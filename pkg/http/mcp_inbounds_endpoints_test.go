package http

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/http/auth"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
)

// stubEndNodeRPCServer is a minimal in-process EndNodeAccess gRPC server used
// to exercise the full HTTP/MCP -> Endpoint -> EndNodeClient -> gRPC roundtrip.
type stubEndNodeRPCServer struct {
	proto.UnimplementedEndNodeAccessServer

	mu            sync.Mutex
	lastGetInbTag string
	listInboundFn func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error)
	getInboundFn  func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error)
	getCertsFn    func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error)
}

func (s *stubEndNodeRPCServer) ListInbound(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
	if s.listInboundFn != nil {
		return s.listInboundFn(ctx, req)
	}
	return &proto.ListInboundRsp{Code: 0}, nil
}

func (s *stubEndNodeRPCServer) GetInbound(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
	s.mu.Lock()
	s.lastGetInbTag = req.GetTag()
	s.mu.Unlock()
	if s.getInboundFn != nil {
		return s.getInboundFn(ctx, req)
	}
	return &proto.GetInboundRsp{Code: 0}, nil
}

func (s *stubEndNodeRPCServer) GetCerts(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
	if s.getCertsFn != nil {
		return s.getCertsFn(ctx, req)
	}
	return &proto.GetCertsRsp{Code: 0}, nil
}

func (s *stubEndNodeRPCServer) getLastInboundTag() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastGetInbTag
}

// startTestEndNode launches an encrypted in-process gRPC EndNodeAccessServer
// and returns a registered *cluster.Node pointing to it.
func startTestEndNode(t *testing.T, name, nodeID, clusterToken string, stub *stubEndNodeRPCServer) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	grpcSrv := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)))
	proto.RegisterEndNodeAccessServer(grpcSrv, stub)
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})

	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	node := &cluster.Node{
		Node: &proto.Node{
			Name:   name,
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: nodeID,
		},
		CreateTime: now,
	}
	node.SetOutToken("peer-out-token")
	node.SetReportHeartBeatTime(now)
	t.Cleanup(node.CloseConn)
	return node
}

type testClusterNodesList struct {
	nodes []*cluster.Node
	token string
}

func (c *testClusterNodesList) GetNodesWithFilter(f cluster.NodeFilter) []*cluster.Node {
	var out []*cluster.Node
	for _, n := range c.nodes {
		if f(n) {
			out = append(out, n)
		}
	}
	return out
}

func (c *testClusterNodesList) GetClusterToken() string { return c.token }

func newInboundsTestServer(t *testing.T, clusterToken string, nodes ...*cluster.Node) *HttpServer {
	t.Helper()
	s := newTestHttpServer(nil)
	s.Name = "node-a"
	s.localNode = &cluster.LocalNode{
		Node: proto.Node{
			Name:   "node-a",
			NodeId: "local-id-a",
			Host:   "127.0.0.1",
			Port:   19000,
		},
	}
	s.clusterNodes = &testClusterNodesList{
		nodes: nodes,
		token: clusterToken,
	}
	return s
}

// ---------------------------------------------------------------------------
// HTTP Backwards Compatibility Tests
// ---------------------------------------------------------------------------

func TestInboundListEndpoint_HTTP(t *testing.T) {
	const clusterToken = "test-cluster-token-123456"

	t.Run("no available node returns 502 via legacy handler and registerEndpoint", func(t *testing.T) {
		s := newInboundsTestServer(t, clusterToken)
		handler := &InboundListHandler{}
		handler.setHttpServer(s)

		r := handlerEngine(http.MethodGet, "/inbounds", handler.handlerFunc)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/inbounds", nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadGateway {
			t.Fatalf("expected 502, got %d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if body.Code != 502 || body.Msg != "no available node" {
			t.Fatalf("unexpected error envelope: %+v", body)
		}
	})

	t.Run("default target=all queries all nodes and returns succList", func(t *testing.T) {
		stubA := &stubEndNodeRPCServer{
			listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
				return &proto.ListInboundRsp{
					Code: 0,
					Inbounds: []*proto.InboundInfo{
						{Container: "xray", Name: "vless-in"},
						{Container: "hysteria", Name: "hy2-in"},
					},
				}, nil
			},
		}
		stubB := &stubEndNodeRPCServer{
			listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
				return &proto.ListInboundRsp{
					Code: 0,
					Inbounds: []*proto.InboundInfo{
						{Container: "snell", Name: "snell-in"},
					},
				}, nil
			},
		}
		nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
		nodeB := startTestEndNode(t, "node-b", "id-b", clusterToken, stubB)
		s := newInboundsTestServer(t, clusterToken, nodeA, nodeB)
		s.registerOn(s.RestfulServer, &HelpHandler{}, http.MethodGet)
		api := s.RestfulServer.Group("/api")
		registerEndpoint(s, api, s.inboundListEndpoint())

		for _, rawURL := range []string{"/api/inbounds", "/api/inbounds?target="} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, rawURL, nil)
			s.RestfulServer.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("%s: expected 200, got %d body=%s", rawURL, w.Code, w.Body.String())
			}
			var got map[string][]map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s: unmarshal response: %v (body=%s)", rawURL, err, w.Body.String())
			}
			if len(got["node-a"]) != 2 || len(got["node-b"]) != 1 {
				t.Fatalf("%s: expected 2 inbounds on node-a and 1 on node-b, got %+v", rawURL, got)
			}
		}

		// Target single node.
		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbounds?target=node-b", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		var single map[string][]map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &single); err != nil {
			t.Fatalf("unmarshal single: %v", err)
		}
		if len(single) != 1 || len(single["node-b"]) != 1 {
			t.Fatalf("expected only node-b, got %+v", single)
		}

		// Verify /help/inbounds matches legacy help text and reflects default target="all" + node map shape.
		wHelp := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(wHelp, httptest.NewRequest(http.MethodGet, "/help/inbounds", nil))
		if wHelp.Code != http.StatusOK || wHelp.Body.String() != (&InboundListHandler{}).help() {
			t.Fatalf("unexpected /help/inbounds: code=%d body=%q", wHelp.Code, wHelp.Body.String())
		}
		if strings.Contains(wHelp.Body.String(), "默认当前节点") || !strings.Contains(wHelp.Body.String(), `默认 "all"`) || !strings.Contains(wHelp.Body.String(), `{"node1":`) {
			t.Fatalf("stale /help/inbounds text: %q", wHelp.Body.String())
		}
	})

	t.Run("RPC failure on all nodes returns 500", func(t *testing.T) {
		stubErr := &stubEndNodeRPCServer{
			listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
				return &proto.ListInboundRsp{Code: 300, Msg: "container down"}, nil
			},
		}
		nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubErr)
		s := newInboundsTestServer(t, clusterToken, nodeA)
		api := s.RestfulServer.Group("/api")
		registerEndpoint(s, api, s.inboundListEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbounds", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "container down") {
			t.Fatalf("expected body to mention 'container down', got %s", w.Body.String())
		}
	})

	t.Run("unregistered remote node returns 500 and mixed target=all returns 200", func(t *testing.T) {
		// Node is valid (fresh CreateTime) so GetTargetNodes returns it,
		// but RegisteredRemote() is false (empty outToken), so ReqToMultiEndNodeServer
		// records it in failedList with "node not registered with cluster yet".
		unregNode := &cluster.Node{
			Node:       &proto.Node{Name: "node-unreg", Host: "127.0.0.1", Port: 19999, NodeId: "id-u"},
			CreateTime: time.Now().Unix(),
		}
		s := newInboundsTestServer(t, clusterToken, unregNode)
		api := s.RestfulServer.Group("/api")
		registerEndpoint(s, api, s.inboundListEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbounds", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "node not registered with cluster yet") {
			t.Fatalf("expected body to mention 'node not registered with cluster yet', got %s", w.Body.String())
		}

		// Mixed registered + unregistered with target=all still returns 200 with the registered node's data.
		stubA := &stubEndNodeRPCServer{
			listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
				return &proto.ListInboundRsp{
					Code:     0,
					Inbounds: []*proto.InboundInfo{{Container: "xray", Name: "vless-ok"}},
				}, nil
			},
		}
		regNode := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
		sMix := newInboundsTestServer(t, clusterToken, regNode, unregNode)
		registerEndpoint(sMix, sMix.RestfulServer.Group("/api"), sMix.inboundListEndpoint())

		wMix := httptest.NewRecorder()
		sMix.RestfulServer.ServeHTTP(wMix, httptest.NewRequest(http.MethodGet, "/api/inbounds?target=all", nil))
		if wMix.Code != http.StatusOK {
			t.Fatalf("expected 200 on mixed target=all, got %d body=%s", wMix.Code, wMix.Body.String())
		}
		if !strings.Contains(wMix.Body.String(), "vless-ok") {
			t.Fatalf("expected registered node data in body, got %s", wMix.Body.String())
		}
	})
}

func TestInboundGetEndpoint_HTTP(t *testing.T) {
	const clusterToken = "test-cluster-token-123456"

	t.Run("container filter accepts all container types and defaults to all", func(t *testing.T) {
		s := newInboundsTestServer(t, clusterToken)
		handler := &InboundGetHandler{}
		handler.setHttpServer(s)
		r := handlerEngine(http.MethodGet, "/inbound", handler.handlerFunc)

		for _, tc := range []struct {
			name       string
			query      string
			wantStatus int
			wantSubstr string
		}{
			{"default empty container proceeds to node check (502)", "src_tag=t1", http.StatusBadGateway, "no available node"},
			{"explicit empty container= proceeds to node check (502)", "container=", http.StatusBadGateway, "no available node"},
			{"container=all proceeds to node check (502)", "container=all", http.StatusBadGateway, "no available node"},
			{"container=ALL proceeds to node check (502)", "container=ALL", http.StatusBadGateway, "no available node"},
			{"explicit container=xray proceeds to node check (502)", "container=xray", http.StatusBadGateway, "no available node"},
			{"snell accepted and proceeds to node check (502)", "container=snell&src_tag=t1", http.StatusBadGateway, "no available node"},
			{"hysteria accepted and proceeds to node check (502)", "container=hysteria", http.StatusBadGateway, "no available node"},
			{"hysteria2 alias accepted and proceeds to node check (502)", "container=hysteria2", http.StatusBadGateway, "no available node"},
			{"mihomo accepted and proceeds to node check (502)", "container=mihomo", http.StatusBadGateway, "no available node"},
			{"singbox accepted and proceeds to node check (502)", "container=singbox", http.StatusBadGateway, "no available node"},
			{"sing-box alias accepted and proceeds to node check (502)", "container=sing-box", http.StatusBadGateway, "no available node"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				url := "/inbound"
				if tc.query != "" {
					url += "?" + tc.query
				}
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
				if w.Code != tc.wantStatus {
					t.Fatalf("expected %d, got %d body=%s", tc.wantStatus, w.Code, w.Body.String())
				}
				var envelope struct {
					Code int    `json:"code"`
					Msg  string `json:"msg"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
					t.Fatalf("unmarshal error body %q: %v", w.Body.String(), err)
				}
				if envelope.Code != tc.wantStatus {
					t.Fatalf("expected code %d, got %+v", tc.wantStatus, envelope)
				}
				if !strings.Contains(envelope.Msg, tc.wantSubstr) {
					t.Fatalf("expected msg %q to contain %q", envelope.Msg, tc.wantSubstr)
				}
			})
		}
	})

	t.Run("success forwards src_tag and returns succList; empty returns code=0 ok", func(t *testing.T) {
		stubA := &stubEndNodeRPCServer{
			getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
				return &proto.GetInboundRsp{Code: 0, Data: `{"tag":"` + req.GetTag() + `","protocol":"vless"}`}, nil
			},
		}
		nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
		s := newInboundsTestServer(t, clusterToken, nodeA)
		s.registerOn(s.RestfulServer, &HelpHandler{}, http.MethodGet)
		api := s.RestfulServer.Group("/api")
		registerEndpoint(s, api, s.inboundGetEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbound?src_tag=my-vless", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		if stubA.getLastInboundTag() != "my-vless" {
			t.Fatalf("expected src_tag 'my-vless' forwarded to RPC, got %q", stubA.getLastInboundTag())
		}
		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal response: %v (body=%s)", err, w.Body.String())
		}
		if !strings.Contains(got["node-a"], `"tag":"my-vless"`) {
			t.Fatalf("unexpected node-a response: %+v", got)
		}

		// Verify /help/inbound matches legacy help text exactly.
		wHelp := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(wHelp, httptest.NewRequest(http.MethodGet, "/help/inbound", nil))
		if wHelp.Code != http.StatusOK || wHelp.Body.String() != (&InboundGetHandler{}).help() {
			t.Fatalf("unexpected /help/inbound: code=%d body=%q", wHelp.Code, wHelp.Body.String())
		}
	})

	t.Run("RPC failure returns 500 and empty succ/failed returns legacy code=0 ok", func(t *testing.T) {
		stubErr := &stubEndNodeRPCServer{
			getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
				return &proto.GetInboundRsp{Code: 300, Msg: "inbound not found"}, nil
			},
		}
		nodeErr := startTestEndNode(t, "node-err", "id-err", clusterToken, stubErr)
		sErr := newInboundsTestServer(t, clusterToken, nodeErr)
		registerEndpoint(sErr, sErr.RestfulServer.Group("/api"), sErr.inboundGetEndpoint())

		w := httptest.NewRecorder()
		sErr.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbound?src_tag=missing", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "inbound not found") {
			t.Fatalf("expected 'inbound not found' in body, got %s", w.Body.String())
		}

		// Unregistered remote node only -> failedList has "node not registered with cluster yet" -> 500.
		unregNode := &cluster.Node{
			Node:       &proto.Node{Name: "node-unreg", Host: "127.0.0.1", Port: 19999, NodeId: "id-u"},
			CreateTime: time.Now().Unix(),
		}
		sUnreg := newInboundsTestServer(t, clusterToken, unregNode)
		registerEndpoint(sUnreg, sUnreg.RestfulServer.Group("/api"), sUnreg.inboundGetEndpoint())

		w2 := httptest.NewRecorder()
		sUnreg.RestfulServer.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/inbound", nil))
		if w2.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d body=%s", w2.Code, w2.Body.String())
		}
		if !strings.Contains(w2.Body.String(), "node not registered with cluster yet") {
			t.Fatalf("expected 'node not registered with cluster yet' in body, got %s", w2.Body.String())
		}

		// Mixed registered + unregistered with target=all still returns 200 with registered node's payload.
		stubOK := &stubEndNodeRPCServer{
			getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
				return &proto.GetInboundRsp{Code: 0, Data: `[{"container":"xray","tag":"ok-in"}]`}, nil
			},
		}
		regNode := startTestEndNode(t, "node-a", "id-a", clusterToken, stubOK)
		sMix := newInboundsTestServer(t, clusterToken, regNode, unregNode)
		registerEndpoint(sMix, sMix.RestfulServer.Group("/api"), sMix.inboundGetEndpoint())

		w3 := httptest.NewRecorder()
		sMix.RestfulServer.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/api/inbound?target=all", nil))
		if w3.Code != http.StatusOK {
			t.Fatalf("expected 200 on mixed target=all, got %d body=%s", w3.Code, w3.Body.String())
		}
		if !strings.Contains(w3.Body.String(), "ok-in") {
			t.Fatalf("expected registered node payload in body, got %s", w3.Body.String())
		}
	})
}

func TestCertsListEndpoint_HTTP(t *testing.T) {
	const clusterToken = "test-cluster-token-123456"

	t.Run("no available node returns 502 via GetCertsHandler", func(t *testing.T) {
		s := newInboundsTestServer(t, clusterToken)
		handler := &GetCertsHandler{}
		handler.setHttpServer(s)

		r := handlerEngine(http.MethodGet, "/getCerts", handler.handlerFunc)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/getCerts", nil))

		if w.Code != http.StatusBadGateway {
			t.Fatalf("expected 502, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "no available node") {
			t.Fatalf("expected 'no available node' in body, got %s", w.Body.String())
		}
	})

	t.Run("default target=all returns certs across nodes and preserves partial success", func(t *testing.T) {
		stubA := &stubEndNodeRPCServer{
			getCertsFn: func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
				return &proto.GetCertsRsp{
					Code: 0,
					Certs: []*proto.Cert{
						{Domain: "a.example.com", ExpireTime: "2027-01-01"},
					},
				}, nil
			},
		}
		stubB := &stubEndNodeRPCServer{
			getCertsFn: func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
				return &proto.GetCertsRsp{
					Code: 0,
					Certs: []*proto.Cert{
						{Domain: "b.example.com", ExpireTime: "2027-06-01"},
					},
				}, nil
			},
		}
		nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
		nodeB := startTestEndNode(t, "node-b", "id-b", clusterToken, stubB)
		s := newInboundsTestServer(t, clusterToken, nodeA, nodeB)
		s.registerOn(s.RestfulServer, &HelpHandler{}, http.MethodGet)
		registerEndpoint(s, s.RestfulServer.Group("/api"), s.certsListEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/getCerts", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		var certs map[string][]map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &certs); err != nil {
			t.Fatalf("unmarshal certs: %v (body=%s)", err, w.Body.String())
		}
		if len(certs["node-a"]) != 1 || certs["node-a"][0]["domain"] != "a.example.com" {
			t.Fatalf("unexpected node-a certs: %+v", certs["node-a"])
		}
		if len(certs["node-b"]) != 1 || certs["node-b"][0]["domain"] != "b.example.com" {
			t.Fatalf("unexpected node-b certs: %+v", certs["node-b"])
		}

		// Verify /help/getCerts matches legacy help text and reflects default target="all" + node map shape.
		wHelp := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(wHelp, httptest.NewRequest(http.MethodGet, "/help/getCerts", nil))
		if wHelp.Code != http.StatusOK || wHelp.Body.String() != (&GetCertsHandler{}).help() {
			t.Fatalf("unexpected /help/getCerts: code=%d body=%q", wHelp.Code, wHelp.Body.String())
		}
		if !strings.Contains(wHelp.Body.String(), `默认 "all"`) || !strings.Contains(wHelp.Body.String(), `{"node1":`) {
			t.Fatalf("stale /help/getCerts text: %q", wHelp.Body.String())
		}
	})

	t.Run("partial RPC failure still returns 200 with successful nodes", func(t *testing.T) {
		stubOK := &stubEndNodeRPCServer{
			getCertsFn: func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
				return &proto.GetCertsRsp{
					Code:  0,
					Certs: []*proto.Cert{{Domain: "ok.example.com", ExpireTime: "2027-03-01"}},
				}, nil
			},
		}
		nodeOK := startTestEndNode(t, "node-ok", "id-ok", clusterToken, stubOK)
		// Unreachable port causes RPC failure on node-fail while node-ok succeeds.
		badLis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		deadPort := badLis.Addr().(*net.TCPAddr).Port
		_ = badLis.Close()
		now := time.Now().Unix()
		nodeFail := &cluster.Node{
			Node:       &proto.Node{Name: "node-fail", Host: "127.0.0.1", Port: int32(deadPort), NodeId: "id-fail"},
			CreateTime: now,
		}
		nodeFail.SetOutToken("peer-out-token")
		nodeFail.SetReportHeartBeatTime(now)
		t.Cleanup(nodeFail.CloseConn)

		s := newInboundsTestServer(t, clusterToken, nodeOK, nodeFail)
		registerEndpoint(s, s.RestfulServer.Group("/api"), s.certsListEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/getCerts", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 on partial failure, got %d body=%s", w.Code, w.Body.String())
		}
		var certs map[string][]map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &certs); err != nil {
			t.Fatalf("unmarshal partial certs: %v", err)
		}
		if len(certs["node-ok"]) != 1 || certs["node-ok"][0]["domain"] != "ok.example.com" {
			t.Fatalf("expected node-ok certs preserved, got %+v", certs)
		}
		if _, exists := certs["node-fail"]; exists {
			t.Fatalf("did not expect failed node in succList, got %+v", certs)
		}
	})
}

// ---------------------------------------------------------------------------
// MCP Integration Tests (Real MCP Client + StreamableClientTransport)
// ---------------------------------------------------------------------------

func TestMCP_InboundsAndCertsEndpoints(t *testing.T) {
	const clusterToken = "mcp-inbounds-cluster-token"

	stubA := &stubEndNodeRPCServer{
		listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
			return &proto.ListInboundRsp{
				Code: 0,
				Inbounds: []*proto.InboundInfo{
					{Container: "xray", Name: "xray-vless"},
					{Container: "mihomo", Name: "mihomo-hy2"},
				},
			}, nil
		},
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			return &proto.GetInboundRsp{
				Code: 0,
				Data: `{"node":"node-a","tag":"` + req.GetTag() + `"}`,
			}, nil
		},
		getCertsFn: func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
			return &proto.GetCertsRsp{
				Code: 0,
				Certs: []*proto.Cert{
					{Domain: "alpha.example.com", ExpireTime: "2027-02-01"},
				},
			}, nil
		},
	}
	stubB := &stubEndNodeRPCServer{
		listInboundFn: func(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
			return &proto.ListInboundRsp{
				Code: 0,
				Inbounds: []*proto.InboundInfo{
					{Container: "snell", Name: "snell-main"},
				},
			}, nil
		},
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			return &proto.GetInboundRsp{
				Code: 0,
				Data: `{"node":"node-b","tag":"` + req.GetTag() + `"}`,
			}, nil
		},
		getCertsFn: func(ctx context.Context, req *proto.GetCertsReq) (*proto.GetCertsRsp, error) {
			return &proto.GetCertsRsp{
				Code: 0,
				Certs: []*proto.Cert{
					{Domain: "beta.example.com", ExpireTime: "2027-08-01"},
				},
			}, nil
		},
	}

	nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
	nodeB := startTestEndNode(t, "node-b", "id-b", clusterToken, stubB)

	s := newInboundsTestServer(t, clusterToken, nodeA, nodeB)
	s.MCPReadOnly = true // all 3 endpoints are ReadOnly: true and must remain visible in read-only mode
	adminGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret), auth.AdminOnly())
	registerEndpoint(s, adminGroup, s.inboundListEndpoint())
	registerEndpoint(s, adminGroup, s.inboundGetEndpoint())
	registerEndpoint(s, adminGroup, s.certsListEndpoint())
	RegisterMCP(s)

	ts := httptest.NewServer(s.RestfulServer)
	defer ts.Close()

	ctx := context.Background()

	t.Run("admin sees all 3 read-only tools and normal JWT user sees none", func(t *testing.T) {
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
		adminList, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("admin ListTools failed: %v", err)
		}
		got := toolNames(adminList.Tools)
		want := []string{"get_inbound", "list_certs", "list_inbounds"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("admin tools mismatch: got %v want %v", got, want)
		}
		for _, tl := range adminList.Tools {
			if tl.Description == "" {
				t.Errorf("tool %s missing description", tl.Name)
			}
			if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
				t.Errorf("tool %s expected ReadOnlyHint=true, got %+v", tl.Name, tl.Annotations)
			}
			if tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
				t.Errorf("tool %s expected DestructiveHint=false, got %+v", tl.Name, tl.Annotations)
			}
			schemaBytes, err := json.Marshal(tl.InputSchema)
			if err != nil {
				t.Fatalf("marshal schema for %s: %v", tl.Name, err)
			}
			var schemaMap struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
				Required []string `json:"required"`
			}
			if err := json.Unmarshal(schemaBytes, &schemaMap); err != nil {
				t.Fatalf("unmarshal schema for %s: %v", tl.Name, err)
			}
			if len(schemaMap.Required) != 0 {
				t.Errorf("tool %s should have all optional params, got required=%v", tl.Name, schemaMap.Required)
			}
			if prop, ok := schemaMap.Properties["target"]; !ok || prop.Description == "" {
				t.Errorf("tool %s missing target property description in schema: %s", tl.Name, string(schemaBytes))
			}
			if tl.Name == "get_inbound" {
				for _, field := range []string{"src_tag", "container"} {
					if prop, ok := schemaMap.Properties[field]; !ok || prop.Description == "" {
						t.Errorf("get_inbound missing %s property description in schema: %s", field, string(schemaBytes))
					}
				}
			}
		}

		// Normal JWT user MUST NOT see any of the 3 admin-only tools.
		normalJWT := makeJWT(t, s, "alice", "normal")
		userSess := connectMCPClient(t, ts.URL, map[string]string{"Authorization": "Bearer " + normalJWT})
		userList, err := userSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("normal user ListTools failed: %v", err)
		}
		if len(userList.Tools) != 0 {
			t.Fatalf("expected normal user to see 0 admin tools, got %v", toolNames(userList.Tools))
		}

		// Calling any admin tool directly as normal user must fail.
		for _, name := range want {
			if _, err := userSess.CallTool(ctx, &mcp.CallToolParams{Name: name}); err == nil {
				t.Fatalf("expected error when normal user calls admin tool %s", name)
			}
		}
	})

	t.Run("list_inbounds default target=all and single target", func(t *testing.T) {
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})

		res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_inbounds"})
		if err != nil {
			t.Fatalf("CallTool list_inbounds: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, res))
		}
		var all map[string][]map[string]any
		if err := json.Unmarshal([]byte(extractText(t, res)), &all); err != nil {
			t.Fatalf("unmarshal list_inbounds: %v", err)
		}
		if len(all["node-a"]) != 2 || len(all["node-b"]) != 1 {
			t.Fatalf("expected both node-a (2) and node-b (1) when target omitted, got %+v", all)
		}

		resSingle, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "list_inbounds",
			Arguments: map[string]any{"target": "node-b"},
		})
		if err != nil {
			t.Fatalf("CallTool list_inbounds single: %v", err)
		}
		if resSingle.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, resSingle))
		}
		var onlyB map[string][]map[string]any
		if err := json.Unmarshal([]byte(extractText(t, resSingle)), &onlyB); err != nil {
			t.Fatalf("unmarshal single: %v", err)
		}
		if len(onlyB) != 1 || len(onlyB["node-b"]) != 1 {
			t.Fatalf("expected only node-b, got %+v", onlyB)
		}
	})

	t.Run("get_inbound defaults parity (target=all, container=all) and mismatch errors", func(t *testing.T) {
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})

		// Omitted args -> target="all", container="" (all containers)
		res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "get_inbound"})
		if err != nil {
			t.Fatalf("CallTool get_inbound: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, res))
		}
		var gotAll map[string]string
		if err := json.Unmarshal([]byte(extractText(t, res)), &gotAll); err != nil {
			t.Fatalf("unmarshal get_inbound: %v", err)
		}
		if _, okA := gotAll["node-a"]; !okA {
			t.Fatalf("expected node-a in default get_inbound response, got %+v", gotAll)
		}
		if _, okB := gotAll["node-b"]; !okB {
			t.Fatalf("expected node-b in default get_inbound response, got %+v", gotAll)
		}

		// With src_tag & empty container (queries all) & single target
		resTag, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": "node-a", "src_tag": "vless-443", "container": ""},
		})
		if err != nil {
			t.Fatalf("CallTool get_inbound with src_tag: %v", err)
		}
		if resTag.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, resTag))
		}
		var gotTag map[string]string
		if err := json.Unmarshal([]byte(extractText(t, resTag)), &gotTag); err != nil {
			t.Fatalf("unmarshal get_inbound tag: %v", err)
		}
		if len(gotTag) != 1 || !strings.Contains(gotTag["node-a"], `"tag":"vless-443"`) {
			t.Fatalf("unexpected get_inbound response: %+v", gotTag)
		}

		// container="snell" with src_tag="" is now accepted and filters to "[]" for legacy xray objects.
		resSnellList, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"container": "snell"},
		})
		if err != nil {
			t.Fatalf("CallTool get_inbound(container=snell): %v", err)
		}
		if resSnellList.IsError {
			t.Fatalf("expected success for container=snell without src_tag, got IsError: %s", extractText(t, resSnellList))
		}

		// Container mismatch when src_tag belongs to another container (legacy response treated as xray) -> MCP IsError: true
		resMismatch, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": "node-a", "src_tag": "vless-443", "container": "snell"},
		})
		if err != nil {
			t.Fatalf("expected tool error (IsError=true), not protocol error: %v", err)
		}
		if !resMismatch.IsError {
			t.Fatalf("expected IsError=true for container mismatch on src_tag")
		}
		if txt := extractText(t, resMismatch); !strings.Contains(txt, `belongs to container "xray", not "snell"`) {
			t.Fatalf("unexpected error text: %q", txt)
		}
	})

	t.Run("list_certs default target=all and single target", func(t *testing.T) {
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})

		res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_certs"})
		if err != nil {
			t.Fatalf("CallTool list_certs: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, res))
		}
		var all map[string][]map[string]any
		if err := json.Unmarshal([]byte(extractText(t, res)), &all); err != nil {
			t.Fatalf("unmarshal list_certs: %v", err)
		}
		if len(all["node-a"]) != 1 || len(all["node-b"]) != 1 {
			t.Fatalf("expected certs from both nodes when target omitted, got %+v", all)
		}

		resSingle, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "list_certs",
			Arguments: map[string]any{"target": "node-a"},
		})
		if err != nil {
			t.Fatalf("CallTool list_certs single: %v", err)
		}
		if resSingle.IsError {
			t.Fatalf("unexpected IsError: %s", extractText(t, resSingle))
		}
		var onlyA map[string][]map[string]any
		if err := json.Unmarshal([]byte(extractText(t, resSingle)), &onlyA); err != nil {
			t.Fatalf("unmarshal single certs: %v", err)
		}
		if len(onlyA) != 1 || onlyA["node-a"][0]["domain"] != "alpha.example.com" {
			t.Fatalf("expected only node-a cert, got %+v", onlyA)
		}
	})

	t.Run("all 3 tools return IsError=true on no available node", func(t *testing.T) {
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})

		for _, toolName := range []string{"list_inbounds", "get_inbound", "list_certs"} {
			res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      toolName,
				Arguments: map[string]any{"target": "nonexistent-node"},
			})
			if err != nil {
				t.Fatalf("%s: expected tool error (IsError=true), not protocol error: %v", toolName, err)
			}
			if !res.IsError {
				t.Fatalf("%s: expected IsError=true when target has no available node", toolName)
			}
			if txt := extractText(t, res); !strings.Contains(txt, "no available node") {
				t.Fatalf("%s: expected 'no available node' in error text, got %q", toolName, txt)
			}
		}
	})
}

func TestInboundGet_MultiContainer_HTTPAndMCP(t *testing.T) {
	const clusterToken = "multi-container-get-inbound-token"

	detailXray := `{"container":"xray","tag":"x-vless","protocol":"vless","port":10001,"listen_addr":"127.0.0.1","transport":"tcp","security":"reality","inbound_type":"direct","extensions":{"password":"ext-pw-secret"},"native":{"tag":"x-vless","protocol":"vless","port":10001,"settings":{"clients":[{"id":"xray-uuid-secret","email":"alice@example.com"}]},"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"privateKey":"xray-priv-secret","publicKey":"xray-pub-ok"}}}}`
	detailMihomoChain := `{"container":"mihomo","tag":"mh-chain","protocol":"shadowsocks","port":10002,"listen_addr":"127.0.0.1","transport":"tcp","security":"none","inbound_type":"chain","groups":["vip"],"remark":"HK Chain","chain_protocol":"socks5","chain_target":"198.51.100.10:1080","extensions":{"obfs_password":"mh-obfs-ext-secret"},"native":{"name":"mh-chain","type":"ss","users":{"default":"mh-ss-pw-secret"}}}`
	detailSnell := `{"container":"snell","tag":"snell-default","protocol":"snell","port":16160,"listen_addr":"127.0.0.1","transport":"tcp","security":"none","inbound_type":"direct","native":{"tag":"snell-default","protocol":"snell","port":16160,"psk":"snell-psk-secret","version":"v5.0.1"}}`
	detailHysteria := `{"container":"hysteria","tag":"hysteria-default","protocol":"hysteria2","port":9443,"listen_addr":"127.0.0.1","transport":"quic","security":"tls","inbound_type":"direct","native":{"tag":"hysteria-default","protocol":"hysteria2","port":9443,"auth_token":"hy-auth-secret"}}`
	detailSingbox := `{"container":"singbox","tag":"sb-tuic","protocol":"tuic","port":20443,"listen_addr":"127.0.0.1","transport":"quic","security":"tls","inbound_type":"direct","native":{"type":"tuic","tag":"sb-tuic","users":[{"uuid":"sb-uuid-secret","password":"sb-pw-secret"}]}}`

	nodeADetailsByTag := map[string]string{
		"x-vless":          detailXray,
		"mh-chain":         detailMihomoChain,
		"snell-default":    detailSnell,
		"hysteria-default": detailHysteria,
		"sb-tuic":          detailSingbox,
		"shared-tag":       `{"container":"mihomo","tag":"shared-tag","protocol":"vmess","port":10099,"listen_addr":"127.0.0.1","inbound_type":"direct","native":{"users":[{"uuid":"nodea-shared-secret"}]}}`,
	}
	nodeAAllJSON := "[" + strings.Join([]string{
		detailHysteria,
		detailMihomoChain,
		detailSingbox,
		detailSnell,
		detailXray,
	}, ",") + "]"

	nodeBLegacyObject := `{"tag":"legacy-vless","protocol":"vless","port":443,"listen":"0.0.0.0","settings":{"clients":[{"id":"legacy-uuid-secret","email":"bob@example.com"}]},"streamSettings":{"realitySettings":{"privateKey":"legacy-priv-secret","publicKey":"legacy-pub-ok"}}}`

	stubA := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			tag := strings.TrimSpace(req.GetTag())
			if tag == "" {
				return &proto.GetInboundRsp{Code: 0, Data: nodeAAllJSON}, nil
			}
			if payload, ok := nodeADetailsByTag[tag]; ok {
				return &proto.GetInboundRsp{Code: 0, Data: payload}, nil
			}
			return &proto.GetInboundRsp{Code: 901, Msg: "inbound with tag(" + tag + ") is not exist"}, nil
		},
	}
	stubB := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			tag := strings.TrimSpace(req.GetTag())
			if tag == "shared-tag" {
				return &proto.GetInboundRsp{
					Code: 0,
					Data: `{"container":"xray","tag":"shared-tag","protocol":"vless","port":10100,"listen_addr":"127.0.0.1","inbound_type":"direct","native":{"settings":{"clients":[{"id":"nodeb-shared-secret"}]}}}`,
				}, nil
			}
			if tag == "" || tag == "legacy-vless" {
				return &proto.GetInboundRsp{Code: 0, Data: nodeBLegacyObject}, nil
			}
			return &proto.GetInboundRsp{Code: 901, Msg: "inbound with tag(" + tag + ") is not exist"}, nil
		},
	}

	nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stubA)
	nodeB := startTestEndNode(t, "node-b", "id-b", clusterToken, stubB)
	s := newInboundsTestServer(t, clusterToken, nodeA, nodeB)
	adminGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret), auth.AdminOnly())
	registerEndpoint(s, adminGroup, s.inboundGetEndpoint())
	RegisterMCP(s)

	ts := httptest.NewServer(s.RestfulServer)
	defer ts.Close()

	httpGet := func(t *testing.T, query string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/inbound"+query, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-Token", s.token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("HTTP GET %s: %v", query, err)
		}
		defer resp.Body.Close()
		var raw json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			t.Fatalf("decode response body: %v", err)
		}
		return resp.StatusCode, raw
	}

	ctx := context.Background()
	adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})

	allSecrets := []string{
		"ext-pw-secret",
		"xray-uuid-secret",
		"xray-priv-secret",
		"mh-obfs-ext-secret",
		"mh-ss-pw-secret",
		"snell-psk-secret",
		"hy-auth-secret",
		"sb-uuid-secret",
		"sb-pw-secret",
		"legacy-uuid-secret",
		"legacy-priv-secret",
	}

	t.Run("container empty and all return all containers including future singbox and redact only on MCP", func(t *testing.T) {
		for _, containerArg := range []string{"", "all", " ALL "} {
			q := "?target=node-a"
			mcpArgs := map[string]any{"target": "node-a"}
			if containerArg != "" {
				q += "&container=" + strings.TrimSpace(containerArg)
				mcpArgs["container"] = containerArg
			}

			code, body := httpGet(t, q)
			if code != http.StatusOK {
				t.Fatalf("HTTP %s status=%d body=%s", q, code, string(body))
			}
			var httpMap map[string]string
			if err := json.Unmarshal(body, &httpMap); err != nil {
				t.Fatalf("unmarshal HTTP map: %v", err)
			}
			var httpItems []map[string]any
			if err := json.Unmarshal([]byte(httpMap["node-a"]), &httpItems); err != nil {
				t.Fatalf("unmarshal node-a array: %v", err)
			}
			if len(httpItems) != 5 {
				t.Fatalf("container=%q: expected 5 containers on node-a, got %d (%s)", containerArg, len(httpItems), httpMap["node-a"])
			}
			// HTTP Admin response MUST remain verbatim with plaintext credentials.
			for _, sec := range allSecrets[:9] {
				if !strings.Contains(httpMap["node-a"], sec) {
					t.Errorf("HTTP Admin GET /api/inbound missing verbatim secret %q", sec)
				}
			}

			// MCP response MUST redact every credential while keeping chain summary & publicKey.
			mcpRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "get_inbound",
				Arguments: mcpArgs,
			})
			if err != nil || mcpRes.IsError {
				t.Fatalf("MCP get_inbound(%v) failed: err=%v res=%+v", mcpArgs, err, mcpRes)
			}
			mcpText := extractText(t, mcpRes)
			var mcpMap map[string]string
			if err := json.Unmarshal([]byte(mcpText), &mcpMap); err != nil {
				t.Fatalf("unmarshal MCP map: %v", err)
			}
			for _, sec := range allSecrets[:9] {
				if strings.Contains(mcpMap["node-a"], sec) {
					t.Errorf("SECURITY: MCP get_inbound leaked secret %q: %s", sec, mcpMap["node-a"])
				}
			}
			if !strings.Contains(mcpMap["node-a"], "[REDACTED]") ||
				!strings.Contains(mcpMap["node-a"], `"chain_protocol":"socks5"`) ||
				!strings.Contains(mcpMap["node-a"], `"chain_target":"198.51.100.10:1080"`) ||
				!strings.Contains(mcpMap["node-a"], `"publicKey":"xray-pub-ok"`) {
				t.Errorf("MCP sanitized output missing expected metadata/markers: %s", mcpMap["node-a"])
			}
		}
	})

	t.Run("container filter with src_tag unset across xray/mihomo/snell/hysteria/hysteria2/singbox and unknown", func(t *testing.T) {
		cases := []struct {
			containerParam string
			wantTags       []string
		}{
			{"xray", []string{"x-vless"}},
			{"mihomo", []string{"mh-chain"}},
			{"snell", []string{"snell-default"}},
			{"hysteria", []string{"hysteria-default"}},
			{"hysteria2", []string{"hysteria-default"}},
			{"  HYSTERIA2 ", []string{"hysteria-default"}},
			{"singbox", []string{"sb-tuic"}},
			{"sing-box", []string{"sb-tuic"}},
			{"  SING-BOX ", []string{"sb-tuic"}},
			{"caddy", []string{}},
		}
		for _, tc := range cases {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/inbound", nil)
			q := req.URL.Query()
			q.Set("target", "node-a")
			q.Set("container", tc.containerParam)
			req.URL.RawQuery = q.Encode()
			req.Header.Set("X-Token", s.token)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("HTTP %q: %v", tc.containerParam, err)
			}
			var httpMap map[string]string
			err = json.NewDecoder(resp.Body).Decode(&httpMap)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("HTTP %q status=%d err=%v", tc.containerParam, resp.StatusCode, err)
			}

			var items []struct {
				Tag string `json:"tag"`
			}
			if err := json.Unmarshal([]byte(httpMap["node-a"]), &items); err != nil {
				t.Fatalf("HTTP %q invalid array %q: %v", tc.containerParam, httpMap["node-a"], err)
			}
			gotTags := make([]string, 0, len(items))
			for _, it := range items {
				gotTags = append(gotTags, it.Tag)
			}
			if !reflect.DeepEqual(gotTags, tc.wantTags) {
				t.Errorf("HTTP container=%q tags=%v, want %v", tc.containerParam, gotTags, tc.wantTags)
			}

			// Verify MCP parity with same filter.
			mcpRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "get_inbound",
				Arguments: map[string]any{"target": "node-a", "container": tc.containerParam},
			})
			if err != nil || mcpRes.IsError {
				t.Fatalf("MCP container=%q failed: err=%v res=%+v", tc.containerParam, err, mcpRes)
			}
			var mcpMap map[string]string
			if err := json.Unmarshal([]byte(extractText(t, mcpRes)), &mcpMap); err != nil {
				t.Fatalf("unmarshal MCP map: %v", err)
			}
			var mcpItems []struct {
				Tag string `json:"tag"`
			}
			if err := json.Unmarshal([]byte(mcpMap["node-a"]), &mcpItems); err != nil {
				t.Fatalf("MCP %q invalid array %q: %v", tc.containerParam, mcpMap["node-a"], err)
			}
			gotMCPTags := make([]string, 0, len(mcpItems))
			for _, it := range mcpItems {
				gotMCPTags = append(gotMCPTags, it.Tag)
			}
			if !reflect.DeepEqual(gotMCPTags, tc.wantTags) {
				t.Errorf("MCP container=%q tags=%v, want %v", tc.containerParam, gotMCPTags, tc.wantTags)
			}
			for _, sec := range allSecrets[:9] {
				if strings.Contains(mcpMap["node-a"], sec) {
					t.Errorf("SECURITY: MCP container=%q leaked secret %q", tc.containerParam, sec)
				}
			}
		}
	})

	t.Run("container filter with src_tag set matches normalized container and rejects mismatch", func(t *testing.T) {
		matchCases := []struct {
			srcTag    string
			container string
			wantCT    string
			secret    string
		}{
			{"x-vless", "xray", "xray", "xray-uuid-secret"},
			{"mh-chain", "mihomo", "mihomo", "mh-ss-pw-secret"},
			{"snell-default", "snell", "snell", "snell-psk-secret"},
			{"hysteria-default", "hysteria", "hysteria", "hy-auth-secret"},
			{"hysteria-default", "hysteria2", "hysteria", "hy-auth-secret"},
			{"sb-tuic", "singbox", "singbox", "sb-pw-secret"},
			{"mh-chain", "all", "mihomo", "mh-ss-pw-secret"},
		}
		for _, tc := range matchCases {
			code, body := httpGet(t, "?target=node-a&src_tag="+tc.srcTag+"&container="+tc.container)
			if code != http.StatusOK {
				t.Fatalf("HTTP (%s,%s) status=%d body=%s", tc.srcTag, tc.container, code, string(body))
			}
			var httpMap map[string]string
			_ = json.Unmarshal(body, &httpMap)
			if !strings.Contains(httpMap["node-a"], `"container":"`+tc.wantCT+`"`) || !strings.Contains(httpMap["node-a"], tc.secret) {
				t.Errorf("HTTP (%s,%s) unexpected body: %s", tc.srcTag, tc.container, httpMap["node-a"])
			}

			mcpRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "get_inbound",
				Arguments: map[string]any{"target": "node-a", "src_tag": tc.srcTag, "container": tc.container},
			})
			if err != nil || mcpRes.IsError {
				t.Fatalf("MCP (%s,%s) failed: err=%v res=%+v", tc.srcTag, tc.container, err, mcpRes)
			}
			mcpText := extractText(t, mcpRes)
			if strings.Contains(mcpText, tc.secret) {
				t.Errorf("SECURITY: MCP (%s,%s) leaked secret %q: %s", tc.srcTag, tc.container, tc.secret, mcpText)
			}
			if !strings.Contains(mcpText, "[REDACTED]") {
				t.Errorf("MCP (%s,%s) expected [REDACTED], got %s", tc.srcTag, tc.container, mcpText)
			}
		}

		// Container mismatch rejection (all nodes failed -> HTTP 500 / MCP IsError=true).
		code, body := httpGet(t, "?target=node-a&src_tag=mh-chain&container=xray")
		if code != http.StatusInternalServerError {
			t.Fatalf("HTTP mismatch expected 500, got %d body=%s", code, string(body))
		}
		var errEnv struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(body, &errEnv); err != nil {
			t.Fatalf("unmarshal HTTP mismatch error body: %v (%s)", err, string(body))
		}
		if !strings.Contains(errEnv.Msg, `inbound "mh-chain" belongs to container "mihomo", not "xray"`) {
			t.Fatalf("HTTP mismatch unexpected error message: %+v", errEnv)
		}

		mcpErrRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": "node-a", "src_tag": "mh-chain", "container": "xray"},
		})
		if err != nil {
			t.Fatalf("MCP mismatch expected IsError=true, not transport err: %v", err)
		}
		if !mcpErrRes.IsError || !strings.Contains(extractText(t, mcpErrRes), `inbound "mh-chain" belongs to container "mihomo", not "xray"`) {
			t.Fatalf("MCP mismatch unexpected response: isErr=%v text=%s", mcpErrRes.IsError, extractText(t, mcpErrRes))
		}

		// Multi-node partial match: node-a has shared-tag in mihomo, node-b has shared-tag in xray.
		// Filtering container=xray keeps node-b and excludes node-a.
		partialCode, partialBody := httpGet(t, "?target=all&src_tag=shared-tag&container=xray")
		if partialCode != http.StatusOK {
			t.Fatalf("HTTP partial match expected 200, got %d body=%s", partialCode, string(partialBody))
		}
		var partialMap map[string]string
		_ = json.Unmarshal(partialBody, &partialMap)
		if _, hasA := partialMap["node-a"]; hasA {
			t.Errorf("expected node-a (mihomo) filtered out from container=xray partial response: %+v", partialMap)
		}
		if !strings.Contains(partialMap["node-b"], "nodeb-shared-secret") {
			t.Errorf("expected node-b (xray) preserved in partial response: %+v", partialMap)
		}
	})

	t.Run("legacy pre-v2.10.2 node JSON compatibility", func(t *testing.T) {
		// src_tag unset: container=xray keeps legacy single object; container=mihomo replaces with "[]".
		codeX, bodyX := httpGet(t, "?target=node-b&container=xray")
		if codeX != http.StatusOK {
			t.Fatalf("HTTP legacy container=xray status=%d body=%s", codeX, string(bodyX))
		}
		var mapX map[string]string
		_ = json.Unmarshal(bodyX, &mapX)
		if !strings.Contains(mapX["node-b"], `"tag":"legacy-vless"`) || !strings.Contains(mapX["node-b"], "legacy-uuid-secret") {
			t.Errorf("expected legacy single object kept verbatim on HTTP container=xray: %s", mapX["node-b"])
		}

		codeM, bodyM := httpGet(t, "?target=node-b&container=mihomo")
		if codeM != http.StatusOK {
			t.Fatalf("HTTP legacy container=mihomo status=%d body=%s", codeM, string(bodyM))
		}
		var mapM map[string]string
		_ = json.Unmarshal(bodyM, &mapM)
		if strings.TrimSpace(mapM["node-b"]) != "[]" {
			t.Errorf("expected legacy object replaced with [] for container=mihomo, got %q", mapM["node-b"])
		}

		// src_tag set: container=xray succeeds (treated as xray) and MCP redacts legacy secrets; container=mihomo rejects.
		mcpRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": "node-b", "src_tag": "legacy-vless", "container": "xray"},
		})
		if err != nil || mcpRes.IsError {
			t.Fatalf("MCP legacy src_tag+xray failed: err=%v res=%+v", err, mcpRes)
		}
		mcpText := extractText(t, mcpRes)
		for _, sec := range []string{"legacy-uuid-secret", "legacy-priv-secret"} {
			if strings.Contains(mcpText, sec) {
				t.Errorf("SECURITY: MCP legacy get_inbound leaked %q: %s", sec, mcpText)
			}
		}
		if !strings.Contains(mcpText, "legacy-pub-ok") {
			t.Errorf("MCP legacy get_inbound lost non-secret publicKey: %s", mcpText)
		}

		codeMismatch, bodyMismatch := httpGet(t, "?target=node-b&src_tag=legacy-vless&container=mihomo")
		var legacyErrEnv struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		_ = json.Unmarshal(bodyMismatch, &legacyErrEnv)
		if codeMismatch != http.StatusInternalServerError || !strings.Contains(legacyErrEnv.Msg, `belongs to container "xray", not "mihomo"`) {
			t.Fatalf("legacy src_tag+mihomo mismatch got status=%d env=%+v raw=%s", codeMismatch, legacyErrEnv, string(bodyMismatch))
		}
	})

	t.Run("MCPSanitize never mutates original HTTP response and preserves code=0 ok envelope", func(t *testing.T) {
		ep := s.inboundGetEndpoint()
		resp, err := ep.Execute(ctx, Caller{Username: "admin", Role: "admin"}, InboundGetReq{
			Target: "node-a",
		})
		if err != nil {
			t.Fatalf("ep.Execute failed: %v", err)
		}
		origMap := resp.(map[string]any)
		origCopy := origMap["node-a"].(string)

		sanitized := ep.MCPSanitize(resp).(map[string]any)
		if origMap["node-a"].(string) != origCopy {
			t.Fatal("MCPSanitize mutated original response map in place")
		}
		for _, sec := range allSecrets[:9] {
			if !strings.Contains(origMap["node-a"].(string), sec) {
				t.Errorf("original response lost secret %q after MCPSanitize", sec)
			}
			if strings.Contains(sanitized["node-a"].(string), sec) {
				t.Errorf("sanitized response leaked secret %q", sec)
			}
		}

		// Legacy empty fallback gin.H{"code": 0, "msg": "ok"} must not be corrupted into "[REDACTED]".
		env := gin.H{"code": 0, "msg": "ok"}
		sanitizedEnv := sanitizeInboundGetResponseForMCP(env).(gin.H)
		if sanitizedEnv["code"] != 0 || sanitizedEnv["msg"] != "ok" {
			t.Fatalf("status envelope corrupted by MCPSanitize: %+v", sanitizedEnv)
		}
		sanitizedEnv["msg"] = "mutated"
		if env["msg"] != "ok" {
			t.Fatal("mutating sanitized status envelope mutated input gin.H")
		}
	})
}

func TestInboundGet_MCPRedactsAllP0SecretFields(t *testing.T) {
	const clusterToken = "mcp-p0-redaction-token-123"

	p0Secrets := []string{
		"cert-key-pem-secret",
		"mldsa65-seed-native-secret",
		"ext-reality-mldsa65-seed-secret",
		"ext-reality-priv-key-secret",
		"socks-account-pass-secret",
		"quic-settings-key-secret",
		"kcp-settings-seed-secret",
		"wg-secret-key-secret",
		"tls-ech-server-keys-secret",
	}

	detailPayload := `{"container":"xray","tag":"p0-in","protocol":"vless","port":10443,"listen_addr":"127.0.0.1","inbound_type":"direct","extensions":{"reality_mldsa65_seed":"ext-reality-mldsa65-seed-secret","reality_private_key":"ext-reality-priv-key-secret","reality_public_key":"ext-pub-ok"},"native":{"tag":"p0-in","settings":{"secretKey":"wg-secret-key-secret","accounts":[{"user":"socks-user-ok","pass":"socks-account-pass-secret"}]},"streamSettings":{"tlsSettings":{"certificates":[{"certificateFile":"/etc/ssl/cert.pem","key":"cert-key-pem-secret"}],"echServerKeys":"tls-ech-server-keys-secret"},"realitySettings":{"privateKey":"native-priv-secret","mldsa65Seed":"mldsa65-seed-native-secret","publicKey":"native-pub-ok"},"quicSettings":{"key":"quic-settings-key-secret"},"kcpSettings":{"seed":"kcp-settings-seed-secret"}}}}`
	listPayload := `[` + detailPayload + `]`

	stub := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			if strings.TrimSpace(req.GetTag()) == "" {
				return &proto.GetInboundRsp{Code: 0, Data: listPayload}, nil
			}
			return &proto.GetInboundRsp{Code: 0, Data: detailPayload}, nil
		},
	}

	nodeA := startTestEndNode(t, "node-a", "id-a", clusterToken, stub)
	s := newInboundsTestServer(t, clusterToken, nodeA)
	s.MCPReadOnly = true
	adminGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret), auth.AdminOnly())
	registerEndpoint(s, adminGroup, s.inboundGetEndpoint())
	RegisterMCP(s)

	ts := httptest.NewServer(s.RestfulServer)
	defer ts.Close()

	// HTTP Admin must preserve verbatim secrets.
	reqHTTP, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/inbound?target=node-a&src_tag=p0-in", nil)
	reqHTTP.Header.Set("X-Token", s.token)
	httpResp, err := ts.Client().Do(reqHTTP)
	if err != nil {
		t.Fatalf("HTTP GET /api/inbound: %v", err)
	}
	defer httpResp.Body.Close()
	var httpMap map[string]string
	if err := json.NewDecoder(httpResp.Body).Decode(&httpMap); err != nil {
		t.Fatalf("decode HTTP map: %v", err)
	}
	for _, sec := range p0Secrets {
		if !strings.Contains(httpMap["node-a"], sec) {
			t.Fatalf("HTTP GET /api/inbound missing verbatim secret %q", sec)
		}
	}

	// MCP get_inbound must redact EVERY P0 #1 secret field in both single-object and array responses.
	ctx := context.Background()
	adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
	for _, args := range []map[string]any{
		{"target": "node-a", "src_tag": "p0-in"},
		{"target": "node-a"},
	} {
		mcpRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: args,
		})
		if err != nil || mcpRes.IsError {
			t.Fatalf("MCP get_inbound(%v) failed: err=%v res=%+v", args, err, mcpRes)
		}
		var mcpMap map[string]string
		if err := json.Unmarshal([]byte(extractText(t, mcpRes)), &mcpMap); err != nil {
			t.Fatalf("unmarshal MCP map: %v", err)
		}
		sanitized := mcpMap["node-a"]
		for _, sec := range p0Secrets {
			if strings.Contains(sanitized, sec) {
				t.Errorf("SECURITY: MCP get_inbound(%v) leaked P0 secret %q in %s", args, sec, sanitized)
			}
		}
		// Non-secret fields must remain intact.
		for _, keep := range []string{"ext-pub-ok", "socks-user-ok", "/etc/ssl/cert.pem", "native-pub-ok", "[REDACTED]"} {
			if !strings.Contains(sanitized, keep) {
				t.Errorf("MCP get_inbound(%v) unexpectedly stripped %q in %s", args, keep, sanitized)
			}
		}
	}
}

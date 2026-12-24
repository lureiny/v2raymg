package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/http/auth"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
)

const bandwidthTestClusterToken = "bandwidth-test-cluster-token-123456"

type bandwidthFakeRPCServer struct {
	proto.UnimplementedEndNodeAccessServer

	mu sync.Mutex

	nodeBandwidthRsp     *proto.GetNodeBandwidthRsp
	nodeBandwidthErr     error
	nodeBandwidthCalls   int
	setNodeBandwidthReqs []*proto.SetNodeBandwidthReq
	setNodeBandwidthRsp  *proto.SetNodeBandwidthRsp
	setNodeBandwidthErr  error

	setInboundBandwidthReqs []*proto.SetInboundBandwidthReq
	setInboundBandwidthRsp  *proto.SetInboundBandwidthRsp
	setInboundBandwidthErr  error

	fastAddReqs []*proto.FastAddInboundReq
	fastAddErr  error

	statusRsp *proto.NodeStatus
}

func (f *bandwidthFakeRPCServer) GetNodeBandwidth(_ context.Context, _ *proto.GetNodeBandwidthReq) (*proto.GetNodeBandwidthRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodeBandwidthCalls++
	if f.nodeBandwidthErr != nil {
		return nil, f.nodeBandwidthErr
	}
	if f.nodeBandwidthRsp != nil {
		return f.nodeBandwidthRsp, nil
	}
	return &proto.GetNodeBandwidthRsp{Code: 0, Msg: "ok", UploadBps: 1024, DownloadBps: 2048}, nil
}

func (f *bandwidthFakeRPCServer) SetNodeBandwidth(_ context.Context, req *proto.SetNodeBandwidthReq) (*proto.SetNodeBandwidthRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setNodeBandwidthReqs = append(f.setNodeBandwidthReqs, &proto.SetNodeBandwidthReq{
		UploadBps:   req.GetUploadBps(),
		DownloadBps: req.GetDownloadBps(),
	})
	if f.setNodeBandwidthErr != nil {
		return nil, f.setNodeBandwidthErr
	}
	if f.setNodeBandwidthRsp != nil {
		return f.setNodeBandwidthRsp, nil
	}
	return &proto.SetNodeBandwidthRsp{Code: 0, Msg: "ok", UploadBps: req.GetUploadBps(), DownloadBps: req.GetDownloadBps()}, nil
}

func (f *bandwidthFakeRPCServer) SetInboundBandwidth(_ context.Context, req *proto.SetInboundBandwidthReq) (*proto.SetInboundBandwidthRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setInboundBandwidthReqs = append(f.setInboundBandwidthReqs, &proto.SetInboundBandwidthReq{
		Container:   req.GetContainer(),
		Name:        req.GetName(),
		UploadBps:   req.GetUploadBps(),
		DownloadBps: req.GetDownloadBps(),
	})
	if f.setInboundBandwidthErr != nil {
		return nil, f.setInboundBandwidthErr
	}
	if f.setInboundBandwidthRsp != nil {
		return f.setInboundBandwidthRsp, nil
	}
	return &proto.SetInboundBandwidthRsp{Code: 0, Msg: "ok", UploadBps: req.GetUploadBps(), DownloadBps: req.GetDownloadBps()}, nil
}

func (f *bandwidthFakeRPCServer) FastAddInbound(_ context.Context, req *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fastAddReqs = append(f.fastAddReqs, &proto.FastAddInboundReq{
		Tag:           req.GetTag(),
		ContainerType: req.GetContainerType(),
		InboundType:   req.GetInboundType(),
		ChainUri:      req.GetChainUri(),
		UploadBps:     req.GetUploadBps(),
		DownloadBps:   req.GetDownloadBps(),
	})
	if f.fastAddErr != nil {
		return nil, f.fastAddErr
	}
	return &proto.FastAddInboundRsp{Code: 0, Msg: "ok"}, nil
}

func (f *bandwidthFakeRPCServer) ProvisionChainRelay(_ context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
	return &proto.ProvisionChainRelayRsp{
		Code:         0,
		Msg:          "ok",
		RelayId:      "relay-123",
		OutboundUri:  "socks5://127.0.0.1:21080",
		ExitNodeId:   "node-b-id",
		ExitNodeName: "node-b",
	}, nil
}

func (f *bandwidthFakeRPCServer) GetStatus(_ context.Context, _ *proto.GetStatusReq) (*proto.GetStatusRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusRsp != nil {
		return &proto.GetStatusRsp{Code: 0, Msg: "ok", Status: f.statusRsp}, nil
	}
	return &proto.GetStatusRsp{
		Code: 0,
		Msg:  "ok",
		Status: &proto.NodeStatus{
			NodeName:             "node-a",
			ClusterUserEnabled:   true,
			BandwidthUploadBps:   5_000_000,
			BandwidthDownloadBps: 10_000_000,
		},
	}, nil
}

func (f *bandwidthFakeRPCServer) lastSetNodeReq() *proto.SetNodeBandwidthReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.setNodeBandwidthReqs) == 0 {
		return nil
	}
	return f.setNodeBandwidthReqs[len(f.setNodeBandwidthReqs)-1]
}

func (f *bandwidthFakeRPCServer) lastSetInboundReq() *proto.SetInboundBandwidthReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.setInboundBandwidthReqs) == 0 {
		return nil
	}
	return f.setInboundBandwidthReqs[len(f.setInboundBandwidthReqs)-1]
}

func (f *bandwidthFakeRPCServer) lastFastAddReq() *proto.FastAddInboundReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.fastAddReqs) == 0 {
		return nil
	}
	return f.fastAddReqs[len(f.fastAddReqs)-1]
}

type bandwidthClusterNodes struct {
	nodes []*cluster.Node
	token string
}

func (c *bandwidthClusterNodes) GetNodesWithFilter(f cluster.NodeFilter) []*cluster.Node {
	var out []*cluster.Node
	for _, n := range c.nodes {
		if f(n) {
			out = append(out, n)
		}
	}
	return out
}

func (c *bandwidthClusterNodes) GetClusterToken() string { return c.token }

func startBandwidthFakeNode(t *testing.T, name, nodeID string, srv *bandwidthFakeRPCServer) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake grpc node %s: %v", name, err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(bandwidthTestClusterToken)))
	proto.RegisterEndNodeAccessServer(gs, srv)
	go func() {
		_ = gs.Serve(lis)
	}()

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
	node.SetOutToken("test-out-token")
	node.SetReportHeartBeatTime(now)
	node.SetRecvHeartBeatTime(now)

	t.Cleanup(func() {
		node.CloseConn()
		gs.Stop()
		_ = lis.Close()
	})
	return node
}

type bandwidthTestFixture struct {
	server *HttpServer
	ts     *httptest.Server
	rpcA   *bandwidthFakeRPCServer
	rpcB   *bandwidthFakeRPCServer
}

func setupBandwidthFixture(t *testing.T, readOnly bool, extraNodes ...*cluster.Node) *bandwidthTestFixture {
	t.Helper()
	rpcA := &bandwidthFakeRPCServer{}
	rpcB := &bandwidthFakeRPCServer{}
	nodeA := startBandwidthFakeNode(t, "node-a", "node-a-id", rpcA)
	nodeB := startBandwidthFakeNode(t, "node-b", "node-b-id", rpcB)
	allNodes := append([]*cluster.Node{nodeA, nodeB}, extraNodes...)

	s := newTestHttpServer(nil)
	s.Name = "node-a"
	s.MCPReadOnly = readOnly
	s.localNode = &cluster.LocalNode{
		Node: proto.Node{
			Name:   "node-a",
			Host:   "127.0.0.1",
			Port:   19998,
			NodeId: "node-a-id",
		},
	}
	s.clusterNodes = &bandwidthClusterNodes{
		nodes: allNodes,
		token: bandwidthTestClusterToken,
	}

	userGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret))
	registerEndpoint(s, userGroup, s.statusEndpoint())

	adminGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret), auth.AdminOnly())
	registerEndpoint(s, adminGroup, s.nodeBandwidthGetEndpoint())
	registerEndpoint(s, adminGroup, s.nodeBandwidthSetEndpoint())
	registerEndpoint(s, adminGroup, s.inboundBandwidthSetEndpoint())
	registerEndpoint(s, adminGroup, s.fastAddInboundEndpoint())

	RegisterMCP(s)

	ts := httptest.NewServer(s.RestfulServer)
	t.Cleanup(ts.Close)

	return &bandwidthTestFixture{server: s, ts: ts, rpcA: rpcA, rpcB: rpcB}
}

func doBandwidthHTTP(t *testing.T, client *http.Client, method, fullURL string, body string, headers map[string]string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, fullURL, r)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, fullURL, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, fullURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, raw
}

func TestBandwidthRoutes_RegisterWithoutPanic(t *testing.T) {
	for _, clusterEnabled := range []bool{false, true} {
		name := "clusterEnabled=false"
		if clusterEnabled {
			name = "clusterEnabled=true"
		}
		t.Run(name, func(t *testing.T) {
			s := NewHttpServer()
			s.token = "bw-route-token"
			s.jwtSecret = "bw-route-secret-32-chars-padding"
			s.clusterEnabled = clusterEnabled
			s.registerRoutes()

			got := map[string]bool{}
			for _, rt := range s.RestfulServer.Routes() {
				got[rt.Method+" "+rt.Path] = true
			}
			for _, want := range []string{
				"GET /api/node/:name/bandwidth",
				"PUT /api/node/:name/bandwidth",
				"PUT /api/inbounds/bandwidth",
			} {
				if !got[want] {
					t.Errorf("route %q not registered when %s", want, name)
				}
			}
			if got["GET /api/node/:name/groups"] != clusterEnabled {
				t.Errorf("GET /api/node/:name/groups registered=%v, want %v", got["GET /api/node/:name/groups"], clusterEnabled)
			}
		})
	}
}

func TestBandwidthEndpoints_MCPVisibilityAndAnnotations(t *testing.T) {
	ctx := context.Background()

	t.Run("MCPReadOnly=true exposes get_node_bandwidth only", func(t *testing.T) {
		fix := setupBandwidthFixture(t, true)
		adminSess := connectMCPClient(t, fix.ts.URL, map[string]string{"X-Token": fix.server.token})
		res, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		if got := strings.Join(toolNames(res.Tools), ","); got != "get_node_bandwidth,get_node_status" {
			t.Fatalf("read-only admin tools = %q, want get_node_bandwidth,get_node_status", got)
		}
	})

	t.Run("MCPReadOnly=false annotations and RBAC", func(t *testing.T) {
		fix := setupBandwidthFixture(t, false)
		adminSess := connectMCPClient(t, fix.ts.URL, map[string]string{"X-Token": fix.server.token})
		res, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("admin ListTools failed: %v", err)
		}
		byName := map[string]*mcp.Tool{}
		for _, tl := range res.Tools {
			byName[tl.Name] = tl
		}
		if tl := byName["get_node_bandwidth"]; tl == nil || tl.Annotations == nil || !tl.Annotations.ReadOnlyHint || *tl.Annotations.DestructiveHint {
			t.Fatalf("unexpected get_node_bandwidth tool metadata: %+v", tl)
		}
		for _, writeName := range []string{"set_node_bandwidth", "set_inbound_bandwidth"} {
			tl := byName[writeName]
			if tl == nil || tl.Annotations == nil || tl.Annotations.ReadOnlyHint || *tl.Annotations.DestructiveHint {
				t.Fatalf("unexpected %s tool metadata: %+v", writeName, tl)
			}
		}

		normalJWT := makeJWT(t, fix.server, "alice", "normal")
		userSess := connectMCPClient(t, fix.ts.URL, map[string]string{"Authorization": "Bearer " + normalJWT})
		userRes, err := userSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("normal user ListTools failed: %v", err)
		}
		if got := strings.Join(toolNames(userRes.Tools), ","); got != "get_node_status" {
			t.Fatalf("normal user tools = %q, want get_node_status only", got)
		}
		for _, toolName := range []string{"get_node_bandwidth", "set_node_bandwidth", "set_inbound_bandwidth"} {
			callRes, callErr := userSess.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: map[string]any{"name": "node-a"}})
			if callErr == nil && !callRes.IsError {
				t.Fatalf("expected normal user call to %q to fail", toolName)
			}
		}
	})
}

func TestGetNodeBandwidthEndpoint_HTTPAndMCP(t *testing.T) {
	dup1 := startBandwidthFakeNode(t, "dup-node", "dup-1", &bandwidthFakeRPCServer{})
	dup2 := startBandwidthFakeNode(t, "dup-node", "dup-2", &bandwidthFakeRPCServer{})
	fix := setupBandwidthFixture(t, false, dup1, dup2)
	ctx := context.Background()
	adminHeaders := map[string]string{"X-Token": fix.server.token}
	normalJWT := makeJWT(t, fix.server, "alice", "normal")
	normalHeaders := map[string]string{"Authorization": "Bearer " + normalJWT}
	adminSess := connectMCPClient(t, fix.ts.URL, adminHeaders)

	// Direct Execute validates empty name.
	if _, err := fix.server.nodeBandwidthGetEndpoint().Execute(ctx, Caller{Role: "admin"}, NodeBandwidthGetReq{Name: "   "}); err == nil {
		t.Fatal("expected error for blank node name")
	}

	// Normal user rejected with 403.
	code, _ := doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/node-a/bandwidth", "", normalHeaders)
	if code != http.StatusForbidden {
		t.Fatalf("normal user GET expected 403, got %d", code)
	}

	// "all" rejected with 400.
	code, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/all/bandwidth", "", adminHeaders)
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "GET /api/status?target=all") {
		t.Fatalf("target=all expected 400, got %d body=%s", code, string(raw))
	}

	// Ambiguous duplicate node name rejected with 400.
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/dup-node/bandwidth", "", adminHeaders)
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "node_id") {
		t.Fatalf("ambiguous name expected 400 directing to node_id, got %d body=%s", code, string(raw))
	}

	// Unknown node -> 502.
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/missing/bandwidth", "", adminHeaders)
	if code != http.StatusBadGateway || !strings.Contains(string(raw), "no available node") {
		t.Fatalf("missing node expected 502, got %d body=%s", code, string(raw))
	}

	// Success via node name and via node_id when duplicate names exist.
	fix.rpcA.mu.Lock()
	fix.rpcA.nodeBandwidthRsp = &proto.GetNodeBandwidthRsp{Code: 0, Msg: "ok", UploadBps: 12345, DownloadBps: 67890}
	fix.rpcA.mu.Unlock()
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/node-a/bandwidth", "", adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("GET node-a expected 200, got %d body=%s", code, string(raw))
	}
	var got NodeBandwidthResp
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.UploadBps != 12345 || got.DownloadBps != 67890 {
		t.Fatalf("unexpected response: %+v", got)
	}

	code, _ = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/dup-1/bandwidth", "", adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("GET by unique node_id dup-1 expected 200, got %d", code)
	}

	// RPC error -> 500.
	fix.rpcB.mu.Lock()
	fix.rpcB.nodeBandwidthErr = errors.New("rpc boom")
	fix.rpcB.mu.Unlock()
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/node/node-b/bandwidth", "", adminHeaders)
	if code != http.StatusInternalServerError || !strings.Contains(string(raw), "rpc boom") {
		t.Fatalf("rpc error expected 500, got %d body=%s", code, string(raw))
	}

	// MCP success & validation error.
	res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_node_bandwidth",
		Arguments: map[string]any{"name": "node-a"},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP get_node_bandwidth failed: err=%v res=%+v", err, res)
	}
	if err := json.Unmarshal([]byte(extractText(t, res)), &got); err != nil || got.UploadBps != 12345 || got.DownloadBps != 67890 {
		t.Fatalf("unexpected MCP response: err=%v got=%+v text=%s", err, got, extractText(t, res))
	}
	allRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_node_bandwidth",
		Arguments: map[string]any{"name": "all"},
	})
	if err != nil || !allRes.IsError {
		t.Fatalf("expected MCP IsError for name=all, err=%v res=%+v", err, allRes)
	}
}

func TestSetNodeBandwidthEndpoint_HTTPAndMCP(t *testing.T) {
	fix := setupBandwidthFixture(t, false)
	ctx := context.Background()
	adminHeaders := map[string]string{"X-Token": fix.server.token}
	normalJWT := makeJWT(t, fix.server, "alice", "normal")
	adminSess := connectMCPClient(t, fix.ts.URL, adminHeaders)

	// Empty name rejected.
	if _, err := fix.server.nodeBandwidthSetEndpoint().Execute(ctx, Caller{Role: "admin"}, NodeBandwidthSetReq{Name: " "}); err == nil {
		t.Fatal("expected error for blank node name")
	}

	// Normal user rejected with 403.
	code, _ := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/node/node-a/bandwidth", `{"upload_bps":100}`, map[string]string{"Authorization": "Bearer " + normalJWT})
	if code != http.StatusForbidden {
		t.Fatalf("normal user PUT expected 403, got %d", code)
	}

	// Validation errors.
	for _, tc := range []struct {
		name string
		path string
		body string
		want int
	}{
		{"both nil", "/api/node/node-a/bandwidth", `{}`, http.StatusBadRequest},
		{"negative upload", "/api/node/node-a/bandwidth", `{"upload_bps":-1}`, http.StatusBadRequest},
		{"negative download", "/api/node/node-a/bandwidth", `{"download_bps":-5}`, http.StatusBadRequest},
		{"no available node", "/api/node/missing/bandwidth", `{"upload_bps":100}`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+tc.path, tc.body, adminHeaders)
			if c != tc.want {
				t.Fatalf("expected %d, got %d body=%s", tc.want, c, string(raw))
			}
		})
	}

	// Sentinel mapping: 0 -> -1 (remove), omitted -> 0 (keep unchanged), >0 -> value.
	code, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/node/node-a/bandwidth", `{"upload_bps":0}`, adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", code, string(raw))
	}
	if req := fix.rpcA.lastSetNodeReq(); req == nil || req.GetUploadBps() != -1 || req.GetDownloadBps() != 0 {
		t.Fatalf("expected sentinel {up:-1 down:0}, got %+v", req)
	}

	// Fan-out to "all".
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/node/all/bandwidth", `{"upload_bps":5000,"download_bps":9000}`, adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on all fan-out, got %d body=%s", code, string(raw))
	}
	for label, rpcSrv := range map[string]*bandwidthFakeRPCServer{"node-a": fix.rpcA, "node-b": fix.rpcB} {
		if req := rpcSrv.lastSetNodeReq(); req == nil || req.GetUploadBps() != 5000 || req.GetDownloadBps() != 9000 {
			t.Fatalf("%s expected {up:5000 down:9000}, got %+v", label, req)
		}
	}

	// RPC error -> 500.
	fix.rpcB.mu.Lock()
	fix.rpcB.setNodeBandwidthRsp = &proto.SetNodeBandwidthRsp{Code: 500, Msg: "db write failed"}
	fix.rpcB.mu.Unlock()
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/node/node-b/bandwidth", `{"download_bps":1000}`, adminHeaders)
	if code != http.StatusInternalServerError || !strings.Contains(string(raw), "db write failed") {
		t.Fatalf("expected 500 with 'db write failed', got %d body=%s", code, string(raw))
	}

	// MCP sentinel mapping: download_bps=0 -> -1, upload_bps omitted -> 0.
	res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_node_bandwidth",
		Arguments: map[string]any{"name": "node-a", "download_bps": 0},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP set_node_bandwidth failed: err=%v res=%+v", err, res)
	}
	if req := fix.rpcA.lastSetNodeReq(); req == nil || req.GetUploadBps() != 0 || req.GetDownloadBps() != -1 {
		t.Fatalf("MCP expected {up:0 down:-1}, got %+v", req)
	}
}

func TestSetInboundBandwidthEndpoint_HTTPAndMCP(t *testing.T) {
	fix := setupBandwidthFixture(t, false)
	ctx := context.Background()
	adminHeaders := map[string]string{"X-Token": fix.server.token}
	normalJWT := makeJWT(t, fix.server, "alice", "normal")
	adminSess := connectMCPClient(t, fix.ts.URL, adminHeaders)

	// Normal user rejected with 403.
	code, _ := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/inbounds/bandwidth",
		`{"container":"xray","name":"vless-1","upload_bps":100}`, map[string]string{"Authorization": "Bearer " + normalJWT})
	if code != http.StatusForbidden {
		t.Fatalf("normal user PUT expected 403, got %d", code)
	}

	// Validation errors.
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"missing container", `{"name":"v1","upload_bps":100}`, http.StatusBadRequest},
		{"blank container", `{"container":"   ","name":"v1","upload_bps":100}`, http.StatusBadRequest},
		{"missing name", `{"container":"xray","upload_bps":100}`, http.StatusBadRequest},
		{"blank name", `{"container":"xray","name":"   ","upload_bps":100}`, http.StatusBadRequest},
		{"both nil", `{"container":"xray","name":"v1"}`, http.StatusBadRequest},
		{"negative upload", `{"container":"xray","name":"v1","upload_bps":-1}`, http.StatusBadRequest},
		{"negative download", `{"container":"xray","name":"v1","download_bps":-2}`, http.StatusBadRequest},
		{"no available node", `{"target":"missing","container":"xray","name":"v1","upload_bps":100}`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/inbounds/bandwidth", tc.body, adminHeaders)
			if c != tc.want {
				t.Fatalf("expected %d, got %d body=%s", tc.want, c, string(raw))
			}
		})
	}

	// Default target is local node ("node-a") + sentinel mapping + container alias normalization.
	code, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/inbounds/bandwidth",
		`{"container":"sing-box","name":" in-1 ","upload_bps":0,"download_bps":4096}`, adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", code, string(raw))
	}
	req := fix.rpcA.lastSetInboundReq()
	if req == nil || req.GetContainer() != "singbox" || req.GetName() != "in-1" || req.GetUploadBps() != -1 || req.GetDownloadBps() != 4096 {
		t.Fatalf("unexpected SetInboundBandwidthReq on node-a: %+v", req)
	}

	// RPC error -> 500.
	fix.rpcB.mu.Lock()
	fix.rpcB.setInboundBandwidthErr = errors.New("inbound not found")
	fix.rpcB.mu.Unlock()
	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodPut, fix.ts.URL+"/api/inbounds/bandwidth",
		`{"target":"node-b","container":"xray","name":"missing","upload_bps":1000}`, adminHeaders)
	if code != http.StatusInternalServerError || !strings.Contains(string(raw), "inbound not found") {
		t.Fatalf("expected 500, got %d body=%s", code, string(raw))
	}

	// MCP success with omitted upload_bps -> 0, download_bps=0 -> -1.
	res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "set_inbound_bandwidth",
		Arguments: map[string]any{
			"container":    "mihomo",
			"name":         "hy2-1",
			"download_bps": 0,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP set_inbound_bandwidth failed: err=%v res=%+v", err, res)
	}
	req = fix.rpcA.lastSetInboundReq()
	if req == nil || req.GetContainer() != "mihomo" || req.GetName() != "hy2-1" || req.GetUploadBps() != 0 || req.GetDownloadBps() != -1 {
		t.Fatalf("unexpected MCP SetInboundBandwidthReq: %+v", req)
	}
}

func TestFastAddInboundAndStatus_BandwidthFields(t *testing.T) {
	fix := setupBandwidthFixture(t, false)
	ctx := context.Background()
	adminHeaders := map[string]string{"X-Token": fix.server.token}
	adminSess := connectMCPClient(t, fix.ts.URL, adminHeaders)

	// FastAddInbound rejects negative upload_bps / download_bps with HTTP 400.
	for _, body := range []string{
		`{"protocol":"vless","upload_bps":-1}`,
		`{"protocol":"vless","download_bps":-10}`,
	} {
		code, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPost, fix.ts.URL+"/api/inbound/fast", body, adminHeaders)
		if code != http.StatusBadRequest {
			t.Fatalf("body=%s expected 400, got %d body=%s", body, code, string(raw))
		}
	}

	// FastAddInbound direct path forwards upload_bps / download_bps.
	code, raw := doBandwidthHTTP(t, fix.ts.Client(), http.MethodPost, fix.ts.URL+"/api/inbound/fast",
		`{"tag":"bw-direct","protocol":"vless","upload_bps":1111,"download_bps":2222}`, adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("FastAddInbound direct expected 200, got %d body=%s", code, string(raw))
	}
	if req := fix.rpcA.lastFastAddReq(); req == nil || req.GetUploadBps() != 1111 || req.GetDownloadBps() != 2222 {
		t.Fatalf("unexpected direct FastAddInboundReq bandwidth: %+v", req)
	}

	// FastAddInbound chain_target path also forwards upload_bps / download_bps via MCP.
	res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name: "fast_add_inbound",
		Arguments: map[string]any{
			"tag":          "bw-chain",
			"protocol":     "vless",
			"container":    "mihomo",
			"upload_bps":   3333,
			"download_bps": 4444,
			"chain_target": map[string]any{
				"node":      "node-b",
				"container": "xray",
				"inbound":   "direct-exit",
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP fast_add_inbound chain_target failed: err=%v res=%+v", err, res)
	}
	if req := fix.rpcA.lastFastAddReq(); req == nil || req.GetTag() != "bw-chain" || req.GetUploadBps() != 3333 || req.GetDownloadBps() != 4444 {
		t.Fatalf("unexpected chain_target FastAddInboundReq bandwidth: %+v", req)
	}

	// Status HTTP + MCP echo bandwidth_upload_bps and bandwidth_download_bps (including 0).
	fix.rpcB.mu.Lock()
	fix.rpcB.statusRsp = &proto.NodeStatus{
		NodeName:             "node-b",
		BandwidthUploadBps:   0,
		BandwidthDownloadBps: 0,
	}
	fix.rpcB.mu.Unlock()

	code, raw = doBandwidthHTTP(t, fix.ts.Client(), http.MethodGet, fix.ts.URL+"/api/status?target=all", "", adminHeaders)
	if code != http.StatusOK {
		t.Fatalf("GET /api/status expected 200, got %d body=%s", code, string(raw))
	}
	var statusResp StatusResp
	if err := json.Unmarshal(raw, &statusResp); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(statusResp.Nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %+v", statusResp.Nodes)
	}
	if statusResp.Nodes[0].NodeName != "node-a" || statusResp.Nodes[0].BandwidthUploadBps != 5_000_000 || statusResp.Nodes[0].BandwidthDownloadBps != 10_000_000 {
		t.Fatalf("unexpected node-a status bandwidth: %+v", statusResp.Nodes[0])
	}
	if statusResp.Nodes[1].NodeName != "node-b" || statusResp.Nodes[1].BandwidthUploadBps != 0 || statusResp.Nodes[1].BandwidthDownloadBps != 0 {
		t.Fatalf("unexpected node-b status bandwidth: %+v", statusResp.Nodes[1])
	}
	if !strings.Contains(string(raw), `"bandwidth_upload_bps":0`) || !strings.Contains(string(raw), `"bandwidth_download_bps":0`) {
		t.Fatalf("expected zero bandwidth fields explicitly serialized in JSON, got %s", string(raw))
	}

	mcpStatus, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_node_status",
		Arguments: map[string]any{"target": "node-a"},
	})
	if err != nil || mcpStatus.IsError {
		t.Fatalf("MCP get_node_status failed: err=%v res=%+v", err, mcpStatus)
	}
	if !strings.Contains(extractText(t, mcpStatus), `"bandwidth_upload_bps":5000000`) || !strings.Contains(extractText(t, mcpStatus), `"bandwidth_download_bps":10000000`) {
		t.Fatalf("MCP status missing bandwidth fields: %s", extractText(t, mcpStatus))
	}
}

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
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

const containerHandlerTestToken = "container-handler-test-secret-token-123"

type containerTestFakeRPCServer struct {
	proto.UnimplementedEndNodeAccessServer

	mu               sync.Mutex
	getReqs          []*proto.GetContainersReq
	setReqs          []*proto.SetContainerEnabledReq
	enabledInfos     []*proto.ContainerInfo
	allInfos         []*proto.ContainerInfo
	legacyInfos      []*proto.ContainerInfo // omits enabled/state to test backward compat
	legacyNames      []string
	setErr           string
	setUnimplemented bool
	setRespHandler   func(*proto.SetContainerEnabledReq) *proto.SetContainerEnabledRsp
}

func (f *containerTestFakeRPCServer) GetContainers(_ context.Context, req *proto.GetContainersReq) (*proto.GetContainersRsp, error) {
	f.mu.Lock()
	f.getReqs = append(f.getReqs, req)
	legacyNames := append([]string(nil), f.legacyNames...)
	legacyInfos := f.legacyInfos
	enabledInfos := f.enabledInfos
	allInfos := f.allInfos
	f.mu.Unlock()

	if len(legacyInfos) > 0 {
		return &proto.GetContainersRsp{
			Code:           0,
			Containers:     legacyNames,
			ContainerInfos: legacyInfos,
		}, nil
	}

	selected := enabledInfos
	if req.GetIncludeDisabled() {
		selected = allInfos
	}
	containers := make([]string, 0, len(selected))
	for _, info := range selected {
		if info.GetEnabled() {
			containers = append(containers, info.GetType())
		}
	}
	return &proto.GetContainersRsp{
		Code:           0,
		Containers:     containers,
		ContainerInfos: selected,
	}, nil
}

func (f *containerTestFakeRPCServer) SetContainerEnabled(ctx context.Context, req *proto.SetContainerEnabledReq) (*proto.SetContainerEnabledRsp, error) {
	f.mu.Lock()
	f.setReqs = append(f.setReqs, req)
	setErr := f.setErr
	custom := f.setRespHandler
	unimpl := f.setUnimplemented
	f.mu.Unlock()

	if unimpl {
		return f.UnimplementedEndNodeAccessServer.SetContainerEnabled(ctx, req)
	}
	if custom != nil {
		return custom(req), nil
	}
	if setErr != "" {
		return &proto.SetContainerEnabledRsp{Code: 601, Msg: setErr}, nil
	}
	state := "disabled"
	version := ""
	if req.GetEnabled() {
		state = "running"
		version = "v1.0.0"
	}
	return &proto.SetContainerEnabledRsp{
		Code: 0,
		ContainerInfo: &proto.ContainerInfo{
			Type:          req.GetContainer(),
			SupportsChain: req.GetContainer() == "xray" || req.GetContainer() == "mihomo",
			Enabled:       req.GetEnabled(),
			State:         state,
			Version:       version,
			Source:        "runtime",
		},
	}, nil
}

func (f *containerTestFakeRPCServer) LastGetReq() *proto.GetContainersReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.getReqs) == 0 {
		return nil
	}
	return f.getReqs[len(f.getReqs)-1]
}

func (f *containerTestFakeRPCServer) LastSetReq() *proto.SetContainerEnabledReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.setReqs) == 0 {
		return nil
	}
	return f.setReqs[len(f.setReqs)-1]
}

type containerTestClusterNodes struct {
	nodes []*cluster.Node
	token string
}

func (c *containerTestClusterNodes) GetNodesWithFilter(f cluster.NodeFilter) []*cluster.Node {
	var out []*cluster.Node
	for _, n := range c.nodes {
		if f(n) {
			out = append(out, n)
		}
	}
	return out
}

func (c *containerTestClusterNodes) GetClusterToken() string { return c.token }

func startContainerTestNode(t *testing.T, name, nodeID string, srv *containerTestFakeRPCServer) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake grpc %s: %v", name, err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(containerHandlerTestToken)))
	proto.RegisterEndNodeAccessServer(gs, srv)
	go func() {
		_ = gs.Serve(lis)
	}()

	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	n := &cluster.Node{
		Node: &proto.Node{
			Name:   name,
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: nodeID,
		},
		CreateTime: now,
	}
	n.SetOutToken("test-out-token")
	n.SetReportHeartBeatTime(now)
	n.SetRecvHeartBeatTime(now)

	t.Cleanup(func() {
		n.CloseConn()
		gs.Stop()
		_ = lis.Close()
	})
	return n
}

func setupContainerHandlerTestServer(t *testing.T, localName string, nodes []*cluster.Node, readOnly bool) (*HttpServer, *httptest.Server) {
	t.Helper()
	s := newTestHttpServer(nil)
	s.Name = localName
	s.MCPReadOnly = readOnly
	s.localNode = &cluster.LocalNode{
		Node: proto.Node{
			Name:   localName,
			Host:   "127.0.0.1",
			Port:   19998,
			NodeId: "id-" + localName,
		},
		Token: "local-token",
	}
	s.clusterNodes = &containerTestClusterNodes{
		nodes: nodes,
		token: containerHandlerTestToken,
	}

	adminGroup := s.RestfulServer.Group("/api", auth.AuthMiddleware(s.token, s.jwtSecret), auth.AdminOnly())
	registerEndpoint(s, adminGroup, s.containersEndpoint())
	registerEndpoint(s, adminGroup, s.setContainerEnabledEndpoint())
	RegisterMCP(s)

	ts := httptest.NewServer(s.RestfulServer)
	t.Cleanup(ts.Close)
	return s, ts
}

func doJSONReq(t *testing.T, method, url string, headers map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if rawStr, ok := body.(string); ok {
			buf.WriteString(rawStr)
		} else {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode request body: %v", err)
			}
		}
	}
	req, err := http.NewRequest(method, url, &buf)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()
	var out []byte
	tmp := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(tmp)
		if n > 0 {
			out = append(out, tmp[:n]...)
		}
		if rerr != nil {
			break
		}
	}
	return resp, out
}

func TestNodeContainersHandler_GET_IncludeDisabledAndLegacyCompat(t *testing.T) {
	nodeASrv := &containerTestFakeRPCServer{
		enabledInfos: []*proto.ContainerInfo{
			{Type: "xray", SupportsChain: true, Enabled: true, State: "running", Version: "26.2", Source: "config"},
		},
		allInfos: []*proto.ContainerInfo{
			{Type: "mihomo", SupportsChain: true, Enabled: false, State: "disabled", Source: "runtime"},
			{Type: "snell", SupportsChain: false, Enabled: false, State: "disabled", Source: "default"},
			{Type: "xray", SupportsChain: true, Enabled: true, State: "running", Version: "26.2", Source: "config"},
		},
	}
	// nodeB has NO enabled containers, only disabled ones — tests that `nodes[nodeB]` stays []string{}!
	nodeBSrv := &containerTestFakeRPCServer{
		enabledInfos: nil,
		allInfos: []*proto.ContainerInfo{
			{Type: "xray", SupportsChain: true, Enabled: false, State: "disabled", Source: "runtime"},
		},
	}
	// nodeC simulates a pre-Wave-2 peer omitting enabled/state in ContainerInfos.
	nodeCSrv := &containerTestFakeRPCServer{
		legacyNames: []string{"xray", "snell"},
		legacyInfos: []*proto.ContainerInfo{
			{Type: "xray", SupportsChain: true},
			{Type: "snell", SupportsChain: false},
		},
	}
	// nodeD simulates a legacy peer that leaves Containers empty while populating ContainerInfos without enabled/state.
	nodeDSrv := &containerTestFakeRPCServer{
		legacyNames: nil,
		legacyInfos: []*proto.ContainerInfo{
			{Type: "xray", SupportsChain: true},
			{Type: "snell", SupportsChain: false},
		},
	}

	nodeA := startContainerTestNode(t, "node-a", "id-node-a", nodeASrv)
	nodeB := startContainerTestNode(t, "node-b", "id-node-b", nodeBSrv)
	nodeC := startContainerTestNode(t, "node-c", "id-node-c", nodeCSrv)
	nodeD := startContainerTestNode(t, "node-d", "id-node-d", nodeDSrv)

	s, ts := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA, nodeB, nodeC, nodeD}, false)
	adminHdr := map[string]string{"X-Token": s.token}

	t.Run("default include_disabled=false returns enabled-only", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/containers", adminHdr, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, body)
		}
		if req := nodeASrv.LastGetReq(); req == nil || req.GetIncludeDisabled() {
			t.Fatalf("expected IncludeDisabled=false forwarded to RPC, got %+v", req)
		}

		var parsed ContainersResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !reflect.DeepEqual(parsed.Nodes["node-a"], []string{"xray"}) {
			t.Fatalf("unexpected nodes[node-a]: %+v", parsed.Nodes["node-a"])
		}
		if len(parsed.Nodes["node-b"]) != 0 {
			t.Fatalf("expected empty nodes[node-b], got %+v", parsed.Nodes["node-b"])
		}
		if !reflect.DeepEqual(parsed.Nodes["node-c"], []string{"xray", "snell"}) {
			t.Fatalf("unexpected nodes[node-c]: %+v", parsed.Nodes["node-c"])
		}
		// Legacy nodeC details should infer Enabled=true from Containers
		if len(parsed.Details["node-c"]) != 2 || !parsed.Details["node-c"][0].Enabled || !parsed.Details["node-c"][1].Enabled {
			t.Fatalf("expected legacy node-c details Enabled=true inferred, got %+v", parsed.Details["node-c"])
		}
		if !reflect.DeepEqual(parsed.Nodes["node-d"], []string{"xray", "snell"}) {
			t.Fatalf("unexpected legacy fallback nodes[node-d] with include_disabled=false: %+v", parsed.Nodes["node-d"])
		}
		if len(parsed.Details["node-d"]) != 2 || !parsed.Details["node-d"][0].Enabled || !parsed.Details["node-d"][1].Enabled {
			t.Fatalf("expected legacy node-d details Enabled=true inferred, got %+v", parsed.Details["node-d"])
		}
		if len(parsed.Details["node-a"]) != 1 || parsed.Details["node-a"][0].State != "running" || parsed.Details["node-a"][0].Version != "26.2" {
			t.Fatalf("unexpected node-a details: %+v", parsed.Details["node-a"])
		}
	})

	t.Run("include_disabled=true keeps nodes enabled-only while exposing disabled in details", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/containers?include_disabled=true", adminHdr, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, body)
		}
		if req := nodeASrv.LastGetReq(); req == nil || !req.GetIncludeDisabled() {
			t.Fatalf("expected IncludeDisabled=true forwarded to RPC, got %+v", req)
		}

		var parsed ContainersResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !reflect.DeepEqual(parsed.Nodes["node-a"], []string{"xray"}) {
			t.Fatalf("nodes[node-a] must stay enabled-only, got %+v", parsed.Nodes["node-a"])
		}
		if len(parsed.Nodes["node-b"]) != 0 {
			t.Fatalf("nodes[node-b] must stay empty even with disabled entries in details, got %+v", parsed.Nodes["node-b"])
		}
		if len(parsed.Details["node-a"]) != 3 {
			t.Fatalf("expected 3 details for node-a, got %+v", parsed.Details["node-a"])
		}
		if parsed.Details["node-a"][0].Type != "mihomo" || parsed.Details["node-a"][0].Enabled || parsed.Details["node-a"][0].State != "disabled" || parsed.Details["node-a"][0].Source != "runtime" {
			t.Fatalf("unexpected disabled mihomo detail: %+v", parsed.Details["node-a"][0])
		}
		if len(parsed.Details["node-b"]) != 1 || parsed.Details["node-b"][0].Enabled || parsed.Details["node-b"][0].State != "disabled" {
			t.Fatalf("unexpected node-b disabled detail: %+v", parsed.Details["node-b"])
		}
		// Legacy node-d fallback must stay consistent between include_disabled=false and include_disabled=true.
		if !reflect.DeepEqual(parsed.Nodes["node-d"], []string{"xray", "snell"}) {
			t.Fatalf("unexpected legacy fallback nodes[node-d] with include_disabled=true: %+v", parsed.Nodes["node-d"])
		}
		if len(parsed.Details["node-d"]) != 2 || !parsed.Details["node-d"][0].Enabled || !parsed.Details["node-d"][1].Enabled {
			t.Fatalf("expected legacy node-d details Enabled=true with include_disabled=true, got %+v", parsed.Details["node-d"])
		}
	})
}

func TestNodeContainersHandler_PUT_ValidationFanoutAndPartialFailure(t *testing.T) {
	nodeASrv := &containerTestFakeRPCServer{}
	nodeBSrv := &containerTestFakeRPCServer{}
	nodeCSrv := &containerTestFakeRPCServer{setErr: "port 62789 conflict"}

	nodeA := startContainerTestNode(t, "node-a", "id-node-a", nodeASrv)
	nodeB := startContainerTestNode(t, "node-b", "id-node-b", nodeBSrv)
	nodeC := startContainerTestNode(t, "node-c", "id-node-c", nodeCSrv)

	s, ts := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA, nodeB}, false)
	adminHdr := map[string]string{"X-Token": s.token}

	t.Run("400 validation checks", func(t *testing.T) {
		// Missing enabled field
		resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{})
		if resp.StatusCode != http.StatusBadRequest || !containsStr(string(body), "enabled is required") {
			t.Fatalf("expected 400 'enabled is required', got %d body=%s", resp.StatusCode, body)
		}

		// Explicit null enabled
		respNull, bodyNull := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, `{"enabled": null}`)
		if respNull.StatusCode != http.StatusBadRequest || !containsStr(string(bodyNull), "enabled is required") {
			t.Fatalf("expected 400 'enabled is required' for null, got %d body=%s", respNull.StatusCode, bodyNull)
		}

		// Config while disabling rejected
		respCfgDis, bodyCfgDis := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
			"enabled": false,
			"config":  map[string]any{"secret": "abc"},
		})
		if respCfgDis.StatusCode != http.StatusBadRequest || !containsStr(string(bodyCfgDis), "only supported when enabled is true") {
			t.Fatalf("expected 400 config on disable rejected, got %d body=%s", respCfgDis.StatusCode, bodyCfgDis)
		}

		// Empty container type via direct Execute
		_, err := s.setContainerEnabledEndpoint().Execute(context.Background(), Caller{Role: "admin"}, SetContainerEnabledReq{
			Type:    "   ",
			Enabled: boolPtr(true),
		})
		epErr, ok := err.(*EndpointError)
		if !ok || epErr.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("expected 400 for empty type, got %v", err)
		}
	})

	t.Run("auth isolation rejects normal user with 403", func(t *testing.T) {
		normalJWT := makeJWT(t, s, "alice", "normal")
		hdr := map[string]string{"Authorization": "Bearer " + normalJWT}
		resp, _ := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", hdr, map[string]any{"enabled": false})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for normal user PUT /api/containers/:type, got %d", resp.StatusCode)
		}
		respGet, _ := doJSONReq(t, http.MethodGet, ts.URL+"/api/containers", hdr, nil)
		if respGet.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for normal user GET /api/containers, got %d", respGet.StatusCode)
		}
	})

	t.Run("default target resolves to local node and sends empty config_json on disable", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
			"enabled": false,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, body)
		}
		var parsed SetContainerEnabledResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(parsed.Nodes) != 1 || parsed.Nodes["node-a"].Type != "mihomo" || parsed.Nodes["node-a"].Enabled || parsed.Nodes["node-a"].State != "disabled" {
			t.Fatalf("unexpected disable response: %+v", parsed)
		}
		req := nodeASrv.LastSetReq()
		if req == nil || req.GetContainer() != "mihomo" || req.GetEnabled() || req.GetConfigJson() != "" {
			t.Fatalf("unexpected RPC request to node-a: %+v", req)
		}
		if nodeBSrv.LastSetReq() != nil {
			t.Fatalf("expected node-b not called when target omitted")
		}
	})

	t.Run("enable with config forwards marshaled config_json", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
			"target":  "node-b",
			"enabled": true,
			"config":  map[string]any{"secret": "s3cr3t"},
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, body)
		}
		var parsed SetContainerEnabledResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !parsed.Nodes["node-b"].Enabled || parsed.Nodes["node-b"].State != "running" || !parsed.Nodes["node-b"].SupportsChain {
			t.Fatalf("unexpected enable response: %+v", parsed)
		}
		req := nodeBSrv.LastSetReq()
		if req == nil || !req.GetEnabled() || !strings.Contains(req.GetConfigJson(), `"secret":"s3cr3t"`) {
			t.Fatalf("unexpected RPC request to node-b: %+v", req)
		}
	})

	t.Run("multi-node fanout partial failure returns 200 with nodes and failed", func(t *testing.T) {
		sPartial, tsPartial := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA, nodeB, nodeC}, false)
		resp, body := doJSONReq(t, http.MethodPut, tsPartial.URL+"/api/containers/xray", map[string]string{"X-Token": sPartial.token}, map[string]any{
			"target":  "all",
			"enabled": true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on partial failure, got %d body=%s", resp.StatusCode, body)
		}
		var parsed SetContainerEnabledResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(parsed.Nodes) != 2 || len(parsed.Failed) != 1 || !containsStr(parsed.Failed["node-c"], "port 62789 conflict") {
			t.Fatalf("unexpected partial failure payload: %+v", parsed)
		}
	})

	t.Run("all failed returns 500", func(t *testing.T) {
		sFail, tsFail := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeC}, false)
		resp, body := doJSONReq(t, http.MethodPut, tsFail.URL+"/api/containers/xray", map[string]string{"X-Token": sFail.token}, map[string]any{
			"target":  "node-c",
			"enabled": true,
		})
		if resp.StatusCode != http.StatusInternalServerError || !containsStr(string(body), "port 62789 conflict") {
			t.Fatalf("expected 500 on total failure, got %d body=%s", resp.StatusCode, body)
		}
	})

	t.Run("unregistered remote peer returns 500 instead of silent 200", func(t *testing.T) {
		unregNode := &cluster.Node{
			Node:       &proto.Node{Name: "node-unreg", Host: "127.0.0.1", Port: 19999, NodeId: "id-unreg"},
			CreateTime: time.Now().Unix(),
		}
		// Single unregistered target -> 500 error.
		sUnreg, tsUnreg := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{unregNode}, false)
		resp, body := doJSONReq(t, http.MethodPut, tsUnreg.URL+"/api/containers/mihomo", map[string]string{"X-Token": sUnreg.token}, map[string]any{
			"target":  "node-unreg",
			"enabled": false,
		})
		if resp.StatusCode != http.StatusInternalServerError || !containsStr(string(body), "node not registered with cluster yet") {
			t.Fatalf("expected 500 for unregistered peer, got %d body=%s", resp.StatusCode, body)
		}

		// Multi-node target=all with one registered and one unregistered -> 200 with failed populated.
		sMix, tsMix := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA, unregNode}, false)
		respMix, bodyMix := doJSONReq(t, http.MethodPut, tsMix.URL+"/api/containers/mihomo", map[string]string{"X-Token": sMix.token}, map[string]any{
			"target":  "all",
			"enabled": false,
		})
		if respMix.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on mixed partial failure, got %d body=%s", respMix.StatusCode, bodyMix)
		}
		var parsed SetContainerEnabledResp
		if err := json.Unmarshal(bodyMix, &parsed); err != nil {
			t.Fatalf("unmarshal mixed response: %v", err)
		}
		if _, ok := parsed.Nodes["node-a"]; !ok {
			t.Fatalf("expected node-a in nodes, got %+v", parsed)
		}
		if parsed.Failed["node-unreg"] != "node not registered with cluster yet" {
			t.Fatalf("expected node-unreg failure reason recorded, got %+v", parsed.Failed)
		}
	})

	t.Run("no available node returns 502", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/xray", adminHdr, map[string]any{
			"target":  "missing-node",
			"enabled": true,
		})
		if resp.StatusCode != http.StatusBadGateway || !containsStr(string(body), "no available node") {
			t.Fatalf("expected 502, got %d body=%s", resp.StatusCode, body)
		}
	})

	t.Run("legacy SetContainerEnabledHandler wrapper delegates cleanly", func(t *testing.T) {
		h := &SetContainerEnabledHandler{}
		h.setHttpServer(s)
		if h.getRelativePath() != "/containers/:type" || h.help() == "" {
			t.Fatalf("unexpected handler metadata: path=%q help=%q", h.getRelativePath(), h.help())
		}
		r := handlerEngine(http.MethodPut, "/containers/:type", h.getHandlers()[0])
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/containers/snell", bytes.NewBufferString(`{"enabled":false}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 via legacy wrapper, got %d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestNodeContainersHandler_MCPTools(t *testing.T) {
	nodeASrv := &containerTestFakeRPCServer{
		enabledInfos: []*proto.ContainerInfo{
			{Type: "xray", SupportsChain: true, Enabled: true, State: "running", Source: "config"},
		},
		allInfos: []*proto.ContainerInfo{
			{Type: "mihomo", SupportsChain: true, Enabled: false, State: "disabled", Source: "runtime"},
			{Type: "xray", SupportsChain: true, Enabled: true, State: "running", Source: "config"},
		},
	}
	nodeA := startContainerTestNode(t, "node-a", "id-node-a", nodeASrv)

	ctx := context.Background()

	t.Run("MCPReadOnly=true hides set_container_enabled and keeps list_containers", func(t *testing.T) {
		sRO, tsRO := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA}, true)
		sess := connectMCPClient(t, tsRO.URL, map[string]string{"X-Token": sRO.token})
		toolsRes, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		if got := toolNames(toolsRes.Tools); !reflect.DeepEqual(got, []string{"list_containers"}) {
			t.Fatalf("expected only [list_containers] in read-only mode, got %v", got)
		}
	})

	t.Run("MCPReadOnly=false exposes list_containers + set_container_enabled with expected schema & execution", func(t *testing.T) {
		s, ts := setupContainerHandlerTestServer(t, "node-a", []*cluster.Node{nodeA}, false)
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
		toolsRes, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("admin ListTools: %v", err)
		}
		if got := toolNames(toolsRes.Tools); !reflect.DeepEqual(got, []string{"list_containers", "set_container_enabled"}) {
			t.Fatalf("expected [list_containers set_container_enabled], got %v", got)
		}

		var setTool *mcp.Tool
		for _, tl := range toolsRes.Tools {
			if tl.Name == "set_container_enabled" {
				setTool = tl
			}
		}
		if setTool == nil || setTool.Annotations == nil || setTool.Annotations.ReadOnlyHint ||
			setTool.Annotations.DestructiveHint == nil || !*setTool.Annotations.DestructiveHint {
			t.Fatalf("unexpected set_container_enabled annotations: %+v", setTool)
		}
		rawSchema, err := json.Marshal(setTool.InputSchema)
		if err != nil {
			t.Fatalf("marshal schema: %v", err)
		}
		var schemaObj struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(rawSchema, &schemaObj); err != nil {
			t.Fatalf("unmarshal schema: %v", err)
		}
		sort.Strings(schemaObj.Required)
		if !reflect.DeepEqual(schemaObj.Required, []string{"enabled", "type"}) {
			t.Fatalf("expected required [enabled type], got %v (schema=%s)", schemaObj.Required, string(rawSchema))
		}

		// Normal user sees 0 container tools.
		normalJWT := makeJWT(t, s, "alice", "normal")
		userSess := connectMCPClient(t, ts.URL, map[string]string{"Authorization": "Bearer " + normalJWT})
		userTools, err := userSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("user ListTools: %v", err)
		}
		if len(userTools.Tools) != 0 {
			t.Fatalf("normal user should see 0 container tools, got %v", toolNames(userTools.Tools))
		}

		// Call list_containers with include_disabled=true.
		listRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "list_containers",
			Arguments: map[string]any{"include_disabled": true},
		})
		if err != nil || listRes.IsError {
			t.Fatalf("list_containers(include_disabled=true) failed: err=%v res=%+v", err, listRes)
		}
		var listParsed ContainersResp
		if err := json.Unmarshal([]byte(extractText(t, listRes)), &listParsed); err != nil {
			t.Fatalf("unmarshal list_containers: %v", err)
		}
		if !reflect.DeepEqual(listParsed.Nodes["node-a"], []string{"xray"}) || len(listParsed.Details["node-a"]) != 2 {
			t.Fatalf("unexpected list_containers(include_disabled=true) output: %+v", listParsed)
		}

		// Call set_container_enabled enable with config.
		enRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name: "set_container_enabled",
			Arguments: map[string]any{
				"type":    "mihomo",
				"enabled": true,
				"config":  map[string]any{"secret": "mcp-secret"},
			},
		})
		if err != nil || enRes.IsError {
			t.Fatalf("set_container_enabled enable failed: err=%v res=%+v", err, enRes)
		}
		var setParsed SetContainerEnabledResp
		if err := json.Unmarshal([]byte(extractText(t, enRes)), &setParsed); err != nil {
			t.Fatalf("unmarshal set_container_enabled: %v", err)
		}
		if !setParsed.Nodes["node-a"].Enabled || setParsed.Nodes["node-a"].State != "running" {
			t.Fatalf("unexpected set_container_enabled output: %+v", setParsed)
		}
		req := nodeASrv.LastSetReq()
		if req == nil || !req.GetEnabled() || !strings.Contains(req.GetConfigJson(), `"secret":"mcp-secret"`) {
			t.Fatalf("unexpected RPC request from MCP: %+v", req)
		}

		// Call set_container_enabled disable with config -> IsError=true.
		badRes, err := adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name: "set_container_enabled",
			Arguments: map[string]any{
				"type":    "mihomo",
				"enabled": false,
				"config":  map[string]any{"secret": "bad"},
			},
		})
		if err != nil {
			t.Fatalf("expected tool IsError result, got protocol err: %v", err)
		}
		if !badRes.IsError || !containsStr(extractText(t, badRes), "only supported when enabled is true") {
			t.Fatalf("expected IsError=true with config rejection, got isErr=%v text=%q", badRes.IsError, extractText(t, badRes))
		}
	})
}

func TestNodeContainersHandler_PUT_RollingUpgradeUnimplemented(t *testing.T) {
	newSrv := &containerTestFakeRPCServer{}
	oldSrv := &containerTestFakeRPCServer{setUnimplemented: true}

	nodeNew := startContainerTestNode(t, "node-new", "id-node-new", newSrv)
	nodeOld := startContainerTestNode(t, "node-old", "id-node-old", oldSrv)

	s, ts := setupContainerHandlerTestServer(t, "node-new", []*cluster.Node{nodeNew, nodeOld}, false)
	adminHdr := map[string]string{"X-Token": s.token}

	t.Run("single target older server returning codes.Unimplemented fails with 500 and clear error", func(t *testing.T) {
		for _, enabled := range []bool{true, false} {
			resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
				"target":  "node-old",
				"enabled": enabled,
			})
			if resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("enabled=%v expected 500, got %d body=%s", enabled, resp.StatusCode, body)
			}
			var errEnv struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			if err := json.Unmarshal(body, &errEnv); err != nil {
				t.Fatalf("unmarshal error body: %v (%s)", err, body)
			}
			if errEnv.Code != http.StatusInternalServerError ||
				!containsStr(errEnv.Msg, "node-old") ||
				!containsStr(errEnv.Msg, "Unimplemented") ||
				!containsStr(errEnv.Msg, "SetContainerEnabled") {
				t.Fatalf("unexpected 500 error envelope for Unimplemented: %+v", errEnv)
			}
		}
	})

	t.Run("mixed cluster partial success records older node in failed while upgraded node succeeds", func(t *testing.T) {
		resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
			"target":  "all",
			"enabled": true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on mixed cluster rolling upgrade, got %d body=%s", resp.StatusCode, body)
		}
		var parsed SetContainerEnabledResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal mixed cluster response: %v (%s)", err, body)
		}
		if len(parsed.Nodes) != 1 || !parsed.Nodes["node-new"].Enabled || parsed.Nodes["node-new"].State != "running" || parsed.Nodes["node-new"].Type != "mihomo" {
			t.Fatalf("expected node-new succeeded in nodes, got %+v", parsed)
		}
		if len(parsed.Failed) != 1 || !containsStr(parsed.Failed["node-old"], "Unimplemented") || !containsStr(parsed.Failed["node-old"], "SetContainerEnabled") {
			t.Fatalf("expected node-old Unimplemented error in failed, got %+v", parsed.Failed)
		}
	})
}

func TestNodeContainersHandler_PUT_UnnamedIPv6UnregisteredNoDuplicateKey(t *testing.T) {
	srv := &containerTestFakeRPCServer{}
	regNode := startContainerTestNode(t, "node-reg", "id-node-reg", srv)
	unregIPv6Node := &cluster.Node{
		Node: &proto.Node{
			Host: "::1",
			Port: 19999,
		},
		CreateTime: time.Now().Unix(),
	}

	s, ts := setupContainerHandlerTestServer(t, "node-reg", []*cluster.Node{regNode, unregIPv6Node}, false)
	adminHdr := map[string]string{"X-Token": s.token}

	resp, body := doJSONReq(t, http.MethodPut, ts.URL+"/api/containers/mihomo", adminHdr, map[string]any{
		"target":  "all",
		"enabled": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on mixed cluster, got %d body=%s", resp.StatusCode, body)
	}
	var parsed SetContainerEnabledResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, body)
	}
	if len(parsed.Nodes) != 1 || !parsed.Nodes["node-reg"].Enabled {
		t.Fatalf("expected node-reg enabled, got %+v", parsed.Nodes)
	}
	if len(parsed.Failed) != 1 || parsed.Failed["[::1]:19999"] != "node not registered with cluster yet" {
		t.Fatalf("expected single failed entry keyed by [::1]:19999 without ::1:19999 duplicate, got %+v", parsed.Failed)
	}
}

func boolPtr(b bool) *bool { return &b }

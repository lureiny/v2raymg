package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
)

type outboundHTTPMockRPC struct {
	proto.UnimplementedEndNodeAccessServer

	mu         sync.Mutex
	addReqs    []*proto.OutboundOpReq
	updateReqs []*proto.OutboundOpReq
	deleteReqs []*proto.DeleteOutboundReq
	listReqs   []*proto.ListOutboundsReq
	provReqs   []*proto.ProvisionChainRelayReq
	revokeReqs []*proto.RevokeChainRelayReq

	addFn    func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error)
	updateFn func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error)
	deleteFn func(context.Context, *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error)
	listFn   func(context.Context, *proto.ListOutboundsReq) (*proto.ListOutboundsRsp, error)
	provFn   func(context.Context, *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error)
	revokeFn func(context.Context, *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error)
}

func (m *outboundHTTPMockRPC) AddOutbound(ctx context.Context, req *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
	m.mu.Lock()
	m.addReqs = append(m.addReqs, req)
	fn := m.addFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.OutboundOpRsp{
		Code: 0,
		Outbound: &proto.OutboundInfo{
			Tag:       req.GetTag(),
			Container: req.GetContainer(),
			Protocol:  "socks5",
			Target:    "203.0.113.10:1080",
			Remark:    req.GetRemark(),
			ChainRef:  req.GetChainRef(),
			CreatedAt: 100,
			UpdatedAt: 100,
		},
	}, nil
}

func (m *outboundHTTPMockRPC) UpdateOutbound(ctx context.Context, req *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
	m.mu.Lock()
	m.updateReqs = append(m.updateReqs, req)
	fn := m.updateFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.OutboundOpRsp{
		Code: 0,
		Outbound: &proto.OutboundInfo{
			Tag:       req.GetTag(),
			Container: req.GetContainer(),
			Protocol:  "socks5",
			Target:    "203.0.113.20:2080",
			Remark:    req.GetRemark(),
			ChainRef:  req.GetChainRef(),
			CreatedAt: 100,
			UpdatedAt: 200,
		},
	}, nil
}

func (m *outboundHTTPMockRPC) DeleteOutbound(ctx context.Context, req *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
	m.mu.Lock()
	m.deleteReqs = append(m.deleteReqs, req)
	fn := m.deleteFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.OutboundOpRsp{Code: 0}, nil
}

func (m *outboundHTTPMockRPC) ListOutbounds(ctx context.Context, req *proto.ListOutboundsReq) (*proto.ListOutboundsRsp, error) {
	m.mu.Lock()
	m.listReqs = append(m.listReqs, req)
	fn := m.listFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.ListOutboundsRsp{
		Code: 0,
		Outbounds: []*proto.OutboundInfo{
			{Tag: "ob-a", Container: "xray", Protocol: "socks5", Target: "203.0.113.10:1080", Remark: "hk", CreatedAt: 100, UpdatedAt: 100},
		},
	}, nil
}

func (m *outboundHTTPMockRPC) ProvisionChainRelay(ctx context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
	m.mu.Lock()
	m.provReqs = append(m.provReqs, req)
	fn := m.provFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.ProvisionChainRelayRsp{
		Code:         0,
		RelayId:      "relay-ob-1",
		OutboundUri:  "hy2://relay-secret-token-xyz@203.0.113.30:28001?sni=exit.example.com#exit",
		BindPort:     28001,
		Protocol:     "hysteria2",
		ExitNodeId:   "id-exit-1",
		ExitNodeName: "exit-dup",
	}, nil
}

func (m *outboundHTTPMockRPC) RevokeChainRelay(ctx context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	m.mu.Lock()
	m.revokeReqs = append(m.revokeReqs, req)
	fn := m.revokeFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

func startOutboundHTTPMockNode(t *testing.T, name, nodeID, token string, rpcSrv *outboundHTTPMockRPC) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(token)))
	proto.RegisterEndNodeAccessServer(gs, rpcSrv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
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
	n.SetInToken(token)
	n.SetOutToken(token)
	n.SetRecvHeartBeatTime(now)
	n.SetReportHeartBeatTime(now)
	t.Cleanup(n.CloseConn)
	return n
}

func newOutboundHTTPTestServer(t *testing.T, token string, nodes []*cluster.Node) (*HttpServer, *httptest.Server) {
	t.Helper()
	localNode := &cluster.LocalNode{
		Node:  proto.Node{Name: "entry-a", Host: "127.0.0.1", Port: 9090, NodeId: "id-a"},
		Token: token,
	}
	cn := &testClusterNodesList{nodes: nodes, token: token}
	s := NewHttpServer()
	s.Init(HttpServerConfig{
		Token:          token,
		Name:           "entry-a",
		JWTSecret:      "outbound-http-jwt-secret-32bytes",
		JWTExpireHours: 24,
		EnableMCP:      true,
		MCPReadOnly:    false,
	}, localNode, cn, nil, nil, true)
	RegisterMCP(s)
	ts := httptest.NewServer(s.RestfulServer)
	t.Cleanup(ts.Close)
	return s, ts
}

func TestOutboundHTTP_ValidationAndStatusMapping(t *testing.T) {
	const token = "ob-http-tok"
	mockA := &outboundHTTPMockRPC{}
	nodeA := startOutboundHTTPMockNode(t, "entry-a", "id-a", token, mockA)
	s, ts := newOutboundHTTPTestServer(t, token, []*cluster.Node{nodeA})

	doJSON := func(method, path string, headers map[string]string, body any) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.String()
	}

	adminHdr := map[string]string{"X-Token": token}
	normalJWT := makeJWT(t, s, "bob", "normal")
	userHdr := map[string]string{"Authorization": "Bearer " + normalJWT}

	// Normal JWT rejected with 403 on all 4 endpoints.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/outbounds"},
		{http.MethodPost, "/api/outbounds"},
		{http.MethodPut, "/api/outbounds/ob1"},
		{http.MethodDelete, "/api/outbounds/ob1?container=xray"},
	} {
		code, _ := doJSON(tc.method, tc.path, userHdr, map[string]any{"container": "xray", "tag": "ob1", "uri": "socks5://1.2.3.4:1080"})
		if code != http.StatusForbidden {
			t.Errorf("%s %s with normal JWT: got %d, want 403", tc.method, tc.path, code)
		}
	}

	// 400 validation checks.
	badPosts := []struct {
		name string
		body map[string]any
	}{
		{"missing_container", map[string]any{"tag": "ob1", "uri": "socks5://1.2.3.4:1080"}},
		{"invalid_container", map[string]any{"container": "bogus", "tag": "ob1", "uri": "socks5://1.2.3.4:1080"}},
		{"reserved_tag", map[string]any{"container": "xray", "tag": "direct", "uri": "socks5://1.2.3.4:1080"}},
		{"reserved_prefix", map[string]any{"container": "xray", "tag": "__out", "uri": "socks5://1.2.3.4:1080"}},
		{"missing_uri_and_chain_target", map[string]any{"container": "xray", "tag": "ob1"}},
		{"mutual_exclusion", map[string]any{
			"container": "xray", "tag": "ob1", "uri": "socks5://1.2.3.4:1080",
			"chain_target": map[string]any{"node": "exit-b", "container": "mihomo", "inbound": "in1"},
		}},
		{"target_all_with_chain_target", map[string]any{
			"target": "all", "container": "xray", "tag": "ob1",
			"chain_target": map[string]any{"node": "exit-b", "container": "mihomo", "inbound": "in1"},
		}},
		{"self_loop_chain_target", map[string]any{
			"target": "entry-a", "container": "xray", "tag": "ob1",
			"chain_target": map[string]any{"node": "entry-a", "container": "mihomo", "inbound": "in1"},
		}},
	}
	for _, tc := range badPosts {
		code, resp := doJSON(http.MethodPost, "/api/outbounds", adminHdr, tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("POST %s: got %d want 400 (body=%s)", tc.name, code, resp)
		}
	}

	// Missing node -> 502.
	code, _ := doJSON(http.MethodGet, "/api/outbounds?target=no-such-node", adminHdr, nil)
	if code != http.StatusBadGateway {
		t.Errorf("GET missing node: got %d want 502", code)
	}

	// RPC error code mapping: 601 -> 400, 602 -> 409, 604 -> 404, 600 -> 500.
	mockA.addFn = func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 602, Msg: "outbound already exists"}, nil
	}
	if code, _ := doJSON(http.MethodPost, "/api/outbounds", adminHdr, map[string]any{"container": "xray", "tag": "ob1", "uri": "socks5://1.2.3.4:1080"}); code != http.StatusConflict {
		t.Errorf("code 602 mapping: got %d want 409", code)
	}

	mockA.updateFn = func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 604, Msg: "outbound not found"}, nil
	}
	if code, _ := doJSON(http.MethodPut, "/api/outbounds/ob1", adminHdr, map[string]any{"container": "xray", "uri": "socks5://1.2.3.4:1080"}); code != http.StatusNotFound {
		t.Errorf("code 604 mapping: got %d want 404", code)
	}

	mockA.deleteFn = func(context.Context, *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 602, Msg: "outbound xray:ob1 is still referenced by active inbound(s): chain-in; delete referencing inbound(s) first"}, nil
	}
	if code, resp := doJSON(http.MethodDelete, "/api/outbounds/ob1?container=xray", adminHdr, nil); code != http.StatusConflict || !strings.Contains(resp, "still referenced by") {
		t.Errorf("delete code 602 mapping: got %d want 409 (body=%s)", code, resp)
	}

	mockA.deleteFn = func(context.Context, *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 601, Msg: "unsupported container"}, nil
	}
	if code, _ := doJSON(http.MethodDelete, "/api/outbounds/ob1?container=snell", adminHdr, nil); code != http.StatusBadRequest {
		t.Errorf("code 601 mapping: got %d want 400", code)
	}

	mockA.deleteFn = func(context.Context, *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 600, Msg: "boom"}, nil
	}
	if code, _ := doJSON(http.MethodDelete, "/api/outbounds/ob1?container=xray", adminHdr, nil); code != http.StatusInternalServerError {
		t.Errorf("code 600 mapping: got %d want 500", code)
	}

	// DELETE accepts container via JSON body as well as empty body with query params.
	mockA.deleteFn = nil
	if code, resp := doJSON(http.MethodDelete, "/api/outbounds/ob1", adminHdr, map[string]any{"container": "xray"}); code != http.StatusOK {
		t.Errorf("DELETE with JSON body: got %d want 200 (body=%s)", code, resp)
	}
	if code, resp := doJSON(http.MethodDelete, "/api/outbounds/ob1?container=xray", adminHdr, nil); code != http.StatusOK {
		t.Errorf("DELETE with query params and empty body: got %d want 200 (body=%s)", code, resp)
	}
}

func TestOutboundHTTP_ChainTargetDisambiguationAndRollback(t *testing.T) {
	const token = "ob-chain-tok"
	mockA := &outboundHTTPMockRPC{}
	mockExit1 := &outboundHTTPMockRPC{}
	mockExit2 := &outboundHTTPMockRPC{}
	nodeA := startOutboundHTTPMockNode(t, "entry-a", "id-a", token, mockA)
	exit1 := startOutboundHTTPMockNode(t, "exit-dup", "id-exit-1", token, mockExit1)
	exit2 := startOutboundHTTPMockNode(t, "exit-dup", "id-exit-2", token, mockExit2)
	_, ts := newOutboundHTTPTestServer(t, token, []*cluster.Node{nodeA, exit1, exit2})

	postJSON := func(method, path string, body any) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Token", token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("req failed: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	// Ambiguous exit node name without node_id -> 400.
	code, resp := postJSON(http.MethodPost, "/api/outbounds", map[string]any{
		"target":    "entry-a",
		"container": "xray",
		"tag":       "ob-relay",
		"chain_target": map[string]any{
			"node":      "exit-dup",
			"container": "mihomo",
			"inbound":   "ex-in",
		},
	})
	if code != http.StatusBadRequest || !strings.Contains(resp, "node_id") {
		t.Fatalf("expected 400 ambiguous node_id hint, got %d: %s", code, resp)
	}

	// Exact node_id succeeds and uses SourceInboundTag "outbound:ob-relay" without leaking relay URI.
	code, resp = postJSON(http.MethodPost, "/api/outbounds", map[string]any{
		"target":    "entry-a",
		"container": "xray",
		"tag":       "ob-relay",
		"remark":    "Exit 1",
		"chain_target": map[string]any{
			"node":      "exit-dup",
			"node_id":   "id-exit-1",
			"container": "mihomo",
			"inbound":   "ex-in",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("POST chain_target failed: %d %s", code, resp)
	}
	if strings.Contains(resp, "relay-secret-token-xyz") || strings.Contains(resp, `"uri"`) {
		t.Fatalf("SECURITY: leaked relay URI/secret in response: %s", resp)
	}
	mockExit1.mu.Lock()
	if len(mockExit1.provReqs) != 1 || mockExit1.provReqs[0].GetSourceInboundTag() != "outbound:ob-relay" {
		t.Errorf("unexpected provision request: %+v", mockExit1.provReqs)
	}
	mockExit1.mu.Unlock()

	// PUT rollback: if UpdateOutbound fails, newly provisioned relay is synchronously revoked and error sanitized.
	mockA.updateFn = func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
		return &proto.OutboundOpRsp{Code: 604, Msg: "outbound not found hy2://relay-secret-token-xyz@203.0.113.30:28001"}, nil
	}
	code, resp = postJSON(http.MethodPut, "/api/outbounds/ob-relay", map[string]any{
		"target":    "entry-a",
		"container": "xray",
		"chain_target": map[string]any{
			"node_id":   "id-exit-1",
			"container": "mihomo",
			"inbound":   "ex-in",
		},
	})
	if code != http.StatusNotFound {
		t.Fatalf("PUT chain_target failing 604: got %d want 404 (body=%s)", code, resp)
	}
	if strings.Contains(resp, "relay-secret-token-xyz") {
		t.Fatalf("SECURITY: leaked relay token on rollback error: %s", resp)
	}
	mockExit1.mu.Lock()
	if len(mockExit1.revokeReqs) != 1 || mockExit1.revokeReqs[0].GetRelayId() != "relay-ob-1" {
		t.Errorf("expected synchronous rollback revoke of relay-ob-1, got %+v", mockExit1.revokeReqs)
	}
	mockExit1.mu.Unlock()
}

func TestOutboundHTTP_MultiNodeResponsesAndMCP(t *testing.T) {
	const token = "ob-multi-tok"
	mockA := &outboundHTTPMockRPC{}
	mockB := &outboundHTTPMockRPC{
		addFn: func(context.Context, *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
			return &proto.OutboundOpRsp{Code: 600, Msg: "node b down"}, nil
		},
		listFn: func(context.Context, *proto.ListOutboundsReq) (*proto.ListOutboundsRsp, error) {
			return &proto.ListOutboundsRsp{Code: 600, Msg: "list fail"}, nil
		},
		deleteFn: func(context.Context, *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
			return &proto.OutboundOpRsp{Code: 600, Msg: "delete fail"}, nil
		},
	}
	nodeA := startOutboundHTTPMockNode(t, "entry-a", "id-a", token, mockA)
	nodeB := startOutboundHTTPMockNode(t, "entry-b", "id-b", token, mockB)
	s, ts := newOutboundHTTPTestServer(t, token, []*cluster.Node{nodeA, nodeB})

	// Multi-node POST with partial failure returns 200 with results + failed.
	raw, _ := json.Marshal(map[string]any{"target": "all", "container": "xray", "tag": "shared", "uri": "socks5://1.2.3.4:1080"})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/outbounds", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Token", token)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("multi POST: %v", err)
	}
	var postBody struct {
		Code    int                        `json:"code"`
		Results map[string]OutboundSummary `json:"results"`
		Failed  map[string]string          `json:"failed"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&postBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(postBody.Results) != 1 || len(postBody.Failed) != 1 {
		t.Fatalf("unexpected multi-node POST: status=%d body=%+v", resp.StatusCode, postBody)
	}

	// All nodes fail -> 500 on GET/POST/DELETE.
	mockA.listFn = mockB.listFn
	mockA.addFn = mockB.addFn
	mockA.deleteFn = mockB.deleteFn
	rGet, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/outbounds?target=all", nil)
	rGet.Header.Set("X-Token", token)
	resGet, _ := ts.Client().Do(rGet)
	resGet.Body.Close()
	if resGet.StatusCode != http.StatusInternalServerError {
		t.Errorf("all-failed GET: got %d want 500", resGet.StatusCode)
	}
	rDel, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/outbounds/shared?target=all&container=xray", nil)
	rDel.Header.Set("X-Token", token)
	resDel, _ := ts.Client().Do(rDel)
	resDel.Body.Close()
	if resDel.StatusCode != http.StatusInternalServerError {
		t.Errorf("all-failed DELETE: got %d want 500", resDel.StatusCode)
	}

	// Verify MCP annotations and normal-user exclusion.
	ctx := context.Background()
	adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": token})
	toolsRes, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("admin ListTools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tl := range toolsRes.Tools {
		byName[tl.Name] = tl
	}
	for name, want := range map[string]struct{ ro, dest bool }{
		"list_outbounds":  {true, false},
		"add_outbound":    {false, false},
		"update_outbound": {false, false},
		"delete_outbound": {false, true},
	} {
		tl, ok := byName[name]
		if !ok {
			t.Fatalf("missing MCP tool %q", name)
		}
		if tl.Annotations == nil || tl.Annotations.ReadOnlyHint != want.ro {
			t.Errorf("tool %q ReadOnlyHint=%v, want %v", name, tl.Annotations, want.ro)
		}
		if tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint != want.dest {
			t.Errorf("tool %q DestructiveHint=%v, want %v", name, tl.Annotations, want.dest)
		}
	}

	normalJWT := makeJWT(t, s, "bob", "normal")
	userSess := connectMCPClient(t, ts.URL, map[string]string{"Authorization": "Bearer " + normalJWT})
	userTools, err := userSess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("user ListTools: %v", err)
	}
	uNames := toolNames(userTools.Tools)
	sort.Strings(uNames)
	for _, forbidden := range []string{"list_outbounds", "add_outbound", "update_outbound", "delete_outbound"} {
		for _, got := range uNames {
			if got == forbidden {
				t.Errorf("normal user MCP exposed admin tool %q", forbidden)
			}
		}
	}
}

// legacyOutboundPeerMock simulates a pre-Stage-1 (v2.17.0) peer that does not
// implement the 4 new outbound RPCs (returns gRPC codes.Unimplemented via the
// embedded UnimplementedEndNodeAccessServer) while still implementing the
// unchanged ProvisionChainRelay / RevokeChainRelay RPCs.
type legacyOutboundPeerMock struct {
	proto.UnimplementedEndNodeAccessServer

	mu         sync.Mutex
	provReqs   []*proto.ProvisionChainRelayReq
	revokeReqs []*proto.RevokeChainRelayReq
}

func (m *legacyOutboundPeerMock) ProvisionChainRelay(_ context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
	m.mu.Lock()
	m.provReqs = append(m.provReqs, req)
	m.mu.Unlock()
	return &proto.ProvisionChainRelayRsp{
		Code:         0,
		RelayId:      "relay-legacy-1",
		OutboundUri:  "hy2://legacy-relay-secret@203.0.113.55:29001?sni=legacy.example.com#legacy-exit",
		BindPort:     29001,
		Protocol:     "hysteria2",
		ExitNodeId:   "id-legacy",
		ExitNodeName: "node-legacy",
	}, nil
}

func (m *legacyOutboundPeerMock) RevokeChainRelay(_ context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	m.mu.Lock()
	m.revokeReqs = append(m.revokeReqs, req)
	m.mu.Unlock()
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

func startLegacyGRPCNode(t *testing.T, name, nodeID, token string, srv proto.EndNodeAccessServer) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(token)))
	proto.RegisterEndNodeAccessServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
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
	n.SetInToken(token)
	n.SetOutToken(token)
	n.SetRecvHeartBeatTime(now)
	n.SetReportHeartBeatTime(now)
	t.Cleanup(n.CloseConn)
	return n
}

func TestOutboundHTTP_MixedVersionLegacyPeerUnimplemented(t *testing.T) {
	const (
		token     = "mixed-ver-tok"
		secretURI = "socks5://alice:super-secret-pass-999@203.0.113.44:1080#ext"
	)
	newMock := &outboundHTTPMockRPC{}
	legacyMock := &legacyOutboundPeerMock{}

	nodeNew := startOutboundHTTPMockNode(t, "node-new", "id-new", token, newMock)
	nodeLegacy := startLegacyGRPCNode(t, "node-legacy", "id-legacy", token, legacyMock)

	_, ts := newOutboundHTTPTestServer(t, token, []*cluster.Node{nodeNew, nodeLegacy})

	doJSON := func(method, path string, body any) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Token", token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.String()
	}

	// 1. GET /api/outbounds?target=all returns 200 with node-new data and node-legacy Unimplemented in failed.
	status, raw := doJSON(http.MethodGet, "/api/outbounds?target=all", nil)
	if status != http.StatusOK {
		t.Fatalf("mixed GET all: status=%d body=%s", status, raw)
	}
	var listResp struct {
		Nodes  map[string][]OutboundSummary `json:"nodes"`
		Failed map[string]string            `json:"failed"`
	}
	if err := json.Unmarshal([]byte(raw), &listResp); err != nil {
		t.Fatalf("decode GET all: %v", err)
	}
	if len(listResp.Nodes["node-new"]) != 1 {
		t.Fatalf("expected node-new outbound list, got %+v", listResp.Nodes)
	}
	if !strings.Contains(listResp.Failed["node-legacy"], "Unimplemented") {
		t.Fatalf("expected Unimplemented in failed[node-legacy], got %+v", listResp.Failed)
	}

	// 2. POST /api/outbounds target=all succeeds on node-new, records Unimplemented for node-legacy, and leaks no secret.
	status, raw = doJSON(http.MethodPost, "/api/outbounds", map[string]any{
		"target":    "all",
		"container": "xray",
		"tag":       "roll-ob",
		"uri":       secretURI,
	})
	if status != http.StatusOK {
		t.Fatalf("mixed POST all: status=%d body=%s", status, raw)
	}
	if strings.Contains(raw, "super-secret-pass-999") || strings.Contains(raw, secretURI) {
		t.Fatalf("mixed POST all leaked secret: %s", raw)
	}
	var postResp struct {
		Results map[string]OutboundSummary `json:"results"`
		Failed  map[string]string          `json:"failed"`
	}
	if err := json.Unmarshal([]byte(raw), &postResp); err != nil {
		t.Fatalf("decode POST all: %v", err)
	}
	if postResp.Results["node-new"].Tag != "roll-ob" || !strings.Contains(postResp.Failed["node-legacy"], "Unimplemented") {
		t.Fatalf("unexpected mixed POST all resp: %+v", postResp)
	}

	// 3. POST targeting ONLY node-legacy returns 500 with redacted error.
	status, raw = doJSON(http.MethodPost, "/api/outbounds", map[string]any{
		"target":    "node-legacy",
		"container": "xray",
		"tag":       "roll-ob-legacy",
		"uri":       secretURI,
	})
	if status != http.StatusInternalServerError {
		t.Fatalf("legacy-only POST: status=%d want 500 body=%s", status, raw)
	}
	if !strings.Contains(raw, "Unimplemented") || strings.Contains(raw, "super-secret-pass-999") {
		t.Fatalf("unexpected legacy-only POST body: %s", raw)
	}

	// 4. PUT and DELETE target=all partially succeed; legacy-only returns 500.
	status, raw = doJSON(http.MethodPut, "/api/outbounds/ob-a", map[string]any{
		"target":    "all",
		"container": "xray",
		"uri":       secretURI,
	})
	if status != http.StatusOK || !strings.Contains(raw, "Unimplemented") || strings.Contains(raw, "super-secret-pass-999") {
		t.Fatalf("mixed PUT all: status=%d body=%s", status, raw)
	}
	status, raw = doJSON(http.MethodPut, "/api/outbounds/ob-a", map[string]any{
		"target":    "node-legacy",
		"container": "xray",
		"uri":       secretURI,
	})
	if status != http.StatusInternalServerError || !strings.Contains(raw, "Unimplemented") {
		t.Fatalf("legacy-only PUT: status=%d body=%s", status, raw)
	}

	status, raw = doJSON(http.MethodDelete, "/api/outbounds/ob-a?target=all&container=xray", nil)
	if status != http.StatusOK || !strings.Contains(raw, "Unimplemented") {
		t.Fatalf("mixed DELETE all: status=%d body=%s", status, raw)
	}
	status, raw = doJSON(http.MethodDelete, "/api/outbounds/ob-a?target=node-legacy&container=xray", nil)
	if status != http.StatusInternalServerError || !strings.Contains(raw, "Unimplemented") {
		t.Fatalf("legacy-only DELETE: status=%d body=%s", status, raw)
	}

	// 5. POST on node-new with chain_target pointing at legacy exit node succeeds via unchanged ProvisionChainRelay RPC.
	status, raw = doJSON(http.MethodPost, "/api/outbounds", map[string]any{
		"target":    "node-new",
		"container": "xray",
		"tag":       "via-legacy",
		"chain_target": map[string]any{
			"node":      "node-legacy",
			"container": "xray",
			"inbound":   "direct-legacy",
		},
		"remark": "cross-version",
	})
	if status != http.StatusOK {
		t.Fatalf("chain_target to legacy exit: status=%d body=%s", status, raw)
	}
	if strings.Contains(raw, "legacy-relay-secret") {
		t.Fatalf("chain_target to legacy exit leaked relay secret: %s", raw)
	}
	legacyMock.mu.Lock()
	provCount := len(legacyMock.provReqs)
	legacyMock.mu.Unlock()
	if provCount != 1 {
		t.Fatalf("expected 1 ProvisionChainRelay call on node-legacy, got %d", provCount)
	}
}

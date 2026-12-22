package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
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

type routingHTTPMockRPC struct {
	proto.UnimplementedEndNodeAccessServer

	mu          sync.Mutex
	addReqs     []*proto.RoutingRuleOpReq
	updateReqs  []*proto.RoutingRuleOpReq
	deleteReqs  []*proto.DeleteRoutingRuleReq
	listReqs    []*proto.ListRoutingRulesReq
	refreshReqs []*proto.RefreshRoutingRulesReq

	addFn     func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error)
	updateFn  func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error)
	deleteFn  func(context.Context, *proto.DeleteRoutingRuleReq) (*proto.RoutingRuleOpRsp, error)
	listFn    func(context.Context, *proto.ListRoutingRulesReq) (*proto.ListRoutingRulesRsp, error)
	refreshFn func(context.Context, *proto.RefreshRoutingRulesReq) (*proto.RefreshRoutingRulesRsp, error)
}

func routingProtoFromReq(req *proto.RoutingRuleOpReq, createdAt, updatedAt int64) *proto.RoutingRuleInfo {
	return &proto.RoutingRuleInfo{
		Tag:              req.GetTag(),
		Container:        req.GetContainer(),
		Priority:         req.GetPriority(),
		Enabled:          req.GetEnabled(),
		OutboundTag:      req.GetOutboundTag(),
		Inbounds:         req.GetInbounds(),
		Domain:           req.GetDomain(),
		DomainSuffix:     req.GetDomainSuffix(),
		DomainKeyword:    req.GetDomainKeyword(),
		IpCidr:           req.GetIpCidr(),
		Ports:            req.GetPorts(),
		Network:          req.GetNetwork(),
		RemoteUrl:        req.GetRemoteUrl(),
		Remark:           req.GetRemark(),
		RemoteHash:       "sha256:deadbeef",
		RemoteUpdatedAt:  updatedAt,
		RemoteEntryCount: 12,
		CreatedAt:        createdAt,
		UpdatedAt:        updatedAt,
	}
}

func (m *routingHTTPMockRPC) AddRoutingRule(ctx context.Context, req *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
	m.mu.Lock()
	m.addReqs = append(m.addReqs, req)
	fn := m.addFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RoutingRuleOpRsp{Code: 0, Rule: routingProtoFromReq(req, 100, 100)}, nil
}

func (m *routingHTTPMockRPC) UpdateRoutingRule(ctx context.Context, req *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
	m.mu.Lock()
	m.updateReqs = append(m.updateReqs, req)
	fn := m.updateFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RoutingRuleOpRsp{Code: 0, Rule: routingProtoFromReq(req, 100, 200)}, nil
}

func (m *routingHTTPMockRPC) DeleteRoutingRule(ctx context.Context, req *proto.DeleteRoutingRuleReq) (*proto.RoutingRuleOpRsp, error) {
	m.mu.Lock()
	m.deleteReqs = append(m.deleteReqs, req)
	fn := m.deleteFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RoutingRuleOpRsp{Code: 0}, nil
}

func (m *routingHTTPMockRPC) ListRoutingRules(ctx context.Context, req *proto.ListRoutingRulesReq) (*proto.ListRoutingRulesRsp, error) {
	m.mu.Lock()
	m.listReqs = append(m.listReqs, req)
	fn := m.listFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.ListRoutingRulesRsp{
		Code: 0,
		Rules: []*proto.RoutingRuleInfo{
			{
				Tag:              "r-1",
				Container:        "xray",
				Priority:         100,
				Enabled:          true,
				OutboundTag:      "direct",
				DomainSuffix:     []string{"example.com"},
				RemoteUrl:        "https://example.com/list.txt",
				RemoteHash:       "sha256:0011",
				RemoteUpdatedAt:  1700000000,
				RemoteEntryCount: 5,
				RemoteLastError:  "",
				CreatedAt:        100,
				UpdatedAt:        200,
			},
		},
	}, nil
}

func (m *routingHTTPMockRPC) RefreshRoutingRules(ctx context.Context, req *proto.RefreshRoutingRulesReq) (*proto.RefreshRoutingRulesRsp, error) {
	m.mu.Lock()
	m.refreshReqs = append(m.refreshReqs, req)
	fn := m.refreshFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RefreshRoutingRulesRsp{Code: 0, Changed: true}, nil
}

func startRoutingHTTPMockNode(t *testing.T, name, nodeID, token string, rpcSrv *routingHTTPMockRPC) *cluster.Node {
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

func TestRoutingHTTP_ValidationDefaultsAndStatusMapping(t *testing.T) {
	const token = "routing-http-tok"
	mockA := &routingHTTPMockRPC{}
	nodeA := startRoutingHTTPMockNode(t, "entry-a", "id-a", token, mockA)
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

	// Normal JWT rejected with 403 on all 5 routes.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/routing/rules"},
		{http.MethodPost, "/api/routing/rules"},
		{http.MethodPut, "/api/routing/rules/r1"},
		{http.MethodDelete, "/api/routing/rules/r1?container=xray"},
		{http.MethodPost, "/api/routing/rules/refresh"},
	} {
		code, _ := doJSON(tc.method, tc.path, userHdr, map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "domain": []string{"a.com"}})
		if code != http.StatusForbidden {
			t.Errorf("%s %s with normal JWT: got %d, want 403", tc.method, tc.path, code)
		}
	}

	// 400 validation errors.
	badPosts := []struct {
		name string
		body map[string]any
	}{
		{"missing_container", map[string]any{"tag": "r1", "outbound_tag": "direct", "domain": []string{"a.com"}}},
		{"invalid_container", map[string]any{"container": "bogus", "tag": "r1", "outbound_tag": "direct", "domain": []string{"a.com"}}},
		{"reserved_prefix_tag", map[string]any{"container": "xray", "tag": "__r", "outbound_tag": "direct", "domain": []string{"a.com"}}},
		{"no_conditions", map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct"}},
		{"bad_network", map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "network": "icmp"}},
		{"bad_remote_scheme", map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "remote_url": "file:///etc/passwd"}},
	}
	for _, tc := range badPosts {
		code, resp := doJSON(http.MethodPost, "/api/routing/rules", adminHdr, tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("POST %s: got %d want 400 (body=%s)", tc.name, code, resp)
		}
	}

	// Missing node -> 502.
	if code, _ := doJSON(http.MethodGet, "/api/routing/rules?target=missing-node", adminHdr, nil); code != http.StatusBadGateway {
		t.Errorf("GET missing node: got %d want 502", code)
	}

	// POST defaults: enabled=true, priority=100 when omitted.
	code, resp := doJSON(http.MethodPost, "/api/routing/rules", adminHdr, map[string]any{
		"container": "sing-box", "tag": "r-def", "outbound_tag": "direct", "domain": []string{"Example.COM"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST default failed: %d %s", code, resp)
	}
	mockA.mu.Lock()
	defReq := mockA.addReqs[len(mockA.addReqs)-1]
	mockA.mu.Unlock()
	if defReq.GetContainer() != "singbox" || !defReq.GetEnabled() || defReq.GetPriority() != 100 || strings.Join(defReq.GetDomain(), ",") != "example.com" {
		t.Fatalf("unexpected default POST RPC req: %+v", defReq)
	}

	// POST explicit enabled=false & priority=0 preserved.
	code, resp = doJSON(http.MethodPost, "/api/routing/rules", adminHdr, map[string]any{
		"container": "xray", "tag": "r-zero", "outbound_tag": "block", "enabled": false, "priority": 0, "ports": []string{"443"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST explicit zero/false failed: %d %s", code, resp)
	}
	mockA.mu.Lock()
	zeroReq := mockA.addReqs[len(mockA.addReqs)-1]
	mockA.mu.Unlock()
	if zeroReq.GetEnabled() || zeroReq.GetPriority() != 0 {
		t.Fatalf("expected enabled=false priority=0 preserved, got enabled=%t priority=%d", zeroReq.GetEnabled(), zeroReq.GetPriority())
	}

	// PUT defaults and path override, plus explicit enabled=false & priority=0.
	code, resp = doJSON(http.MethodPut, "/api/routing/rules/r-path", adminHdr, map[string]any{
		"tag": "r-body", "container": "xray", "outbound_tag": "direct", "domain": []string{"a.com"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT default failed: %d %s", code, resp)
	}
	mockA.mu.Lock()
	updDef := mockA.updateReqs[len(mockA.updateReqs)-1]
	mockA.mu.Unlock()
	if updDef.GetTag() != "r-path" || !updDef.GetEnabled() || updDef.GetPriority() != 100 {
		t.Fatalf("unexpected default PUT RPC req: %+v", updDef)
	}

	code, resp = doJSON(http.MethodPut, "/api/routing/rules/r-path", adminHdr, map[string]any{
		"container": "xray", "outbound_tag": "direct", "enabled": false, "priority": 0, "domain": []string{"a.com"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT explicit zero/false failed: %d %s", code, resp)
	}
	mockA.mu.Lock()
	updZero := mockA.updateReqs[len(mockA.updateReqs)-1]
	mockA.mu.Unlock()
	if updZero.GetEnabled() || updZero.GetPriority() != 0 {
		t.Fatalf("PUT expected enabled=false priority=0 preserved, got enabled=%t priority=%d", updZero.GetEnabled(), updZero.GetPriority())
	}

	// GET returns remote status fields and normalizes container.
	code, resp = doJSON(http.MethodGet, "/api/routing/rules?container=sing-box", adminHdr, nil)
	if code != http.StatusOK || !strings.Contains(resp, `"remote_hash":"sha256:0011"`) || !strings.Contains(resp, `"remote_entry_count":5`) {
		t.Fatalf("GET failed or missing remote fields: %d %s", code, resp)
	}
	mockA.mu.Lock()
	listReq := mockA.listReqs[len(mockA.listReqs)-1]
	mockA.mu.Unlock()
	if listReq.GetContainer() != "singbox" {
		t.Fatalf("expected normalized container singbox, got %q", listReq.GetContainer())
	}

	// DELETE accepts query params with empty body and JSON body.
	if code, resp := doJSON(http.MethodDelete, "/api/routing/rules/r1?container=xray", adminHdr, nil); code != http.StatusOK {
		t.Errorf("DELETE query: got %d want 200 (body=%s)", code, resp)
	}
	if code, resp := doJSON(http.MethodDelete, "/api/routing/rules/r1", adminHdr, map[string]any{"container": "mihomo"}); code != http.StatusOK {
		t.Errorf("DELETE body: got %d want 200 (body=%s)", code, resp)
	}

	// POST /api/routing/rules/refresh accepts empty body and explicit fields.
	if code, resp := doJSON(http.MethodPost, "/api/routing/rules/refresh", adminHdr, nil); code != http.StatusOK || !strings.Contains(resp, `"changed":true`) {
		t.Errorf("POST refresh empty body: got %d body=%s", code, resp)
	}
	if code, resp := doJSON(http.MethodPost, "/api/routing/rules/refresh", adminHdr, map[string]any{"container": "xray", "tag": "r1"}); code != http.StatusOK {
		t.Errorf("POST refresh scoped: got %d body=%s", code, resp)
	}
	if code, _ := doJSON(http.MethodPost, "/api/routing/rules/refresh", adminHdr, map[string]any{"tag": "__bad"}); code != http.StatusBadRequest {
		t.Errorf("POST refresh bad tag: got %d want 400", code)
	}

	// RPC error code mapping: 601 -> 400, 602 -> 409, 604 -> 404, 600 -> 500.
	mockA.addFn = func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
		return &proto.RoutingRuleOpRsp{Code: 601, Msg: "fetch remote routing rule \"r1\": ssrf guard: blocked non-public address 169.254.169.254"}, nil
	}
	if code, _ := doJSON(http.MethodPost, "/api/routing/rules", adminHdr, map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "remote_url": "http://example.com/list.txt"}); code != http.StatusBadRequest {
		t.Errorf("ssrf 601: got %d want 400", code)
	}
	mockA.addFn = func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
		return &proto.RoutingRuleOpRsp{Code: 604, Msg: `inbound "missing-in" not found in container xray`}, nil
	}
	if code, _ := doJSON(http.MethodPost, "/api/routing/rules", adminHdr, map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "inbounds": []string{"missing-in"}, "domain": []string{"a.com"}}); code != http.StatusNotFound {
		t.Errorf("missing inbound 604: got %d want 404", code)
	}
	mockA.addFn = func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
		return &proto.RoutingRuleOpRsp{Code: 602, Msg: "routing rule already exists"}, nil
	}
	if code, _ := doJSON(http.MethodPost, "/api/routing/rules", adminHdr, map[string]any{"container": "xray", "tag": "r1", "outbound_tag": "direct", "domain": []string{"a.com"}}); code != http.StatusConflict {
		t.Errorf("code 602: got %d want 409", code)
	}
	mockA.updateFn = func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
		return &proto.RoutingRuleOpRsp{Code: 604, Msg: "routing rule not found"}, nil
	}
	if code, _ := doJSON(http.MethodPut, "/api/routing/rules/r1", adminHdr, map[string]any{"container": "xray", "outbound_tag": "direct", "domain": []string{"a.com"}}); code != http.StatusNotFound {
		t.Errorf("code 604: got %d want 404", code)
	}
	mockA.deleteFn = func(context.Context, *proto.DeleteRoutingRuleReq) (*proto.RoutingRuleOpRsp, error) {
		return &proto.RoutingRuleOpRsp{Code: 601, Msg: "unsupported container"}, nil
	}
	if code, _ := doJSON(http.MethodDelete, "/api/routing/rules/r1?container=snell", adminHdr, nil); code != http.StatusBadRequest {
		t.Errorf("code 601: got %d want 400", code)
	}
	mockA.refreshFn = func(context.Context, *proto.RefreshRoutingRulesReq) (*proto.RefreshRoutingRulesRsp, error) {
		return &proto.RefreshRoutingRulesRsp{Code: 600, Msg: "refresh boom"}, nil
	}
	if code, _ := doJSON(http.MethodPost, "/api/routing/rules/refresh", adminHdr, nil); code != http.StatusInternalServerError {
		t.Errorf("code 600: got %d want 500", code)
	}
}

func TestRoutingHTTP_MultiNodeResponsesAndMCP(t *testing.T) {
	const token = "routing-multi-tok"
	mockA := &routingHTTPMockRPC{}
	mockB := &routingHTTPMockRPC{
		addFn: func(context.Context, *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
			return &proto.RoutingRuleOpRsp{Code: 600, Msg: "node b down"}, nil
		},
		listFn: func(context.Context, *proto.ListRoutingRulesReq) (*proto.ListRoutingRulesRsp, error) {
			return &proto.ListRoutingRulesRsp{Code: 600, Msg: "list fail"}, nil
		},
		deleteFn: func(context.Context, *proto.DeleteRoutingRuleReq) (*proto.RoutingRuleOpRsp, error) {
			return &proto.RoutingRuleOpRsp{Code: 600, Msg: "delete fail"}, nil
		},
		refreshFn: func(context.Context, *proto.RefreshRoutingRulesReq) (*proto.RefreshRoutingRulesRsp, error) {
			return &proto.RefreshRoutingRulesRsp{Code: 600, Msg: "refresh fail"}, nil
		},
	}
	nodeA := startRoutingHTTPMockNode(t, "entry-a", "id-a", token, mockA)
	nodeB := startRoutingHTTPMockNode(t, "entry-b", "id-b", token, mockB)
	s, ts := newOutboundHTTPTestServer(t, token, []*cluster.Node{nodeA, nodeB})

	doJSON := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Token", token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("req failed: %v", err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}

	// Partial multi-node POST -> 200 with results + failed.
	code, raw := doJSON(http.MethodPost, "/api/routing/rules", map[string]any{
		"target": "all", "container": "xray", "tag": "shared", "outbound_tag": "direct", "domain": []string{"a.com"},
	})
	var postBody struct {
		Results map[string]RoutingRuleSummary `json:"results"`
		Failed  map[string]string             `json:"failed"`
	}
	_ = json.Unmarshal(raw, &postBody)
	if code != http.StatusOK || len(postBody.Results) != 1 || len(postBody.Failed) != 1 {
		t.Fatalf("unexpected multi POST: status=%d body=%s", code, raw)
	}

	// Partial multi-node Refresh -> 200 with results + failed.
	code, raw = doJSON(http.MethodPost, "/api/routing/rules/refresh", map[string]any{"target": "all"})
	var refBody struct {
		Results map[string]bool   `json:"results"`
		Failed  map[string]string `json:"failed"`
	}
	_ = json.Unmarshal(raw, &refBody)
	if code != http.StatusOK || !refBody.Results["entry-a"] || len(refBody.Failed) != 1 {
		t.Fatalf("unexpected multi refresh: status=%d body=%s", code, raw)
	}

	// All nodes fail -> 500.
	mockA.listFn = mockB.listFn
	mockA.addFn = mockB.addFn
	mockA.deleteFn = mockB.deleteFn
	mockA.refreshFn = mockB.refreshFn
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/routing/rules?target=all", nil},
		{http.MethodPost, "/api/routing/rules", map[string]any{"target": "all", "container": "xray", "tag": "x", "outbound_tag": "direct", "domain": []string{"a.com"}}},
		{http.MethodDelete, "/api/routing/rules/x?target=all&container=xray", nil},
		{http.MethodPost, "/api/routing/rules/refresh", map[string]any{"target": "all"}},
	} {
		if code, _ := doJSON(tc.method, tc.path, tc.body); code != http.StatusInternalServerError {
			t.Errorf("all-fail %s %s: got %d want 500", tc.method, tc.path, code)
		}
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
		"list_routing_rules":    {true, false},
		"add_routing_rule":      {false, false},
		"update_routing_rule":   {false, false},
		"delete_routing_rule":   {false, true},
		"refresh_routing_rules": {false, false},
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
	for _, forbidden := range []string{"list_routing_rules", "add_routing_rule", "update_routing_rule", "delete_routing_rule", "refresh_routing_rules"} {
		for _, got := range uNames {
			if got == forbidden {
				t.Errorf("normal user MCP exposed admin tool %q", forbidden)
			}
		}
	}
}

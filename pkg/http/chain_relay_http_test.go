package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
)

type chainRelayHTTPMockRPC struct {
	proto.UnimplementedEndNodeAccessServer

	mu         sync.Mutex
	provReqs   []*proto.ProvisionChainRelayReq
	revokeReqs []*proto.RevokeChainRelayReq
	fastReqs   []*proto.FastAddInboundReq
	delReqs    []*proto.DeleteInboundByNameReq
	inbounds   []*proto.InboundInfo
	detailJSON string

	provFn   func(context.Context, *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error)
	revokeFn func(context.Context, *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error)
	fastFn   func(context.Context, *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error)
	delFn    func(context.Context, *proto.DeleteInboundByNameReq) (*proto.InboundOpRsp, error)
}

func (m *chainRelayHTTPMockRPC) ProvisionChainRelay(ctx context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
	m.mu.Lock()
	m.provReqs = append(m.provReqs, req)
	fn := m.provFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.ProvisionChainRelayRsp{
		Code:         0,
		RelayId:      "relay-auto-1",
		OutboundUri:  "hy2://secret-relay-token@203.0.113.20:28001?sni=exit.example.com#exit-b-hy2",
		BindPort:     28001,
		Protocol:     "hysteria2",
		ExitNodeId:   "id-b",
		ExitNodeName: "node-b",
	}, nil
}

func (m *chainRelayHTTPMockRPC) RevokeChainRelay(ctx context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	m.mu.Lock()
	m.revokeReqs = append(m.revokeReqs, req)
	fn := m.revokeFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

func (m *chainRelayHTTPMockRPC) FastAddInbound(ctx context.Context, req *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
	m.mu.Lock()
	m.fastReqs = append(m.fastReqs, req)
	fn := m.fastFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.FastAddInboundRsp{Code: 0}, nil
}

func (m *chainRelayHTTPMockRPC) DeleteInboundByName(ctx context.Context, req *proto.DeleteInboundByNameReq) (*proto.InboundOpRsp, error) {
	m.mu.Lock()
	m.delReqs = append(m.delReqs, req)
	fn := m.delFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &proto.InboundOpRsp{Code: 0}, nil
}

func (m *chainRelayHTTPMockRPC) ListInbound(_ context.Context, _ *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &proto.ListInboundRsp{Code: 0, Inbounds: m.inbounds}, nil
}

func (m *chainRelayHTTPMockRPC) GetInbound(_ context.Context, _ *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &proto.GetInboundRsp{Code: 0, Data: m.detailJSON}, nil
}

func startChainRelayHTTPNode(t *testing.T, name, nodeID, token string, rpcSrv *chainRelayHTTPMockRPC) *cluster.Node {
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
	n.SetOutToken("peer-out-token")
	n.SetReportHeartBeatTime(now)
	t.Cleanup(n.CloseConn)
	return n
}

func TestFastAddInbound_ChainTargetValidation(t *testing.T) {
	const clusterToken = "chain-target-val-token"

	rpcA := &chainRelayHTTPMockRPC{}
	rpcB1 := &chainRelayHTTPMockRPC{}
	rpcB2 := &chainRelayHTTPMockRPC{}
	nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
	nodeB1 := startChainRelayHTTPNode(t, "dup-b", "id-b1", clusterToken, rpcB1)
	nodeB2 := startChainRelayHTTPNode(t, "dup-b", "id-b2", clusterToken, rpcB2)

	s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB1, nodeB2)

	postFast := func(body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/inbound/fast", strings.NewReader(body))
		req.Header.Set("X-Token", s.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/inbound/fast: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantSub    string
	}{
		{
			name:       "mutually exclusive chain_uri and chain_target",
			body:       `{"inbound_type":"chain","chain_uri":"socks5://1.2.3.4:1080","chain_target":{"node":"dup-b","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "mutually exclusive",
		},
		{
			name:       "direct inbound_type with chain_target",
			body:       `{"inbound_type":"direct","chain_target":{"node":"dup-b","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "must not be specified when inbound_type is 'direct'",
		},
		{
			name:       "chain inbound_type with neither chain_uri nor chain_target",
			body:       `{"inbound_type":"chain"}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "chain_uri, chain_target, or outbound_tag is required",
		},
		{
			name:       "chain_target.node is all",
			body:       `{"chain_target":{"node":"all","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "cannot be 'all'",
		},
		{
			name:       "missing chain_target.node",
			body:       `{"chain_target":{"node":"","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "chain_target.node is required",
		},
		{
			name:       "missing chain_target.container",
			body:       `{"chain_target":{"node":"id-b1","container":"","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "chain_target.container is required",
		},
		{
			name:       "unsupported chain_target.container",
			body:       `{"chain_target":{"node":"id-b1","container":"unknown","inbound":"in1"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "unsupported chain_target.container",
		},
		{
			name:       "chain_target.container singbox passes validation",
			body:       `{"target":"node-a","chain_target":{"node":"ghost-node","container":"singbox","inbound":"in1"}}`,
			wantStatus: http.StatusBadGateway,
			wantSub:    "no available exit node",
		},
		{
			name:       "chain_target.container sing-box normalizes and passes validation",
			body:       `{"target":"node-a","chain_target":{"node":"ghost-node","container":"sing-box","inbound":"in1"}}`,
			wantStatus: http.StatusBadGateway,
			wantSub:    "no available exit node",
		},
		{
			name:       "missing chain_target.inbound",
			body:       `{"chain_target":{"node":"id-b1","container":"hysteria","inbound":""}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "chain_target.inbound is required",
		},
		{
			name:       "ambiguous chain_target.node matching multiple nodes",
			body:       `{"chain_target":{"node":"dup-b","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "matched multiple nodes",
		},
		{
			name:       "self-loop chain_target rejected",
			body:       `{"target":"node-a","chain_target":{"node":"node-a","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadRequest,
			wantSub:    "self-loop",
		},
		{
			name:       "missing exit node returns 502",
			body:       `{"target":"node-a","chain_target":{"node":"ghost-node","container":"hysteria","inbound":"hysteria-default"}}`,
			wantStatus: http.StatusBadGateway,
			wantSub:    "no available exit node",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, respBody := postFast(tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status=%d, want %d (body=%s)", status, tc.wantStatus, respBody)
			}
			if !strings.Contains(respBody, tc.wantSub) {
				t.Fatalf("body=%q missing %q", respBody, tc.wantSub)
			}
		})
	}
}

func TestFastAddInbound_ChainTargetOrchestrationRollbackAndNoSecretLeak(t *testing.T) {
	const clusterToken = "chain-target-orch-token"

	t.Run("single-node success returns tag and chain_ref without outbound_uri", func(t *testing.T) {
		rpcA := &chainRelayHTTPMockRPC{}
		rpcB := &chainRelayHTTPMockRPC{}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		body := `{"target":"node-a","container":"mihomo","protocol":"vless","security":"reality","reality_target":"www.microsoft.com:443","chain_target":{"node":"node-b","container":"hysteria2","inbound":"hysteria-default","host_override":"203.0.113.20"},"groups":["vip"]}`
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/inbound/fast", strings.NewReader(body))
		req.Header.Set("X-Token", s.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/inbound/fast: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		rawResp := buf.String()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.StatusCode, rawResp)
		}
		if strings.Contains(rawResp, "secret-relay-token") || strings.Contains(rawResp, "outbound_uri") || strings.Contains(rawResp, "hy2://") {
			t.Fatalf("SECURITY VIOLATION: response leaked relay URI/secret: %s", rawResp)
		}

		var out map[string]any
		if err := json.Unmarshal([]byte(rawResp), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		tagStr, _ := out["tag"].(string)
		if !strings.HasPrefix(tagStr, "chain-vless-") {
			t.Fatalf("expected canonical tag chain-vless-*, got %q", tagStr)
		}
		refMap, ok := out["chain_ref"].(map[string]any)
		if !ok {
			t.Fatalf("missing chain_ref in response: %+v", out)
		}
		if refMap["exit_node_id"] != "id-b" || refMap["exit_node_name"] != "node-b" || refMap["exit_container"] != "hysteria" || refMap["exit_inbound_tag"] != "hysteria-default" || refMap["relay_id"] != "relay-auto-1" {
			t.Fatalf("unexpected chain_ref: %+v", refMap)
		}

		// Verify ProvisionChainRelay received generated tag & normalized container
		rpcB.mu.Lock()
		if len(rpcB.provReqs) != 1 {
			rpcB.mu.Unlock()
			t.Fatalf("expected 1 ProvisionChainRelay call, got %d", len(rpcB.provReqs))
		}
		provReq := rpcB.provReqs[0]
		rpcB.mu.Unlock()
		if provReq.GetContainer() != "hysteria" || provReq.GetInboundTag() != "hysteria-default" || provReq.GetSourceInboundTag() != tagStr || provReq.GetSourceNodeId() != "id-a" || provReq.GetHostOverride() != "203.0.113.20" {
			t.Fatalf("unexpected ProvisionChainRelayReq: %+v", provReq)
		}

		// Verify Entry Node FastAddInbound received ChainUri + ChainRef + tag
		rpcA.mu.Lock()
		if len(rpcA.fastReqs) != 1 {
			rpcA.mu.Unlock()
			t.Fatalf("expected 1 FastAddInbound call, got %d", len(rpcA.fastReqs))
		}
		fastReq := rpcA.fastReqs[0]
		rpcA.mu.Unlock()
		if fastReq.GetTag() != tagStr || fastReq.GetInboundType() != "chain" || fastReq.GetChainUri() != "hy2://secret-relay-token@203.0.113.20:28001?sni=exit.example.com#exit-b-hy2" {
			t.Fatalf("unexpected FastAddInboundReq: %+v", fastReq)
		}
		if fastReq.GetChainRef() == nil || fastReq.GetChainRef().GetRelayId() != "relay-auto-1" || fastReq.GetChainRef().GetExitContainer() != "hysteria" {
			t.Fatalf("unexpected FastAddInboundReq.ChainRef: %+v", fastReq.GetChainRef())
		}
	})

	t.Run("singbox and sing-box chain_target.container normalize to singbox end-to-end", func(t *testing.T) {
		for _, rawExitContainer := range []string{"singbox", "sing-box"} {
			t.Run(rawExitContainer, func(t *testing.T) {
				rpcA := &chainRelayHTTPMockRPC{}
				rpcB := &chainRelayHTTPMockRPC{}
				nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
				nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
				s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

				body := fmt.Sprintf(`{"target":"node-a","container":"singbox","protocol":"vless","security":"reality","reality_target":"www.microsoft.com:443","chain_target":{"node":"node-b","container":%q,"inbound":"sb-direct"}}`, rawExitContainer)
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/inbound/fast", strings.NewReader(body))
				req.Header.Set("X-Token", s.token)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("POST /api/inbound/fast: %v", err)
				}
				var buf bytes.Buffer
				_, _ = buf.ReadFrom(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status=%d body=%s", resp.StatusCode, buf.String())
				}

				var out map[string]any
				if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				refMap, ok := out["chain_ref"].(map[string]any)
				if !ok || refMap["exit_container"] != "singbox" {
					t.Fatalf("expected normalized exit_container=singbox, got %+v", out)
				}

				rpcB.mu.Lock()
				if len(rpcB.provReqs) != 1 || rpcB.provReqs[0].GetContainer() != "singbox" {
					rpcB.mu.Unlock()
					t.Fatalf("expected ProvisionChainRelay container=singbox, got %+v", rpcB.provReqs)
				}
				rpcB.mu.Unlock()

				rpcA.mu.Lock()
				if len(rpcA.fastReqs) != 1 || rpcA.fastReqs[0].GetContainerType() != "singbox" ||
					rpcA.fastReqs[0].GetChainRef().GetExitContainer() != "singbox" {
					rpcA.mu.Unlock()
					t.Fatalf("expected FastAddInbound container=singbox and exit_container=singbox, got %+v", rpcA.fastReqs)
				}
				rpcA.mu.Unlock()
			})
		}
	})

	t.Run("entry node failure triggers synchronous RevokeChainRelay rollback and sanitizes logs/errors", func(t *testing.T) {
		var logBuf bytes.Buffer
		origLogger := log.Default()
		log.SetDefault(log.New(log.WithOutput(&logBuf)))
		t.Cleanup(func() { log.SetDefault(origLogger) })

		const leakedSecret = "hy2://top-secret-token@203.0.113.20:28002?sni=exit.example.com#exit-b"
		rpcA := &chainRelayHTTPMockRPC{
			fastFn: func(_ context.Context, _ *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
				// Simulate a worst-case downstream error trying to echo raw URI/token
				return &proto.FastAddInboundRsp{
					Code: 1020,
					Msg:  fmt.Sprintf("container rejected %s (token=top-secret-token)", leakedSecret),
				}, nil
			},
		}
		rpcB := &chainRelayHTTPMockRPC{
			provFn: func(_ context.Context, _ *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
				return &proto.ProvisionChainRelayRsp{
					Code:         0,
					RelayId:      "relay-rollback-1",
					OutboundUri:  leakedSecret,
					BindPort:     28002,
					Protocol:     "hysteria2",
					ExitNodeId:   "id-b",
					ExitNodeName: "node-b",
				}, nil
			},
		}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		// Also test via MCP fast_add_inbound
		adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
		res, err := adminSess.CallTool(context.Background(), &mcp.CallToolParams{
			Name: "fast_add_inbound",
			Arguments: map[string]any{
				"target":    "node-a",
				"container": "xray",
				"tag":       "fail-entry",
				"chain_target": map[string]any{
					"node":      "node-b",
					"container": "hysteria",
					"inbound":   "hysteria-default",
				},
			},
		})
		if err != nil {
			t.Fatalf("MCP CallTool error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("expected MCP IsError=true when entry node fails")
		}
		errTxt := extractText(t, res)
		if strings.Contains(errTxt, "top-secret-token") || strings.Contains(errTxt, leakedSecret) {
			t.Fatalf("SECURITY VIOLATION: error message leaked outbound_uri/auth_token: %q", errTxt)
		}
		if logs := logBuf.String(); strings.Contains(logs, "top-secret-token") || strings.Contains(logs, leakedSecret) {
			t.Fatalf("SECURITY VIOLATION: logs leaked outbound_uri/auth_token: %q", logs)
		}

		// Verify synchronous rollback RevokeChainRelay was called on node-b
		rpcB.mu.Lock()
		defer rpcB.mu.Unlock()
		if len(rpcB.revokeReqs) != 1 || rpcB.revokeReqs[0].GetRelayId() != "relay-rollback-1" {
			t.Fatalf("expected synchronous RevokeChainRelay rollback for relay-rollback-1, got %+v", rpcB.revokeReqs)
		}
	})

	t.Run("ProvisionChainRelay nesting or not found returns HTTP 400", func(t *testing.T) {
		rpcA := &chainRelayHTTPMockRPC{}
		rpcB := &chainRelayHTTPMockRPC{
			provFn: func(_ context.Context, _ *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
				return &proto.ProvisionChainRelayRsp{
					Code: 1101,
					Msg:  "nesting forbidden: inbound \"chain-1\" is a chain inbound",
				}, nil
			},
		}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/inbound/fast", strings.NewReader(`{"target":"node-a","chain_target":{"node":"node-b","container":"mihomo","inbound":"chain-1"}}`))
		req.Header.Set("X-Token", s.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/inbound/fast: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 on nesting forbidden, got %d", resp.StatusCode)
		}
	})
}

func TestDeleteInboundByName_409ConflictAndForce(t *testing.T) {
	const clusterToken = "del-409-token"

	rpcA := &chainRelayHTTPMockRPC{
		delFn: func(_ context.Context, req *proto.DeleteInboundByNameReq) (*proto.InboundOpRsp, error) {
			if !req.GetForce() {
				return &proto.InboundOpRsp{
					Code: 602,
					Msg:  "inbound hysteria:hysteria-default is referenced by active chain inbound(s): entry-c:chain-hy; delete upstream chain inbound(s) first or pass force=true",
				}, nil
			}
			return &proto.InboundOpRsp{Code: 0}, nil
		},
	}
	nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
	s, ts := setupChainHTTPServer(t, clusterToken, nodeA)

	// 1. Without force -> HTTP 409 Conflict
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/inbounds", strings.NewReader(`{"container":"hysteria","name":"hysteria-default"}`))
	req.Header.Set("X-Token", s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE /api/inbounds: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected HTTP 409 Conflict, got %d", resp.StatusCode)
	}

	// 2. With force: true -> HTTP 200 and RPC receives Force=true
	reqForce, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/inbounds", strings.NewReader(`{"container":"hysteria","name":"hysteria-default","force":true}`))
	reqForce.Header.Set("X-Token", s.token)
	reqForce.Header.Set("Content-Type", "application/json")
	respForce, err := http.DefaultClient.Do(reqForce)
	if err != nil {
		t.Fatalf("DELETE /api/inbounds force=true: %v", err)
	}
	respForce.Body.Close()
	if respForce.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 on force=true, got %d", respForce.StatusCode)
	}
	rpcA.mu.Lock()
	if len(rpcA.delReqs) != 2 || rpcA.delReqs[0].GetForce() || !rpcA.delReqs[1].GetForce() {
		rpcA.mu.Unlock()
		t.Fatalf("unexpected DeleteInboundByNameReqs: %+v", rpcA.delReqs)
	}
	rpcA.mu.Unlock()
}

func TestGetInboundAndListInbounds_PreservesChainRef(t *testing.T) {
	const clusterToken = "chain-ref-get-token"

	detail := &inbound.Detail{
		Container:     contracts.ContainerMihomo,
		Tag:           "chain-hy",
		Protocol:      contracts.ProtocolVLess,
		Port:          10001,
		ListenAddr:    "127.0.0.1",
		InboundType:   contracts.InboundTypeChain,
		ChainProtocol: "hysteria2",
		ChainTarget:   "203.0.113.20:28001",
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "id-b",
			ExitNodeName:   "node-b",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayID:        "relay-xyz",
		},
		Native: json.RawMessage(`{"password":"secret-entry-password"}`),
	}
	detailBytes, _ := json.Marshal(detail)

	rpcA := &chainRelayHTTPMockRPC{
		inbounds: []*proto.InboundInfo{
			{
				Container:     "mihomo",
				Name:          "chain-hy",
				InboundType:   "chain",
				ChainProtocol: "hysteria2",
				ChainTarget:   "203.0.113.20:28001",
				ChainRef: &proto.ChainRef{
					ExitNodeId:     "id-b",
					ExitNodeName:   "node-b",
					ExitContainer:  "hysteria",
					ExitInboundTag: "hysteria-default",
					RelayId:        "relay-xyz",
				},
			},
		},
		detailJSON: string(detailBytes),
	}
	nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
	s, ts := setupChainHTTPServer(t, clusterToken, nodeA)

	// 1. GET /api/inbounds preserves chain_ref
	reqList, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/inbounds?target=node-a", nil)
	reqList.Header.Set("X-Token", s.token)
	respList, err := http.DefaultClient.Do(reqList)
	if err != nil {
		t.Fatalf("GET /api/inbounds: %v", err)
	}
	defer respList.Body.Close()
	var listOut map[string][]map[string]any
	if err := json.NewDecoder(respList.Body).Decode(&listOut); err != nil {
		t.Fatalf("decode /api/inbounds: %v", err)
	}
	ref, ok := listOut["node-a"][0]["chain_ref"].(map[string]any)
	if !ok || ref["relay_id"] != "relay-xyz" || ref["exit_node_id"] != "id-b" || ref["exit_inbound_tag"] != "hysteria-default" {
		t.Fatalf("expected chain_ref in GET /api/inbounds, got %+v", listOut)
	}

	// 2. GET /api/inbound preserves chain_ref unredacted
	reqGet, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/inbound?target=node-a&src_tag=chain-hy&container=mihomo", nil)
	reqGet.Header.Set("X-Token", s.token)
	respGet, err := http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("GET /api/inbound: %v", err)
	}
	defer respGet.Body.Close()
	var getOut map[string]string
	if err := json.NewDecoder(respGet.Body).Decode(&getOut); err != nil {
		t.Fatalf("decode /api/inbound: %v", err)
	}
	if !strings.Contains(getOut["node-a"], `"relay_id":"relay-xyz"`) {
		t.Fatalf("expected chain_ref in GET /api/inbound, got %q", getOut["node-a"])
	}

	// 3. MCP get_inbound preserves chain_ref unredacted while redacting native credentials
	adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
	mcpRes, err := adminSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_inbound",
		Arguments: map[string]any{"target": "node-a", "src_tag": "chain-hy", "container": "mihomo"},
	})
	if err != nil || mcpRes.IsError {
		t.Fatalf("MCP get_inbound failed: err=%v res=%+v", err, mcpRes)
	}
	txt := extractText(t, mcpRes)
	var mcpMap map[string]string
	if err := json.Unmarshal([]byte(txt), &mcpMap); err != nil {
		t.Fatalf("unmarshal MCP get_inbound: %v", err)
	}
	if strings.Contains(mcpMap["node-a"], "secret-entry-password") {
		t.Fatalf("expected native password redacted in MCP get_inbound: %s", mcpMap["node-a"])
	}
	if !strings.Contains(mcpMap["node-a"], `"relay_id":"relay-xyz"`) || !strings.Contains(mcpMap["node-a"], `"exit_inbound_tag":"hysteria-default"`) {
		t.Fatalf("expected chain_ref unredacted in MCP get_inbound: %s", mcpMap["node-a"])
	}
}

func TestStage2_HTTP_FastAddOutboundTag_And_DeleteOutboundConflict(t *testing.T) {
	const clusterToken = "stage2-http-token"

	rpcA := &chainRelayHTTPMockRPC{
		fastFn: func(_ context.Context, req *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
			switch req.GetOutboundTag() {
			case "missing-ob":
				return &proto.FastAddInboundRsp{Code: 1020, Msg: `outbound "missing-ob" not found in container xray`}, nil
			case "modea-ob":
				return &proto.FastAddInboundRsp{Code: 1020, Msg: "container hysteria does not support outbound_tag"}, nil
			case "disabled-ct-ob":
				return &proto.FastAddInboundRsp{Code: 1020, Msg: `container "xray" (resolved from "xray") not found or not enabled`}, nil
			case "missing-cert-ob":
				return &proto.FastAddInboundRsp{Code: 1022, Msg: "tls cert not found for example.com"}, nil
			case "runtime-invalid-ob":
				return &proto.FastAddInboundRsp{Code: 1021, Msg: "sing-box check failed: invalid json"}, nil
			case "rpc-invalid-tag-ob":
				return &proto.FastAddInboundRsp{Code: 1020, Msg: "invalid outbound_tag: reserved"}, nil
			case "shared-ob":
				return &proto.FastAddInboundRsp{Code: 0, OutboundTag: "shared-ob"}, nil
			}
			if req.GetChainUri() != "" {
				return &proto.FastAddInboundRsp{Code: 0, OutboundTag: "chain-auto-1"}, nil
			}
			return &proto.FastAddInboundRsp{Code: 0}, nil
		},
		delFn: func(_ context.Context, req *proto.DeleteInboundByNameReq) (*proto.InboundOpRsp, error) {
			if req.GetName() == "shared-in" && req.GetDeleteOutbound() {
				return &proto.InboundOpRsp{
					Code: 602,
					Msg:  "outbound xray:shared-ob is still referenced by other active inbound(s): other-in; omit delete_outbound or delete referencing inbound(s) first",
				}, nil
			}
			return &proto.InboundOpRsp{Code: 0}, nil
		},
	}
	rpcB := &chainRelayHTTPMockRPC{}
	nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
	nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
	s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

	doReq := func(method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("X-Token", s.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	// 1. Validation: mutual exclusion, invalid tag, direct + outbound_tag -> 400
	for _, tc := range []struct {
		name string
		body string
	}{
		{"chain_uri+outbound_tag", `{"target":"node-a","chain_uri":"socks5://1.2.3.4:1080","outbound_tag":"shared-ob"}`},
		{"chain_target+outbound_tag", `{"target":"node-a","outbound_tag":"shared-ob","chain_target":{"node":"node-b","container":"xray","inbound":"in1"}}`},
		{"invalid_outbound_tag", `{"target":"node-a","outbound_tag":"direct"}`},
		{"direct+outbound_tag", `{"target":"node-a","inbound_type":"direct","outbound_tag":"shared-ob"}`},
		{"modeA_unsupported", `{"target":"node-a","container":"hysteria","outbound_tag":"modea-ob"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := doReq(http.MethodPost, "/api/inbound/fast", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status=%d, want 400 (body=%s)", status, body)
			}
		})
	}

	// 2. Missing outbound -> 404; non-outbound "not found" / runtime "invalid" -> 500; invalid outbound_tag -> 400
	status, body := doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","outbound_tag":"missing-ob"}`)
	if status != http.StatusNotFound {
		t.Fatalf("missing outbound status=%d, want 404 (body=%s)", status, body)
	}
	for _, tc := range []struct {
		name       string
		obTag      string
		wantStatus int
	}{
		{"disabled_container_not_404", "disabled-ct-ob", http.StatusInternalServerError},
		{"missing_cert_not_404", "missing-cert-ob", http.StatusInternalServerError},
		{"runtime_invalid_not_400", "runtime-invalid-ob", http.StatusInternalServerError},
		{"rpc_invalid_outbound_tag_400", "rpc-invalid-tag-ob", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, b := doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","outbound_tag":"`+tc.obTag+`"}`)
			if st != tc.wantStatus {
				t.Fatalf("status=%d, want %d (body=%s)", st, tc.wantStatus, b)
			}
		})
	}

	// 3. Success with outbound_tag -> 200 with outbound_tag
	status, body = doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","outbound_tag":"shared-ob"}`)
	if status != http.StatusOK || !strings.Contains(body, `"outbound_tag":"shared-ob"`) {
		t.Fatalf("outbound_tag success status=%d body=%s", status, body)
	}

	// 4. Success with chain_uri returns auto-created outbound_tag
	status, body = doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","chain_uri":"socks5://1.2.3.4:1080"}`)
	if status != http.StatusOK || !strings.Contains(body, `"outbound_tag":"chain-auto-1"`) {
		t.Fatalf("chain_uri outbound_tag status=%d body=%s", status, body)
	}

	// 5. Direct inbound omits outbound_tag
	status, body = doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","protocol":"vless"}`)
	if status != http.StatusOK || strings.Contains(body, "outbound_tag") {
		t.Fatalf("direct inbound should omit outbound_tag: status=%d body=%s", status, body)
	}

	// 6. chain_target returns outbound_tag when RPC supplies it
	status, body = doReq(http.MethodPost, "/api/inbound/fast", `{"target":"node-a","chain_target":{"node":"node-b","container":"xray","inbound":"in1"}}`)
	if status != http.StatusOK || !strings.Contains(body, `"outbound_tag":"chain-auto-1"`) {
		t.Fatalf("chain_target outbound_tag status=%d body=%s", status, body)
	}

	// 7. DELETE /api/inbounds forwards delete_outbound and maps 602 -> 409
	status, body = doReq(http.MethodDelete, "/api/inbounds", `{"target":"node-a","container":"xray","name":"shared-in","delete_outbound":true}`)
	if status != http.StatusConflict || !strings.Contains(body, "still referenced by") {
		t.Fatalf("shared delete_outbound status=%d, want 409 (body=%s)", status, body)
	}
	rpcA.mu.Lock()
	lastDel := rpcA.delReqs[len(rpcA.delReqs)-1]
	rpcA.mu.Unlock()
	if !lastDel.GetDeleteOutbound() {
		t.Fatalf("expected DeleteOutbound=true forwarded to RPC")
	}
}

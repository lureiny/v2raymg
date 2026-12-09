package http

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
)

const metricTestClusterToken = "metric-handler-test-cluster-token-123456"

type fakeMetricRPCServer struct {
	proto.UnimplementedEndNodeAccessServer
	nodeName string
	userName string
	delay    time.Duration
}

func (f *fakeMetricRPCServer) GetBandWidthStats(_ context.Context, _ *proto.GetBandwidthStatsReq) (*proto.GetBandwidthStatsRsp, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return &proto.GetBandwidthStatsRsp{
		Code: 0,
		Stats: []*proto.Stats{
			{
				Name:      f.userName,
				Type:      "user",
				Downlink:  1024,
				Uplink:    512,
				Protocol:  "vless",
				Container: "xray",
			},
		},
	}, nil
}

func (f *fakeMetricRPCServer) GetPingMetric(_ context.Context, _ *proto.GetPingMetricReq) (*proto.GetPingMetricRsp, error) {
	return &proto.GetPingMetricRsp{
		Code: 0,
		Metric: &proto.PingMetric{
			Host:   "127.0.0.1",
			Source: f.nodeName,
			Results: []*proto.PingResult{
				{Geo: "HK", Isp: "BGP", PingIp: "1.1.1.1", PingChecker: "icmp", LatestDelay: 10},
			},
		},
	}, nil
}

func (f *fakeMetricRPCServer) GetNodeMetric(_ context.Context, _ *proto.GetNodeMetricReq) (*proto.GetNodeMetricRsp, error) {
	return &proto.GetNodeMetricRsp{
		Code:        0,
		NodeMetrics: &proto.NodeMetrics{Host: "127.0.0.1", Source: f.nodeName},
	}, nil
}

func startFakeMetricNode(t *testing.T, nodeName, userName string, delay time.Duration) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake metric node %s: %v", nodeName, err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(metricTestClusterToken)))
	proto.RegisterEndNodeAccessServer(gs, &fakeMetricRPCServer{
		nodeName: nodeName,
		userName: userName,
		delay:    delay,
	})
	go func() {
		_ = gs.Serve(lis)
	}()

	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	n := &cluster.Node{
		Node: &proto.Node{
			Name:   nodeName,
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: "id-" + nodeName,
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

type metricTestClusterNodes struct {
	nodes []*cluster.Node
	token string
}

func (m *metricTestClusterNodes) GetNodesWithFilter(f cluster.NodeFilter) []*cluster.Node {
	// Return non-nil empty slice when nothing matches, matching NodeManager behavior.
	out := make([]*cluster.Node, 0)
	for _, n := range m.nodes {
		if f(n) {
			out = append(out, n)
		}
	}
	return out
}

func (m *metricTestClusterNodes) GetClusterToken() string { return m.token }

func TestMetricHandler_EmptyNodesReturns502(t *testing.T) {
	s := newTestHttpServer(nil)
	s.token = "admin-secret"
	s.localNode = &cluster.LocalNode{Node: proto.Node{Name: "local", NodeId: "id-local"}}
	s.clusterNodes = &metricTestClusterNodes{nodes: nil, token: metricTestClusterToken}
	RegisterPrometheus(s)

	req := httptest.NewRequest(http.MethodGet, "/api/metrics?target=missing", nil)
	req.Header.Set("X-Token", s.token)
	w := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when len(nodes)==0, got %d body=%s", w.Code, w.Body.String())
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("expected JSON error envelope, got %q: %v", w.Body.String(), err)
	}
	if env.Code != http.StatusBadGateway || env.Msg != "no available node" {
		t.Fatalf("unexpected error envelope: %+v", env)
	}
}

func TestMetricHandler_ConcurrentScrapesIsolated(t *testing.T) {
	nodeA := startFakeMetricNode(t, "node-a", "user-only-a", 15*time.Millisecond)
	nodeB := startFakeMetricNode(t, "node-b", "user-only-b", 5*time.Millisecond)

	s := newTestHttpServer(nil)
	s.token = "admin-secret"
	s.localNode = &cluster.LocalNode{Node: proto.Node{Name: "local", NodeId: "id-local"}}
	s.clusterNodes = &metricTestClusterNodes{
		nodes: []*cluster.Node{nodeA, nodeB},
		token: metricTestClusterToken,
	}
	RegisterPrometheus(s)

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			target := "node-a"
			wantUser := "user-only-a"
			forbidUser := "user-only-b"
			if idx%2 == 1 {
				target = "node-b"
				wantUser = "user-only-b"
				forbidUser = "user-only-a"
			}
			req := httptest.NewRequest(http.MethodGet, "/api/metrics?target="+target, nil)
			req.Header.Set("X-Token", s.token)
			w := httptest.NewRecorder()
			s.RestfulServer.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errs <- "unexpected status " + w.Result().Status + ": " + w.Body.String()
				return
			}
			body := w.Body.String()
			if !strings.Contains(body, `name="`+wantUser+`"`) || !strings.Contains(body, `node="`+target+`"`) {
				errs <- "missing expected metrics for " + target + ": " + body
				return
			}
			if strings.Contains(body, forbidUser) {
				errs <- "cross-request bleed: " + target + " response contained " + forbidUser
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestMetricHandler_HelpAndAuth(t *testing.T) {
	node := startFakeMetricNode(t, "node-a", "alice", 0)
	s := newTestHttpServer(nil)
	s.token = "admin-secret"
	s.localNode = &cluster.LocalNode{Node: proto.Node{Name: "local", NodeId: "id-local"}}
	s.clusterNodes = &metricTestClusterNodes{nodes: []*cluster.Node{node}, token: metricTestClusterToken}
	s.registerOn(s.RestfulServer, &HelpHandler{}, http.MethodGet)
	RegisterPrometheus(s)

	// 1. /help/api/metrics reflects X-Token-only auth (rejects JWT) and default target="all".
	wHelp := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(wHelp, httptest.NewRequest(http.MethodGet, "/help/api/metrics", nil))
	if wHelp.Code != http.StatusOK {
		t.Fatalf("expected 200 for /help/api/metrics, got %d", wHelp.Code)
	}
	helpText := wHelp.Body.String()
	if helpText != (&MetricHandler{}).help() {
		t.Fatalf("help mismatch: got %q, want %q", helpText, (&MetricHandler{}).help())
	}
	if !strings.Contains(helpText, "X-Token") || !strings.Contains(helpText, "不接受 JWT") || !strings.Contains(helpText, `"all"`) {
		t.Fatalf("MetricHandler help text missing expected auth/default target info: %q", helpText)
	}
	if strings.Contains(helpText, "X-Token 或 JWT") {
		t.Fatalf("MetricHandler help text still contains stale JWT claim: %q", helpText)
	}

	// 2. JWT auth is rejected with 401 on /api/metrics, whereas X-Token succeeds.
	adminJWT := makeJWT(t, s, "boss", "admin")
	jwtReq := httptest.NewRequest(http.MethodGet, "/api/metrics", nil)
	jwtReq.Header.Set("Authorization", "Bearer "+adminJWT)
	wJWT := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(wJWT, jwtReq)
	if wJWT.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for JWT on /api/metrics, got %d body=%s", wJWT.Code, wJWT.Body.String())
	}

	tokReq := httptest.NewRequest(http.MethodGet, "/api/metrics", nil)
	tokReq.Header.Set("X-Token", s.token)
	wTok := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(wTok, tokReq)
	if wTok.Code != http.StatusOK {
		t.Fatalf("expected 200 for X-Token on /api/metrics, got %d body=%s", wTok.Code, wTok.Body.String())
	}
}

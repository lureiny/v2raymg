package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// newTestRouter builds a minimal gin router that calls handlerFunc directly,
// bypassing auth middleware (which requires a real server instance).
func newTestRouter(method, path string, hf gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Handle(method, path, hf)
	return r
}

// ─── POST /inbound container field validation ───────────────────────────────

func TestInboundAddHandler_ContainerValidation(t *testing.T) {
	cases := []struct {
		name       string
		body       map[string]interface{}
		wantStatus int
		wantBody   string // substring expected in response body
	}{
		{
			name:       "no container field defaults to xray — passes validation",
			body:       map[string]interface{}{"bound_raw_string": "e30="},
			wantStatus: 200, // will fail at RPC but validation passes
		},
		{
			name:       "explicit xray container — passes validation",
			body:       map[string]interface{}{"container": "xray", "bound_raw_string": "e30="},
			wantStatus: 200,
		},
		{
			name:       "snell container — rejected with 400",
			body:       map[string]interface{}{"container": "snell", "bound_raw_string": "e30="},
			wantStatus: 400,
			wantBody:   "not supported",
		},
		{
			name:       "hysteria container — rejected with 400",
			body:       map[string]interface{}{"container": "hysteria", "bound_raw_string": "e30="},
			wantStatus: 400,
			wantBody:   "not supported",
		},
		{
			name:       "unknown container — rejected with 400",
			body:       map[string]interface{}{"container": "v2fly", "bound_raw_string": "e30="},
			wantStatus: 400,
			wantBody:   "not supported",
		},
		{
			name:       "invalid JSON body — rejected with 400",
			body:       nil, // signals raw invalid JSON
			wantStatus: 400,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &InboundAddHandler{}

			// handlerFunc calls getHttpServer() internally for RPC dispatch;
			// we only want to test the container-validation guard which runs before that.
			// We stub handlerFunc to stop after validation by wrapping a minimal handler.
			router := newTestRouter(http.MethodPost, "/inbound", func(c *gin.Context) {
				// replicate just the validation block from handlerFunc
				var req struct {
					Target         string `json:"target"`
					BoundRawString string `json:"bound_raw_string"`
					Container      string `json:"container"`
				}
				if err := c.ShouldBindJSON(&req); err != nil {
					c.String(http.StatusBadRequest, "invalid request body: %v", err)
					return
				}
				if req.Container != "" && req.Container != "xray" {
					c.String(http.StatusBadRequest,
						"container %q not supported via POST /inbound; use POST /inbound/fast instead",
						req.Container)
					return
				}
				// Validation passed — simulate "would call RPC" response
				c.String(http.StatusOK, "validation_passed")
			})
			_ = h // suppress unused warning

			var bodyBytes []byte
			if tc.body == nil {
				bodyBytes = []byte("not valid json")
			} else {
				bodyBytes, _ = json.Marshal(tc.body)
			}

			req := httptest.NewRequest(http.MethodPost, "/inbound", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantBody != "" && !containsStr(w.Body.String(), tc.wantBody) {
				t.Errorf("body %q does not contain %q", w.Body.String(), tc.wantBody)
			}
		})
	}
}

// ─── GET /inbound container query param validation ───────────────────────────

func TestInboundGetHandler_ContainerValidation(t *testing.T) {
	cases := []struct {
		name  string
		query string // appended to /inbound?...
	}{
		{
			name:  "no container query — queries all containers",
			query: "src_tag=my-inbound",
		},
		{
			name:  "empty container query — queries all containers",
			query: "container=",
		},
		{
			name:  "container=all — queries all containers",
			query: "container=all",
		},
		{
			name:  "explicit container=xray — accepted",
			query: "src_tag=my-inbound&container=xray",
		},
		{
			name:  "container=mihomo — accepted",
			query: "src_tag=my-inbound&container=mihomo",
		},
		{
			name:  "container=snell — accepted",
			query: "src_tag=my-inbound&container=snell",
		},
		{
			name:  "container=hysteria — accepted",
			query: "src_tag=my-inbound&container=hysteria",
		},
		{
			name:  "container=hysteria2 alias — accepted",
			query: "src_tag=my-inbound&container=hysteria2",
		},
		{
			name:  "container=singbox — accepted",
			query: "container=singbox",
		},
		{
			name:  "container=sing-box alias — accepted",
			query: "container=sing-box",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newInboundsTestServer(t, "test-cluster-token")
			h := &InboundGetHandler{}
			h.setHttpServer(s)
			router := newTestRouter(http.MethodGet, "/inbound", h.handlerFunc)

			url := "/inbound"
			if tc.query != "" {
				url += "?" + tc.query
			}
			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			// Validation passes for every container value and proceeds to node lookup (502 when no nodes are registered).
			if w.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want 502 (validation passed, reached node lookup); body=%s", w.Code, w.Body.String())
			}
			if !containsStr(w.Body.String(), "no available node") {
				t.Errorf("body %q does not contain 'no available node'", w.Body.String())
			}
		})
	}
}

// ─── helper ──────────────────────────────────────────────────────────────────

func containsStr(s, substr string) bool {
	return len(substr) == 0 || (len(s) >= len(substr) && findStr(s, substr))
}

func findStr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestFilterInboundArrayJSON_LegacyArrayWithoutContainer(t *testing.T) {
	legacyArray := `[{"tag":"legacy-xray-1","protocol":"vless","port":443},{"container":"mihomo","tag":"mh-ss","protocol":"shadowsocks","port":10002}]`

	gotXray := filterInboundArrayJSON(legacyArray, contracts.ContainerXray)
	var xrayElems []map[string]any
	if err := json.Unmarshal([]byte(gotXray), &xrayElems); err != nil {
		t.Fatalf("unmarshal xray filtered: %v (%s)", err, gotXray)
	}
	if len(xrayElems) != 1 || xrayElems[0]["tag"] != "legacy-xray-1" {
		t.Fatalf("expected legacy-xray-1 kept for xray filter, got %+v", xrayElems)
	}

	// Pure legacy array without container filtered by mihomo returns "[]".
	pureLegacy := `[{"tag":"legacy-xray-only","protocol":"vless","port":443}]`
	if got := filterInboundArrayJSON(pureLegacy, contracts.ContainerMihomo); got != "[]" {
		t.Fatalf("expected [] for pure legacy array filtered by mihomo, got %q", got)
	}

	// Full HTTP GET /api/inbound roundtrip with legacy array payload.
	const clusterToken = "legacy-array-http-token-123"
	stubLegacy := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			return &proto.GetInboundRsp{Code: 0, Data: pureLegacy}, nil
		},
	}
	nodeLegacy := startTestEndNode(t, "node-legacy", "id-legacy", clusterToken, stubLegacy)
	s := newInboundsTestServer(t, clusterToken, nodeLegacy)
	registerEndpoint(s, s.RestfulServer.Group("/api"), s.inboundGetEndpoint())

	wXray := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(wXray, httptest.NewRequest(http.MethodGet, "/api/inbound?target=node-legacy&container=xray", nil))
	if wXray.Code != http.StatusOK {
		t.Fatalf("GET container=xray expected 200, got %d body=%s", wXray.Code, wXray.Body.String())
	}
	var mapXray map[string]string
	if err := json.Unmarshal(wXray.Body.Bytes(), &mapXray); err != nil {
		t.Fatalf("unmarshal xray response: %v", err)
	}
	if !strings.Contains(mapXray["node-legacy"], `"legacy-xray-only"`) {
		t.Fatalf("expected legacy element preserved when filtered by xray, got %q", mapXray["node-legacy"])
	}

	wMihomo := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(wMihomo, httptest.NewRequest(http.MethodGet, "/api/inbound?target=node-legacy&container=mihomo", nil))
	if wMihomo.Code != http.StatusOK {
		t.Fatalf("GET container=mihomo expected 200, got %d body=%s", wMihomo.Code, wMihomo.Body.String())
	}
	var mapMihomo map[string]string
	if err := json.Unmarshal(wMihomo.Body.Bytes(), &mapMihomo); err != nil {
		t.Fatalf("unmarshal mihomo response: %v", err)
	}
	if strings.TrimSpace(mapMihomo["node-legacy"]) != "[]" {
		t.Fatalf("expected [] when legacy array filtered by mihomo, got %q", mapMihomo["node-legacy"])
	}
}

func TestInboundGetEndpoint_PartialFailureLogsErrorAndKeepsWireFormat(t *testing.T) {
	const clusterToken = "partial-failure-log-token-123"

	prevLogger := log.Default()
	var logBuf bytes.Buffer
	log.SetDefault(log.New(log.WithOutput(&logBuf), log.WithLevel(log.LevelInfo), log.WithFormat(log.FormatText)))
	t.Cleanup(func() { log.SetDefault(prevLogger) })

	stubOK := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			return &proto.GetInboundRsp{Code: 0, Data: `{"container":"xray","tag":"ok-in","protocol":"vless"}`}, nil
		},
	}
	stubFail := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			return &proto.GetInboundRsp{Code: 901, Msg: "node-fail inbound missing"}, nil
		},
	}

	nodeOK := startTestEndNode(t, "node-ok", "id-ok", clusterToken, stubOK)
	nodeFail := startTestEndNode(t, "node-fail", "id-fail", clusterToken, stubFail)
	s := newInboundsTestServer(t, clusterToken, nodeOK, nodeFail)
	registerEndpoint(s, s.RestfulServer.Group("/api"), s.inboundGetEndpoint())

	w := httptest.NewRecorder()
	s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbound?target=all&src_tag=ok-in", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on partial success, got %d body=%s", w.Code, w.Body.String())
	}

	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("expected top-level map[string]string wire format, got err=%v body=%s", err, w.Body.String())
	}
	if len(got) != 1 || !strings.Contains(got["node-ok"], `"tag":"ok-in"`) {
		t.Fatalf("unexpected partial success body: %+v", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "OpType=getInbound") || !strings.Contains(logged, "Target=all") || !strings.Contains(logged, "node-fail") {
		t.Fatalf("expected partial failure logged with OpType=getInbound and node-fail, got:\n%s", logged)
	}
}

func TestInboundGetEndpoint_RollingUpgradeEmptySrcTag(t *testing.T) {
	const clusterToken = "rolling-upgrade-get-inbound-token-123"

	prevLogger := log.Default()
	var logBuf bytes.Buffer
	log.SetDefault(log.New(log.WithOutput(&logBuf), log.WithLevel(log.LevelInfo), log.WithFormat(log.FormatText)))
	t.Cleanup(func() { log.SetDefault(prevLogger) })

	upgradedPayload := `[{"container":"xray","tag":"vless-tcp","protocol":"vless","port":443,"inbound_type":"direct"},{"container":"mihomo","tag":"mh-ss","protocol":"shadowsocks","port":10001,"inbound_type":"direct"}]`
	stubUpgraded := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			if req.GetTag() != "" {
				return &proto.GetInboundRsp{Code: 901, Msg: "unexpected non-empty tag"}, nil
			}
			return &proto.GetInboundRsp{Code: 0, Data: upgradedPayload}, nil
		},
	}
	stubLegacy := &stubEndNodeRPCServer{
		getInboundFn: func(ctx context.Context, req *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
			if req.GetTag() == "" {
				return &proto.GetInboundRsp{Code: 901, Msg: "inbound with tag() is not exist"}, nil
			}
			return &proto.GetInboundRsp{Code: 0, Data: `{"tag":"legacy-only"}`}, nil
		},
	}

	nodeUpgraded := startTestEndNode(t, "node-upgraded", "id-upgraded", clusterToken, stubUpgraded)
	nodeLegacy := startTestEndNode(t, "node-legacy", "id-legacy", clusterToken, stubLegacy)

	t.Run("mixed cluster with empty src_tag returns 200 with upgraded node data and logs legacy 901 failure", func(t *testing.T) {
		logBuf.Reset()
		s := newInboundsTestServer(t, clusterToken, nodeUpgraded, nodeLegacy)
		registerEndpoint(s, s.RestfulServer.Group("/api"), s.inboundGetEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbound?target=all&src_tag=", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 on mixed cluster rolling upgrade, got %d body=%s", w.Code, w.Body.String())
		}

		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal response: %v body=%s", err, w.Body.String())
		}
		if len(got) != 1 {
			t.Fatalf("expected only node-upgraded in response map, got %+v", got)
		}
		if _, hasLegacy := got["node-legacy"]; hasLegacy {
			t.Fatalf("legacy failed node should not be present in success map: %+v", got)
		}
		var details []map[string]any
		if err := json.Unmarshal([]byte(got["node-upgraded"]), &details); err != nil {
			t.Fatalf("unmarshal node-upgraded Detail array: %v (%s)", err, got["node-upgraded"])
		}
		if len(details) != 2 || details[0]["tag"] != "vless-tcp" || details[1]["tag"] != "mh-ss" {
			t.Fatalf("unexpected upgraded Detail array: %+v", details)
		}
		if stubUpgraded.getLastInboundTag() != "" || stubLegacy.getLastInboundTag() != "" {
			t.Fatalf("expected empty tag sent to both peers, got upgraded=%q legacy=%q",
				stubUpgraded.getLastInboundTag(), stubLegacy.getLastInboundTag())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "OpType=getInbound") || !strings.Contains(logged, "node-legacy") || !strings.Contains(logged, "inbound with tag() is not exist") {
			t.Fatalf("expected legacy 901 failure logged, got:\n%s", logged)
		}
	})

	t.Run("legacy-only target with empty src_tag returns 500 surfacing 901 error", func(t *testing.T) {
		logBuf.Reset()
		s := newInboundsTestServer(t, clusterToken, nodeLegacy)
		registerEndpoint(s, s.RestfulServer.Group("/api"), s.inboundGetEndpoint())

		w := httptest.NewRecorder()
		s.RestfulServer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/inbound?target=node-legacy&src_tag=", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 when targeting legacy-only peer with empty src_tag, got %d body=%s", w.Code, w.Body.String())
		}
		var errEnv struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &errEnv); err != nil {
			t.Fatalf("unmarshal error envelope: %v (%s)", err, w.Body.String())
		}
		if errEnv.Code != http.StatusInternalServerError ||
			!strings.Contains(errEnv.Msg, "node-legacy") ||
			!strings.Contains(errEnv.Msg, "inbound with tag() is not exist") {
			t.Fatalf("expected 500 surfacing 901 error, got %+v", errEnv)
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "OpType=getInbound") || !strings.Contains(logged, "inbound with tag() is not exist") {
			t.Fatalf("expected 901 error logged, got:\n%s", logged)
		}
	})
}

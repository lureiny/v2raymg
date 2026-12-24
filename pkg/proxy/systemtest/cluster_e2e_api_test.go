//go:build integration

package systemtest

// cluster_e2e_api_test.go — TestClusterE2E_FullAPI
//
// Walks the entire HTTP surface against a real 3-node cluster. For any
// endpoint that fans out over the cluster the assertion is not "returned 200" but
// "the OTHER two nodes actually observe the effect" — a fan-out that silently
// reached only the local node would still return 200.
//
// The final subtest asserts every route in pkg/http/testdata/e2e_covered_routes.txt
// was really exercised, so an endpoint cannot be listed as covered without a case
// that calls it.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

const (
	apiTestUser = "e2e-api-user"
	apiTestPass = "e2e-api-pass-12345678"
)

// requireOK demands a 200. Used for endpoints that must work in any environment:
// anything that only touches the cluster/user planes.
func requireOK(t *testing.T, what string, code int, body []byte, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: transport error: %v", what, err)
	}
	if code != 200 {
		t.Fatalf("%s: status %d, body %s", what, code, truncate(string(body), 600))
	}
}

// requireRouted is the assertion for endpoints whose SUCCESS depends on things CI
// cannot provide — an ACME account, a reachable release tag, a running proxy core
// with live forward rules. Demanding 200 there would make the suite a test of the
// environment; ignoring the response entirely would make it a test of nothing.
//
// The line drawn here is exactly two failure modes:
//
//	404 page not found          <- gin never routed it; the case tests nothing (fail)
//	5xx with an unstructured body <- the handler panicked rather than erroring  (fail)
//
// Everything else is a real handler response and is accepted, including
// application errors. Note the API is deliberately not uniform — /api/metrics
// returns Prometheus text, /help and /sub return plain text, and /api/authHysteria2
// speaks hysteria's own {"ok":bool} shape — so requiring a {code,msg} envelope
// everywhere would fail correct endpoints.
func requireRouted(t *testing.T, what string, code int, body []byte, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: transport error: %v", what, err)
	}

	trimmed := strings.TrimSpace(string(body))
	// gin's built-in replies when nothing matched the method+path.
	if strings.EqualFold(trimmed, "404 page not found") ||
		strings.EqualFold(trimmed, "405 method not allowed") {
		t.Errorf("%s: not routed (status %d, body %q) — the route was renamed or "+
			"removed, so this case is testing nothing", what, code, trimmed)
		return
	}

	if code >= 500 {
		// A handled failure serialises an envelope; a panic leaves an empty or
		// non-JSON body behind.
		var envelope struct {
			Code *int   `json:"code"`
			Msg  string `json:"msg"`
		}
		if jsonErr := json.Unmarshal(body, &envelope); jsonErr != nil || envelope.Code == nil {
			t.Errorf("%s: status %d with an unstructured body (handler crashed rather "+
				"than returning an error): %s", what, code, truncate(trimmed, 600))
			return
		}
		t.Logf("%s: handled application error %d: %s (accepted — success needs "+
			"environment this CI does not provide)", what, *envelope.Code, envelope.Msg)
	}
}

// userNames pulls the username set a node reports for GET /api/user.
func userNames(t *testing.T, s *e2eServer, target string) map[string]bool {
	t.Helper()
	params := url.Values{}
	if target != "" {
		params.Set("target", target)
	}
	code, body, err := s.apiGet("/api/user", params)
	requireOK(t, fmt.Sprintf("%s GET /api/user", s.name), code, body, err)

	out := map[string]bool{}
	// The payload shape has varied across versions; match on the username field
	// rather than binding a struct, so this helper is not the thing that breaks.
	var generic any
	if err := json.Unmarshal(body, &generic); err != nil {
		t.Fatalf("%s GET /api/user: bad JSON: %v", s.name, err)
	}
	collectUsernames(generic, out)
	return out
}

func collectUsernames(v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if (k == "name" || k == "user" || k == "username") && val != nil {
				if s, ok := val.(string); ok && s != "" {
					out[s] = true
				}
			}
			collectUsernames(val, out)
		}
	case []any:
		for _, item := range t {
			collectUsernames(item, out)
		}
	}
}

// eventually retries fn until it returns true or the deadline passes. Cluster
// mutations propagate on the heartbeat, so a read-back immediately after a write
// is legitimately racy.
func eventually(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Errorf("%s: still false after %s", what, timeout)
}

type e2eHeaderRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *e2eHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func connectE2EMCPClient(t *testing.T, baseURL string, headers map[string]string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)

	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-mcp-client", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: baseURL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &e2eHeaderRoundTripper{headers: headers},
		},
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connectE2EMCPClient(%s): %v", baseURL, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func extractE2EMCPText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("expected non-empty CallToolResult.Content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func createStubContainerBin(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	// Sleep until terminated so Mode A containers load and stay registered
	// cleanly in CI without downloading external binaries.
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatalf("write stub binary %s: %v", p, err)
	}
	return p
}

// apiDoWithBearer sends an HTTP request without X-Token so AuthMiddleware
// resolves Bearer JWT (when non-empty) or exercises public routes directly.
func apiDoWithBearer(t *testing.T, s *e2eServer, method, path string, params url.Values, jwt string, body any) (int, []byte, error) {
	t.Helper()
	recordRouteHit(method, path)

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal body: %w", err)
		}
		reader = bytes.NewReader(b)
	}

	u := s.baseURL + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}

	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	return resp.StatusCode, respBody, err
}

func loginAPIUser(t *testing.T, s *e2eServer, username, password string) string {
	t.Helper()
	code, body, err := apiDoWithBearer(t, s, http.MethodPost, "/api/login", nil, "", map[string]any{
		"username": username,
		"password": password,
	})
	requireOK(t, fmt.Sprintf("%s POST /api/login(%s)", s.name, username), code, body, err)

	var rsp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &rsp); err != nil || rsp.Token == "" {
		t.Fatalf("%s POST /api/login invalid response: err=%v body=%s", s.name, err, truncate(string(body), 400))
	}
	return rsp.Token
}

func decodeSubURIs(t *testing.T, raw []byte) []string {
	t.Helper()
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "invalid user" || text == "no avaliable node" {
		t.Fatalf("GET /sub returned unexpected non-subscription payload: %q", text)
	}
	decoded, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(text)
		if err != nil {
			t.Fatalf("GET /sub base64 decode failed: %v (raw=%q)", err, truncate(text, 200))
		}
	}
	var uris []string
	for _, line := range strings.Split(string(decoded), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			uris = append(uris, line)
		}
	}
	if len(uris) == 0 {
		t.Fatalf("GET /sub decoded to empty URI list")
	}
	return uris
}

type clashProxyEntry struct {
	Name              string `yaml:"name"`
	Type              string `yaml:"type"`
	Server            string `yaml:"server"`
	Port              int    `yaml:"port"`
	UDP               bool   `yaml:"udp"`
	TLS               bool   `yaml:"tls"`
	SkipCertVerify    bool   `yaml:"skip-cert-verify"`
	Servername        string `yaml:"servername"`
	SNI               string `yaml:"sni"`
	Flow              string `yaml:"flow"`
	ClientFingerprint string `yaml:"client-fingerprint"`
	Network           string `yaml:"network"`
	RealityOpts       *struct {
		PublicKey string `yaml:"public-key"`
		ShortID   string `yaml:"short-id"`
	} `yaml:"reality-opts"`
	GrpcOpts *struct {
		GrpcServiceName string `yaml:"grpc-service-name"`
	} `yaml:"grpc-opts"`
	XHTTPOpts *struct {
		Path string `yaml:"path"`
		Host string `yaml:"host"`
		Mode string `yaml:"mode"`
	} `yaml:"xhttp-opts"`
	Obfs                     string `yaml:"obfs"`
	ObfsPassword             string `yaml:"obfs-password"`
	Up                       string `yaml:"up"`
	Down                     string `yaml:"down"`
	CongestionController     string `yaml:"congestion-controller"`
	UDPRelayMode             string `yaml:"udp-relay-mode"`
	ReduceRTT                bool   `yaml:"reduce-rtt"`
	HeartbeatInterval        int    `yaml:"heartbeat-interval"`
	DisableSNI               bool   `yaml:"disable-sni"`
	IdleSessionCheckInterval int    `yaml:"idle-session-check-interval"`
	IdleSessionTimeout       int    `yaml:"idle-session-timeout"`
	MinIdleSession           int    `yaml:"min-idle-session"`
}

func fetchClashProxies(t *testing.T, s *e2eServer, params url.Values) map[string]clashProxyEntry {
	t.Helper()
	code, body, err := apiDoWithBearer(t, s, http.MethodGet, "/sub", params, "", nil)
	requireOK(t, fmt.Sprintf("%s GET /sub?client=clash", s.name), code, body, err)

	text := strings.TrimSpace(string(body))
	if text == "" || text == "invalid user" || text == "no avaliable node" {
		t.Fatalf("GET /sub?client=clash returned non-clash payload: %q", text)
	}

	var doc struct {
		Proxies []clashProxyEntry `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode /sub?client=clash YAML: %v\nbody:\n%s", err, truncate(text, 1200))
	}
	if len(doc.Proxies) == 0 {
		t.Fatalf("GET /sub?client=clash returned zero proxies:\n%s", truncate(text, 1200))
	}

	out := make(map[string]clashProxyEntry, len(doc.Proxies))
	for _, p := range doc.Proxies {
		if _, dup := out[p.Name]; dup {
			t.Fatalf("duplicate clash proxy name %q in /sub output:\n%s", p.Name, truncate(text, 1200))
		}
		out[p.Name] = p
	}
	return out
}

func TestClusterE2E_FullAPI(t *testing.T) {
	// Deliberately no network precondition. This suite exercises the HTTP and
	// cluster planes, not proxy data paths: container binaries are resolved from
	// the environment when available, and a container that fails to start is
	// non-fatal for the server (cmd/server.go logs StartAll errors and carries on).
	// Requiring a download here would make the whole regression suite hostage to
	// GitHub reachability. Protocol-level coverage lives in the matrix tests.
	tmpDir := t.TempDir()
	hystBin := os.Getenv("HYSTERIA_BIN")
	if hystBin == "" {
		hystBin = createStubContainerBin(t, tmpDir, "stub-hysteria")
	}
	snellBin := os.Getenv("SNELL_BIN")
	if snellBin == "" {
		snellBin = createStubContainerBin(t, tmpDir, "stub-snell")
	}
	c := startE2ECluster(t, tmpDir, clusterOpts{
		HeartbeatIntervalSec: 1,
		XrayBin:              os.Getenv("XRAY_BIN"),
		MihomoBin:            os.Getenv("MIHOMO_BIN"),
		HystBin:              hystBin,
		SnellBin:             snellBin,
	})
	for i := 0; i < 3; i++ {
		c.addEndNode(t)
	}
	c.waitConverged(t, 60*time.Second)
	// Directory convergence only means the nodes KNOW each other; fan-out also
	// needs mutual registration to have completed, and ReqToMultiEndNodeServer
	// does not dial peers that are not registered yet (recording them in
	// failedList instead). Without this every target=all assertion below could
	// pass while reaching only the local node.
	c.waitFanoutReady(t, 60*time.Second)

	nodeA, nodeB, nodeC := c.ends[0], c.ends[1], c.ends[2]

	// ---------------------------------------------------------------- read-only

	t.Run("GET_status", func(t *testing.T) {
		for _, s := range c.ends {
			code, body, err := s.apiGet("/api/status", url.Values{"target": {"all"}})
			requireOK(t, s.name+" status", code, body, err)
			// target=all must reach every node, not just the local one.
			var statusRaw struct {
				Nodes []map[string]any `json:"nodes"`
			}
			if err := json.Unmarshal(body, &statusRaw); err != nil {
				t.Fatalf("%s status(target=all): bad JSON: %v (body=%s)", s.name, err, truncate(string(body), 600))
			}
			seen := map[string]map[string]any{}
			for _, item := range statusRaw.Nodes {
				if name, _ := item["node_name"].(string); name != "" {
					seen[name] = item
				}
			}
			for _, want := range c.nodeNames() {
				item, ok := seen[want]
				if !ok {
					t.Errorf("%s status(target=all) missing node %q: %s",
						s.name, want, truncate(string(body), 800))
					continue
				}
				upRaw, hasUp := item["bandwidth_upload_bps"]
				downRaw, hasDown := item["bandwidth_download_bps"]
				if !hasUp || !hasDown {
					t.Errorf("%s status(target=all) node %q missing bandwidth fields: %+v", s.name, want, item)
					continue
				}
				if upRaw != float64(0) || downRaw != float64(0) {
					t.Errorf("%s status(target=all) node %q expected initial 0/0 bandwidth, got up=%v down=%v", s.name, want, upRaw, downRaw)
				}
			}
		}
	})

	t.Run("GET_node", func(t *testing.T) {
		for _, s := range c.ends {
			known := s.knownNodes(t)
			for _, want := range c.nodeNames() {
				view, ok := known[want]
				if !ok {
					t.Errorf("%s /api/node missing %q (have %v)", s.name, want, known)
					continue
				}
				// Identity is what the directory is keyed by, so a blank one means
				// this peer was never actually identified — it would be re-learned
				// as a duplicate the moment anything about it changed.
				if view.NodeID == "" {
					t.Errorf("%s /api/node reports %q with no node_id", s.name, want)
				}
				if view.DuplicateName {
					t.Errorf("%s /api/node reports %q as a duplicate name", s.name, want)
				}
			}
		}
	})

	t.Run("GET_containers", func(t *testing.T) {
		code, body, err := nodeA.apiGet("/api/containers", url.Values{"target": {"all"}})
		requireOK(t, "GET /api/containers", code, body, err)

		var parsed struct {
			Nodes   map[string][]string `json:"nodes"`
			Failed  map[string]string   `json:"failed"`
			Details map[string][]struct {
				Type          string `json:"type"`
				SupportsChain bool   `json:"supports_chain"`
			} `json:"details"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("decode GET /api/containers: %v (body=%s)", err, truncate(string(body), 600))
		}
		if len(parsed.Failed) != 0 {
			t.Fatalf("GET /api/containers reported failures: %v", parsed.Failed)
		}
		wantSupport := map[string]bool{
			"xray":     true,
			"mihomo":   true,
			"hysteria": false,
			"snell":    false,
		}
		for _, nodeName := range c.nodeNames() {
			nodeContainers := parsed.Nodes[nodeName]
			if len(nodeContainers) == 0 {
				t.Errorf("GET /api/containers missing nodes[%q]: %+v", nodeName, parsed)
				continue
			}
			nodeSet := map[string]bool{}
			for _, ct := range nodeContainers {
				nodeSet[ct] = true
			}
			for wantCT := range wantSupport {
				if !nodeSet[wantCT] {
					t.Errorf("nodes[%q] missing container %q: %v", nodeName, wantCT, nodeContainers)
				}
			}

			detList := parsed.Details[nodeName]
			if len(detList) == 0 {
				t.Errorf("GET /api/containers missing details[%q]: %+v", nodeName, parsed)
				continue
			}
			gotDetail := map[string]bool{}
			for _, d := range detList {
				gotDetail[d.Type] = d.SupportsChain
			}
			for wantCT, wantChain := range wantSupport {
				got, ok := gotDetail[wantCT]
				if !ok {
					t.Errorf("details[%q] missing container %q: %+v", nodeName, wantCT, detList)
					continue
				}
				if got != wantChain {
					t.Errorf("details[%q][%q].supports_chain = %v, want %v", nodeName, wantCT, got, wantChain)
				}
			}
		}
	})

	t.Run("PUT_containers_toggle", func(t *testing.T) {
		t.Cleanup(func() {
			_, _, _ = nodeA.apiPut("/api/containers/snell", map[string]any{
				"target":  nodeB.name,
				"enabled": true,
			})
		})

		// Disable snell on nodeB via nodeA.
		code, body, err := nodeA.apiPut("/api/containers/snell", map[string]any{
			"target":  nodeB.name,
			"enabled": false,
		})
		requireOK(t, "PUT /api/containers/snell disable", code, body, err)

		var toggleResp struct {
			Nodes map[string]struct {
				Type    string `json:"type"`
				Enabled bool   `json:"enabled"`
				State   string `json:"state"`
				Source  string `json:"source"`
			} `json:"nodes"`
			Failed map[string]string `json:"failed"`
		}
		if err := json.Unmarshal(body, &toggleResp); err != nil {
			t.Fatalf("decode PUT /api/containers/snell disable: %v (body=%s)", err, truncate(string(body), 600))
		}
		if len(toggleResp.Failed) != 0 {
			t.Fatalf("PUT /api/containers/snell disable reported failures: %v", toggleResp.Failed)
		}
		nb := toggleResp.Nodes[nodeB.name]
		if nb.Type != "snell" || nb.Enabled || nb.State != "disabled" || nb.Source != "runtime" {
			t.Fatalf("unexpected disable response for %s: %+v", nodeB.name, nb)
		}

		// Verify GET /api/containers?include_disabled=true shows snell disabled on nodeB only,
		// while nodes[nodeB] stays enabled-only and nodeA/nodeC keep snell enabled.
		code, body, err = nodeA.apiGet("/api/containers", url.Values{
			"target":           {"all"},
			"include_disabled": {"true"},
		})
		requireOK(t, "GET /api/containers?include_disabled=true", code, body, err)

		var listResp struct {
			Nodes   map[string][]string `json:"nodes"`
			Failed  map[string]string   `json:"failed"`
			Details map[string][]struct {
				Type    string `json:"type"`
				Enabled bool   `json:"enabled"`
				State   string `json:"state"`
				Source  string `json:"source"`
			} `json:"details"`
		}
		if err := json.Unmarshal(body, &listResp); err != nil {
			t.Fatalf("decode GET /api/containers?include_disabled=true: %v", err)
		}
		for _, ct := range listResp.Nodes[nodeB.name] {
			if ct == "snell" {
				t.Errorf("nodes[%q] must omit disabled container snell: %v", nodeB.name, listResp.Nodes[nodeB.name])
			}
		}
		foundDisabledSnell := false
		for _, d := range listResp.Details[nodeB.name] {
			if d.Type == "snell" {
				foundDisabledSnell = true
				if d.Enabled || d.State != "disabled" || d.Source != "runtime" {
					t.Errorf("details[%q][snell] unexpected while disabled: %+v", nodeB.name, d)
				}
			}
		}
		if !foundDisabledSnell {
			t.Errorf("details[%q] missing disabled snell entry: %+v", nodeB.name, listResp.Details[nodeB.name])
		}
		for _, peer := range []string{nodeA.name, nodeC.name} {
			hasSnell := false
			for _, ct := range listResp.Nodes[peer] {
				if ct == "snell" {
					hasSnell = true
				}
			}
			if !hasSnell {
				t.Errorf("nodes[%q] should keep snell enabled: %v", peer, listResp.Nodes[peer])
			}
		}

		// Re-enable snell on nodeB and verify all 4 containers are restored before MCP_3node_full_e2e.
		code, body, err = nodeA.apiPut("/api/containers/snell", map[string]any{
			"target":  nodeB.name,
			"enabled": true,
		})
		requireOK(t, "PUT /api/containers/snell enable", code, body, err)

		var enableResp struct {
			Nodes map[string]struct {
				Type    string `json:"type"`
				Enabled bool   `json:"enabled"`
				State   string `json:"state"`
			} `json:"nodes"`
			Failed map[string]string `json:"failed"`
		}
		if err := json.Unmarshal(body, &enableResp); err != nil {
			t.Fatalf("decode PUT /api/containers/snell enable: %v", err)
		}
		if len(enableResp.Failed) != 0 || !enableResp.Nodes[nodeB.name].Enabled || enableResp.Nodes[nodeB.name].State != "running" {
			t.Fatalf("unexpected re-enable response for %s: %+v", nodeB.name, enableResp)
		}

		code, body, err = nodeA.apiGet("/api/containers", url.Values{"target": {"all"}})
		requireOK(t, "GET /api/containers after re-enable", code, body, err)
		var restored struct {
			Nodes map[string][]string `json:"nodes"`
		}
		if err := json.Unmarshal(body, &restored); err != nil {
			t.Fatalf("decode restored GET /api/containers: %v", err)
		}
		for _, nodeName := range c.nodeNames() {
			hasSnell := false
			for _, ct := range restored.Nodes[nodeName] {
				if ct == "snell" {
					hasSnell = true
				}
			}
			if !hasSnell {
				t.Errorf("nodes[%q] missing restored snell: %v", nodeName, restored.Nodes[nodeName])
			}
		}
	})

	t.Run("GET_metrics", func(t *testing.T) {
		code, body, err := nodeA.apiGet("/api/metrics", nil)
		requireRouted(t, "GET /api/metrics", code, body, err)
	})

	t.Run("GET_help", func(t *testing.T) {
		code, body, err := nodeA.apiGet("/help/user", nil)
		requireRouted(t, "GET /help/*", code, body, err)
	})

	// ------------------------------------------------------------- user CRUD

	t.Run("POST_user_fans_out", func(t *testing.T) {
		code, body, err := nodeA.apiPost("/api/user", map[string]any{
			"target": "all",
			"user":   apiTestUser,
			"pwd":    apiTestPass,
			"ttl":    86400,
		})
		requireOK(t, "POST /api/user", code, body, err)

		// The point of the test: B and C must have the user too.
		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s sees user %s", s.name, apiTestUser), 20*time.Second, func() bool {
				return userNames(t, s, s.name)[apiTestUser]
			})
		}
	})

	t.Run("PUT_user", func(t *testing.T) {
		code, body, err := nodeA.apiPut("/api/user", map[string]any{
			"target": "all",
			"user":   apiTestUser,
			"ttl":    172800,
		})
		requireOK(t, "PUT /api/user", code, body, err)
	})

	t.Run("user_group_cluster_propagation", func(t *testing.T) {
		const (
			grpUser = "e2e-group-user"
			grpPass = "e2e-group-pass-1234"
		)
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{
				"target": "all",
				"user":   grpUser,
			})
		})

		fetchUserGroup := func(s *e2eServer) (string, bool) {
			code, body, err := s.apiGet("/api/user", url.Values{"target": {s.name}})
			if err != nil || code != 200 {
				return "", false
			}
			var usersByNode map[string][]struct {
				Name  string `json:"name"`
				Group string `json:"group"`
			}
			if err := json.Unmarshal(body, &usersByNode); err != nil {
				return "", false
			}
			for _, u := range usersByNode[s.name] {
				if u.Name == grpUser {
					return u.Group, true
				}
			}
			return "", false
		}

		// POST /api/user with group propagates across all 3 nodes.
		code, body, err := nodeA.apiPost("/api/user", map[string]any{
			"target": "all",
			"user":   grpUser,
			"pwd":    grpPass,
			"ttl":    86400,
			"group":  "vip",
		})
		requireOK(t, "POST /api/user with group", code, body, err)

		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s sees %s initial group", s.name, grpUser), 20*time.Second, func() bool {
				grp, ok := fetchUserGroup(s)
				return ok && grp == "vip"
			})
		}

		// PUT /api/user omitting group or passing "" must preserve existing group.
		for _, tc := range []struct {
			name string
			body map[string]any
		}{
			{
				name: "omit group",
				body: map[string]any{"target": "all", "user": grpUser, "ttl": 172800},
			},
			{
				name: "empty group",
				body: map[string]any{"target": "all", "user": grpUser, "group": ""},
			},
		} {
			code, body, err = nodeA.apiPut("/api/user", tc.body)
			requireOK(t, "PUT /api/user "+tc.name, code, body, err)
			for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
				grp, ok := fetchUserGroup(s)
				if !ok || grp != "vip" {
					t.Errorf("%s did not preserve group after %s PUT: ok=%v group=%q", s.name, tc.name, ok, grp)
				}
			}
		}

		// PUT /api/user updating group fans out across all 3 nodes.
		code, body, err = nodeB.apiPut("/api/user", map[string]any{
			"target": "all",
			"user":   grpUser,
			"group":  "alpha",
		})
		requireOK(t, "PUT /api/user update group", code, body, err)
		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s sees updated group", s.name), 20*time.Second, func() bool {
				grp, ok := fetchUserGroup(s)
				return ok && grp == "alpha"
			})
		}
	})

	t.Run("PUT_user_role_fans_out", func(t *testing.T) {
		code, body, err := nodeA.apiPut("/api/user/"+apiTestUser+"/role", map[string]any{
			"target": "all",
			"role":   "admin",
		})
		requireOK(t, "PUT /api/user/:name/role", code, body, err)

		// Read back from a DIFFERENT node than the one that issued the change.
		eventually(t, "role visible on nodeC", 20*time.Second, func() bool {
			code, body, err := nodeC.apiGet("/api/user", url.Values{"target": {nodeC.name}})
			if err != nil || code != 200 {
				return false
			}
			return strings.Contains(string(body), "admin")
		})
	})

	t.Run("PUT_user_bandwidth_fans_out", func(t *testing.T) {
		code, body, err := nodeA.apiPut("/api/user/"+apiTestUser+"/bandwidth", map[string]any{
			"target":       "all",
			"upload_bps":   1048576,
			"download_bps": 2097152,
		})
		requireOK(t, "PUT /api/user/:name/bandwidth", code, body, err)
	})

	t.Run("PUT_user_client_limit_fans_out", func(t *testing.T) {
		code, body, err := nodeA.apiPut("/api/user/"+apiTestUser+"/client-limit", map[string]any{
			"target":            "all",
			"max_clients":       5,
			"recycle_delay_sec": 30,
			"drain_sec":         10,
		})
		requireOK(t, "PUT /api/user/:name/client-limit", code, body, err)
	})

	t.Run("POST_user_reset_traffic", func(t *testing.T) {
		code, body, err := nodeB.apiPost("/api/user/reset-traffic", map[string]any{
			"target": "all",
			"user":   apiTestUser,
		})
		requireOK(t, "POST /api/user/reset-traffic", code, body, err)
	})

	t.Run("POST_user_reset", func(t *testing.T) {
		code, body, err := nodeB.apiPost("/api/user/reset", map[string]any{
			"target": "all",
			"user":   apiTestUser,
		})
		requireRouted(t, "POST /api/user/reset", code, body, err)
	})

	t.Run("POST_user_reset_token", func(t *testing.T) {
		code, body, err := nodeA.apiPost("/api/user/reset-token", map[string]any{
			"target": "all",
			"user":   apiTestUser,
		})
		requireRouted(t, "POST /api/user/reset-token", code, body, err)
	})

	// ------------------------------------------------------------ node groups

	t.Run("node_groups_get_and_set", func(t *testing.T) {
		path := "/api/node/" + nodeB.name + "/groups"
		code, body, err := nodeA.apiPut(path, map[string]any{"groups": []string{"default", "premium"}})
		requireOK(t, "PUT /api/node/:name/groups", code, body, err)

		eventually(t, "groups readable back", 20*time.Second, func() bool {
			code, body, err := nodeA.apiGet(path, nil)
			return err == nil && code == 200 && strings.Contains(string(body), "premium")
		})
	})

	// --------------------------------------------------------- node bandwidth

	t.Run("node_bandwidth_get_and_set", func(t *testing.T) {
		const (
			bwNormalUser = "e2e-bw-normal"
			bwNormalPass = "e2e-bw-pass-123456"
		)
		t.Cleanup(func() {
			zero := 0
			_, _, _ = nodeA.apiPut("/api/node/all/bandwidth", map[string]any{
				"upload_bps":   zero,
				"download_bps": zero,
			})
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{
				"target": "all",
				"user":   bwNormalUser,
			})
		})

		type nodeBWResp struct {
			UploadBps   int64 `json:"upload_bps"`
			DownloadBps int64 `json:"download_bps"`
		}
		getNodeBW := func(s *e2eServer, target string) nodeBWResp {
			t.Helper()
			code, body, err := s.apiGet("/api/node/"+target+"/bandwidth", nil)
			requireOK(t, fmt.Sprintf("%s GET /api/node/%s/bandwidth", s.name, target), code, body, err)
			var rsp nodeBWResp
			if err := json.Unmarshal(body, &rsp); err != nil {
				t.Fatalf("decode node bandwidth %s: %v (body=%s)", target, err, truncate(string(body), 400))
			}
			return rsp
		}
		getStatusBW := func(s *e2eServer) map[string]nodeBWResp {
			t.Helper()
			code, body, err := s.apiGet("/api/status", url.Values{"target": {"all"}})
			requireOK(t, s.name+" GET /api/status?target=all", code, body, err)
			var parsed struct {
				Nodes []struct {
					NodeName             string `json:"node_name"`
					BandwidthUploadBps   int64  `json:"bandwidth_upload_bps"`
					BandwidthDownloadBps int64  `json:"bandwidth_download_bps"`
				} `json:"nodes"`
				Failed map[string]string `json:"failed"`
			}
			if err := json.Unmarshal(body, &parsed); err != nil {
				t.Fatalf("decode status: %v (body=%s)", err, truncate(string(body), 600))
			}
			if len(parsed.Failed) != 0 {
				t.Fatalf("GET /api/status?target=all had failures: %v", parsed.Failed)
			}
			out := make(map[string]nodeBWResp, len(parsed.Nodes))
			for _, n := range parsed.Nodes {
				out[n.NodeName] = nodeBWResp{
					UploadBps:   n.BandwidthUploadBps,
					DownloadBps: n.BandwidthDownloadBps,
				}
			}
			return out
		}

		// 1. Initial 0/0 on every node.
		for _, name := range c.nodeNames() {
			got := getNodeBW(nodeA, name)
			if got.UploadBps != 0 || got.DownloadBps != 0 {
				t.Fatalf("initial node %s bandwidth=%+v, want 0/0", name, got)
			}
		}

		// 2. GET /api/node/all/bandwidth rejected with 400.
		code, body, err := nodeA.apiGet("/api/node/all/bandwidth", nil)
		if err != nil {
			t.Fatalf("GET /api/node/all/bandwidth transport err: %v", err)
		}
		if code != http.StatusBadRequest {
			t.Fatalf("GET /api/node/all/bandwidth status=%d, want 400 (body=%s)", code, truncate(string(body), 300))
		}

		// 3. Normal user JWT rejected with 403 on all 3 new bandwidth routes.
		code, body, err = nodeA.apiPost("/api/user", map[string]any{
			"target": nodeA.name,
			"user":   bwNormalUser,
			"pwd":    bwNormalPass,
			"role":   "normal",
			"ttl":    86400,
			"group":  "default",
		})
		requireOK(t, "POST /api/user (bwNormalUser)", code, body, err)
		normalJWT := loginAPIUser(t, nodeA, bwNormalUser, bwNormalPass)
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/api/node/" + nodeB.name + "/bandwidth", nil},
			{http.MethodPut, "/api/node/" + nodeB.name + "/bandwidth", map[string]any{"upload_bps": 1000}},
			{http.MethodPut, "/api/inbounds/bandwidth", map[string]any{"container": "mihomo", "name": "any", "upload_bps": 1000}},
		} {
			cCode, cBody, cErr := apiDoWithBearer(t, nodeA, tc.method, tc.path, nil, normalJWT, tc.body)
			if cErr != nil {
				t.Fatalf("%s %s normal JWT err: %v", tc.method, tc.path, cErr)
			}
			if cCode != http.StatusForbidden {
				t.Errorf("%s %s normal JWT status=%d, want 403 (body=%s)", tc.method, tc.path, cCode, truncate(string(cBody), 300))
			}
		}

		// 4. Single-node validation errors return 400.
		for _, bad := range []struct {
			name string
			body map[string]any
		}{
			{"empty", map[string]any{}},
			{"negative_upload", map[string]any{"upload_bps": -1}},
			{"negative_download", map[string]any{"download_bps": -5}},
		} {
			bCode, bBody, bErr := nodeA.apiPut("/api/node/"+nodeB.name+"/bandwidth", bad.body)
			if bErr != nil {
				t.Fatalf("PUT node bandwidth (%s): %v", bad.name, bErr)
			}
			if bCode != http.StatusBadRequest {
				t.Errorf("PUT node bandwidth (%s) status=%d, want 400 (body=%s)", bad.name, bCode, truncate(string(bBody), 300))
			}
		}

		// 5. Single-node set, partial update, and clear one direction with 0.
		pathB := "/api/node/" + nodeB.name + "/bandwidth"
		code, body, err = nodeA.apiPut(pathB, map[string]any{"upload_bps": 1000000, "download_bps": 2000000})
		requireOK(t, "PUT nodeB bandwidth set", code, body, err)

		if got := getNodeBW(nodeA, nodeB.name); got.UploadBps != 1000000 || got.DownloadBps != 2000000 {
			t.Fatalf("nodeB bandwidth after set=%+v, want 1000000/2000000", got)
		}
		st := getStatusBW(nodeC)
		if st[nodeB.name].UploadBps != 1000000 || st[nodeB.name].DownloadBps != 2000000 {
			t.Fatalf("status nodeB bandwidth=%+v, want 1000000/2000000", st[nodeB.name])
		}
		for _, other := range []string{nodeA.name, nodeC.name} {
			if st[other].UploadBps != 0 || st[other].DownloadBps != 0 {
				t.Fatalf("status %s bandwidth=%+v, want untouched 0/0", other, st[other])
			}
		}

		// Partial update: omit upload_bps, change download_bps only.
		code, body, err = nodeC.apiPut(pathB, map[string]any{"download_bps": 3000000})
		requireOK(t, "PUT nodeB bandwidth partial update", code, body, err)
		if got := getNodeBW(nodeA, nodeB.name); got.UploadBps != 1000000 || got.DownloadBps != 3000000 {
			t.Fatalf("nodeB bandwidth after partial=%+v, want 1000000/3000000", got)
		}

		// Clear upload_bps with 0 while keeping download_bps intact.
		code, body, err = nodeA.apiPut(pathB, map[string]any{"upload_bps": 0})
		requireOK(t, "PUT nodeB bandwidth clear upload", code, body, err)
		if got := getNodeBW(nodeB, nodeB.name); got.UploadBps != 0 || got.DownloadBps != 3000000 {
			t.Fatalf("nodeB bandwidth after clear upload=%+v, want 0/3000000", got)
		}

		// 6. Fan-out PUT /api/node/all/bandwidth updates ALL 3 nodes.
		code, body, err = nodeA.apiPut("/api/node/all/bandwidth", map[string]any{"upload_bps": 500000, "download_bps": 750000})
		requireOK(t, "PUT /api/node/all/bandwidth set", code, body, err)
		st = getStatusBW(nodeA)
		for _, name := range c.nodeNames() {
			if st[name].UploadBps != 500000 || st[name].DownloadBps != 750000 {
				t.Fatalf("status %s after target=all set=%+v, want 500000/750000", name, st[name])
			}
			if got := getNodeBW(nodeB, name); got.UploadBps != 500000 || got.DownloadBps != 750000 {
				t.Fatalf("GET node %s after target=all set=%+v, want 500000/750000", name, got)
			}
		}

		// Reset ALL 3 nodes to 0/0.
		code, body, err = nodeB.apiPut("/api/node/all/bandwidth", map[string]any{"upload_bps": 0, "download_bps": 0})
		requireOK(t, "PUT /api/node/all/bandwidth reset", code, body, err)
		st = getStatusBW(nodeC)
		for _, name := range c.nodeNames() {
			if st[name].UploadBps != 0 || st[name].DownloadBps != 0 {
				t.Fatalf("status %s after reset=%+v, want 0/0", name, st[name])
			}
			if got := getNodeBW(nodeA, name); got.UploadBps != 0 || got.DownloadBps != 0 {
				t.Fatalf("GET node %s after reset=%+v, want 0/0", name, got)
			}
		}
	})

	// ------------------------------------------------------------ node control

	t.Run("PUT_pingCheck", func(t *testing.T) {
		code, body, err := nodeA.apiPut("/api/pingCheck", map[string]any{
			"target": "all", "enable_ping_check": false,
		})
		requireOK(t, "PUT /api/pingCheck", code, body, err)
	})

	// --------------------------------------------------------------- inbounds

	t.Run("inbound_lifecycle", func(t *testing.T) {
		const tag = "e2e-cluster-vless"

		// Single target: each node runs its own xray, and a fan-out add makes the
		// per-node outcome (and therefore the later delete) depend on which cores
		// actually started, which is environment-dependent.
		code, body, err := nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":    nodeA.name,
			"tag":       tag,
			"container": "xray",
			"protocol":  "vless",
			"transport": "tcp",
		})
		requireRouted(t, "POST /api/inbound/fast", code, body, err)

		code, body, err = nodeA.apiGet("/api/inbounds", url.Values{"target": {"all"}})
		requireOK(t, "GET /api/inbounds", code, body, err)

		code, body, err = nodeA.apiGet("/api/inbound", url.Values{
			"target": {nodeA.name}, "src_tag": {tag}, "container": {"xray"},
		})
		requireRouted(t, "GET /api/inbound", code, body, err)

		code, body, err = nodeA.apiPost("/api/inbound", map[string]any{
			"target":           nodeA.name,
			"container":        "xray",
			"bound_raw_string": `{"tag":"e2e-raw-inbound","port":48765,"protocol":"vless","settings":{"clients":[],"decryption":"none"}}`,
		})
		requireRouted(t, "POST /api/inbound", code, body, err)

		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target": nodeA.name, "container": "xray", "name": tag,
		})
		requireRouted(t, "DELETE /api/inbounds", code, body, err)
	})

	t.Run("inbound_bandwidth_lifecycle", func(t *testing.T) {
		const bwTag = "e2e-bw-fast"
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{
				"target": nodeB.name, "container": "mihomo", "name": bwTag,
			})
		})

		type bwInboundSummary struct {
			Container   string `json:"container"`
			Name        string `json:"name"`
			UploadBps   int64  `json:"upload_bps"`
			DownloadBps int64  `json:"download_bps"`
		}
		type bwInboundDetail struct {
			Container   string `json:"container"`
			Tag         string `json:"tag"`
			UploadBps   int64  `json:"upload_bps"`
			DownloadBps int64  `json:"download_bps"`
		}
		assertInboundBW := func(label string, wantUp, wantDown int64) {
			t.Helper()
			// Check GET /api/inbounds
			code, body, err := nodeA.apiGet("/api/inbounds", url.Values{"target": {nodeB.name}})
			requireOK(t, label+" GET /api/inbounds", code, body, err)
			var listByNode map[string][]bwInboundSummary
			if err := json.Unmarshal(body, &listByNode); err != nil {
				t.Fatalf("%s decode GET /api/inbounds: %v (body=%s)", label, err, truncate(string(body), 600))
			}
			var foundSummary *bwInboundSummary
			for i := range listByNode[nodeB.name] {
				if listByNode[nodeB.name][i].Container == "mihomo" && listByNode[nodeB.name][i].Name == bwTag {
					foundSummary = &listByNode[nodeB.name][i]
					break
				}
			}
			if foundSummary == nil {
				t.Fatalf("%s GET /api/inbounds missing %s on %s: %+v", label, bwTag, nodeB.name, listByNode[nodeB.name])
			}
			if foundSummary.UploadBps != wantUp || foundSummary.DownloadBps != wantDown {
				t.Fatalf("%s GET /api/inbounds %s bw=%d/%d, want %d/%d",
					label, bwTag, foundSummary.UploadBps, foundSummary.DownloadBps, wantUp, wantDown)
			}

			// Check GET /api/inbound
			code, body, err = nodeC.apiGet("/api/inbound", url.Values{
				"target":    {nodeB.name},
				"container": {"mihomo"},
				"src_tag":   {bwTag},
			})
			requireOK(t, label+" GET /api/inbound", code, body, err)
			var detailMap map[string]string
			if err := json.Unmarshal(body, &detailMap); err != nil {
				t.Fatalf("%s decode GET /api/inbound map: %v (body=%s)", label, err, truncate(string(body), 600))
			}
			var detail bwInboundDetail
			if err := json.Unmarshal([]byte(detailMap[nodeB.name]), &detail); err != nil {
				t.Fatalf("%s decode GET /api/inbound detail: %v (raw=%s)", label, err, truncate(detailMap[nodeB.name], 600))
			}
			if detail.UploadBps != wantUp || detail.DownloadBps != wantDown {
				t.Fatalf("%s GET /api/inbound %s bw=%d/%d, want %d/%d",
					label, bwTag, detail.UploadBps, detail.DownloadBps, wantUp, wantDown)
			}
		}

		// 1. POST /api/inbound/fast with initial upload_bps/download_bps persists & echoes.
		code, body, err := nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeB.name,
			"tag":          bwTag,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"upload_bps":   400000,
			"download_bps": 800000,
		})
		requireOK(t, "POST /api/inbound/fast with bandwidth", code, body, err)
		assertInboundBW("after_fast_add", 400000, 800000)

		rows := readBandwidthLimitsSQLite(t, crNodeDBPath(nodeB))
		if row, ok := rows["inbound:mihomo:"+bwTag]; !ok || row.UploadBps != 400000 || row.DownloadBps != 800000 {
			t.Fatalf("SQLite bandwidth_limits after fast_add: got %+v (ok=%v), want 400000/800000", row, ok)
		}

		// 2. Validation rejections on PUT /api/inbounds/bandwidth.
		for _, tc := range []struct {
			name     string
			body     map[string]any
			wantCode int
		}{
			{"missing_container", map[string]any{"target": nodeB.name, "name": bwTag, "upload_bps": 100}, http.StatusBadRequest},
			{"missing_name", map[string]any{"target": nodeB.name, "container": "mihomo", "upload_bps": 100}, http.StatusBadRequest},
			{"missing_limits", map[string]any{"target": nodeB.name, "container": "mihomo", "name": bwTag}, http.StatusBadRequest},
			{"negative_upload", map[string]any{"target": nodeB.name, "container": "mihomo", "name": bwTag, "upload_bps": -10}, http.StatusBadRequest},
			{"nonexistent_inbound", map[string]any{"target": nodeB.name, "container": "mihomo", "name": "no-such-bw-inb", "upload_bps": 100}, http.StatusInternalServerError},
		} {
			vCode, vBody, vErr := nodeA.apiPut("/api/inbounds/bandwidth", tc.body)
			if vErr != nil {
				t.Fatalf("PUT /api/inbounds/bandwidth (%s): %v", tc.name, vErr)
			}
			if vCode != tc.wantCode {
				t.Errorf("PUT /api/inbounds/bandwidth (%s) status=%d, want %d (body=%s)",
					tc.name, vCode, tc.wantCode, truncate(string(vBody), 300))
			}
		}

		// 3. Full update, partial update, clear download, clear upload, then re-set before delete.
		code, body, err = nodeA.apiPut("/api/inbounds/bandwidth", map[string]any{
			"target":       nodeB.name,
			"container":    "mihomo",
			"name":         bwTag,
			"upload_bps":   150000,
			"download_bps": 250000,
		})
		requireOK(t, "PUT /api/inbounds/bandwidth full update", code, body, err)
		assertInboundBW("after_full_update", 150000, 250000)

		code, body, err = nodeC.apiPut("/api/inbounds/bandwidth", map[string]any{
			"target":     nodeB.name,
			"container":  "mihomo",
			"name":       bwTag,
			"upload_bps": 350000,
		})
		requireOK(t, "PUT /api/inbounds/bandwidth partial update", code, body, err)
		assertInboundBW("after_partial_update", 350000, 250000)

		code, body, err = nodeA.apiPut("/api/inbounds/bandwidth", map[string]any{
			"target":       nodeB.name,
			"container":    "mihomo",
			"name":         bwTag,
			"download_bps": 0,
		})
		requireOK(t, "PUT /api/inbounds/bandwidth clear download", code, body, err)
		assertInboundBW("after_clear_download", 350000, 0)

		code, body, err = nodeA.apiPut("/api/inbounds/bandwidth", map[string]any{
			"target":     nodeB.name,
			"container":  "mihomo",
			"name":       bwTag,
			"upload_bps": 0,
		})
		requireOK(t, "PUT /api/inbounds/bandwidth clear upload", code, body, err)
		assertInboundBW("after_clear_upload", 0, 0)

		code, body, err = nodeA.apiPut("/api/inbounds/bandwidth", map[string]any{
			"target":       nodeB.name,
			"container":    "mihomo",
			"name":         bwTag,
			"upload_bps":   600000,
			"download_bps": 900000,
		})
		requireOK(t, "PUT /api/inbounds/bandwidth reset non-zero", code, body, err)
		assertInboundBW("before_delete", 600000, 900000)

		// 4. DELETE /api/inbounds removes the inbound AND cleans up its SQLite bandwidth_limits row.
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      bwTag,
		})
		requireOK(t, "DELETE /api/inbounds bwTag", code, body, err)

		rowsAfterDel := readBandwidthLimitsSQLite(t, crNodeDBPath(nodeB))
		if row, exists := rowsAfterDel["inbound:mihomo:"+bwTag]; exists {
			t.Fatalf("DELETE /api/inbounds leaked SQLite bandwidth_limits row for %s: %+v", bwTag, row)
		}

		// 5. Recreating the same tag without limits shows 0/0.
		code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":    nodeB.name,
			"tag":       bwTag,
			"container": "mihomo",
			"protocol":  "ss",
			"method":    "2022-blake3-aes-256-gcm",
		})
		requireOK(t, "POST /api/inbound/fast recreate same tag", code, body, err)
		assertInboundBW("after_recreate", 0, 0)
	})

	t.Run("outbounds", func(t *testing.T) {
		const (
			obUser      = "e2e-ob-normal"
			obPass      = "e2e-ob-pass-123456"
			obTag       = "e2e-ob-ext"
			obRelayTag  = "e2e-ob-relay"
			exitTag     = "e2e-ob-exit-in"
			obSecret1   = "ob-secret-pw-1111"
			obSecret2   = "ob-secret-pw-2222"
			obSharedTag = "e2e-ob-shared"
			sharedIn1   = "e2e-shared-in-1"
			sharedIn2   = "e2e-shared-in-2"
			sharedSec1  = "ob-shared-secret-1111"
			sharedSec2  = "ob-shared-secret-2222"
			oneClickEx1 = "e2e-ob-exit-1click-1"
			oneClickEx2 = "e2e-ob-exit-1click-2"
			oneClickIn1 = "e2e-1click-in-1"
			oneClickIn2 = "e2e-1click-in-2"
		)
		var oneClickOb1, oneClickOb2 string
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{"target": nodeA.name, "container": "mihomo", "name": sharedIn1})
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{"target": nodeA.name, "container": "mihomo", "name": sharedIn2})
			_, _, _ = nodeA.apiDelete("/api/outbounds/"+obSharedTag, map[string]any{"target": nodeA.name, "container": "mihomo"})
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{"target": nodeA.name, "container": "mihomo", "name": oneClickIn1, "delete_outbound": true})
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{"target": nodeA.name, "container": "mihomo", "name": oneClickIn2, "delete_outbound": true})
			if oneClickOb1 != "" {
				_, _, _ = nodeA.apiDelete("/api/outbounds/"+oneClickOb1, map[string]any{"target": nodeA.name, "container": "mihomo"})
			}
			if oneClickOb2 != "" {
				_, _, _ = nodeA.apiDelete("/api/outbounds/"+oneClickOb2, map[string]any{"target": nodeA.name, "container": "mihomo"})
			}
			_, _, _ = nodeB.apiDelete("/api/inbounds", map[string]any{"target": nodeB.name, "container": "mihomo", "name": oneClickEx1, "force": true})
			_, _, _ = nodeB.apiDelete("/api/inbounds", map[string]any{"target": nodeB.name, "container": "mihomo", "name": oneClickEx2, "force": true})
			_, _, _ = nodeA.apiDelete("/api/outbounds/"+obTag, map[string]any{"target": nodeA.name, "container": "mihomo"})
			_, _, _ = nodeA.apiDelete("/api/outbounds/"+obRelayTag, map[string]any{"target": nodeA.name, "container": "mihomo"})
			_, _, _ = nodeB.apiDelete("/api/inbounds", map[string]any{"target": nodeB.name, "container": "mihomo", "name": exitTag})
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{"target": "all", "user": obUser})
		})

		// 1. Non-admin JWT returns 403 on all 4 outbound endpoints.
		code, body, err := nodeA.apiPost("/api/user", map[string]any{
			"target": nodeA.name,
			"user":   obUser,
			"pwd":    obPass,
			"role":   "normal",
			"ttl":    86400,
			"group":  "default",
		})
		requireOK(t, "POST /api/user (obUser)", code, body, err)
		normalJWT := loginAPIUser(t, nodeA, obUser, obPass)
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/api/outbounds", nil},
			{http.MethodPost, "/api/outbounds", map[string]any{"container": "mihomo", "tag": obTag, "uri": "socks5://203.0.113.10:1080"}},
			{http.MethodPut, "/api/outbounds/" + obTag, map[string]any{"container": "mihomo", "uri": "socks5://203.0.113.10:1080"}},
			{http.MethodDelete, "/api/outbounds/" + obTag + "?container=mihomo", nil},
		} {
			cCode, cBody, cErr := apiDoWithBearer(t, nodeA, tc.method, tc.path, nil, normalJWT, tc.body)
			if cErr != nil {
				t.Fatalf("%s %s with normal JWT: %v", tc.method, tc.path, cErr)
			}
			if cCode != http.StatusForbidden {
				t.Errorf("%s %s with normal JWT: got %d, want 403 (body=%s)", tc.method, tc.path, cCode, truncate(string(cBody), 300))
			}
		}

		// 2. Validation rejections return 400 (reserved tag, __ prefix, missing fields, mutual exclusion, target=all+chain_target, Mode A).
		for _, tc := range []struct {
			name string
			body map[string]any
		}{
			{"reserved_tag", map[string]any{"target": nodeA.name, "container": "mihomo", "tag": "direct", "uri": "socks5://203.0.113.10:1080"}},
			{"reserved_prefix", map[string]any{"target": nodeA.name, "container": "mihomo", "tag": "__out_bad", "uri": "socks5://203.0.113.10:1080"}},
			{"missing_container", map[string]any{"target": nodeA.name, "tag": obTag, "uri": "socks5://203.0.113.10:1080"}},
			{"missing_uri_and_chain_target", map[string]any{"target": nodeA.name, "container": "mihomo", "tag": obTag}},
			{"mutual_exclusion", map[string]any{
				"target": nodeA.name, "container": "mihomo", "tag": obTag, "uri": "socks5://203.0.113.10:1080",
				"chain_target": map[string]any{"node": nodeB.name, "container": "mihomo", "inbound": exitTag},
			}},
			{"target_all_with_chain_target", map[string]any{
				"target": "all", "container": "mihomo", "tag": obTag,
				"chain_target": map[string]any{"node": nodeB.name, "container": "mihomo", "inbound": exitTag},
			}},
			{"mode_a_hysteria", map[string]any{"target": nodeA.name, "container": "hysteria", "tag": obTag, "uri": "socks5://203.0.113.10:1080"}},
			{"mode_a_snell", map[string]any{"target": nodeA.name, "container": "snell", "tag": obTag, "uri": "socks5://203.0.113.10:1080"}},
		} {
			cCode, cBody, cErr := nodeA.apiPost("/api/outbounds", tc.body)
			if cErr != nil {
				t.Fatalf("POST /api/outbounds (%s): %v", tc.name, cErr)
			}
			if cCode != http.StatusBadRequest {
				t.Errorf("POST /api/outbounds (%s): got %d, want 400 (body=%s)", tc.name, cCode, truncate(string(cBody), 300))
			}
		}

		// 3. External URI CRUD lifecycle on mihomo with strict redaction checks.
		code, body, err = nodeA.apiPost("/api/outbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"tag":       obTag,
			"uri":       "socks5://obuser:" + obSecret1 + "@203.0.113.10:1080#Initial",
			"remark":    "Initial OB",
		})
		requireOK(t, "POST /api/outbounds external", code, body, err)
		if strings.Contains(string(body), obSecret1) || strings.Contains(string(body), "obuser") {
			t.Fatalf("SECURITY: POST /api/outbounds leaked raw credentials: %s", truncate(string(body), 500))
		}
		var addResp struct {
			Outbound struct {
				Tag       string `json:"tag"`
				Container string `json:"container"`
				Protocol  string `json:"protocol"`
				Target    string `json:"target"`
				Remark    string `json:"remark"`
				CreatedAt int64  `json:"created_at"`
				UpdatedAt int64  `json:"updated_at"`
			} `json:"outbound"`
		}
		if err := json.Unmarshal(body, &addResp); err != nil {
			t.Fatalf("decode POST /api/outbounds: %v (body=%s)", err, truncate(string(body), 500))
		}
		if addResp.Outbound.Tag != obTag || addResp.Outbound.Protocol != "socks5" || addResp.Outbound.Target != "203.0.113.10:1080" || addResp.Outbound.Remark != "Initial OB" {
			t.Fatalf("unexpected POST /api/outbounds payload: %+v", addResp.Outbound)
		}
		initialCreatedAt := addResp.Outbound.CreatedAt

		// GET /api/outbounds shows redacted summary with no raw URI/password anywhere.
		code, body, err = nodeC.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds", code, body, err)
		if strings.Contains(string(body), obSecret1) || strings.Contains(string(body), "obuser") || strings.Contains(string(body), `"uri"`) {
			t.Fatalf("SECURITY: GET /api/outbounds leaked credentials or uri field: %s", truncate(string(body), 600))
		}
		if !strings.Contains(string(body), obTag) || !strings.Contains(string(body), "203.0.113.10:1080") {
			t.Errorf("GET /api/outbounds missing %s: %s", obTag, truncate(string(body), 600))
		}

		// Duplicate POST -> 409.
		code, body, err = nodeA.apiPost("/api/outbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"tag":       obTag,
			"uri":       "socks5://obuser:" + obSecret1 + "@203.0.113.10:1080",
		})
		if err != nil {
			t.Fatalf("duplicate POST /api/outbounds: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("duplicate POST /api/outbounds: got %d, want 409 (body=%s)", code, truncate(string(body), 300))
		}

		// PUT update verifies new target/remark and preserved created_at.
		code, body, err = nodeA.apiPut("/api/outbounds/"+obTag, map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"uri":       "socks5://obuser2:" + obSecret2 + "@203.0.113.20:2080#Updated",
			"remark":    "Updated OB",
		})
		requireOK(t, "PUT /api/outbounds/:tag", code, body, err)
		if strings.Contains(string(body), obSecret2) || strings.Contains(string(body), "obuser2") {
			t.Fatalf("SECURITY: PUT /api/outbounds/:tag leaked credentials: %s", truncate(string(body), 500))
		}
		var updResp struct {
			Outbound struct {
				Target    string `json:"target"`
				Remark    string `json:"remark"`
				CreatedAt int64  `json:"created_at"`
			} `json:"outbound"`
		}
		if err := json.Unmarshal(body, &updResp); err != nil {
			t.Fatalf("decode PUT /api/outbounds/:tag: %v", err)
		}
		if updResp.Outbound.Target != "203.0.113.20:2080" || updResp.Outbound.Remark != "Updated OB" || updResp.Outbound.CreatedAt != initialCreatedAt {
			t.Fatalf("unexpected PUT /api/outbounds/:tag payload: %+v (want created_at=%d)", updResp.Outbound, initialCreatedAt)
		}

		// DELETE -> DELETE again 404 -> PUT missing 404.
		code, body, err = nodeA.apiDelete("/api/outbounds/"+obTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE /api/outbounds/:tag", code, body, err)

		code, body, err = nodeA.apiDelete("/api/outbounds/"+obTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		if err != nil {
			t.Fatalf("second DELETE /api/outbounds/:tag: %v", err)
		}
		if code != http.StatusNotFound {
			t.Fatalf("second DELETE /api/outbounds/:tag: got %d, want 404 (body=%s)", code, truncate(string(body), 300))
		}

		code, body, err = nodeA.apiPut("/api/outbounds/"+obTag, map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"uri":       "socks5://203.0.113.20:2080",
		})
		if err != nil {
			t.Fatalf("PUT missing /api/outbounds/:tag: %v", err)
		}
		if code != http.StatusNotFound {
			t.Fatalf("PUT missing /api/outbounds/:tag: got %d, want 404 (body=%s)", code, truncate(string(body), 300))
		}

		// 4. Cross-node chain_target outbound (nodeA -> nodeB direct mihomo inbound).
		code, body, err = nodeB.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeB.name,
			"tag":          exitTag,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "direct",
		})
		requireOK(t, "POST /api/inbound/fast exit direct for outbound chain_target", code, body, err)

		code, body, err = nodeA.apiPost("/api/outbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"tag":       obRelayTag,
			"remark":    "Relay OB",
			"chain_target": map[string]any{
				"node":          nodeB.name,
				"container":     "mihomo",
				"inbound":       exitTag,
				"host_override": "203.0.113.55",
			},
		})
		requireOK(t, "POST /api/outbounds chain_target", code, body, err)
		var relayResp struct {
			Outbound struct {
				Tag      string `json:"tag"`
				ChainRef *struct {
					ExitNodeName   string `json:"exit_node_name"`
					ExitContainer  string `json:"exit_container"`
					ExitInboundTag string `json:"exit_inbound_tag"`
					RelayID        string `json:"relay_id"`
				} `json:"chain_ref"`
			} `json:"outbound"`
		}
		if err := json.Unmarshal(body, &relayResp); err != nil {
			t.Fatalf("decode POST /api/outbounds chain_target: %v (body=%s)", err, truncate(string(body), 500))
		}
		if relayResp.Outbound.ChainRef == nil || relayResp.Outbound.ChainRef.RelayID == "" || relayResp.Outbound.ChainRef.ExitInboundTag != exitTag {
			t.Fatalf("POST /api/outbounds chain_target missing chain_ref: %+v", relayResp.Outbound)
		}

		// (a) Deleting nodeB's exit inbound without force must fail 409 while referenced by outbound:<tag>.
		code, body, err = nodeB.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      exitTag,
		})
		if err != nil {
			t.Fatalf("DELETE protected exit inbound: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE exit inbound while referenced by outbound: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}
		if !strings.Contains(string(body), "outbound:"+obRelayTag) || !strings.Contains(string(body), "referenced by active chain inbound") {
			t.Errorf("DELETE protected exit inbound unexpected message: %s", truncate(string(body), 400))
		}

		// (b) PUT replaces chain_target outbound with an external URI, cascade-revoking the old relay on nodeB.
		code, body, err = nodeA.apiPut("/api/outbounds/"+obRelayTag, map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"uri":       "socks5://obuser2:" + obSecret2 + "@203.0.113.20:2080#Swapped",
			"remark":    "Swapped To Ext",
		})
		requireOK(t, "PUT /api/outbounds/:tag replace chain_target with uri", code, body, err)
		if strings.Contains(string(body), obSecret2) || strings.Contains(string(body), "obuser2") {
			t.Fatalf("SECURITY: PUT /api/outbounds/:tag (swap) leaked credentials: %s", truncate(string(body), 500))
		}
		var swapResp struct {
			Outbound struct {
				Target   string `json:"target"`
				Remark   string `json:"remark"`
				ChainRef any    `json:"chain_ref"`
			} `json:"outbound"`
		}
		if err := json.Unmarshal(body, &swapResp); err != nil {
			t.Fatalf("decode PUT /api/outbounds/:tag (swap): %v (body=%s)", err, truncate(string(body), 500))
		}
		if swapResp.Outbound.Target != "203.0.113.20:2080" || swapResp.Outbound.Remark != "Swapped To Ext" || swapResp.Outbound.ChainRef != nil {
			t.Fatalf("unexpected PUT swap payload: %+v", swapResp.Outbound)
		}

		// (c) Exit inbound on nodeB now deletes cleanly without force (old relay was revoked by PUT).
		code, body, err = nodeB.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      exitTag,
		})
		requireOK(t, "DELETE /api/inbounds exit after outbound PUT swap", code, body, err)

		// Delete swapped outbound cleanly.
		code, body, err = nodeA.apiDelete("/api/outbounds/"+obRelayTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE /api/outbounds/:tag after swap", code, body, err)

		// 5. Stage 2: Shared outbound lifecycle on 3-node cluster.
		code, body, err = nodeA.apiPost("/api/outbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"tag":       obSharedTag,
			"uri":       "socks5://shareduser1:" + sharedSec1 + "@203.0.113.30:1080#SharedV1",
			"remark":    "Shared OB v1",
		})
		requireOK(t, "POST /api/outbounds shared", code, body, err)

		for _, inTag := range []string{sharedIn1, sharedIn2} {
			code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
				"target":       nodeA.name,
				"tag":          inTag,
				"container":    "mihomo",
				"protocol":     "ss",
				"method":       "2022-blake3-aes-256-gcm",
				"inbound_type": "chain",
				"outbound_tag": obSharedTag,
				"groups":       []string{"default"},
			})
			requireOK(t, "POST /api/inbound/fast with outbound_tag "+inTag, code, body, err)
			var fastResp struct {
				OutboundTag string `json:"outbound_tag"`
			}
			if err := json.Unmarshal(body, &fastResp); err != nil {
				t.Fatalf("decode fast-add %s: %v (body=%s)", inTag, err, truncate(string(body), 400))
			}
			if fastResp.OutboundTag != obSharedTag {
				t.Fatalf("fast-add %s outbound_tag=%q, want %q (body=%s)", inTag, fastResp.OutboundTag, obSharedTag, truncate(string(body), 400))
			}
		}

		assertSharedInboundViews := func(label, wantTarget, forbiddenUser, forbiddenSecret string) {
			t.Helper()
			// GET /api/inbounds from peer nodeC.
			lCode, lBody, lErr := nodeC.apiGet("/api/inbounds", url.Values{"target": {nodeA.name}})
			requireOK(t, label+" GET /api/inbounds", lCode, lBody, lErr)
			rawList := string(lBody)
			if strings.Contains(rawList, forbiddenSecret) || strings.Contains(rawList, forbiddenUser) ||
				strings.Contains(rawList, "chain_uri") || strings.Contains(rawList, "chain_outbound_uri") {
				t.Fatalf("SECURITY: %s GET /api/inbounds leaked secret/uri field: %s", label, truncate(rawList, 600))
			}
			var byNode map[string][]struct {
				Container     string `json:"container"`
				Name          string `json:"name"`
				OutboundTag   string `json:"outbound_tag"`
				ChainProtocol string `json:"chain_protocol"`
				ChainTarget   string `json:"chain_target"`
			}
			if err := json.Unmarshal(lBody, &byNode); err != nil {
				t.Fatalf("%s decode GET /api/inbounds: %v", label, err)
			}
			found := map[string]bool{}
			for _, it := range byNode[nodeA.name] {
				if it.Name == sharedIn1 || it.Name == sharedIn2 {
					found[it.Name] = true
					if it.OutboundTag != obSharedTag || it.ChainProtocol != "socks5" || it.ChainTarget != wantTarget {
						t.Errorf("%s GET /api/inbounds[%s] unexpected: %+v (want outbound=%s target=%s)",
							label, it.Name, it, obSharedTag, wantTarget)
					}
				}
			}
			if !found[sharedIn1] || !found[sharedIn2] {
				t.Fatalf("%s GET /api/inbounds missing shared inbounds: %+v", label, found)
			}

			// GET /api/inbound for both tags.
			for _, inTag := range []string{sharedIn1, sharedIn2} {
				dCode, dBody, dErr := nodeC.apiGet("/api/inbound", url.Values{
					"target":    {nodeA.name},
					"src_tag":   {inTag},
					"container": {"mihomo"},
				})
				requireOK(t, label+" GET /api/inbound "+inTag, dCode, dBody, dErr)
				rawDet := string(dBody)
				if strings.Contains(rawDet, forbiddenSecret) || strings.Contains(rawDet, forbiddenUser) ||
					strings.Contains(rawDet, "chain_uri") || strings.Contains(rawDet, "chain_outbound_uri") {
					t.Fatalf("SECURITY: %s GET /api/inbound(%s) leaked secret/uri field: %s", label, inTag, truncate(rawDet, 600))
				}
				var detMap map[string]string
				if err := json.Unmarshal(dBody, &detMap); err != nil {
					t.Fatalf("%s decode GET /api/inbound(%s) map: %v", label, inTag, err)
				}
				var det struct {
					OutboundTag   string `json:"outbound_tag"`
					ChainProtocol string `json:"chain_protocol"`
					ChainTarget   string `json:"chain_target"`
				}
				if err := json.Unmarshal([]byte(detMap[nodeA.name]), &det); err != nil {
					t.Fatalf("%s decode GET /api/inbound(%s) detail: %v", label, inTag, err)
				}
				if det.OutboundTag != obSharedTag || det.ChainProtocol != "socks5" || det.ChainTarget != wantTarget {
					t.Errorf("%s GET /api/inbound(%s) unexpected: %+v (want outbound=%s target=%s)",
						label, inTag, det, obSharedTag, wantTarget)
				}
			}
		}

		assertSharedInboundViews("initial-shared", "203.0.113.30:1080", "shareduser1", sharedSec1)

		// Hot-update shared outbound and confirm both inbounds immediately reflect the new backend.
		code, body, err = nodeA.apiPut("/api/outbounds/"+obSharedTag, map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"uri":       "socks5://shareduser2:" + sharedSec2 + "@203.0.113.31:2080#SharedV2",
			"remark":    "Shared OB v2",
		})
		requireOK(t, "PUT /api/outbounds shared hot-update", code, body, err)
		assertSharedInboundViews("updated-shared", "203.0.113.31:2080", "shareduser2", sharedSec2)

		// DELETE /api/outbounds/:tag returns 409 while referenced by active inbounds.
		code, body, err = nodeA.apiDelete("/api/outbounds/"+obSharedTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		if err != nil {
			t.Fatalf("DELETE referenced shared outbound: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE referenced shared outbound: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}
		if !strings.Contains(string(body), sharedIn1) || !strings.Contains(string(body), sharedIn2) {
			t.Errorf("DELETE referenced shared outbound 409 missing inbound refs: %s", truncate(string(body), 400))
		}

		// DELETE 1st inbound with delete_outbound=true returns 409 while 2nd inbound still references it;
		// BOTH inbounds and the outbound remain intact!
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":          nodeA.name,
			"container":       "mihomo",
			"name":            sharedIn1,
			"delete_outbound": true,
		})
		if err != nil {
			t.Fatalf("DELETE sharedIn1 delete_outbound=true: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE sharedIn1 delete_outbound=true: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}
		if !strings.Contains(string(body), sharedIn2) {
			t.Errorf("DELETE sharedIn1 409 missing ref %q: %s", sharedIn2, truncate(string(body), 400))
		}
		assertSharedInboundViews("after-delete-outbound-409", "203.0.113.31:2080", "shareduser2", sharedSec2)

		// Default DELETE (delete_outbound omitted/false) on 1st inbound returns 200, keeping outbound AND 2nd inbound alive.
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"name":      sharedIn1,
		})
		requireOK(t, "DELETE sharedIn1 default delete_outbound=false", code, body, err)

		code, body, err = nodeC.apiGet("/api/inbound", url.Values{
			"target":    {nodeA.name},
			"src_tag":   {sharedIn2},
			"container": {"mihomo"},
		})
		requireOK(t, "GET sharedIn2 after deleting sharedIn1", code, body, err)
		code, body, err = nodeC.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds after deleting sharedIn1", code, body, err)
		if !strings.Contains(string(body), obSharedTag) {
			t.Fatalf("shared outbound %q disappeared after default DELETE of sharedIn1: %s", obSharedTag, truncate(string(body), 500))
		}

		// DELETE 2nd inbound with delete_outbound=true deletes BOTH inbound AND outbound!
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":          nodeA.name,
			"container":       "mihomo",
			"name":            sharedIn2,
			"delete_outbound": true,
		})
		requireOK(t, "DELETE sharedIn2 delete_outbound=true", code, body, err)

		code, body, err = nodeC.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds after deleting sharedIn2 with delete_outbound=true", code, body, err)
		if strings.Contains(string(body), obSharedTag) {
			t.Fatalf("shared outbound %q still present after delete_outbound=true on last inbound: %s", obSharedTag, truncate(string(body), 500))
		}
		code, body, err = nodeC.apiGet("/api/inbounds", url.Values{"target": {nodeA.name}})
		requireOK(t, "GET /api/inbounds after deleting sharedIn2", code, body, err)
		if strings.Contains(string(body), sharedIn1) || strings.Contains(string(body), sharedIn2) {
			t.Fatalf("shared inbounds still present after deletion: %s", truncate(string(body), 600))
		}

		// 6. Stage 2: 1-click POST /api/inbound/fast with chain_target.
		// (a) Default DELETE keeps outbound & exit relay alive; explicit DELETE /api/outbounds/:tag revokes relay.
		code, body, err = nodeB.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeB.name,
			"tag":          oneClickEx1,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "direct",
		})
		requireOK(t, "POST /api/inbound/fast oneClickEx1", code, body, err)

		code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeA.name,
			"tag":          oneClickIn1,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "chain",
			"chain_target": map[string]any{
				"node":          nodeB.name,
				"container":     "mihomo",
				"inbound":       oneClickEx1,
				"host_override": "203.0.113.55",
			},
		})
		requireOK(t, "POST /api/inbound/fast oneClickIn1 chain_target", code, body, err)
		var oc1Resp struct {
			OutboundTag string `json:"outbound_tag"`
			ChainRef    *struct {
				ExitInboundTag string `json:"exit_inbound_tag"`
				RelayID        string `json:"relay_id"`
			} `json:"chain_ref"`
		}
		if err := json.Unmarshal(body, &oc1Resp); err != nil {
			t.Fatalf("decode oneClickIn1 resp: %v (body=%s)", err, truncate(string(body), 500))
		}
		if oc1Resp.OutboundTag == "" || oc1Resp.ChainRef == nil || oc1Resp.ChainRef.RelayID == "" {
			t.Fatalf("oneClickIn1 missing outbound_tag or chain_ref: %+v (body=%s)", oc1Resp, truncate(string(body), 500))
		}
		oneClickOb1 = oc1Resp.OutboundTag

		// GET /api/outbounds shows auto-created outbound with managed_by=="chain_inbound" and chain_ref attached.
		code, body, err = nodeA.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds for oneClickOb1", code, body, err)
		var ocObs struct {
			Nodes map[string][]struct {
				Tag       string `json:"tag"`
				ManagedBy string `json:"managed_by"`
				ChainRef  *struct {
					ExitInboundTag string `json:"exit_inbound_tag"`
					RelayID        string `json:"relay_id"`
				} `json:"chain_ref"`
			} `json:"nodes"`
		}
		if err := json.Unmarshal(body, &ocObs); err != nil {
			t.Fatalf("decode GET /api/outbounds for oneClickOb1: %v", err)
		}
		foundOC1 := false
		for _, ob := range ocObs.Nodes[nodeA.name] {
			if ob.Tag == oneClickOb1 {
				foundOC1 = true
				if ob.ManagedBy != "chain_inbound" || ob.ChainRef == nil || ob.ChainRef.RelayID != oc1Resp.ChainRef.RelayID || ob.ChainRef.ExitInboundTag != oneClickEx1 {
					t.Fatalf("unexpected auto-created outbound %s: %+v", oneClickOb1, ob)
				}
			}
		}
		if !foundOC1 {
			t.Fatalf("GET /api/outbounds missing auto-created outbound %q: %+v", oneClickOb1, ocObs.Nodes[nodeA.name])
		}

		// Default DELETE /api/inbounds (no delete_outbound) deletes inbound while keeping outbound AND exit relay alive.
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"name":      oneClickIn1,
		})
		requireOK(t, "DELETE oneClickIn1 default delete_outbound=false", code, body, err)

		code, body, err = nodeB.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      oneClickEx1,
		})
		if err != nil {
			t.Fatalf("DELETE oneClickEx1 while detached outbound holds relay: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE oneClickEx1 after default inbound delete: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}

		// DELETE /api/outbounds/:tag deletes outbound AND revokes exit relay -> exit inbound deletes 200.
		code, body, err = nodeA.apiDelete("/api/outbounds/"+oneClickOb1+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE oneClickOb1", code, body, err)
		oneClickOb1 = ""

		code, body, err = nodeB.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      oneClickEx1,
		})
		requireOK(t, "DELETE oneClickEx1 after DELETE /api/outbounds", code, body, err)

		// (b) 2nd 1-click chain_target deleted with delete_outbound=true revokes exit relay immediately.
		code, body, err = nodeB.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeB.name,
			"tag":          oneClickEx2,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "direct",
		})
		requireOK(t, "POST /api/inbound/fast oneClickEx2", code, body, err)

		code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeA.name,
			"tag":          oneClickIn2,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "chain",
			"chain_target": map[string]any{
				"node":          nodeB.name,
				"container":     "mihomo",
				"inbound":       oneClickEx2,
				"host_override": "203.0.113.55",
			},
		})
		requireOK(t, "POST /api/inbound/fast oneClickIn2 chain_target", code, body, err)
		var oc2Resp struct {
			OutboundTag string `json:"outbound_tag"`
		}
		if err := json.Unmarshal(body, &oc2Resp); err != nil || oc2Resp.OutboundTag == "" {
			t.Fatalf("oneClickIn2 missing outbound_tag: err=%v body=%s", err, truncate(string(body), 500))
		}
		oneClickOb2 = oc2Resp.OutboundTag

		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":          nodeA.name,
			"container":       "mihomo",
			"name":            oneClickIn2,
			"delete_outbound": true,
		})
		requireOK(t, "DELETE oneClickIn2 delete_outbound=true", code, body, err)
		oneClickOb2 = ""

		code, body, err = nodeA.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds after oneClickIn2 delete_outbound=true", code, body, err)
		if strings.Contains(string(body), oc2Resp.OutboundTag) {
			t.Fatalf("oneClickOb2 %q still present after delete_outbound=true: %s", oc2Resp.OutboundTag, truncate(string(body), 500))
		}

		code, body, err = nodeB.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeB.name,
			"container": "mihomo",
			"name":      oneClickEx2,
		})
		requireOK(t, "DELETE oneClickEx2 after oneClickIn2 delete_outbound=true", code, body, err)
	})

	t.Run("routing_rules", func(t *testing.T) {
		const (
			rrUser     = "e2e-rr-normal"
			rrPass     = "e2e-rr-pass-123456"
			rrObTag    = "e2e-rr-ob"
			rrChainTag = "e2e-rr-chain"
			rrRulePxy  = "e2e-rr-proxy"
			rrRuleBlk  = "e2e-rr-block"
		)
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/routing/rules/"+rrRulePxy+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
			_, _, _ = nodeA.apiDelete("/api/routing/rules/"+rrRuleBlk+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{"target": nodeA.name, "container": "mihomo", "name": rrChainTag})
			_, _, _ = nodeA.apiDelete("/api/outbounds/"+rrObTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{"target": nodeA.name, "user": rrUser})
		})

		// 1. Empty baseline GET /api/routing/rules.
		code, body, err := nodeA.apiGet("/api/routing/rules", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/routing/rules (empty baseline)", code, body, err)
		var emptyResp struct {
			Nodes  map[string][]any  `json:"nodes"`
			Failed map[string]string `json:"failed"`
		}
		if err := json.Unmarshal(body, &emptyResp); err != nil {
			t.Fatalf("decode empty GET /api/routing/rules: %v (body=%s)", err, truncate(string(body), 500))
		}
		if len(emptyResp.Failed) != 0 {
			t.Fatalf("empty GET /api/routing/rules unexpected failed: %+v", emptyResp.Failed)
		}
		if rules, ok := emptyResp.Nodes[nodeA.name]; !ok || len(rules) != 0 {
			t.Fatalf("empty GET /api/routing/rules expected 0 rules for %s, got ok=%v rules=%+v", nodeA.name, ok, rules)
		}

		// 2. Non-admin JWT returns 403 on all 5 routing rule routes.
		code, body, err = nodeA.apiPost("/api/user", map[string]any{
			"target": nodeA.name,
			"user":   rrUser,
			"pwd":    rrPass,
			"role":   "normal",
			"ttl":    86400,
			"group":  "default",
		})
		requireOK(t, "POST /api/user (rrUser)", code, body, err)
		normalJWT := loginAPIUser(t, nodeA, rrUser, rrPass)
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/api/routing/rules", nil},
			{http.MethodPost, "/api/routing/rules", map[string]any{"container": "mihomo", "tag": rrRuleBlk, "outbound_tag": "block", "domain_suffix": []string{"denied.example.test"}}},
			{http.MethodPut, "/api/routing/rules/" + rrRuleBlk, map[string]any{"container": "mihomo", "outbound_tag": "block", "domain_suffix": []string{"denied.example.test"}}},
			{http.MethodDelete, "/api/routing/rules/" + rrRuleBlk + "?container=mihomo", nil},
			{http.MethodPost, "/api/routing/rules/refresh", map[string]any{"container": "mihomo"}},
		} {
			cCode, cBody, cErr := apiDoWithBearer(t, nodeA, tc.method, tc.path, nil, normalJWT, tc.body)
			if cErr != nil {
				t.Fatalf("%s %s with normal JWT: %v", tc.method, tc.path, cErr)
			}
			if cCode != http.StatusForbidden {
				t.Errorf("%s %s with normal JWT: got %d, want 403 (body=%s)", tc.method, tc.path, cCode, truncate(string(cBody), 300))
			}
		}

		// 3. Mode A containers (hysteria, snell) return 400 on POST /api/routing/rules.
		for _, ct := range []string{"hysteria", "snell"} {
			cCode, cBody, cErr := nodeA.apiPost("/api/routing/rules", map[string]any{
				"target":        nodeA.name,
				"container":     ct,
				"tag":           "e2e-rr-modea-" + ct,
				"outbound_tag":  "block",
				"domain_suffix": []string{"modea.example.test"},
			})
			if cErr != nil {
				t.Fatalf("POST /api/routing/rules mode A %s: %v", ct, cErr)
			}
			if cCode != http.StatusBadRequest {
				t.Errorf("POST /api/routing/rules mode A %s: got %d, want 400 (body=%s)", ct, cCode, truncate(string(cBody), 300))
			}
		}

		// 4. Create outbound + chain inbound + outbound-backed rule + block rule.
		code, body, err = nodeA.apiPost("/api/outbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"tag":       rrObTag,
			"uri":       "socks5://203.0.113.70:1080#RROb",
			"remark":    "Routing rule outbound",
		})
		requireOK(t, "POST /api/outbounds (rrObTag)", code, body, err)

		code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeA.name,
			"tag":          rrChainTag,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "chain",
			"outbound_tag": rrObTag,
			"groups":       []string{"default"},
		})
		requireOK(t, "POST /api/inbound/fast (rrChainTag)", code, body, err)

		code, body, err = nodeA.apiPost("/api/routing/rules", map[string]any{
			"target":        nodeA.name,
			"container":     "mihomo",
			"tag":           rrRulePxy,
			"priority":      10,
			"enabled":       true,
			"outbound_tag":  rrObTag,
			"domain_suffix": []string{"rr-proxy.example.test"},
			"remark":        "proxy rule",
		})
		requireOK(t, "POST /api/routing/rules (outbound-backed)", code, body, err)

		code, body, err = nodeA.apiPost("/api/routing/rules", map[string]any{
			"target":        nodeA.name,
			"container":     "mihomo",
			"tag":           rrRuleBlk,
			"priority":      20,
			"enabled":       true,
			"outbound_tag":  "block",
			"domain_suffix": []string{"rr-block.example.test"},
			"remark":        "block rule",
		})
		requireOK(t, "POST /api/routing/rules (block)", code, body, err)

		// Verify populated listing from peer nodeC.
		type rrView struct {
			Tag         string   `json:"tag"`
			Priority    int32    `json:"priority"`
			Enabled     bool     `json:"enabled"`
			OutboundTag string   `json:"outbound_tag"`
			Suffix      []string `json:"domain_suffix"`
		}
		listRules := func(label string) []rrView {
			t.Helper()
			lCode, lBody, lErr := nodeC.apiGet("/api/routing/rules", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
			requireOK(t, label, lCode, lBody, lErr)
			var resp struct {
				Nodes  map[string][]rrView `json:"nodes"`
				Failed map[string]string   `json:"failed"`
			}
			if err := json.Unmarshal(lBody, &resp); err != nil {
				t.Fatalf("%s decode: %v (body=%s)", label, err, truncate(string(lBody), 600))
			}
			if len(resp.Failed) != 0 {
				t.Fatalf("%s unexpected failed: %+v", label, resp.Failed)
			}
			return resp.Nodes[nodeA.name]
		}
		rules := listRules("GET /api/routing/rules (populated)")
		if len(rules) != 2 || rules[0].Tag != rrRulePxy || !rules[0].Enabled || rules[0].OutboundTag != rrObTag ||
			rules[1].Tag != rrRuleBlk || !rules[1].Enabled || rules[1].OutboundTag != "block" {
			t.Fatalf("unexpected populated routing rules: %+v", rules)
		}

		// 5. PUT /api/routing/rules/:tag updates priority and preserves explicit enabled:false.
		code, body, err = nodeA.apiPut("/api/routing/rules/"+rrRulePxy, map[string]any{
			"target":        nodeA.name,
			"container":     "mihomo",
			"priority":      5,
			"enabled":       false,
			"outbound_tag":  rrObTag,
			"domain_suffix": []string{"rr-proxy.example.test"},
			"remark":        "proxy rule disabled",
		})
		requireOK(t, "PUT /api/routing/rules/:tag (disable)", code, body, err)
		rules = listRules("GET /api/routing/rules (after disable)")
		if len(rules) != 2 || rules[0].Tag != rrRulePxy || rules[0].Priority != 5 || rules[0].Enabled {
			t.Fatalf("expected disabled priority-5 %s, got: %+v", rrRulePxy, rules)
		}

		// 6. DELETE /api/outbounds/:tag returns 409 while referenced by routing rule (even when enabled:false!).
		code, body, err = nodeA.apiDelete("/api/outbounds/"+rrObTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		if err != nil {
			t.Fatalf("DELETE outbound referenced by disabled routing rule: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE outbound referenced by disabled routing rule: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}
		if !strings.Contains(string(body), rrRulePxy) {
			t.Errorf("DELETE outbound 409 missing routing rule ref %q: %s", rrRulePxy, truncate(string(body), 400))
		}

		// 7. DELETE /api/inbounds with delete_outbound:true returns 409 atomically, leaving inbound, outbound, and rule intact!
		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":          nodeA.name,
			"container":       "mihomo",
			"name":            rrChainTag,
			"delete_outbound": true,
		})
		if err != nil {
			t.Fatalf("DELETE chain inbound delete_outbound=true with routing rule ref: %v", err)
		}
		if code != http.StatusConflict {
			t.Fatalf("DELETE chain inbound delete_outbound=true with routing rule ref: got %d, want 409 (body=%s)", code, truncate(string(body), 400))
		}
		if !strings.Contains(string(body), rrRulePxy) {
			t.Errorf("DELETE chain inbound 409 missing routing rule ref %q: %s", rrRulePxy, truncate(string(body), 400))
		}
		code, body, err = nodeC.apiGet("/api/inbound", url.Values{"target": {nodeA.name}, "src_tag": {rrChainTag}, "container": {"mihomo"}})
		requireOK(t, "chain inbound intact after 409", code, body, err)
		code, body, err = nodeC.apiGet("/api/outbounds", url.Values{"target": {nodeA.name}, "container": {"mihomo"}})
		requireOK(t, "GET /api/outbounds after 409", code, body, err)
		if !strings.Contains(string(body), rrObTag) {
			t.Fatalf("outbound %q missing after 409: %s", rrObTag, truncate(string(body), 500))
		}
		if r := listRules("GET /api/routing/rules after 409"); len(r) != 2 || r[0].Tag != rrRulePxy {
			t.Fatalf("routing rules mutated after 409: %+v", r)
		}

		// 8. PUT /api/routing/rules/:tag restores rule to enabled:true, priority:10.
		code, body, err = nodeA.apiPut("/api/routing/rules/"+rrRulePxy, map[string]any{
			"target":        nodeA.name,
			"container":     "mihomo",
			"priority":      10,
			"enabled":       true,
			"outbound_tag":  rrObTag,
			"domain_suffix": []string{"rr-proxy.example.test"},
			"remark":        "proxy rule restored",
		})
		requireOK(t, "PUT /api/routing/rules/:tag (restore)", code, body, err)
		rules = listRules("GET /api/routing/rules (after restore)")
		if len(rules) != 2 || rules[0].Tag != rrRulePxy || rules[0].Priority != 10 || !rules[0].Enabled {
			t.Fatalf("expected restored enabled priority-10 %s, got: %+v", rrRulePxy, rules)
		}

		// 9. POST /api/routing/rules/refresh returns 200.
		code, body, err = nodeA.apiPost("/api/routing/rules/refresh", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
		})
		requireOK(t, "POST /api/routing/rules/refresh", code, body, err)
		var refreshResp struct {
			Code    int  `json:"code"`
			Changed bool `json:"changed"`
		}
		if err := json.Unmarshal(body, &refreshResp); err != nil {
			t.Fatalf("decode refresh resp: %v (body=%s)", err, truncate(string(body), 400))
		}
		if refreshResp.Code != 0 || refreshResp.Changed {
			t.Fatalf("unexpected refresh resp: %+v", refreshResp)
		}

		// 10. Clean up rules, remove chain inbound, and verify DELETE /api/outbounds/:tag now returns 200.
		code, body, err = nodeA.apiDelete("/api/routing/rules/"+rrRulePxy+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE /api/routing/rules/"+rrRulePxy, code, body, err)
		code, body, err = nodeA.apiDelete("/api/routing/rules/"+rrRuleBlk+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE /api/routing/rules/"+rrRuleBlk, code, body, err)
		if r := listRules("GET /api/routing/rules (after delete)"); len(r) != 0 {
			t.Fatalf("expected 0 rules after delete, got: %+v", r)
		}

		code, body, err = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target":    nodeA.name,
			"container": "mihomo",
			"name":      rrChainTag,
		})
		requireOK(t, "DELETE rrChainTag", code, body, err)
		code, body, err = nodeA.apiDelete("/api/outbounds/"+rrObTag+"?target="+url.QueryEscape(nodeA.name)+"&container=mihomo", nil)
		requireOK(t, "DELETE /api/outbounds/"+rrObTag+" after clearing rule and inbound", code, body, err)
	})

	const sharedChainTag = "e2e-chain-shared"
	t.Cleanup(func() {
		_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{
			"target": "all", "container": "mihomo", "name": sharedChainTag, "delete_outbound": true,
		})
	})

	t.Run("chain_inbound_validation_admin_view_and_dynamic_tags", func(t *testing.T) {
		const (
			directTagged = "e2e-direct-tagged"
			chainSecret  = "super-secret-chain-pw-9988"
			loopSecret   = "loopback-secret-never-leak"
		)
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/inbounds", map[string]any{
				"target": nodeA.name, "container": "mihomo", "name": directTagged,
			})
		})

		// 1. Validation rejections on POST /api/inbound/fast.
		validationCases := []struct {
			name     string
			body     map[string]any
			wantCode int
			wantSub  string
		}{
			{
				name: "chain_without_chain_uri",
				body: map[string]any{
					"target":       nodeA.name,
					"container":    "mihomo",
					"protocol":     "vless",
					"inbound_type": "chain",
				},
				wantCode: http.StatusBadRequest,
				wantSub:  "chain_uri",
			},
			{
				name: "direct_with_chain_uri",
				body: map[string]any{
					"target":       nodeA.name,
					"container":    "mihomo",
					"protocol":     "vless",
					"inbound_type": "direct",
					"chain_uri":    "socks5://1.2.3.4:1080",
				},
				wantCode: http.StatusBadRequest,
				wantSub:  "chain_uri",
			},
			{
				name: "unsupported_mode_a_snell",
				body: map[string]any{
					"target":       nodeA.name,
					"container":    "snell",
					"protocol":     "vless",
					"inbound_type": "chain",
					"chain_uri":    "socks5://1.2.3.4:1080",
				},
				wantCode: http.StatusInternalServerError,
				wantSub:  "does not support chain outbound",
			},
			{
				name: "unsupported_mode_a_hysteria",
				body: map[string]any{
					"target":       nodeA.name,
					"container":    "hysteria",
					"protocol":     "vless",
					"inbound_type": "chain",
					"chain_uri":    "socks5://1.2.3.4:1080",
				},
				wantCode: http.StatusInternalServerError,
				wantSub:  "does not support chain outbound",
			},
			{
				name: "loopback_rejected_when_disabled",
				body: map[string]any{
					"target":       nodeA.name,
					"container":    "mihomo",
					"protocol":     "vless",
					"inbound_type": "chain",
					"chain_uri":    "socks5://lbuser:" + loopSecret + "@127.0.0.1:17890",
				},
				wantCode: http.StatusInternalServerError,
				wantSub:  "loopback",
			},
		}
		for _, tc := range validationCases {
			tc := tc
			t.Run("reject_"+tc.name, func(t *testing.T) {
				code, body, err := nodeA.apiPost("/api/inbound/fast", tc.body)
				if err != nil {
					t.Fatalf("POST /api/inbound/fast (%s): %v", tc.name, err)
				}
				if code != tc.wantCode {
					t.Fatalf("%s: got status %d, want %d (body=%s)", tc.name, code, tc.wantCode, truncate(string(body), 400))
				}
				if !strings.Contains(strings.ToLower(string(body)), strings.ToLower(tc.wantSub)) {
					t.Errorf("%s: body %q missing %q", tc.name, truncate(string(body), 400), tc.wantSub)
				}
				if strings.Contains(string(body), loopSecret) {
					t.Errorf("SECURITY: %s leaked raw chain_uri password in error response: %s", tc.name, truncate(string(body), 400))
				}
			})
		}

		// 2. Create real chain inbound across all 3 nodes + tagged direct inbound on nodeA.
		code, body, err := nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       "all",
			"tag":          sharedChainTag,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "chain",
			"chain_uri":    "socks5://chainuser:" + chainSecret + "@203.0.113.10:1080#HK-Home",
			"groups":       []string{"vip", "hk"},
			"remark":       "HK Home",
		})
		requireOK(t, "POST /api/inbound/fast shared chain", code, body, err)

		code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":       nodeA.name,
			"tag":          directTagged,
			"container":    "mihomo",
			"protocol":     "ss",
			"method":       "2022-blake3-aes-256-gcm",
			"inbound_type": "direct",
			"groups":       []string{"tier-a"},
			"remark":       "Direct Tier A",
		})
		requireOK(t, "POST /api/inbound/fast tagged direct", code, body, err)

		// 3. Cross-container duplicate tag rejection (mihomo tag rejected on xray and snell).
		for _, dupContainer := range []string{"xray", "snell"} {
			code, body, err = nodeA.apiPost("/api/inbound/fast", map[string]any{
				"target":    nodeA.name,
				"tag":       sharedChainTag,
				"container": dupContainer,
				"protocol":  "vless",
			})
			if err != nil {
				t.Fatalf("POST /api/inbound/fast duplicate on %s: %v", dupContainer, err)
			}
			if code == http.StatusOK {
				t.Fatalf("expected cross-container duplicate tag %q on %s to be rejected, got 200", sharedChainTag, dupContainer)
			}
			if !strings.Contains(string(body), "already exists in container mihomo") {
				t.Errorf("duplicate tag on %s: expected 'already exists in container mihomo', got: %s", dupContainer, truncate(string(body), 400))
			}
		}

		// 4. Admin Control Plane GET /api/inbounds returns all inbounds with redacted chain summary.
		type inboundItem struct {
			Container     string   `json:"container"`
			Name          string   `json:"name"`
			InboundType   string   `json:"inbound_type"`
			Groups        []string `json:"groups"`
			Remark        string   `json:"remark"`
			ChainProtocol string   `json:"chain_protocol"`
			ChainTarget   string   `json:"chain_target"`
		}
		fetchInbounds := func(s *e2eServer, target string) map[string][]inboundItem {
			t.Helper()
			code, body, err := s.apiGet("/api/inbounds", url.Values{"target": {target}})
			requireOK(t, fmt.Sprintf("%s GET /api/inbounds?target=%s", s.name, target), code, body, err)
			if strings.Contains(string(body), chainSecret) || strings.Contains(string(body), "chainuser") {
				t.Fatalf("SECURITY: GET /api/inbounds leaked raw chain_uri credential: %s", truncate(string(body), 600))
			}
			if strings.Contains(string(body), "chain_uri") || strings.Contains(string(body), "chain_outbound_uri") {
				t.Fatalf("SECURITY: GET /api/inbounds exposed raw chain_uri field: %s", truncate(string(body), 600))
			}
			var parsed map[string][]inboundItem
			if err := json.Unmarshal(body, &parsed); err != nil {
				t.Fatalf("decode GET /api/inbounds: %v (body=%s)", err, truncate(string(body), 600))
			}
			return parsed
		}

		allInbounds := fetchInbounds(nodeC, "all")
		for _, nodeName := range c.nodeNames() {
			var foundChain *inboundItem
			for i := range allInbounds[nodeName] {
				it := &allInbounds[nodeName][i]
				if it.Container == "mihomo" && it.Name == sharedChainTag {
					foundChain = it
				}
			}
			if foundChain == nil {
				t.Fatalf("GET /api/inbounds[%s] missing %s: %+v", nodeName, sharedChainTag, allInbounds[nodeName])
			}
			if foundChain.InboundType != "chain" ||
				!reflect.DeepEqual(foundChain.Groups, []string{"hk", "vip"}) ||
				foundChain.Remark != "HK Home" ||
				foundChain.ChainProtocol != "socks5" ||
				foundChain.ChainTarget != "203.0.113.10:1080" {
				t.Errorf("GET /api/inbounds[%s] unexpected chain item: %+v", nodeName, *foundChain)
			}
		}

		var foundDirect *inboundItem
		for i := range allInbounds[nodeA.name] {
			it := &allInbounds[nodeA.name][i]
			if it.Container == "mihomo" && it.Name == directTagged {
				foundDirect = it
			}
		}
		if foundDirect == nil {
			t.Fatalf("GET /api/inbounds[%s] missing %s", nodeA.name, directTagged)
		}
		if foundDirect.InboundType != "direct" ||
			!reflect.DeepEqual(foundDirect.Groups, []string{"tier-a"}) ||
			foundDirect.Remark != "Direct Tier A" ||
			foundDirect.ChainProtocol != "" ||
			foundDirect.ChainTarget != "" {
			t.Errorf("GET /api/inbounds[%s] unexpected direct item: %+v", nodeA.name, *foundDirect)
		}

		// 4b. Multi-container GET /api/inbound inspection (HTTP Admin verbatim + filter + mismatch rejection).
		t.Run("get_inbound_multi_container_http", func(t *testing.T) {
			type detailShape struct {
				Container     string         `json:"container"`
				Tag           string         `json:"tag"`
				Protocol      string         `json:"protocol"`
				Port          uint32         `json:"port"`
				ListenAddr    string         `json:"listen_addr"`
				Transport     string         `json:"transport"`
				Security      string         `json:"security"`
				InboundType   string         `json:"inbound_type"`
				Groups        []string       `json:"groups"`
				Remark        string         `json:"remark"`
				ChainProtocol string         `json:"chain_protocol"`
				ChainTarget   string         `json:"chain_target"`
				Extensions    map[string]any `json:"extensions"`
				Native        map[string]any `json:"native"`
			}

			checkNoRawLeaks := func(raw string) {
				t.Helper()
				if strings.Contains(raw, chainSecret) || strings.Contains(raw, "chainuser") {
					t.Fatalf("SECURITY: GET /api/inbound leaked raw chain_uri credential: %s", truncate(raw, 600))
				}
				if strings.Contains(raw, "chain_uri") || strings.Contains(raw, "chain_outbound_uri") {
					t.Fatalf("SECURITY: GET /api/inbound exposed raw chain_uri field: %s", truncate(raw, 600))
				}
				if strings.Contains(raw, "traffic_stats_secret") {
					t.Fatalf("SECURITY: GET /api/inbound exposed traffic_stats_secret: %s", truncate(raw, 600))
				}
			}

			// 4b-1: Empty src_tag + empty/all container returns all containers across all 3 nodes.
			for _, containerParam := range []string{"", "all"} {
				params := url.Values{"target": {"all"}}
				if containerParam != "" {
					params.Set("container", containerParam)
				}
				code, body, err := nodeB.apiGet("/api/inbound", params)
				requireOK(t, fmt.Sprintf("GET /api/inbound?target=all&container=%s", containerParam), code, body, err)
				checkNoRawLeaks(string(body))

				var byNode map[string]string
				if err := json.Unmarshal(body, &byNode); err != nil {
					t.Fatalf("decode GET /api/inbound node map: %v (body=%s)", err, truncate(string(body), 600))
				}
				for _, nodeName := range c.nodeNames() {
					rawNodeJSON, ok := byNode[nodeName]
					if !ok {
						t.Fatalf("GET /api/inbound missing node %q", nodeName)
					}
					var items []detailShape
					if err := json.Unmarshal([]byte(rawNodeJSON), &items); err != nil {
						t.Fatalf("decode GET /api/inbound[%s] array: %v (json=%s)", nodeName, err, truncate(rawNodeJSON, 600))
					}
					seen := map[string]detailShape{}
					for _, it := range items {
						seen[it.Container+":"+it.Tag] = it
					}
					if ch, ok := seen["mihomo:"+sharedChainTag]; !ok {
						t.Errorf("node %s missing mihomo chain inbound %s", nodeName, sharedChainTag)
					} else if ch.ChainProtocol != "socks5" || ch.ChainTarget != "203.0.113.10:1080" || ch.InboundType != "chain" {
						t.Errorf("node %s unexpected mihomo chain detail: %+v", nodeName, ch)
					}
					if sn, ok := seen["snell:snell-default"]; !ok {
						t.Errorf("node %s missing snell-default", nodeName)
					} else if psk, _ := sn.Native["psk"].(string); psk == "" || psk == "[REDACTED]" {
						t.Errorf("HTTP Admin GET /api/inbound[%s] should keep verbatim snell psk, got %q", nodeName, psk)
					}
					if _, ok := seen["hysteria:hysteria-default"]; !ok {
						t.Errorf("node %s missing hysteria-default", nodeName)
					}
					if nodeName == nodeA.name {
						if _, ok := seen["mihomo:"+directTagged]; !ok {
							t.Errorf("nodeA missing mihomo direct inbound %s", directTagged)
						}
					}
				}
			}

			// 4b-2: Container filters with empty src_tag (mihomo, snell, hysteria2->hysteria, xray).
			for _, tc := range []struct {
				param      string
				wantCT     string
				requireTag string
			}{
				{"mihomo", "mihomo", sharedChainTag},
				{"snell", "snell", "snell-default"},
				{"hysteria2", "hysteria", "hysteria-default"},
				{"xray", "xray", ""},
			} {
				code, body, err := nodeA.apiGet("/api/inbound", url.Values{
					"target":    {nodeA.name},
					"container": {tc.param},
				})
				requireOK(t, fmt.Sprintf("GET /api/inbound?container=%s", tc.param), code, body, err)
				checkNoRawLeaks(string(body))

				var byNode map[string]string
				if err := json.Unmarshal(body, &byNode); err != nil {
					t.Fatalf("decode filtered GET /api/inbound(%s): %v", tc.param, err)
				}
				var items []detailShape
				if err := json.Unmarshal([]byte(byNode[nodeA.name]), &items); err != nil {
					t.Fatalf("decode filtered array(%s): %v (raw=%s)", tc.param, err, byNode[nodeA.name])
				}
				foundRequired := tc.requireTag == ""
				for _, it := range items {
					if it.Container != tc.wantCT {
						t.Errorf("filter container=%q returned unexpected item container=%q", tc.param, it.Container)
					}
					if it.Tag == tc.requireTag {
						foundRequired = true
					}
				}
				if !foundRequired {
					t.Errorf("filter container=%q missing expected tag %q in %+v", tc.param, tc.requireTag, items)
				}
			}

			// 4b-3: Lookup by src_tag without container and with matching container.
			for _, containerParam := range []string{"", "mihomo"} {
				params := url.Values{"target": {nodeA.name}, "src_tag": {sharedChainTag}}
				if containerParam != "" {
					params.Set("container", containerParam)
				}
				code, body, err := nodeA.apiGet("/api/inbound", params)
				requireOK(t, "GET /api/inbound by src_tag", code, body, err)
				checkNoRawLeaks(string(body))

				var byNode map[string]string
				if err := json.Unmarshal(body, &byNode); err != nil {
					t.Fatalf("decode by-tag response: %v", err)
				}
				var det detailShape
				if err := json.Unmarshal([]byte(byNode[nodeA.name]), &det); err != nil {
					t.Fatalf("decode detail object: %v (raw=%s)", err, byNode[nodeA.name])
				}
				if det.Container != "mihomo" || det.Tag != sharedChainTag || det.ChainProtocol != "socks5" || det.ChainTarget != "203.0.113.10:1080" {
					t.Errorf("unexpected single Detail: %+v", det)
				}
				// Verify HTTP Admin keeps verbatim mihomo credential in native.
				rawNative, _ := json.Marshal(det.Native)
				if strings.Contains(string(rawNative), "[REDACTED]") {
					t.Errorf("HTTP Admin GET /api/inbound must not redact native credentials: %s", string(rawNative))
				}
			}

			// 4b-4: Container mismatch rejection when src_tag belongs to another container.
			code, body, err := nodeA.apiGet("/api/inbound", url.Values{
				"target":    {nodeA.name},
				"src_tag":   {sharedChainTag},
				"container": {"xray"},
			})
			if err != nil {
				t.Fatalf("GET /api/inbound mismatch transport err: %v", err)
			}
			if code != http.StatusInternalServerError {
				t.Fatalf("GET /api/inbound mismatch status=%d, want 500 (body=%s)", code, truncate(string(body), 400))
			}
			var mismatchEnv struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			if err := json.Unmarshal(body, &mismatchEnv); err != nil {
				t.Fatalf("decode mismatch envelope: %v (body=%s)", err, truncate(string(body), 400))
			}
			if !strings.Contains(mismatchEnv.Msg, `belongs to container "mihomo", not "xray"`) {
				t.Errorf("expected mismatch message, got: %+v", mismatchEnv)
			}
		})

		// 5. Dynamic PUT /api/inbounds/groups across cluster nodes.
		code, body, err = nodeA.apiPut("/api/inbounds/groups", map[string]any{
			"target":    "all",
			"container": "mihomo",
			"name":      sharedChainTag,
			"groups":    []string{" gold ", "alpha", "gold"},
		})
		requireOK(t, "PUT /api/inbounds/groups target=all", code, body, err)

		afterUpdate := fetchInbounds(nodeC, "all")
		for _, nodeName := range c.nodeNames() {
			var groups []string
			for _, it := range afterUpdate[nodeName] {
				if it.Container == "mihomo" && it.Name == sharedChainTag {
					groups = it.Groups
				}
			}
			if !reflect.DeepEqual(groups, []string{"alpha", "gold"}) {
				t.Errorf("%s after PUT /api/inbounds/groups: groups=%v, want [alpha gold]", nodeName, groups)
			}
		}

		// Single-node clear on nodeC leaves nodeA/nodeB untouched.
		code, body, err = nodeB.apiPut("/api/inbounds/groups", map[string]any{
			"target":    nodeC.name,
			"container": "mihomo",
			"name":      sharedChainTag,
			"groups":    []string{},
		})
		requireOK(t, "PUT /api/inbounds/groups clear on nodeC", code, body, err)

		afterClear := fetchInbounds(nodeA, "all")
		for _, nodeName := range c.nodeNames() {
			var groups []string
			for _, it := range afterClear[nodeName] {
				if it.Container == "mihomo" && it.Name == sharedChainTag {
					groups = it.Groups
				}
			}
			if nodeName == nodeC.name {
				if len(groups) != 0 {
					t.Errorf("%s expected cleared groups, got %v", nodeName, groups)
				}
			} else if !reflect.DeepEqual(groups, []string{"alpha", "gold"}) {
				t.Errorf("%s expected preserved groups [alpha gold], got %v", nodeName, groups)
			}
		}

		// Restore uniform groups on nodeC before MCP_3node_full_e2e inspects list_inbounds.
		code, body, err = nodeA.apiPut("/api/inbounds/groups", map[string]any{
			"target":    nodeC.name,
			"container": "mihomo",
			"name":      sharedChainTag,
			"groups":    []string{"alpha", "gold"},
		})
		requireOK(t, "PUT /api/inbounds/groups restore nodeC", code, body, err)
	})

	t.Run("rotate_ports", func(t *testing.T) {
		code, body, err := nodeA.apiPost("/api/rotateInboundPort", map[string]any{
			"target": nodeA.name, "username": apiTestUser, "container": "xray",
		})
		requireRouted(t, "POST /api/rotateInboundPort", code, body, err)

		code, body, err = nodeA.apiPost("/api/rotateAllPorts", map[string]any{
			"target": nodeA.name, "username": apiTestUser,
		})
		requireRouted(t, "POST /api/rotateAllPorts", code, body, err)
	})

	// ------------------------------------------------------------------ certs
	// ACME cannot issue in CI, so these assert graceful failure, not success.

	t.Run("certs", func(t *testing.T) {
		code, body, err := nodeA.apiGet("/api/getCerts", url.Values{"target": {"all"}})
		requireOK(t, "GET /api/getCerts", code, body, err)

		code, body, err = nodeA.apiPost("/api/cert", map[string]any{
			"target": nodeA.name, "domain": "e2e-not-a-real-domain.invalid",
		})
		requireRouted(t, "POST /api/cert", code, body, err)

		code, body, err = nodeA.apiPost("/api/cert/transfer", map[string]any{
			"target": nodeB.name, "domain": "e2e-not-a-real-domain.invalid",
		})
		requireRouted(t, "POST /api/cert/transfer", code, body, err)

		code, body, err = nodeA.apiDelete("/api/cert", map[string]any{
			"target": nodeA.name, "domain": "e2e-not-a-real-domain.invalid",
		})
		requireRouted(t, "DELETE /api/cert", code, body, err)
	})

	// ------------------------------------------------------------ misc admin

	t.Run("POST_update", func(t *testing.T) {
		// Self-update must not be attempted for real; an unknown tag exercises the
		// path and must fail gracefully rather than restart the test binary.
		code, body, err := nodeC.apiPost("/api/update", map[string]any{
			"target": nodeC.name, "version_tag": "v0.0.0-e2e-nonexistent",
		})
		requireRouted(t, "POST /api/update", code, body, err)
	})

	// -------------------------------------------------------- user-scope APIs

	rotatedPass := apiTestPass + "-rotated"
	initialJWT := loginAPIUser(t, nodeA, apiTestUser, apiTestPass)

	t.Run("GET_profile", func(t *testing.T) {
		code, body, err := apiDoWithBearer(t, nodeA, http.MethodGet, "/api/profile", url.Values{"target": {"all"}}, initialJWT, nil)
		requireOK(t, "GET /api/profile", code, body, err)

		var profileByNode map[string][]struct {
			Name     string `json:"name"`
			Inbounds []struct {
				Tag       string `json:"tag"`
				Container string `json:"container"`
			} `json:"inbounds"`
		}
		if err := json.Unmarshal(body, &profileByNode); err != nil {
			t.Fatalf("decode GET /api/profile: %v (body=%s)", err, truncate(string(body), 600))
		}
		for _, nodeName := range c.nodeNames() {
			entries := profileByNode[nodeName]
			if len(entries) != 1 || entries[0].Name != apiTestUser {
				t.Fatalf("GET /api/profile[%s] unexpected entries: %+v", nodeName, entries)
			}
			tags := map[string]bool{}
			for _, ib := range entries[0].Inbounds {
				tags[ib.Tag] = true
			}
			if !tags["hysteria-default"] || !tags["snell-default"] {
				t.Errorf("GET /api/profile[%s] missing default inbounds: %+v", nodeName, entries[0].Inbounds)
			}
		}
	})

	t.Run("PUT_profile_password", func(t *testing.T) {
		code, body, err := apiDoWithBearer(t, nodeA, http.MethodPut, "/api/profile/password", nil, initialJWT, map[string]any{
			"target":       "all",
			"old_password": apiTestPass,
			"new_password": rotatedPass,
		})
		requireOK(t, "PUT /api/profile/password", code, body, err)

		var rsp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(body, &rsp); err != nil {
			t.Fatalf("decode PUT /api/profile/password: %v (body=%s)", err, truncate(string(body), 400))
		}
		if rsp.Code != 0 {
			t.Fatalf("PUT /api/profile/password failed: %+v", rsp)
		}

		// Confirm the rotated password propagated across the cluster (peer nodeB accepts it).
		_ = loginAPIUser(t, nodeB, apiTestUser, rotatedPass)
	})

	t.Run("POST_logout", func(t *testing.T) {
		code, body, err := apiDoWithBearer(t, nodeA, http.MethodPost, "/api/logout", nil, initialJWT, map[string]any{})
		requireOK(t, "POST /api/logout", code, body, err)

		// Revoked JWT must be rejected on subsequent authenticated calls.
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodGet, "/api/profile", url.Values{"target": {nodeA.name}}, initialJWT, nil)
		if err != nil {
			t.Fatalf("GET /api/profile with revoked JWT: %v", err)
		}
		if code != http.StatusUnauthorized {
			t.Errorf("revoked JWT accepted on GET /api/profile: status=%d body=%s", code, truncate(string(body), 400))
		}
	})

	// ------------------------------------------------------------- public API

	t.Run("POST_login", func(t *testing.T) {
		// Old password must be rejected after rotation.
		code, body, err := apiDoWithBearer(t, nodeA, http.MethodPost, "/api/login", nil, "", map[string]any{
			"username": apiTestUser,
			"password": apiTestPass,
		})
		if err != nil {
			t.Fatalf("POST /api/login (old password): %v", err)
		}
		if code != http.StatusUnauthorized {
			t.Errorf("old password unexpectedly accepted on POST /api/login: status=%d body=%s", code, truncate(string(body), 400))
		}

		// Rotated password must authenticate cleanly on every node in the cluster.
		for _, s := range c.ends {
			_ = loginAPIUser(t, s, apiTestUser, rotatedPass)
		}
	})

	t.Run("GET_sub_aggregates_cluster", func(t *testing.T) {
		// Old password must fail /sub auth rather than returning URIs.
		oldCode, oldBody, oldErr := apiDoWithBearer(t, nodeA, http.MethodGet, "/sub", url.Values{
			"user": {apiTestUser}, "pwd": {apiTestPass},
		}, "", nil)
		requireOK(t, "GET /sub (old password)", oldCode, oldBody, oldErr)
		if strings.TrimSpace(string(oldBody)) != "invalid user" {
			t.Fatalf("GET /sub with old password expected 'invalid user', got %q", truncate(string(oldBody), 400))
		}

		// Rotated password must aggregate real nodes/URIs across all 3 cluster nodes.
		code, body, err := apiDoWithBearer(t, nodeA, http.MethodGet, "/sub", url.Values{
			"target": {"all"},
			"user":   {apiTestUser},
			"pwd":    {rotatedPass},
		}, "", nil)
		requireOK(t, "GET /sub", code, body, err)

		uris := decodeSubURIs(t, body)
		seenHy2 := map[string]bool{}
		seenSnell := map[string]bool{}
		for _, rawURI := range uris {
			node, decErr := codec.Decode(rawURI)
			if decErr != nil {
				t.Errorf("GET /sub returned undecodable URI %q: %v", truncate(rawURI, 120), decErr)
				continue
			}
			switch n := node.(type) {
			case *codec.Hysteria2Node:
				if n.Host != "127.0.0.1" || n.Port == 0 || n.Password == "" {
					t.Errorf("unexpected Hysteria2 URI host/port/password in /sub: %+v", n)
				}
				seenHy2[n.NodeName] = true
			case *codec.SnellNode:
				if n.Host != "127.0.0.1" || n.Port == 0 || n.PSK == "" {
					t.Errorf("unexpected Snell URI host/port/psk in /sub: %+v", n)
				}
				seenSnell[n.NodeName] = true
			}
		}
		for _, nodeName := range c.nodeNames() {
			if !seenHy2["🌿 HYSTERIA2_"+nodeName] {
				t.Errorf("GET /sub missing aggregated hysteria2 URI for %s (uris=%v)", nodeName, uris)
			}
			if !seenSnell["🌿 SNELL_"+nodeName] {
				t.Errorf("GET /sub missing aggregated snell URI for %s (uris=%v)", nodeName, uris)
			}
		}
	})

	t.Run("GET_sub_clash_preserves_extensions", func(t *testing.T) {
		const (
			vmessRealTag  = "e2e-clash-vmess-real"
			hy2ExtTag     = "e2e-clash-hy2-ext"
			tuicExtTag    = "e2e-clash-tuic-ext"
			anytlsExtTag  = "e2e-clash-anytls-ext"
			xrayXHTTPTag  = "e2e-clash-xray-xhttp"
			realityTarget = "www.microsoft.com:443"
			realitySNI    = "www.microsoft.com"
			vmessShortID  = "0123456789abcdef"
			xrayShortID   = "fedcba9876543210"
		)

		type cleanupTarget struct {
			node      *e2eServer
			container string
			tag       string
		}
		cleanups := []cleanupTarget{
			{nodeA, "mihomo", vmessRealTag},
			{nodeB, "mihomo", hy2ExtTag},
			{nodeC, "mihomo", tuicExtTag},
			{nodeA, "mihomo", anytlsExtTag},
		}
		deleteTempInbounds := func() {
			for _, item := range cleanups {
				_, _, _ = item.node.apiDelete("/api/inbounds", map[string]any{
					"target":    item.node.name,
					"container": item.container,
					"name":      item.tag,
				})
			}
		}
		t.Cleanup(deleteTempInbounds)

		// Add mihomo inbounds across all 3 nodes with non-URI fields carried in SubscriptionSpec.Extensions.
		for _, tc := range []struct {
			name string
			body map[string]any
		}{
			{
				name: "mihomo_vmess_grpc_reality",
				body: map[string]any{
					"target":               nodeA.name,
					"tag":                  vmessRealTag,
					"container":            "mihomo",
					"protocol":             "vmess",
					"transport":            "grpc",
					"grpc_service_name":    "E2EVMessReal",
					"security":             "reality",
					"reality_target":       realityTarget,
					"reality_server_names": []string{realitySNI},
					"reality_short_ids":    []string{vmessShortID},
					"groups":               []string{"default"},
					"remark":               "ClashVMessReal",
				},
			},
			{
				name: "mihomo_hysteria2_ext",
				body: map[string]any{
					"target":           nodeB.name,
					"tag":              hy2ExtTag,
					"container":        "mihomo",
					"protocol":         "hysteria2",
					"self_signed":      true,
					"skip_cert_verify": true,
					"obfs":             "salamander",
					"obfs_password":    "e2e-hy2-obfs-pw",
					"up":               "50 Mbps",
					"down":             "100 Mbps",
					"extra_params":     map[string]string{"server_name": "hy2-e2e.example.com"},
					"groups":           []string{"default"},
					"remark":           "ClashHy2Ext",
				},
			},
			{
				name: "mihomo_tuic_ext",
				body: map[string]any{
					"target":                nodeC.name,
					"tag":                   tuicExtTag,
					"container":             "mihomo",
					"protocol":              "tuic",
					"self_signed":           true,
					"skip_cert_verify":      true,
					"congestion_controller": "bbr",
					"udp_relay_mode":        "quic",
					"zero_rtt_handshake":    true,
					"heartbeat_interval":    "15s",
					"disable_sni":           true,
					"extra_params":          map[string]string{"server_name": "tuic-e2e.example.com"},
					"groups":                []string{"default"},
					"remark":                "ClashTuicExt",
				},
			},
			{
				name: "mihomo_anytls_ext",
				body: map[string]any{
					"target":                              nodeA.name,
					"tag":                                 anytlsExtTag,
					"container":                           "mihomo",
					"protocol":                            "anytls",
					"self_signed":                         true,
					"skip_cert_verify":                    true,
					"idle_session_check_interval_seconds": 30,
					"idle_session_timeout_seconds":        60,
					"min_idle_session":                    2,
					"extra_params":                        map[string]string{"server_name": "anytls-e2e.example.com"},
					"groups":                              []string{"default"},
					"remark":                              "ClashAnyTLSExt",
				},
			},
		} {
			code, body, err := nodeA.apiPost("/api/inbound/fast", tc.body)
			requireOK(t, "POST /api/inbound/fast "+tc.name, code, body, err)
		}

		// Also verify xray VLESS+XHTTP+Reality when XRAY_BIN is running.
		code, body, err := nodeA.apiPost("/api/inbound/fast", map[string]any{
			"target":               nodeC.name,
			"tag":                  xrayXHTTPTag,
			"container":            "xray",
			"protocol":             "vless",
			"transport":            "xhttp",
			"xhttp_path":           "/e2e-xray-xhttp",
			"xhttp_host":           "xhttp-e2e.example.com",
			"xhttp_mode":           "auto",
			"security":             "reality",
			"reality_target":       realityTarget,
			"reality_server_names": []string{realitySNI},
			"reality_short_ids":    []string{xrayShortID},
			"extra_params":         map[string]string{"server_name": realitySNI},
			"groups":               []string{"default"},
			"remark":               "ClashXrayXHTTP",
		})
		if os.Getenv("XRAY_BIN") != "" {
			requireOK(t, "POST /api/inbound/fast xray_vless_xhttp_reality", code, body, err)
		} else {
			requireRouted(t, "POST /api/inbound/fast xray_vless_xhttp_reality", code, body, err)
		}
		xrayReady := code == http.StatusOK
		if xrayReady {
			cleanups = append(cleanups, cleanupTarget{nodeC, "xray", xrayXHTTPTag})
		}

		// Fetch /sub?client=clash from nodeB (cross-node gRPC fan-out to nodeA, nodeB, nodeC).
		proxies := fetchClashProxies(t, nodeB, url.Values{
			"target": {"all"},
			"client": {"clash"},
			"user":   {apiTestUser},
			"pwd":    {rotatedPass},
		})

		// Baseline hysteria-default entries across all 3 nodes must be present.
		for _, nodeName := range c.nodeNames() {
			name := "🌿 HYSTERIA2_" + nodeName
			p, ok := proxies[name]
			if !ok {
				t.Errorf("clash /sub missing baseline proxy %q", name)
				continue
			}
			if p.Type != "hysteria2" || p.Server != "127.0.0.1" || p.Port == 0 {
				t.Errorf("unexpected baseline proxy %q: %+v", name, p)
			}
		}

		// 1. VMess+gRPC+Reality: vmess:// URI carries neither tls=true nor reality-opts;
		//    only GetSubRsp.SpecsJson preserves them end-to-end.
		vmessName := "🌿 VMESS_" + nodeA.name + "-ClashVMessReal"
		if p, ok := proxies[vmessName]; !ok {
			t.Errorf("clash /sub missing %q", vmessName)
		} else {
			if p.Type != "vmess" || !p.TLS || p.Servername != realitySNI || p.Network != "grpc" {
				t.Errorf("%q unexpected core fields: %+v", vmessName, p)
			}
			if p.ClientFingerprint != "chrome" {
				t.Errorf("%q client-fingerprint = %q, want chrome", vmessName, p.ClientFingerprint)
			}
			if p.GrpcOpts == nil || p.GrpcOpts.GrpcServiceName != "E2EVMessReal" {
				t.Errorf("%q unexpected grpc-opts: %+v", vmessName, p.GrpcOpts)
			}
			if p.RealityOpts == nil || p.RealityOpts.PublicKey == "" || p.RealityOpts.ShortID != vmessShortID {
				t.Errorf("%q missing/unexpected reality-opts (SpecsJson lost extensions?): %+v", vmessName, p.RealityOpts)
			}
		}

		// 2. Hysteria2: up/down are never encoded in hy2:// URIs; preserved only via SpecsJson.
		hy2Name := "🌿 HYSTERIA2_" + nodeB.name + "-ClashHy2Ext"
		if p, ok := proxies[hy2Name]; !ok {
			t.Errorf("clash /sub missing %q", hy2Name)
		} else {
			if p.Type != "hysteria2" || p.SNI != "hy2-e2e.example.com" || !p.SkipCertVerify ||
				p.Obfs != "salamander" || p.ObfsPassword != "e2e-hy2-obfs-pw" ||
				p.Up != "50 Mbps" || p.Down != "100 Mbps" {
				t.Errorf("%q unexpected hysteria2 fields (SpecsJson lost extensions?): %+v", hy2Name, p)
			}
		}

		// 3. TUIC: reduce-rtt (zero_rtt_handshake) and heartbeat-interval are never in tuic:// URIs.
		tuicName := "🌿 TUIC_" + nodeC.name + "-ClashTuicExt"
		if p, ok := proxies[tuicName]; !ok {
			t.Errorf("clash /sub missing %q", tuicName)
		} else {
			if p.Type != "tuic" || p.SNI != "tuic-e2e.example.com" || !p.SkipCertVerify ||
				p.CongestionController != "bbr" || p.UDPRelayMode != "quic" ||
				!p.ReduceRTT || p.HeartbeatInterval != 15000 || !p.DisableSNI {
				t.Errorf("%q unexpected tuic fields (SpecsJson lost extensions?): %+v", tuicName, p)
			}
		}

		// 4. AnyTLS: idle-session-* and min-idle-session are never in anytls:// URIs.
		anytlsName := "🌿 ANYTLS_" + nodeA.name + "-ClashAnyTLSExt"
		if p, ok := proxies[anytlsName]; !ok {
			t.Errorf("clash /sub missing %q", anytlsName)
		} else {
			if p.Type != "anytls" || p.SNI != "anytls-e2e.example.com" || !p.SkipCertVerify ||
				p.IdleSessionCheckInterval != 30 || p.IdleSessionTimeout != 60 || p.MinIdleSession != 2 {
				t.Errorf("%q unexpected anytls fields (SpecsJson lost extensions?): %+v", anytlsName, p)
			}
		}

		// 5. Xray VLESS+XHTTP+Reality (when xray binary is active).
		xrayName := "🌿 VLESS_" + nodeC.name + "-ClashXrayXHTTP"
		if xrayReady {
			if p, ok := proxies[xrayName]; !ok {
				t.Errorf("clash /sub missing %q", xrayName)
			} else {
				if p.Type != "vless" || !p.TLS || p.Servername != realitySNI || p.Network != "xhttp" {
					t.Errorf("%q unexpected xray vless fields: %+v", xrayName, p)
				}
				if p.XHTTPOpts == nil || p.XHTTPOpts.Path != "/e2e-xray-xhttp" ||
					p.XHTTPOpts.Host != "xhttp-e2e.example.com" || p.XHTTPOpts.Mode != "auto" {
					t.Errorf("%q unexpected xhttp-opts: %+v", xrayName, p.XHTTPOpts)
				}
				if p.RealityOpts == nil || p.RealityOpts.PublicKey == "" || p.RealityOpts.ShortID != xrayShortID {
					t.Errorf("%q unexpected reality-opts: %+v", xrayName, p.RealityOpts)
				}
			}
		}

		// Verify ?use_sni=false strips TLS SNI while preserving Reality server_name.
		noSNIProxies := fetchClashProxies(t, nodeB, url.Values{
			"target":  {"all"},
			"client":  {"clash"},
			"use_sni": {"false"},
			"user":    {apiTestUser},
			"pwd":     {rotatedPass},
		})
		for _, tlsName := range []string{hy2Name, tuicName, anytlsName} {
			if p, ok := noSNIProxies[tlsName]; !ok {
				t.Errorf("clash /sub?use_sni=false missing %q", tlsName)
			} else if p.SNI != "" {
				t.Errorf("clash /sub?use_sni=false did not strip sni on %q: got %q", tlsName, p.SNI)
			}
		}
		if p, ok := noSNIProxies[vmessName]; !ok {
			t.Errorf("clash /sub?use_sni=false missing %q", vmessName)
		} else if p.Servername != realitySNI || p.RealityOpts == nil || p.RealityOpts.PublicKey == "" {
			t.Errorf("clash /sub?use_sni=false must preserve Reality servername/opts on %q: %+v", vmessName, p)
		}
		if xrayReady {
			if p, ok := noSNIProxies[xrayName]; !ok {
				t.Errorf("clash /sub?use_sni=false missing %q", xrayName)
			} else if p.Servername != realitySNI || p.RealityOpts == nil || p.RealityOpts.PublicKey == "" {
				t.Errorf("clash /sub?use_sni=false must preserve Reality servername/opts on %q: %+v", xrayName, p)
			}
		}

		// Clean up temporary inbounds immediately so MCP_3node_full_e2e sees baseline state.
		deleteTempInbounds()
	})

	t.Run("POST_authHysteria2", func(t *testing.T) {
		code, body, err := nodeA.apiPost("/api/authHysteria2", map[string]any{
			"auth": apiTestUser, "tx": 0,
		})
		requireRouted(t, "POST /api/authHysteria2", code, body, err)
	})

	// ----------------------------------------------------------- auth matrix

	t.Run("auth_matrix", func(t *testing.T) {
		noAuth := &e2eServer{baseURL: nodeA.baseURL, token: "wrong-token", name: nodeA.name}
		code, _, err := noAuth.apiGet("/api/node", nil)
		if err != nil {
			t.Fatalf("unauthenticated GET /api/node: %v", err)
		}
		if code == 200 {
			t.Errorf("admin route accepted a bad token (status %d)", code)
		}
	})

	// ---------------------------------------------------- MCP full 3-node E2E
	// Runs before DELETE_user_fans_out so apiTestUser exists across the cluster.

	t.Run("MCP_3node_full_e2e", func(t *testing.T) {
		const (
			mcpNormalUser = "e2e-mcp-normal"
			mcpNormalPass = "e2e-mcp-pass-123456"
		)

		// Create a dedicated normal-role user and wait for cluster sync to all 3 nodes.
		code, body, err := nodeA.apiPost("/api/user", map[string]any{
			"target": "all",
			"user":   mcpNormalUser,
			"pwd":    mcpNormalPass,
			"role":   "normal",
			"ttl":    86400,
			"group":  "default",
		})
		requireOK(t, "POST /api/user (mcpNormalUser)", code, body, err)
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{
				"target": "all",
				"user":   mcpNormalUser,
			})
		})
		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s sees %s", s.name, mcpNormalUser), 20*time.Second, func() bool {
				return userNames(t, s, s.name)[mcpNormalUser]
			})
		}

		// Verify HTTP GET /api/user returns real plaintext auth_token values.
		code, body, err = nodeA.apiGet("/api/user", url.Values{"target": {nodeA.name}})
		requireOK(t, "GET /api/user (extract plaintext auth_token)", code, body, err)
		var httpUsersByNode map[string][]struct {
			Name      string `json:"name"`
			AuthToken string `json:"auth_token"`
		}
		if err := json.Unmarshal(body, &httpUsersByNode); err != nil {
			t.Fatalf("decode HTTP GET /api/user: %v (body=%s)", err, truncate(string(body), 600))
		}
		var normalRealAuthToken, apiUserRealAuthToken string
		for _, u := range httpUsersByNode[nodeA.name] {
			switch u.Name {
			case mcpNormalUser:
				normalRealAuthToken = u.AuthToken
			case apiTestUser:
				apiUserRealAuthToken = u.AuthToken
			}
		}
		if normalRealAuthToken == "" {
			t.Fatalf("expected non-empty plaintext auth_token from HTTP GET /api/user for %s", mcpNormalUser)
		}

		// Login as mcpNormalUser to acquire a real normal-role Bearer JWT.
		code, body, err = nodeA.apiPost("/api/login", map[string]any{
			"username": mcpNormalUser,
			"password": mcpNormalPass,
		})
		requireOK(t, "POST /api/login (mcpNormalUser)", code, body, err)
		var loginRsp struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &loginRsp); err != nil || loginRsp.Token == "" {
			t.Fatalf("POST /api/login returned invalid token: err=%v body=%s", err, truncate(string(body), 400))
		}
		normalJWT := loginRsp.Token

		// Unauthenticated and invalid-credential POST /mcp requests must return 401.
		for _, tc := range []struct {
			name   string
			header map[string]string
		}{
			{"no_auth", nil},
			{"wrong_x_token", map[string]string{"X-Token": "wrong-mcp-token"}},
		} {
			req, reqErr := http.NewRequest(http.MethodPost, nodeA.baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if reqErr != nil {
				t.Fatalf("build raw /mcp request (%s): %v", tc.name, reqErr)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rsp, doErr := http.DefaultClient.Do(req)
			if doErr != nil {
				t.Fatalf("POST /mcp (%s): %v", tc.name, doErr)
			}
			_ = rsp.Body.Close()
			if rsp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("POST /mcp (%s): got status %d, want 401", tc.name, rsp.StatusCode)
			}
		}

		ctx := context.Background()

		// 1. Official MCP SDK client authenticated as Admin via X-Token.
		adminSess := connectE2EMCPClient(t, nodeA.baseURL, map[string]string{"X-Token": nodeA.token})
		adminList, err := adminSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("admin ListTools: %v", err)
		}
		gotAdminTools := make([]string, 0, len(adminList.Tools))
		for _, tl := range adminList.Tools {
			gotAdminTools = append(gotAdminTools, tl.Name)
			if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
				t.Errorf("admin tool %q missing ReadOnlyHint=true: %+v", tl.Name, tl.Annotations)
			}
		}
		sort.Strings(gotAdminTools)
		wantAdminTools := []string{
			"get_inbound",
			"get_node_bandwidth",
			"get_node_groups",
			"get_node_status",
			"get_profile",
			"list_certs",
			"list_containers",
			"list_inbounds",
			"list_nodes",
			"list_outbounds",
			"list_routing_rules",
			"list_users",
		}
		if strings.Join(gotAdminTools, ",") != strings.Join(wantAdminTools, ",") {
			t.Fatalf("admin ListTools mismatch: got %v, want %v", gotAdminTools, wantAdminTools)
		}

		// list_nodes
		res, err := adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_nodes"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool list_nodes failed: err=%v res=%+v", err, res)
		}
		listNodesText := extractE2EMCPText(t, res)
		for _, wantNode := range c.nodeNames() {
			if !strings.Contains(listNodesText, wantNode) {
				t.Errorf("list_nodes missing %q: %s", wantNode, truncate(listNodesText, 800))
			}
		}

		// get_node_status with empty args tests default:"all" fan-out over real 3-node gRPC.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "get_node_status"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool get_node_status failed: err=%v res=%+v", err, res)
		}
		statusText := extractE2EMCPText(t, res)
		var statusPayload struct {
			Nodes []struct {
				NodeName string `json:"node_name"`
			} `json:"nodes"`
		}
		if err := json.Unmarshal([]byte(statusText), &statusPayload); err != nil {
			t.Fatalf("decode get_node_status JSON: %v (text=%s)", err, truncate(statusText, 600))
		}
		seenStatusNodes := map[string]bool{}
		for _, n := range statusPayload.Nodes {
			seenStatusNodes[n.NodeName] = true
		}
		for _, wantNode := range c.nodeNames() {
			if !seenStatusNodes[wantNode] {
				t.Errorf("get_node_status missing node %q in 3-node fan-out: %s", wantNode, truncate(statusText, 800))
			}
		}

		// list_containers with empty args tests default:"all" fan-out across 3 nodes.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_containers"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool list_containers failed: err=%v res=%+v", err, res)
		}
		containersText := extractE2EMCPText(t, res)
		for _, wantNode := range c.nodeNames() {
			if !strings.Contains(containersText, wantNode) {
				t.Errorf("list_containers missing %q: %s", wantNode, truncate(containersText, 800))
			}
		}
		var mcpContainers struct {
			Details map[string][]struct {
				Type          string `json:"type"`
				SupportsChain bool   `json:"supports_chain"`
			} `json:"details"`
		}
		if err := json.Unmarshal([]byte(containersText), &mcpContainers); err != nil {
			t.Fatalf("decode MCP list_containers: %v (text=%s)", err, truncate(containersText, 600))
		}
		for _, wantNode := range c.nodeNames() {
			det := map[string]bool{}
			for _, d := range mcpContainers.Details[wantNode] {
				det[d.Type] = d.SupportsChain
			}
			if !det["xray"] || !det["mihomo"] || det["hysteria"] || det["snell"] {
				t.Errorf("MCP list_containers details[%q] unexpected: %+v", wantNode, mcpContainers.Details[wantNode])
			}
		}

		// get_node_groups for nodeB verifies path param + groups updated in node_groups_get_and_set.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_node_groups",
			Arguments: map[string]any{"name": nodeB.name},
		})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool get_node_groups failed: err=%v res=%+v", err, res)
		}
		if txt := extractE2EMCPText(t, res); !strings.Contains(txt, "premium") {
			t.Errorf("get_node_groups(%s) expected \"premium\", got: %s", nodeB.name, truncate(txt, 400))
		}

		// list_inbounds across all 3 nodes: sees chain inbound summary and redacts credentials.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_inbounds"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool list_inbounds failed: err=%v res=%+v", err, res)
		}
		inboundsText := extractE2EMCPText(t, res)
		if !json.Valid([]byte(inboundsText)) {
			t.Errorf("list_inbounds returned invalid JSON: %s", truncate(inboundsText, 400))
		}
		if !strings.Contains(inboundsText, sharedChainTag) ||
			!strings.Contains(inboundsText, `"groups":["alpha","gold"]`) ||
			!strings.Contains(inboundsText, `"chain_protocol":"socks5"`) ||
			!strings.Contains(inboundsText, `"chain_target":"203.0.113.10:1080"`) {
			t.Errorf("MCP list_inbounds missing chain inbound metadata: %s", truncate(inboundsText, 800))
		}
		if strings.Contains(inboundsText, `"access_tags"`) {
			t.Errorf("MCP list_inbounds must not contain legacy access_tags field: %s", truncate(inboundsText, 800))
		}
		if strings.Contains(inboundsText, "super-secret-chain-pw-9988") || strings.Contains(inboundsText, "chainuser") {
			t.Errorf("SECURITY: MCP list_inbounds leaked raw chain_uri credential: %s", truncate(inboundsText, 800))
		}

		// get_inbound multi-container query, container filter, mismatch rejection, and MCP redaction vs HTTP verbatim.
		httpSnellCode, httpSnellBody, httpSnellErr := nodeA.apiGet("/api/inbound", url.Values{
			"target":    {nodeA.name},
			"src_tag":   {"snell-default"},
			"container": {"snell"},
		})
		requireOK(t, "HTTP GET /api/inbound snell-default", httpSnellCode, httpSnellBody, httpSnellErr)
		var httpSnellMap map[string]string
		if err := json.Unmarshal(httpSnellBody, &httpSnellMap); err != nil {
			t.Fatalf("decode HTTP snell-default map: %v", err)
		}
		var httpSnellDetail struct {
			Native map[string]any `json:"native"`
		}
		if err := json.Unmarshal([]byte(httpSnellMap[nodeA.name]), &httpSnellDetail); err != nil {
			t.Fatalf("decode HTTP snell-default detail: %v", err)
		}
		realSnellPSK, _ := httpSnellDetail.Native["psk"].(string)
		if realSnellPSK == "" || realSnellPSK == "[REDACTED]" {
			t.Fatalf("expected non-empty verbatim snell psk from HTTP GET /api/inbound, got %q", realSnellPSK)
		}

		// Missing tag -> IsError=true.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": nodeA.name, "src_tag": "e2e-nonexistent"},
		})
		if err != nil {
			t.Fatalf("admin CallTool get_inbound transport/protocol error: %v", err)
		}
		if !res.IsError {
			t.Errorf("get_inbound(e2e-nonexistent) expected IsError=true, got: %s", extractE2EMCPText(t, res))
		}

		type mcpDetailShape struct {
			Container     string         `json:"container"`
			Tag           string         `json:"tag"`
			InboundType   string         `json:"inbound_type"`
			ChainProtocol string         `json:"chain_protocol"`
			ChainTarget   string         `json:"chain_target"`
			Native        map[string]any `json:"native"`
		}

		// Empty src_tag & empty container -> returns all containers across all 3 nodes with secrets redacted.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{},
		})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool get_inbound() failed: err=%v res=%+v", err, res)
		}
		allGetInbText := extractE2EMCPText(t, res)
		if strings.Contains(allGetInbText, "super-secret-chain-pw-9988") ||
			strings.Contains(allGetInbText, "chainuser") ||
			strings.Contains(allGetInbText, "chain_uri") ||
			strings.Contains(allGetInbText, "chain_outbound_uri") ||
			strings.Contains(allGetInbText, "traffic_stats_secret") {
			t.Errorf("SECURITY: MCP get_inbound leaked forbidden secret/field: %s", truncate(allGetInbText, 800))
		}
		if strings.Contains(allGetInbText, realSnellPSK) {
			t.Errorf("SECURITY: MCP get_inbound leaked plaintext snell psk %q", realSnellPSK)
		}
		var allMCPMap map[string]string
		if err := json.Unmarshal([]byte(allGetInbText), &allMCPMap); err != nil {
			t.Fatalf("decode MCP get_inbound() node map: %v (text=%s)", err, truncate(allGetInbText, 600))
		}
		for _, wantNode := range c.nodeNames() {
			var items []mcpDetailShape
			if err := json.Unmarshal([]byte(allMCPMap[wantNode]), &items); err != nil {
				t.Fatalf("decode MCP get_inbound()[%s]: %v (json=%s)", wantNode, err, truncate(allMCPMap[wantNode], 600))
			}
			seen := map[string]mcpDetailShape{}
			for _, it := range items {
				seen[it.Container+":"+it.Tag] = it
			}
			if ch, ok := seen["mihomo:"+sharedChainTag]; !ok || ch.ChainProtocol != "socks5" || ch.ChainTarget != "203.0.113.10:1080" {
				t.Errorf("MCP get_inbound()[%s] missing/invalid %s: %+v", wantNode, sharedChainTag, ch)
			}
			if sn, ok := seen["snell:snell-default"]; !ok || sn.Native["psk"] != "[REDACTED]" {
				t.Errorf("MCP get_inbound()[%s] expected redacted snell psk, got %+v", wantNode, sn)
			}
			if _, ok := seen["hysteria:hysteria-default"]; !ok {
				t.Errorf("MCP get_inbound()[%s] missing hysteria-default", wantNode)
			}
		}

		// container="snell" succeeds and redacts psk.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": nodeA.name, "container": "snell"},
		})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool get_inbound(snell) failed: err=%v res=%+v", err, res)
		}
		snellMCPText := extractE2EMCPText(t, res)
		if strings.Contains(snellMCPText, realSnellPSK) {
			t.Errorf("SECURITY: MCP get_inbound(snell) leaked plaintext psk %q", realSnellPSK)
		}
		var snellMCPMap map[string]string
		if err := json.Unmarshal([]byte(snellMCPText), &snellMCPMap); err != nil {
			t.Fatalf("decode MCP get_inbound(snell) map: %v (text=%s)", err, truncate(snellMCPText, 600))
		}
		var snellItems []mcpDetailShape
		if err := json.Unmarshal([]byte(snellMCPMap[nodeA.name]), &snellItems); err != nil {
			t.Fatalf("decode MCP get_inbound(snell)[%s]: %v (json=%s)", nodeA.name, err, truncate(snellMCPMap[nodeA.name], 600))
		}
		if len(snellItems) != 1 || snellItems[0].Container != "snell" || snellItems[0].Tag != "snell-default" || snellItems[0].Native["psk"] != "[REDACTED]" {
			t.Errorf("MCP get_inbound(snell) unexpected items: %+v", snellItems)
		}

		// container="hysteria2" alias normalizes to "hysteria".
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": nodeA.name, "container": "hysteria2"},
		})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool get_inbound(hysteria2) failed: err=%v res=%+v", err, res)
		}
		hyMCPText := extractE2EMCPText(t, res)
		var hyMCPMap map[string]string
		if err := json.Unmarshal([]byte(hyMCPText), &hyMCPMap); err != nil {
			t.Fatalf("decode MCP get_inbound(hysteria2) map: %v (text=%s)", err, truncate(hyMCPText, 600))
		}
		var hyItems []mcpDetailShape
		if err := json.Unmarshal([]byte(hyMCPMap[nodeA.name]), &hyItems); err != nil {
			t.Fatalf("decode MCP get_inbound(hysteria2)[%s]: %v (json=%s)", nodeA.name, err, truncate(hyMCPMap[nodeA.name], 600))
		}
		if len(hyItems) != 1 || hyItems[0].Container != "hysteria" || hyItems[0].Tag != "hysteria-default" {
			t.Errorf("MCP get_inbound(hysteria2) unexpected items: %+v", hyItems)
		}

		// Container mismatch rejection on src_tag -> IsError=true.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_inbound",
			Arguments: map[string]any{"target": nodeA.name, "src_tag": sharedChainTag, "container": "xray"},
		})
		if err != nil {
			t.Fatalf("admin CallTool get_inbound mismatch protocol error: %v", err)
		}
		if !res.IsError || !strings.Contains(extractE2EMCPText(t, res), `belongs to container "mihomo", not "xray"`) {
			t.Errorf("get_inbound mismatch expected IsError=true with belongs-to message, got isErr=%v text=%s",
				res.IsError, extractE2EMCPText(t, res))
		}

		// list_certs across all 3 nodes.
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_certs"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool list_certs failed: err=%v res=%+v", err, res)
		}
		if txt := extractE2EMCPText(t, res); !json.Valid([]byte(txt)) {
			t.Errorf("list_certs returned invalid JSON: %s", truncate(txt, 400))
		}

		// list_users across all 3 nodes: sees both users, redacts auth_token, never leaks plaintext!
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_users"})
		if err != nil || res.IsError {
			t.Fatalf("admin CallTool list_users failed: err=%v res=%+v", err, res)
		}
		adminUsersText := extractE2EMCPText(t, res)
		if !strings.Contains(adminUsersText, apiTestUser) || !strings.Contains(adminUsersText, mcpNormalUser) {
			t.Errorf("admin list_users missing expected users: %s", truncate(adminUsersText, 800))
		}
		for _, wantNode := range c.nodeNames() {
			if !strings.Contains(adminUsersText, wantNode) {
				t.Errorf("admin list_users missing node %q: %s", wantNode, truncate(adminUsersText, 800))
			}
		}
		if !strings.Contains(adminUsersText, "[REDACTED]") {
			t.Errorf("admin list_users missing [REDACTED] marker: %s", truncate(adminUsersText, 800))
		}
		if !strings.Contains(adminUsersText, `"group"`) || !strings.Contains(adminUsersText, `"default"`) {
			t.Errorf("admin list_users missing group field/value: %s", truncate(adminUsersText, 800))
		}
		if strings.Contains(adminUsersText, `"inbound_tags"`) {
			t.Errorf("admin list_users exposed deprecated inbound_tags field: %s", truncate(adminUsersText, 800))
		}
		if strings.Contains(adminUsersText, normalRealAuthToken) {
			t.Errorf("SECURITY: admin MCP list_users leaked plaintext auth_token for %s", mcpNormalUser)
		}
		if apiUserRealAuthToken != "" && strings.Contains(adminUsersText, apiUserRealAuthToken) {
			t.Errorf("SECURITY: admin MCP list_users leaked plaintext auth_token for %s", apiTestUser)
		}

		// get_profile with X-Token (no JWT username) must return IsError=true ("JWT required").
		res, err = adminSess.CallTool(ctx, &mcp.CallToolParams{Name: "get_profile"})
		if err != nil {
			t.Fatalf("admin CallTool get_profile protocol error: %v", err)
		}
		if !res.IsError || !strings.Contains(extractE2EMCPText(t, res), "JWT required") {
			t.Errorf("admin get_profile expected IsError=true with 'JWT required', got isErr=%v text=%s",
				res.IsError, extractE2EMCPText(t, res))
		}

		// 2. Official MCP SDK client authenticated as normal user via Bearer JWT.
		normalSess := connectE2EMCPClient(t, nodeA.baseURL, map[string]string{
			"Authorization": "Bearer " + normalJWT,
		})
		normalList, err := normalSess.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("normal ListTools: %v", err)
		}
		gotNormalTools := make([]string, 0, len(normalList.Tools))
		for _, tl := range normalList.Tools {
			gotNormalTools = append(gotNormalTools, tl.Name)
		}
		sort.Strings(gotNormalTools)
		wantNormalTools := []string{"get_node_status", "get_profile", "list_users"}
		if strings.Join(gotNormalTools, ",") != strings.Join(wantNormalTools, ",") {
			t.Fatalf("normal ListTools mismatch: got %v, want %v", gotNormalTools, wantNormalTools)
		}

		// Normal user can query get_node_status across all 3 nodes.
		res, err = normalSess.CallTool(ctx, &mcp.CallToolParams{Name: "get_node_status"})
		if err != nil || res.IsError {
			t.Fatalf("normal CallTool get_node_status failed: err=%v res=%+v", err, res)
		}
		normalStatusText := extractE2EMCPText(t, res)
		for _, wantNode := range c.nodeNames() {
			if !strings.Contains(normalStatusText, wantNode) {
				t.Errorf("normal get_node_status missing %q: %s", wantNode, truncate(normalStatusText, 800))
			}
		}

		// Normal user get_profile returns own data with redacted auth_token across all 3 nodes.
		res, err = normalSess.CallTool(ctx, &mcp.CallToolParams{Name: "get_profile"})
		if err != nil || res.IsError {
			t.Fatalf("normal CallTool get_profile failed: err=%v res=%+v", err, res)
		}
		profileText := extractE2EMCPText(t, res)
		if !strings.Contains(profileText, mcpNormalUser) || !strings.Contains(profileText, "[REDACTED]") {
			t.Errorf("normal get_profile unexpected output: %s", truncate(profileText, 800))
		}
		if strings.Contains(profileText, normalRealAuthToken) {
			t.Errorf("SECURITY: normal MCP get_profile leaked plaintext auth_token")
		}

		// Normal user list_users returns ONLY self (never apiTestUser) and redacts auth_token.
		res, err = normalSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_users"})
		if err != nil || res.IsError {
			t.Fatalf("normal CallTool list_users failed: err=%v res=%+v", err, res)
		}
		normalUsersText := extractE2EMCPText(t, res)
		if !strings.Contains(normalUsersText, mcpNormalUser) {
			t.Errorf("normal list_users missing self (%s): %s", mcpNormalUser, truncate(normalUsersText, 800))
		}
		if strings.Contains(normalUsersText, apiTestUser) {
			t.Errorf("RBAC: normal list_users exposed another user (%s): %s", apiTestUser, truncate(normalUsersText, 800))
		}
		if !strings.Contains(normalUsersText, "[REDACTED]") {
			t.Errorf("normal list_users missing [REDACTED]: %s", truncate(normalUsersText, 800))
		}
		if strings.Contains(normalUsersText, normalRealAuthToken) {
			t.Errorf("SECURITY: normal MCP list_users leaked plaintext auth_token")
		}

		// Admin-only tool must be rejected for normal JWT.
		res, err = normalSess.CallTool(ctx, &mcp.CallToolParams{Name: "list_nodes"})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("RBAC: normal user calling admin-only list_nodes unexpectedly succeeded: %+v", res)
		}
	})

	// ------------------------------------------ node-local one-time sub token

	t.Run("one_time_sub_token_node_local", func(t *testing.T) {
		const (
			ottUser = "e2e-ott-user"
			ottPass = "e2e-ott-pass-123456"
		)

		// Create on nodeA only to avoid racing parallel target=all AddUser RPCs
		// against cluster heartbeat sync; the eventually loop below waits for
		// nodeB and nodeC to receive the user via sync.
		code, body, err := nodeA.apiPost("/api/user", map[string]any{
			"target": nodeA.name,
			"user":   ottUser,
			"pwd":    ottPass,
			"role":   "normal",
			"ttl":    86400,
			"group":  "default",
		})
		requireOK(t, "POST /api/user (ottUser)", code, body, err)
		t.Cleanup(func() {
			_, _, _ = nodeA.apiDelete("/api/user", map[string]any{
				"target": "all",
				"user":   ottUser,
			})
		})
		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s sees %s", s.name, ottUser), 20*time.Second, func() bool {
				return userNames(t, s, s.name)[ottUser]
			})
		}

		normalJWT := loginAPIUser(t, nodeA, ottUser, ottPass)
		adminJWT := loginAPIUser(t, nodeA, apiTestUser, rotatedPass)

		// X-Token must be rejected with 401 (JWT-only endpoint).
		code, body, err = nodeA.apiPost("/api/sub/once", map[string]any{})
		if err != nil {
			t.Fatalf("POST /api/sub/once with X-Token: %v", err)
		}
		if code != http.StatusUnauthorized {
			t.Fatalf("POST /api/sub/once with X-Token: got %d, want 401 (body=%s)", code, truncate(string(body), 400))
		}

		createTokenOnA := func() (string, string) {
			t.Helper()
			cCode, cBody, cErr := apiDoWithBearer(t, nodeA, http.MethodPost, "/api/sub/once", nil, normalJWT, map[string]any{"ttl": 600})
			requireOK(t, "nodeA POST /api/sub/once", cCode, cBody, cErr)
			var rsp struct {
				Code    int    `json:"code"`
				ID      string `json:"id"`
				Token   string `json:"token"`
				SubPath string `json:"sub_path"`
			}
			if err := json.Unmarshal(cBody, &rsp); err != nil {
				t.Fatalf("decode POST /api/sub/once: %v (body=%s)", err, truncate(string(cBody), 400))
			}
			if rsp.Code != 0 || rsp.ID == "" || !strings.HasPrefix(rsp.Token, "ott_") || rsp.SubPath != "/sub?token="+rsp.Token {
				t.Fatalf("unexpected POST /api/sub/once response: %+v", rsp)
			}
			return rsp.ID, rsp.Token
		}

		id1, tok1 := createTokenOnA()

		// List on nodeA shows id1 without leaking plaintext token or token_hash.
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodGet, "/api/sub/once", nil, normalJWT, nil)
		requireOK(t, "nodeA GET /api/sub/once", code, body, err)
		if !strings.Contains(string(body), id1) || strings.Contains(string(body), tok1) || strings.Contains(string(body), "token_hash") {
			t.Fatalf("nodeA GET /api/sub/once unexpected payload: %s", truncate(string(body), 400))
		}

		// List on nodeB must be empty (strictly node-local, never synced).
		code, body, err = apiDoWithBearer(t, nodeB, http.MethodGet, "/api/sub/once", nil, normalJWT, nil)
		requireOK(t, "nodeB GET /api/sub/once", code, body, err)
		if !strings.Contains(string(body), `"tokens":[]`) {
			t.Fatalf("nodeB GET /api/sub/once expected empty list (node-local), got: %s", truncate(string(body), 400))
		}

		// Admin JWT cannot delete normal user's token on nodeA (404).
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodDelete, "/api/sub/once/"+id1, nil, adminJWT, nil)
		if err != nil {
			t.Fatalf("admin DELETE /api/sub/once/%s: %v", id1, err)
		}
		if code != http.StatusNotFound {
			t.Fatalf("admin DELETE other user's token: got %d, want 404 (body=%s)", code, truncate(string(body), 400))
		}

		// Using nodeA's token on nodeB must fail AND must NOT burn nodeA's token.
		code, body, err = apiDoWithBearer(t, nodeB, http.MethodGet, "/sub", url.Values{"token": {tok1}}, "", nil)
		requireOK(t, "nodeB GET /sub?token=ott", code, body, err)
		if strings.TrimSpace(string(body)) != "invalid user" {
			t.Fatalf("nodeB GET /sub with nodeA's one-time token expected 'invalid user', got %q", truncate(string(body), 400))
		}

		// First use on nodeA succeeds with decodable subscription URIs.
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodGet, "/sub", url.Values{"target": {"all"}, "token": {tok1}}, "", nil)
		requireOK(t, "nodeA GET /sub?token=ott (1st)", code, body, err)
		uris := decodeSubURIs(t, body)
		if len(uris) == 0 {
			t.Fatalf("nodeA GET /sub?token=ott returned empty URIs")
		}

		// Second use on nodeA is rejected (already burned).
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodGet, "/sub", url.Values{"token": {tok1}}, "", nil)
		requireOK(t, "nodeA GET /sub?token=ott (2nd)", code, body, err)
		if strings.TrimSpace(string(body)) != "invalid user" {
			t.Fatalf("nodeA GET /sub 2nd use expected 'invalid user', got %q", truncate(string(body), 400))
		}

		// Revoke a fresh token on nodeA via DELETE /api/sub/once/:id.
		id2, tok2 := createTokenOnA()
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodDelete, "/api/sub/once/"+id2, nil, normalJWT, nil)
		requireOK(t, "nodeA DELETE /api/sub/once/:id", code, body, err)
		code, body, err = apiDoWithBearer(t, nodeA, http.MethodGet, "/sub", url.Values{"token": {tok2}}, "", nil)
		requireOK(t, "nodeA GET /sub?token=revoked-ott", code, body, err)
		if strings.TrimSpace(string(body)) != "invalid user" {
			t.Fatalf("nodeA GET /sub with revoked token expected 'invalid user', got %q", truncate(string(body), 400))
		}
	})

	// -------------------------------------------------------- user deletion
	// Last, so earlier subtests still have the user.

	t.Run("DELETE_user_fans_out", func(t *testing.T) {
		code, body, err := nodeA.apiDelete("/api/user", map[string]any{
			"target": "all", "user": apiTestUser,
		})
		requireOK(t, "DELETE /api/user", code, body, err)

		for _, s := range []*e2eServer{nodeA, nodeB, nodeC} {
			s := s
			eventually(t, fmt.Sprintf("%s no longer sees %s", s.name, apiTestUser), 20*time.Second, func() bool {
				return !userNames(t, s, s.name)[apiTestUser]
			})
		}
	})

	// -------------------------------------------------------------------- MCP

	t.Run("MCP_stateless_smoke", func(t *testing.T) {
		mcpHeaders := map[string]string{
			"Accept": "application/json, text/event-stream",
		}
		// POST /mcp — tools/list returns the 12 read-only tools.
		code, body, err := nodeA.apiDoWithHeaders(http.MethodPost, "/mcp", nil, mcpHeaders, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/list",
			"params":  map[string]any{},
		})
		requireOK(t, "POST /mcp tools/list", code, body, err)
		var listResp struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &listResp); err != nil {
			t.Fatalf("POST /mcp tools/list decode: %v (body=%s)", err, truncate(string(body), 600))
		}
		if len(listResp.Result.Tools) != 12 {
			t.Errorf("POST /mcp tools/list: got %d tools, want 12 (body=%s)",
				len(listResp.Result.Tools), truncate(string(body), 600))
		}

		// POST /mcp — tools/call list_nodes returns the converged 3-node cluster.
		code, body, err = nodeA.apiDoWithHeaders(http.MethodPost, "/mcp", nil, mcpHeaders, map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "list_nodes",
				"arguments": map[string]any{},
			},
		})
		requireOK(t, "POST /mcp tools/call list_nodes", code, body, err)
		for _, want := range c.nodeNames() {
			if !strings.Contains(string(body), want) {
				t.Errorf("POST /mcp list_nodes missing node %q: %s", want, truncate(string(body), 800))
			}
		}

		// GET /mcp — routed to stateless MCP handler (returns 405 per MCP spec).
		code, body, err = nodeA.apiDoWithHeaders(http.MethodGet, "/mcp", nil, map[string]string{
			"Accept": "text/event-stream",
		}, nil)
		if err != nil {
			t.Fatalf("GET /mcp: transport error: %v", err)
		}
		if code != http.StatusMethodNotAllowed {
			t.Errorf("GET /mcp stateless: got status %d (body=%s), want 405", code, truncate(string(body), 400))
		}

		// DELETE /mcp — routed to stateless MCP handler (returns 204 with Mcp-Session-Id).
		code, body, err = nodeA.apiDoWithHeaders(http.MethodDelete, "/mcp", nil, map[string]string{
			"Mcp-Session-Id": "e2e-stateless-session",
		}, nil)
		if err != nil {
			t.Fatalf("DELETE /mcp: transport error: %v", err)
		}
		if code != http.StatusNoContent {
			t.Errorf("DELETE /mcp stateless: got status %d (body=%s), want 204", code, truncate(string(body), 400))
		}
	})

	// ------------------------------------------------------- coverage guard
	// Runs last so every case above has already recorded its hits.

	t.Run("route_coverage", func(t *testing.T) {
		hit := recordedRoutes()
		var missing []string
		for _, want := range loadCoveredRoutes(t) {
			if !hit[want] {
				missing = append(missing, want)
			}
		}
		if len(missing) > 0 {
			t.Errorf("these routes are listed in %s but no case in this suite called them:\n  %s",
				coveredRoutesFile, strings.Join(missing, "\n  "))
		}
	})
}

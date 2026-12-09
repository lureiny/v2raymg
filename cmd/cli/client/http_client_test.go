package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// --- setAuthHeader tests ---

func TestSetAuthHeader_BearerToken(t *testing.T) {
	req, _ := http.NewRequest("GET", "/", nil)
	setAuthHeader(req, "Bearer eyJhbGciOiJIUzI1NiJ9.test.sig")
	if got := req.Header.Get("Authorization"); got != "Bearer eyJhbGciOiJIUzI1NiJ9.test.sig" {
		t.Fatalf("expected Authorization header, got %q", got)
	}
	if got := req.Header.Get("X-Token"); got != "" {
		t.Fatalf("expected no X-Token header, got %q", got)
	}
}

func TestSetAuthHeader_StaticToken(t *testing.T) {
	req, _ := http.NewRequest("GET", "/", nil)
	setAuthHeader(req, "my-static-token")
	if got := req.Header.Get("X-Token"); got != "my-static-token" {
		t.Fatalf("expected X-Token header, got %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("expected no Authorization header, got %q", got)
	}
}

func TestSetAuthHeader_EmptyToken(t *testing.T) {
	req, _ := http.NewRequest("GET", "/", nil)
	setAuthHeader(req, "")
	if got := req.Header.Get("X-Token"); got != "" {
		t.Fatalf("expected no X-Token header, got %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("expected no Authorization header, got %q", got)
	}
}

// --- RotateInboundPort request body tests ---

func TestRotateInboundPort_SendsContainerAndInbound(t *testing.T) {
	var capturedBody map[string]interface{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"port":12345}`))
	}))
	defer srv.Close()

	RotateInboundPort(srv.URL, "Bearer jwt", "", "", "xray", "vless-tcp", 0)

	if capturedBody["container"] != "xray" {
		t.Fatalf("expected container=xray, got %v", capturedBody["container"])
	}
	if capturedBody["inbound"] != "vless-tcp" {
		t.Fatalf("expected inbound=vless-tcp, got %v", capturedBody["inbound"])
	}
	if _, ok := capturedBody["username"]; ok {
		t.Fatal("expected no username when not set")
	}
}

func TestRotateInboundPort_SendsTarget(t *testing.T) {
	var capturedBody map[string]interface{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"port":12345}`))
	}))
	defer srv.Close()

	RotateInboundPort(srv.URL, "Bearer jwt", "node-2", "alice", "xray", "vless-tcp", 0)

	if capturedBody["target"] != "node-2" {
		t.Fatalf("expected target=node-2, got %v", capturedBody["target"])
	}
	if capturedBody["username"] != "alice" {
		t.Fatalf("expected username=alice, got %v", capturedBody["username"])
	}
}

// --- RotateAllPorts request body tests ---

func TestRotateAllPorts_EmptyBodyWhenNoUsername(t *testing.T) {
	var capturedBody map[string]interface{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0}`))
	}))
	defer srv.Close()

	RotateAllPorts(srv.URL, "Bearer jwt", "", "")

	if _, ok := capturedBody["username"]; ok {
		t.Fatal("expected no username field when not specified")
	}
}

func TestRotateAllPorts_SendsTarget(t *testing.T) {
	var capturedBody map[string]interface{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0}`))
	}))
	defer srv.Close()

	RotateAllPorts(srv.URL, "Bearer jwt", "node-3", "bob")

	if capturedBody["target"] != "node-3" {
		t.Fatalf("expected target=node-3, got %v", capturedBody["target"])
	}
	if capturedBody["username"] != "bob" {
		t.Fatalf("expected username=bob, got %v", capturedBody["username"])
	}
}

// --- Logout request tests ---

func TestLogout_SendsBearerTokenAndPOST(t *testing.T) {
	var captured struct {
		method string
		path   string
		auth   string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path
		captured.auth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	Logout(srv.URL, "Bearer testjwt")

	if captured.method != "POST" {
		t.Fatalf("expected POST, got %s", captured.method)
	}
	if captured.path != "/api/logout" {
		t.Fatalf("expected /api/logout, got %s", captured.path)
	}
	if captured.auth != "Bearer testjwt" {
		t.Fatalf("expected Authorization header, got %q", captured.auth)
	}
}

// --- Profile request tests ---

func TestProfile_SendsGETWithBearerToken(t *testing.T) {
	var captured struct {
		method string
		path   string
		auth   string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path
		captured.auth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"node-a":[{"name":"alice","role":"normal","auth_token":"tok-1","traffic_limit":1024,"traffic_used_uplink":10,"traffic_used_downlink":20,"inbounds":[{"node":"node-a","tag":"vless-tcp","container":"xray","port":443}]}]}`))
	}))
	defer srv.Close()

	result, err := Profile(srv.URL, "Bearer testjwt")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured.method != "GET" {
		t.Fatalf("expected GET, got %s", captured.method)
	}
	if captured.path != "/api/profile" {
		t.Fatalf("expected /api/profile, got %s", captured.path)
	}
	if captured.auth != "Bearer testjwt" {
		t.Fatalf("expected Authorization header, got %q", captured.auth)
	}
	if !strings.Contains(result, `"vless-tcp"`) {
		t.Fatalf("expected profile JSON body, got %q", result)
	}
}

// --- SetUserRole request tests ---

func TestSetUserRole_SendsCorrectRequest(t *testing.T) {
	var captured struct {
		method string
		path   string
		token  string
		body   map[string]interface{}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path
		captured.token = r.Header.Get("X-Token")
		json.NewDecoder(r.Body).Decode(&captured.body)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	SetUserRole(srv.URL, "admin-token", "", "bob", "admin")

	if captured.method != "PUT" {
		t.Fatalf("expected PUT, got %s", captured.method)
	}
	if captured.path != "/api/user/bob/role" {
		t.Fatalf("expected /api/user/bob/role, got %s", captured.path)
	}
	if captured.token != "admin-token" {
		t.Fatalf("expected X-Token=admin-token, got %q", captured.token)
	}
	if captured.body["role"] != "admin" {
		t.Fatalf("expected role=admin in body, got %v", captured.body["role"])
	}
}

// --- SetUserBandwidth request tests ---

func TestSetUserBandwidth_SendsCorrectRequest(t *testing.T) {
	var captured struct {
		method string
		path   string
		body   map[string]interface{}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&captured.body)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	up := int64(1000000)
	down := int64(500000)
	SetUserBandwidth(srv.URL, "my-token", "node1", "alice", &up, &down)

	if captured.method != "PUT" {
		t.Fatalf("expected PUT, got %s", captured.method)
	}
	if captured.path != "/api/user/alice/bandwidth" {
		t.Fatalf("expected /api/user/alice/bandwidth, got %s", captured.path)
	}
	if captured.body["upload_bps"] != float64(1000000) {
		t.Fatalf("expected upload_bps=1000000, got %v", captured.body["upload_bps"])
	}
	if captured.body["download_bps"] != float64(500000) {
		t.Fatalf("expected download_bps=500000, got %v", captured.body["download_bps"])
	}
	if captured.body["target"] != "node1" {
		t.Fatalf("expected target=node1, got %v", captured.body["target"])
	}
}

func TestSetUserBandwidth_OmitsNilFields(t *testing.T) {
	var captured struct {
		body map[string]interface{}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&captured.body)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	up := int64(1000000)
	SetUserBandwidth(srv.URL, "my-token", "", "alice", &up, nil)

	if _, ok := captured.body["download_bps"]; ok {
		t.Fatalf("expected download_bps to be absent, got %v", captured.body["download_bps"])
	}
	if captured.body["upload_bps"] != float64(1000000) {
		t.Fatalf("expected upload_bps=1000000, got %v", captured.body["upload_bps"])
	}
}

// --- SetUserClientLimit request tests ---

func TestSetUserClientLimit_SendsCorrectRequest(t *testing.T) {
	var captured struct {
		method string
		path   string
		body   map[string]interface{}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&captured.body)
		w.WriteHeader(200)
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	recycleDelay, drain := 60, 2
	SetUserClientLimit(srv.URL, "my-token", "", "bob", 3, &recycleDelay, &drain)

	if captured.method != "PUT" {
		t.Fatalf("expected PUT, got %s", captured.method)
	}
	if captured.path != "/api/user/bob/client-limit" {
		t.Fatalf("expected /api/user/bob/client-limit, got %s", captured.path)
	}
	if captured.body["max_clients"] != float64(3) {
		t.Fatalf("expected max_clients=3, got %v", captured.body["max_clients"])
	}
	if captured.body["recycle_delay_sec"] != float64(60) {
		t.Fatalf("expected recycle_delay_sec=60, got %v", captured.body["recycle_delay_sec"])
	}
	if captured.body["drain_sec"] != float64(2) {
		t.Fatalf("expected drain_sec=2, got %v", captured.body["drain_sec"])
	}
}

func TestListNode_Unauthorized_ReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte("Unauthorized"))
	}))
	defer srv.Close()

	_, err := ListNode(srv.URL, "bad-token")
	if err == nil {
		t.Fatal("expected error")
	}
	if got := err.Error(); got != "HTTP 401: Unauthorized" {
		t.Fatalf("expected clear HTTP error, got %q", got)
	}
}

func TestListCert_Forbidden_ReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("Admin only"))
	}))
	defer srv.Close()

	_, err := ListCert(srv.URL, "normal-jwt", "all")
	if err == nil {
		t.Fatal("expected error")
	}
	if got := err.Error(); got != "HTTP 403: Admin only" {
		t.Fatalf("expected clear HTTP error, got %q", got)
	}
}

// TestGetStatus_ServerError_ReturnsHTTPError covers finding #3: a 5xx response
// must be returned as an error, not printed as a successful result.
func TestGetStatus_ServerError_ReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	_, err := GetStatus(srv.URL, "tok", "")
	if err == nil {
		t.Fatal("expected an error on HTTP 500, got nil (4xx/5xx treated as success)")
	}
	if got := err.Error(); got != "HTTP 500: boom" {
		t.Fatalf("expected 'HTTP 500: boom', got %q", got)
	}
}

func TestChainAndIsolationHTTPClientPayloads(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	// FastAddInbound omits empty chain fields and sends populated ones.
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{Protocol: "vless"}); err != nil {
		t.Fatalf("FastAddInbound direct: %v", err)
	}
	for _, k := range []string{"inbound_type", "chain_uri", "groups", "remark"} {
		if _, exists := lastBody[k]; exists {
			t.Fatalf("expected empty %q omitted, got %+v", k, lastBody)
		}
	}

	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Protocol:    "vless",
		InboundType: "chain",
		ChainURI:    "socks5://1.2.3.4:1080",
		Groups:      []string{"hk", "vip"},
		Remark:      "HK",
	}); err != nil {
		t.Fatalf("FastAddInbound chain: %v", err)
	}
	if lastBody["inbound_type"] != "chain" || lastBody["chain_uri"] != "socks5://1.2.3.4:1080" || lastBody["remark"] != "HK" || !reflect.DeepEqual(lastBody["groups"], []any{"hk", "vip"}) {
		t.Fatalf("unexpected FastAddInbound body: %+v", lastBody)
	}

	// SetInboundGroups sends PUT /api/inbounds/groups with non-nil [] for empty clear and preserves non-empty groups.
	if _, err := SetInboundGroups(srv.URL, "tok", "node-a", "mihomo", "hy2", nil); err != nil {
		t.Fatalf("SetInboundGroups clear: %v", err)
	}
	if lastMethod != http.MethodPut || lastPath != "/api/inbounds/groups" || !reflect.DeepEqual(lastBody["groups"], []any{}) {
		t.Fatalf("unexpected SetInboundGroups clear call: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	if _, err := SetInboundGroups(srv.URL, "tok", "node-a", "mihomo", "hy2", []string{"vip", "hk"}); err != nil {
		t.Fatalf("SetInboundGroups non-empty: %v", err)
	}
	if lastMethod != http.MethodPut || lastPath != "/api/inbounds/groups" || !reflect.DeepEqual(lastBody["groups"], []any{"vip", "hk"}) {
		t.Fatalf("unexpected SetInboundGroups non-empty call: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	// AddUser & UpdateUser group semantics (set vs empty preserve on update; no inbound_tags field).
	if _, err := AddUser(srv.URL, "tok", "", "alice", "pw", 0, 0, "", "hk", 0, 0, 0, 0, 0); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	if lastBody["group"] != "hk" {
		t.Fatalf("AddUser expected group=hk, got %+v", lastBody)
	}
	if _, hasLegacy := lastBody["inbound_tags"]; hasLegacy {
		t.Fatalf("unexpected legacy inbound_tags in AddUser payload: %+v", lastBody)
	}

	if _, err := UpdateUser(srv.URL, "tok", "", "alice", "", 0, 0, "", 0, 0, 0, 0, 0, ""); err != nil {
		t.Fatalf("UpdateUser empty group: %v", err)
	}
	if lastBody["group"] != "" {
		t.Fatalf("UpdateUser expected empty group string, got %+v", lastBody)
	}
	if _, hasLegacy := lastBody["inbound_tags"]; hasLegacy {
		t.Fatalf("unexpected legacy inbound_tags in UpdateUser payload: %+v", lastBody)
	}

	if _, err := UpdateUser(srv.URL, "tok", "", "alice", "", 0, 0, "", 0, 0, 0, 0, 0, "vip"); err != nil {
		t.Fatalf("UpdateUser set group: %v", err)
	}
	if lastBody["group"] != "vip" {
		t.Fatalf("UpdateUser expected group=vip, got %+v", lastBody)
	}
	if _, hasLegacy := lastBody["inbound_tags"]; hasLegacy {
		t.Fatalf("unexpected legacy inbound_tags in UpdateUser payload: %+v", lastBody)
	}
}

// --- GetInBound / ListContainers / SetContainerEnabled tests ---

func TestGetInBound_QueryParams(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values
	var capturedXToken, capturedAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		capturedXToken = r.Header.Get("X-Token")
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"node1":"[]"}`))
	}))
	defer srv.Close()

	// Without containerType: omits container query param.
	got, err := GetInBound(srv.URL, "static-tok", "node-1", "vless-1", "   ")
	if err != nil {
		t.Fatalf("GetInBound without container: %v", err)
	}
	if got != `{"node1":"[]"}` {
		t.Fatalf("unexpected body: %q", got)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/inbound" {
		t.Fatalf("unexpected request %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "node-1" || capturedQuery.Get("src_tag") != "vless-1" {
		t.Fatalf("unexpected query params: %v", capturedQuery)
	}
	if capturedQuery.Has("container") {
		t.Fatalf("expected container param omitted when empty/whitespace, got %v", capturedQuery)
	}
	if capturedXToken != "static-tok" || capturedAuth != "" {
		t.Fatalf("unexpected headers X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// With containerType: trims whitespace and includes container param.
	_, err = GetInBound(srv.URL, "Bearer jwt-tok", "all", "", "  mihomo  ")
	if err != nil {
		t.Fatalf("GetInBound with container: %v", err)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Get("src_tag") != "" || capturedQuery.Get("container") != "mihomo" {
		t.Fatalf("unexpected query params with container: %v", capturedQuery)
	}
	if capturedAuth != "Bearer jwt-tok" || capturedXToken != "" {
		t.Fatalf("unexpected headers X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// Non-2xx propagates error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("mismatch"))
	}))
	defer errSrv.Close()
	if _, err := GetInBound(errSrv.URL, "tok", "node-1", "tag", "xray"); err == nil || !strings.Contains(err.Error(), "HTTP 500: mismatch") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
}

func TestListContainers_QueryParams(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values
	var capturedXToken, capturedAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		capturedXToken = r.Header.Get("X-Token")
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"nodes":{"node1":["xray"]},"failed":{}}`))
	}))
	defer srv.Close()

	// Empty target defaults to "all", includeDisabled=false.
	got, err := ListContainers(srv.URL, "tok", "", false)
	if err != nil {
		t.Fatalf("ListContainers default: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty response")
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/containers" {
		t.Fatalf("unexpected request %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Get("include_disabled") != "false" {
		t.Fatalf("unexpected query params: %v", capturedQuery)
	}
	if capturedXToken != "tok" || capturedAuth != "" {
		t.Fatalf("unexpected headers X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// Explicit target and includeDisabled=true.
	_, err = ListContainers(srv.URL, "Bearer jwt", " node-2 ", true)
	if err != nil {
		t.Fatalf("ListContainers includeDisabled=true: %v", err)
	}
	if capturedQuery.Get("target") != "node-2" || capturedQuery.Get("include_disabled") != "true" {
		t.Fatalf("unexpected query params for includeDisabled=true: %v", capturedQuery)
	}
	if capturedAuth != "Bearer jwt" || capturedXToken != "" {
		t.Fatalf("unexpected headers X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// Non-2xx propagates error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Admin only"))
	}))
	defer errSrv.Close()
	if _, err := ListContainers(errSrv.URL, "tok", "all", false); err == nil || !strings.Contains(err.Error(), "HTTP 403: Admin only") {
		t.Fatalf("expected HTTP 403 error, got %v", err)
	}
}

func TestSetContainerEnabled_Requests(t *testing.T) {
	var hits int
	var capturedMethod, capturedEscapedPath, capturedContentType string
	var capturedXToken, capturedAuth string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		capturedMethod = r.Method
		capturedEscapedPath = r.URL.EscapedPath()
		capturedContentType = r.Header.Get("Content-Type")
		capturedXToken = r.Header.Get("X-Token")
		capturedAuth = r.Header.Get("Authorization")
		capturedBody = nil
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"nodes":{"node1":{"type":"mihomo","enabled":true}},"failed":{}}`))
	}))
	defer srv.Close()

	// Empty or whitespace containerType is rejected before any HTTP call.
	for _, blank := range []string{"", "   "} {
		if _, err := SetContainerEnabled(srv.URL, "tok", "node1", blank, true, nil); err == nil {
			t.Fatalf("expected error for blank containerType %q", blank)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on blank containerType, got %d", hits)
	}

	// Disable without target or config.
	if _, err := SetContainerEnabled(srv.URL, "admin-tok", "", "xray", false, nil); err != nil {
		t.Fatalf("SetContainerEnabled disable: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/containers/xray" {
		t.Fatalf("unexpected method/path: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedContentType != "application/json" || capturedXToken != "admin-tok" || capturedAuth != "" {
		t.Fatalf("unexpected headers Content-Type=%q X-Token=%q Authorization=%q", capturedContentType, capturedXToken, capturedAuth)
	}
	if capturedBody["enabled"] != false {
		t.Fatalf("expected enabled=false, got %v", capturedBody["enabled"])
	}
	if _, ok := capturedBody["target"]; ok {
		t.Fatalf("expected target omitted when empty, got %+v", capturedBody)
	}
	if _, ok := capturedBody["config"]; ok {
		t.Fatalf("expected config omitted when nil, got %+v", capturedBody)
	}

	// Enable with target and non-empty config.
	cfg := map[string]any{"log_level": "debug", "port": 10080}
	if _, err := SetContainerEnabled(srv.URL, "Bearer jwt-tok", " node-a ", " mihomo ", true, cfg); err != nil {
		t.Fatalf("SetContainerEnabled enable with config: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/containers/mihomo" {
		t.Fatalf("unexpected method/path: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedAuth != "Bearer jwt-tok" || capturedXToken != "" {
		t.Fatalf("unexpected auth headers X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}
	if capturedBody["target"] != "node-a" || capturedBody["enabled"] != true {
		t.Fatalf("unexpected body: %+v", capturedBody)
	}
	gotCfg, ok := capturedBody["config"].(map[string]any)
	if !ok || gotCfg["log_level"] != "debug" || gotCfg["port"] != float64(10080) {
		t.Fatalf("unexpected config in body: %+v", capturedBody["config"])
	}

	// Empty config map omits "config" field.
	if _, err := SetContainerEnabled(srv.URL, "tok", "node-b", "snell", true, map[string]any{}); err != nil {
		t.Fatalf("SetContainerEnabled empty config map: %v", err)
	}
	if _, ok := capturedBody["config"]; ok {
		t.Fatalf("expected empty config map omitted, got %+v", capturedBody)
	}

	// Special characters in containerType are path-escaped.
	if _, err := SetContainerEnabled(srv.URL, "tok", "", "custom/v2 beta", true, nil); err != nil {
		t.Fatalf("SetContainerEnabled escaped path: %v", err)
	}
	if capturedEscapedPath != "/api/containers/custom%2Fv2%20beta" {
		t.Fatalf("expected escaped path /api/containers/custom%%2Fv2%%20beta, got %q", capturedEscapedPath)
	}

	// Non-2xx propagates error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("unknown container"))
	}))
	defer errSrv.Close()
	if _, err := SetContainerEnabled(errSrv.URL, "tok", "", "bad", false, nil); err == nil || !strings.Contains(err.Error(), "HTTP 500: unknown container") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
}

func TestChainRelayHTTPClientPayloads(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	// FastAddInbound sends chain_target when set and omits chain_uri.
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Target:   "entry-a",
		Protocol: "vless",
		ChainTarget: &ChainTargetSpec{
			Node:         "exit-b",
			Container:    "hysteria",
			Inbound:      "hysteria-default",
			HostOverride: "relay.example.com",
		},
	}); err != nil {
		t.Fatalf("FastAddInbound chain_target: %v", err)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/inbound/fast" {
		t.Fatalf("unexpected route: %s %s", lastMethod, lastPath)
	}
	if _, exists := lastBody["chain_uri"]; exists {
		t.Fatalf("expected chain_uri omitted when ChainTarget is set, got %+v", lastBody)
	}
	wantTarget := map[string]any{
		"node":          "exit-b",
		"container":     "hysteria",
		"inbound":       "hysteria-default",
		"host_override": "relay.example.com",
	}
	if !reflect.DeepEqual(lastBody["chain_target"], wantTarget) {
		t.Fatalf("unexpected chain_target payload: %+v, want %+v", lastBody["chain_target"], wantTarget)
	}

	// DeleteInboundByName omits force when false and sets force=true when true.
	if _, err := DeleteInboundByName(srv.URL, "tok", "exit-b", "snell", "snell-direct", false); err != nil {
		t.Fatalf("DeleteInboundByName force=false: %v", err)
	}
	if lastMethod != http.MethodDelete || lastPath != "/api/inbounds" {
		t.Fatalf("unexpected DeleteInboundByName route: %s %s", lastMethod, lastPath)
	}
	if _, exists := lastBody["force"]; exists {
		t.Fatalf("expected force omitted when false, got %+v", lastBody)
	}

	if _, err := DeleteInboundByName(srv.URL, "tok", "exit-b", "snell", "snell-direct", true); err != nil {
		t.Fatalf("DeleteInboundByName force=true: %v", err)
	}
	if lastBody["force"] != true || lastBody["container"] != "snell" || lastBody["name"] != "snell-direct" {
		t.Fatalf("expected force=true in DeleteInboundByName body, got %+v", lastBody)
	}
}

func TestFastAddInbound_OmitsEmptyDefaultsAndSendsCertExtraParams(t *testing.T) {
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	// Empty Stream/InboundType/Transport are omitted; hysteria2/tuic never get forced stream="tcp".
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Container:  "mihomo",
		Protocol:   "hysteria2",
		SelfSigned: true,
	}); err != nil {
		t.Fatalf("FastAddInbound hysteria2: %v", err)
	}
	for _, k := range []string{"stream", "transport", "inbound_type", "extra_params"} {
		if _, exists := lastBody[k]; exists {
			t.Fatalf("expected %q omitted when empty, got %+v", k, lastBody)
		}
	}
	if lastBody["self_signed"] != true {
		t.Fatalf("expected self_signed=true, got %+v", lastBody["self_signed"])
	}

	// CertFile/KeyFile and ExtraParams merge cleanly without mutating caller map.
	callerExtra := map[string]string{"password": "pw", "utls_fingerprint": "chrome"}
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Container:   "xray",
		Protocol:    "trojan",
		Transport:   "grpc",
		CertFile:    "/etc/ssl/cert.pem",
		KeyFile:     "/etc/ssl/key.pem",
		ExtraParams: callerExtra,
	}); err != nil {
		t.Fatalf("FastAddInbound explicit cert + extra_params: %v", err)
	}
	if lastBody["transport"] != "grpc" {
		t.Fatalf("expected transport=grpc, got %v", lastBody["transport"])
	}
	wantExtra := map[string]any{
		"password":         "pw",
		"utls_fingerprint": "chrome",
		"cert_file":        "/etc/ssl/cert.pem",
		"key_file":         "/etc/ssl/key.pem",
	}
	if !reflect.DeepEqual(lastBody["extra_params"], wantExtra) {
		t.Fatalf("unexpected extra_params: %+v, want %+v", lastBody["extra_params"], wantExtra)
	}
	if len(callerExtra) != 2 {
		t.Fatalf("caller ExtraParams mutated: %+v", callerExtra)
	}
}

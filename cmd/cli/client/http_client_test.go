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

	// DeleteInboundByName omits force and delete_outbound when false and sets them when true.
	if _, err := DeleteInboundByName(srv.URL, "tok", "exit-b", "snell", "snell-direct", false, false); err != nil {
		t.Fatalf("DeleteInboundByName force=false: %v", err)
	}
	if lastMethod != http.MethodDelete || lastPath != "/api/inbounds" {
		t.Fatalf("unexpected DeleteInboundByName route: %s %s", lastMethod, lastPath)
	}
	if _, exists := lastBody["force"]; exists {
		t.Fatalf("expected force omitted when false, got %+v", lastBody)
	}
	if _, exists := lastBody["delete_outbound"]; exists {
		t.Fatalf("expected delete_outbound omitted when false, got %+v", lastBody)
	}

	if _, err := DeleteInboundByName(srv.URL, "tok", "exit-b", "snell", "snell-direct", true, true); err != nil {
		t.Fatalf("DeleteInboundByName force=true delete_outbound=true: %v", err)
	}
	if lastBody["force"] != true || lastBody["delete_outbound"] != true || lastBody["container"] != "snell" || lastBody["name"] != "snell-direct" {
		t.Fatalf("expected force=true and delete_outbound=true in DeleteInboundByName body, got %+v", lastBody)
	}

	// FastAddInbound sends outbound_tag when set and omits when empty.
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Target:      "entry-a",
		Protocol:    "vless",
		OutboundTag: "hk-exit",
	}); err != nil {
		t.Fatalf("FastAddInbound outbound_tag: %v", err)
	}
	if lastBody["outbound_tag"] != "hk-exit" {
		t.Fatalf("expected outbound_tag=hk-exit, got %+v", lastBody)
	}
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Target:   "entry-a",
		Protocol: "vless",
	}); err != nil {
		t.Fatalf("FastAddInbound direct: %v", err)
	}
	if _, exists := lastBody["outbound_tag"]; exists {
		t.Fatalf("expected outbound_tag omitted when empty, got %+v", lastBody)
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

// --- ListOutbounds / AddOutbound / UpdateOutbound / DeleteOutbound tests ---

func TestListOutbounds_QueryParamsAndErrors(t *testing.T) {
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
		_, _ = w.Write([]byte(`{"nodes":{"node1":[{"tag":"ob1","container":"xray","protocol":"socks5","target":"1.2.3.4:1080"}]},"failed":{}}`))
	}))
	defer srv.Close()

	// Empty target defaults to "all", empty container is omitted.
	got, err := ListOutbounds(srv.URL, "admin-tok", "  ", "  ")
	if err != nil {
		t.Fatalf("ListOutbounds default: %v", err)
	}
	if !strings.Contains(got, `"ob1"`) {
		t.Fatalf("unexpected response body: %q", got)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/outbounds" {
		t.Fatalf("unexpected route: %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Has("container") {
		t.Fatalf("unexpected default query params: %v", capturedQuery)
	}
	if capturedXToken != "admin-tok" || capturedAuth != "" {
		t.Fatalf("unexpected headers: X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// Explicit target and container are trimmed and sent.
	if _, err := ListOutbounds(srv.URL, "Bearer jwt", " node-2 ", " mihomo "); err != nil {
		t.Fatalf("ListOutbounds filtered: %v", err)
	}
	if capturedQuery.Get("target") != "node-2" || capturedQuery.Get("container") != "mihomo" {
		t.Fatalf("unexpected filtered query params: %v", capturedQuery)
	}
	if capturedAuth != "Bearer jwt" || capturedXToken != "" {
		t.Fatalf("unexpected headers: X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// Non-2xx returns HTTP error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":400,"msg":"unsupported container"}`))
	}))
	defer errSrv.Close()
	if _, err := ListOutbounds(errSrv.URL, "tok", "all", "hysteria"); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 error, got %v", err)
	}
}

func TestAddUpdateDeleteOutbound_RequestsAndValidation(t *testing.T) {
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
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	// Client-side validation rejects invalid requests without making HTTP calls.
	if _, err := AddOutbound(srv.URL, "tok", nil); err == nil {
		t.Fatal("expected error for nil request")
	}
	if _, err := AddOutbound(srv.URL, "tok", &OutboundRequest{Container: " ", Tag: "ob1", URI: "socks5://1.2.3.4:1080"}); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("expected container required error, got %v", err)
	}
	if _, err := AddOutbound(srv.URL, "tok", &OutboundRequest{Container: "xray", Tag: "  ", URI: "socks5://1.2.3.4:1080"}); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("expected tag required error, got %v", err)
	}
	if _, err := AddOutbound(srv.URL, "tok", &OutboundRequest{
		Container:   "xray",
		Tag:         "ob1",
		URI:         "socks5://u:supersecret@1.2.3.4:1080",
		ChainTarget: &ChainTargetPayload{Node: "exit", Container: "xray", Inbound: "in1"},
	}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("expected mutual exclusion error without leaking URI, got %v", err)
	}
	if _, err := UpdateOutbound(srv.URL, "tok", &OutboundRequest{
		Container:   "mihomo",
		Tag:         "ob1",
		URI:         "socks5://1.2.3.4:1080",
		ChainTarget: &ChainTargetPayload{NodeID: "id-1", Container: "snell", Inbound: "snell-default"},
	}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutual exclusion error on update, got %v", err)
	}
	if _, err := AddOutbound(srv.URL, "tok", &OutboundRequest{
		Container: "xray",
		Tag:       "ob1",
	}); err == nil || !strings.Contains(err.Error(), "either uri or chain_target") {
		t.Fatalf("expected uri-or-chain_target error on add, got %v", err)
	}
	if _, err := UpdateOutbound(srv.URL, "tok", &OutboundRequest{
		Container: "mihomo",
		Tag:       "ob1",
		URI:       "   ",
	}); err == nil || !strings.Contains(err.Error(), "either uri or chain_target") {
		t.Fatalf("expected uri-or-chain_target error on update, got %v", err)
	}
	if _, err := DeleteOutbound(srv.URL, "tok", "n1", " ", "ob1"); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("expected container required error on delete, got %v", err)
	}
	if _, err := DeleteOutbound(srv.URL, "tok", "n1", "xray", " "); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("expected tag required error on delete, got %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on invalid inputs, got %d", hits)
	}

	// AddOutbound with external URI omits empty target/remark/chain_target.
	if _, err := AddOutbound(srv.URL, "admin-tok", &OutboundRequest{
		Container: " mihomo ",
		Tag:       " ob-ext ",
		URI:       " socks5://1.2.3.4:1080 ",
	}); err != nil {
		t.Fatalf("AddOutbound uri: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/outbounds" {
		t.Fatalf("unexpected AddOutbound route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedContentType != "application/json" || capturedXToken != "admin-tok" || capturedAuth != "" {
		t.Fatalf("unexpected AddOutbound headers: Content-Type=%q X-Token=%q Authorization=%q", capturedContentType, capturedXToken, capturedAuth)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{
		"container": "mihomo",
		"tag":       "ob-ext",
		"uri":       "socks5://1.2.3.4:1080",
	}) {
		t.Fatalf("unexpected AddOutbound body: %+v", capturedBody)
	}

	// AddOutbound with chain_target sends full ChainTargetPayload and omits uri.
	if _, err := AddOutbound(srv.URL, "Bearer jwt", &OutboundRequest{
		Target:    "entry-1",
		Container: "xray",
		Tag:       "ob-chain",
		ChainTarget: &ChainTargetPayload{
			Node:         "exit-1",
			NodeID:       "exit-uuid",
			Container:    "hysteria",
			Inbound:      "hysteria-default",
			HostOverride: "relay.example.com",
		},
		Remark: "via exit-1",
	}); err != nil {
		t.Fatalf("AddOutbound chain_target: %v", err)
	}
	if _, hasURI := capturedBody["uri"]; hasURI {
		t.Fatalf("expected uri omitted when chain_target is set, got %+v", capturedBody)
	}
	if capturedAuth != "Bearer jwt" || capturedXToken != "" {
		t.Fatalf("unexpected headers: X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}
	wantChain := map[string]any{
		"node":          "exit-1",
		"node_id":       "exit-uuid",
		"container":     "hysteria",
		"inbound":       "hysteria-default",
		"host_override": "relay.example.com",
	}
	if !reflect.DeepEqual(capturedBody["chain_target"], wantChain) || capturedBody["remark"] != "via exit-1" || capturedBody["target"] != "entry-1" {
		t.Fatalf("unexpected AddOutbound chain_target body: %+v", capturedBody)
	}

	// UpdateOutbound path-escapes :tag and omits tag from JSON body.
	if _, err := UpdateOutbound(srv.URL, "tok", &OutboundRequest{
		Target:    "entry-1",
		Container: "singbox",
		Tag:       "custom/tag v2",
		ChainTarget: &ChainTargetPayload{
			NodeID:    "exit-uuid",
			Container: "xray",
			Inbound:   "direct-vless",
		},
	}); err != nil {
		t.Fatalf("UpdateOutbound: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/outbounds/custom%2Ftag%20v2" {
		t.Fatalf("unexpected UpdateOutbound route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if _, hasTag := capturedBody["tag"]; hasTag {
		t.Fatalf("expected tag omitted from UpdateOutbound body, got %+v", capturedBody)
	}
	if capturedBody["container"] != "singbox" || capturedBody["target"] != "entry-1" {
		t.Fatalf("unexpected UpdateOutbound body: %+v", capturedBody)
	}
	if !reflect.DeepEqual(capturedBody["chain_target"], map[string]any{
		"node_id":   "exit-uuid",
		"container": "xray",
		"inbound":   "direct-vless",
	}) {
		t.Fatalf("unexpected UpdateOutbound chain_target: %+v", capturedBody["chain_target"])
	}

	// DeleteOutbound path-escapes :tag and omits empty target.
	if _, err := DeleteOutbound(srv.URL, "tok", " ", "xray", "custom/tag v2"); err != nil {
		t.Fatalf("DeleteOutbound without target: %v", err)
	}
	if capturedMethod != http.MethodDelete || capturedEscapedPath != "/api/outbounds/custom%2Ftag%20v2" {
		t.Fatalf("unexpected DeleteOutbound route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"container": "xray"}) {
		t.Fatalf("unexpected DeleteOutbound body: %+v", capturedBody)
	}

	// DeleteOutbound with target includes target.
	if _, err := DeleteOutbound(srv.URL, "tok", "node-9", "mihomo", "ob-1"); err != nil {
		t.Fatalf("DeleteOutbound with target: %v", err)
	}
	if capturedEscapedPath != "/api/outbounds/ob-1" || !reflect.DeepEqual(capturedBody, map[string]any{"container": "mihomo", "target": "node-9"}) {
		t.Fatalf("unexpected DeleteOutbound with target: %s %+v", capturedEscapedPath, capturedBody)
	}

	// HTTP 404 / 409 / 502 error propagation.
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusNotFound, `{"code":404,"msg":"outbound not found"}`},
		{http.StatusConflict, `{"code":409,"msg":"outbound already exists"}`},
		{http.StatusBadGateway, `{"code":502,"msg":"no available node"}`},
	} {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := DeleteOutbound(errSrv.URL, "tok", "node-1", "xray", "ob-1")
		errSrv.Close()
		if err == nil || !strings.Contains(err.Error(), http.StatusText(tc.status)) && !strings.Contains(err.Error(), tc.body) {
			t.Fatalf("status %d expected error containing body, got %v", tc.status, err)
		}
	}
}

func TestRoutingRulesHTTPClient(t *testing.T) {
	var hits int
	var capturedMethod, capturedEscapedPath string
	var capturedQuery url.Values
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		capturedMethod = r.Method
		capturedEscapedPath = r.URL.EscapedPath()
		capturedQuery = r.URL.Query()
		capturedBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	// Validation errors make zero HTTP requests.
	if _, err := AddRoutingRule(srv.URL, "tok", nil); err == nil {
		t.Fatal("expected error for nil request")
	}
	if _, err := AddRoutingRule(srv.URL, "tok", &RoutingRuleRequest{Container: "", Tag: "r1", OutboundTag: "direct"}); err == nil {
		t.Fatal("expected error for empty container")
	}
	if _, err := AddRoutingRule(srv.URL, "tok", &RoutingRuleRequest{Container: "xray", Tag: "", OutboundTag: "direct"}); err == nil {
		t.Fatal("expected error for empty tag")
	}
	if _, err := UpdateRoutingRule(srv.URL, "tok", &RoutingRuleRequest{Container: "xray", Tag: "r1", OutboundTag: ""}); err == nil {
		t.Fatal("expected error for empty outbound_tag")
	}
	if _, err := DeleteRoutingRule(srv.URL, "tok", "", "", "r1"); err == nil {
		t.Fatal("expected error for delete empty container")
	}
	if _, err := DeleteRoutingRule(srv.URL, "tok", "", "xray", ""); err == nil {
		t.Fatal("expected error for delete empty tag")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits on validation errors, got %d", hits)
	}

	// ListRoutingRules defaults target=all and omits empty container.
	if _, err := ListRoutingRules(srv.URL, "tok", "", ""); err != nil {
		t.Fatalf("ListRoutingRules default: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedEscapedPath != "/api/routing/rules" || capturedQuery.Get("target") != "all" || capturedQuery.Has("container") {
		t.Fatalf("unexpected ListRoutingRules default: %s %s %v", capturedMethod, capturedEscapedPath, capturedQuery)
	}
	if _, err := ListRoutingRules(srv.URL, "tok", "n1", "mihomo"); err != nil {
		t.Fatalf("ListRoutingRules filtered: %v", err)
	}
	if capturedQuery.Get("target") != "n1" || capturedQuery.Get("container") != "mihomo" {
		t.Fatalf("unexpected ListRoutingRules filtered: %v", capturedQuery)
	}

	// AddRoutingRule omits nil Priority/Enabled and sends explicit 0/false.
	if _, err := AddRoutingRule(srv.URL, "tok", &RoutingRuleRequest{
		Container: "xray", Tag: "r-nil", OutboundTag: "direct", Domain: []string{"a.com"},
	}); err != nil {
		t.Fatalf("AddRoutingRule nil ptrs: %v", err)
	}
	if _, has := capturedBody["priority"]; has {
		t.Fatalf("expected nil priority omitted, got %+v", capturedBody)
	}
	if _, has := capturedBody["enabled"]; has {
		t.Fatalf("expected nil enabled omitted, got %+v", capturedBody)
	}

	zero := int32(0)
	disabled := false
	if _, err := AddRoutingRule(srv.URL, "tok", &RoutingRuleRequest{
		Target: "n1", Container: "xray", Tag: "r-zero", Priority: &zero, Enabled: &disabled, OutboundTag: "block",
		Inbounds: []string{"in1"}, Ports: []string{"443"}, Network: "udp", RemoteURL: "https://example.com/r.txt", Remark: "rem",
	}); err != nil {
		t.Fatalf("AddRoutingRule explicit zero/false: %v", err)
	}
	if capturedBody["priority"] != float64(0) || capturedBody["enabled"] != false || capturedBody["tag"] != "r-zero" || capturedBody["remote_url"] != "https://example.com/r.txt" {
		t.Fatalf("unexpected AddRoutingRule body: %+v", capturedBody)
	}

	// UpdateRoutingRule escapes path tag and omits body tag.
	if _, err := UpdateRoutingRule(srv.URL, "tok", &RoutingRuleRequest{
		Container: "singbox", Tag: "rule/a b", Priority: &zero, Enabled: &disabled, OutboundTag: "ob1",
	}); err != nil {
		t.Fatalf("UpdateRoutingRule: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/routing/rules/rule%2Fa%20b" {
		t.Fatalf("unexpected UpdateRoutingRule route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if _, hasTag := capturedBody["tag"]; hasTag {
		t.Fatalf("expected body tag omitted on UpdateRoutingRule, got %+v", capturedBody)
	}

	// DeleteRoutingRule escapes path tag.
	if _, err := DeleteRoutingRule(srv.URL, "tok", "n1", "xray", "rule/a b"); err != nil {
		t.Fatalf("DeleteRoutingRule: %v", err)
	}
	if capturedMethod != http.MethodDelete || capturedEscapedPath != "/api/routing/rules/rule%2Fa%20b" {
		t.Fatalf("unexpected DeleteRoutingRule route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"container": "xray", "target": "n1"}) {
		t.Fatalf("unexpected DeleteRoutingRule body: %+v", capturedBody)
	}

	// RefreshRoutingRules omits empty optional fields and sends non-empty ones.
	if _, err := RefreshRoutingRules(srv.URL, "tok", "", "", ""); err != nil {
		t.Fatalf("RefreshRoutingRules empty: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/routing/rules/refresh" || len(capturedBody) != 0 {
		t.Fatalf("unexpected RefreshRoutingRules empty: %s %s %+v", capturedMethod, capturedEscapedPath, capturedBody)
	}
	if _, err := RefreshRoutingRules(srv.URL, "tok", "n1", "xray", "r1"); err != nil {
		t.Fatalf("RefreshRoutingRules scoped: %v", err)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"target": "n1", "container": "xray", "tag": "r1"}) {
		t.Fatalf("unexpected RefreshRoutingRules scoped body: %+v", capturedBody)
	}

	// Error propagation.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":409,"msg":"routing rule already exists"}`))
	}))
	defer errSrv.Close()
	if _, err := AddRoutingRule(errSrv.URL, "tok", &RoutingRuleRequest{Container: "xray", Tag: "r1", OutboundTag: "direct"}); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("expected HTTP 409 error, got %v", err)
	}
}

// --- GetNodeBandwidth / SetNodeBandwidth / SetInboundBandwidth / FastAddInbound bandwidth tests ---

func TestBandwidthHTTPClient(t *testing.T) {
	var hits int
	var capturedMethod, capturedEscapedPath string
	var capturedXToken, capturedAuth string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		capturedMethod = r.Method
		capturedEscapedPath = r.URL.EscapedPath()
		capturedXToken = r.Header.Get("X-Token")
		capturedAuth = r.Header.Get("Authorization")
		capturedBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","upload_bps":1024,"download_bps":2048}`))
	}))
	defer srv.Close()

	// Validation rejects empty inputs before making HTTP calls.
	if _, err := GetNodeBandwidth(srv.URL, "tok", "  "); err == nil {
		t.Fatal("expected error for blank node name on GetNodeBandwidth")
	}
	up := int64(5000)
	if _, err := SetNodeBandwidth(srv.URL, "tok", "  ", &up, nil); err == nil {
		t.Fatal("expected error for blank node name on SetNodeBandwidth")
	}
	if _, err := SetInboundBandwidth(srv.URL, "tok", "node-a", " ", "in-1", &up, nil); err == nil {
		t.Fatal("expected error for blank container on SetInboundBandwidth")
	}
	if _, err := SetInboundBandwidth(srv.URL, "tok", "node-a", "xray", " ", &up, nil); err == nil {
		t.Fatal("expected error for blank name on SetInboundBandwidth")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits on validation errors, got %d", hits)
	}

	// GetNodeBandwidth path-escapes node name/id and sends GET.
	res, err := GetNodeBandwidth(srv.URL, "admin-tok", "node a/1")
	if err != nil {
		t.Fatalf("GetNodeBandwidth failed: %v", err)
	}
	if !strings.Contains(res, `"upload_bps":1024`) {
		t.Fatalf("unexpected GetNodeBandwidth response: %s", res)
	}
	if capturedMethod != http.MethodGet || capturedEscapedPath != "/api/node/node%20a%2F1/bandwidth" {
		t.Fatalf("unexpected GetNodeBandwidth route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedXToken != "admin-tok" || capturedAuth != "" {
		t.Fatalf("unexpected headers: X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}

	// SetNodeBandwidth omits nil fields and sends explicit 0.
	zero := int64(0)
	if _, err := SetNodeBandwidth(srv.URL, "Bearer jwt-tok", "all", &zero, nil); err != nil {
		t.Fatalf("SetNodeBandwidth failed: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/node/all/bandwidth" {
		t.Fatalf("unexpected SetNodeBandwidth route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedAuth != "Bearer jwt-tok" || capturedXToken != "" {
		t.Fatalf("unexpected headers: X-Token=%q Authorization=%q", capturedXToken, capturedAuth)
	}
	if capturedBody["upload_bps"] != float64(0) {
		t.Fatalf("expected upload_bps=0, got %+v", capturedBody)
	}
	if _, exists := capturedBody["download_bps"]; exists {
		t.Fatalf("expected nil download_bps omitted, got %+v", capturedBody)
	}

	// SetInboundBandwidth omits empty target and nil pointers, sends populated fields.
	if _, err := SetInboundBandwidth(srv.URL, "tok", " ", " mihomo ", " hy2-in ", nil, &up); err != nil {
		t.Fatalf("SetInboundBandwidth without target failed: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/inbounds/bandwidth" {
		t.Fatalf("unexpected SetInboundBandwidth route: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{
		"container":    "mihomo",
		"name":         "hy2-in",
		"download_bps": float64(5000),
	}) {
		t.Fatalf("unexpected SetInboundBandwidth body: %+v", capturedBody)
	}

	if _, err := SetInboundBandwidth(srv.URL, "tok", " node-b ", "xray", "vless-1", &up, &zero); err != nil {
		t.Fatalf("SetInboundBandwidth with target failed: %v", err)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{
		"target":       "node-b",
		"container":    "xray",
		"name":         "vless-1",
		"upload_bps":   float64(5000),
		"download_bps": float64(0),
	}) {
		t.Fatalf("unexpected SetInboundBandwidth with target body: %+v", capturedBody)
	}

	// FastAddInbound omits zero bandwidth fields and sends non-zero values.
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{Protocol: "vless"}); err != nil {
		t.Fatalf("FastAddInbound zero bw: %v", err)
	}
	for _, k := range []string{"upload_bps", "download_bps"} {
		if _, exists := capturedBody[k]; exists {
			t.Fatalf("expected zero %q omitted in FastAddInbound, got %+v", k, capturedBody)
		}
	}
	if _, err := FastAddInbound(srv.URL, "tok", &FastAddInboundRequest{
		Protocol:    "vless",
		UploadBps:   12345,
		DownloadBps: 67890,
	}); err != nil {
		t.Fatalf("FastAddInbound non-zero bw: %v", err)
	}
	if capturedBody["upload_bps"] != float64(12345) || capturedBody["download_bps"] != float64(67890) {
		t.Fatalf("unexpected FastAddInbound bandwidth body: %+v", capturedBody)
	}

	// Non-2xx propagates error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":400,"msg":"target 'all' is not supported"}`))
	}))
	defer errSrv.Close()
	if _, err := GetNodeBandwidth(errSrv.URL, "tok", "all"); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 error, got %v", err)
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/go-prompt"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func TestCLI_FastAddInbound_DefaultsChainUDPAndCerts(t *testing.T) {
	t.Chdir(t.TempDir())

	var lastMethod, lastPath string
	var lastBody map[string]any
	var hits int

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/node":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
			return
		case "/api/user", "/api/inbounds":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
		}
		hits++
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	})

	p := InitPromptAndRegister()
	if p == nil {
		t.Fatal("InitPromptAndRegister returned nil")
	}

	var callbackErr error
	fastH := prompt.NewHandlerInfo("FastAddInbound", fastAddInbound,
		prompt.WithSuggests(fastAddInboundSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
		prompt.WithCallback(func(res []reflect.Value) {
			if len(res) > 0 && !res[0].IsNil() {
				callbackErr = res[0].Interface().(error)
			} else {
				callbackErr = nil
			}
		}),
	)
	if err := fastH.CheckAndInitHandler(); err != nil {
		t.Fatalf("FastAddInbound CheckAndInitHandler: %v", err)
	}

	// Verify suggest defaults do not force inbound_type="direct", stream="tcp", or security="tls".
	suggestDefaults := make(map[string]any, len(fastAddInboundSuggests))
	for _, s := range fastAddInboundSuggests {
		suggestDefaults[s.Text] = s.Default
	}
	if suggestDefaults["inbound_type"] != "" {
		t.Fatalf("inbound_type default = %v, want empty", suggestDefaults["inbound_type"])
	}
	if suggestDefaults["stream"] != "" {
		t.Fatalf("stream default = %v, want empty", suggestDefaults["stream"])
	}
	if suggestDefaults["security"] != "" {
		t.Fatalf("security default = %v, want empty", suggestDefaults["security"])
	}

	// Seed localNodeList with both domain-host and IP-host nodes.
	nodeMutex.Lock()
	prevNodes := localNodeList
	localNodeList = map[string]*cluster.Node{
		"node-domain": {Node: &proto.Node{Name: "node-domain", Host: "node-domain.example.com"}},
		"node-ip":     {Node: &proto.Node{Name: "node-ip", Host: "192.0.2.10"}},
	}
	nodeMutex.Unlock()
	t.Cleanup(func() {
		nodeMutex.Lock()
		localNodeList = prevNodes
		nodeMutex.Unlock()
	})

	// 1. -chain_uri supplied without -inbound_type must NOT send inbound_type="direct".
	if err := fastH.Run("FastAddInbound -target node-domain -protocol vless -security reality -chain_uri socks5://1.2.3.4:1080"); err != nil {
		t.Fatalf("Run chain_uri failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr chain_uri: %v", callbackErr)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/inbound/fast" {
		t.Fatalf("unexpected request %s %s", lastMethod, lastPath)
	}
	if _, hasType := lastBody["inbound_type"]; hasType {
		t.Fatalf("expected inbound_type omitted when -chain_uri supplied without -inbound_type, got %v", lastBody["inbound_type"])
	}
	if lastBody["chain_uri"] != "socks5://1.2.3.4:1080" {
		t.Fatalf("expected chain_uri preserved, got %v", lastBody["chain_uri"])
	}
	if lastBody["domain"] != "" {
		t.Fatalf("expected domain empty for reality chain inbound, got %v", lastBody["domain"])
	}

	// 2. UDP protocols (hysteria2 & tuic) with -self_signed must NOT force stream="tcp" or backfill domain.
	for _, protoName := range []string{"hysteria2", "tuic"} {
		if err := fastH.Run("FastAddInbound -target node-domain -container mihomo -protocol " + protoName + " -self_signed"); err != nil {
			t.Fatalf("Run %s failed: %v", protoName, err)
		}
		if callbackErr != nil {
			t.Fatalf("callbackErr %s: %v", protoName, callbackErr)
		}
		if _, hasStream := lastBody["stream"]; hasStream {
			t.Fatalf("%s: expected stream omitted, got %v", protoName, lastBody["stream"])
		}
		if lastBody["self_signed"] != true {
			t.Fatalf("%s: expected self_signed=true, got %v", protoName, lastBody["self_signed"])
		}
		if lastBody["domain"] != "" {
			t.Fatalf("%s: expected empty domain when -self_signed is set, got %v", protoName, lastBody["domain"])
		}
	}

	// 3. Shadowsocks omitted -security must NOT force security="tls" or backfill domain.
	if err := fastH.Run("FastAddInbound -target node-domain -container mihomo -protocol shadowsocks -port 8388"); err != nil {
		t.Fatalf("Run shadowsocks failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr shadowsocks: %v", callbackErr)
	}
	if lastBody["security"] != "" {
		t.Fatalf("shadowsocks: expected empty security, got %v", lastBody["security"])
	}
	if lastBody["domain"] != "" {
		t.Fatalf("shadowsocks: expected empty domain, got %v", lastBody["domain"])
	}

	// 4. Explicit cert_file + key_file work cleanly via extra_params and suppress domain backfill.
	if err := fastH.Run("FastAddInbound -target node-domain -container xray -protocol trojan -cert_file /etc/ssl/c.crt -key_file /etc/ssl/c.key"); err != nil {
		t.Fatalf("Run explicit cert failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr explicit cert: %v", callbackErr)
	}
	if lastBody["domain"] != "" {
		t.Fatalf("explicit cert: expected empty domain, got %v", lastBody["domain"])
	}
	extra, _ := lastBody["extra_params"].(map[string]any)
	if extra["cert_file"] != "/etc/ssl/c.crt" || extra["key_file"] != "/etc/ssl/c.key" {
		t.Fatalf("unexpected extra_params for explicit cert: %+v", extra)
	}

	// 5. Mismatched -cert_file without -key_file fails before HTTP call.
	beforeHits := hits
	if err := fastH.Run("FastAddInbound -target node-domain -protocol trojan -cert_file /etc/ssl/only.crt"); err != nil {
		t.Fatalf("Run mismatched cert failed: %v", err)
	}
	if callbackErr == nil || !strings.Contains(callbackErr.Error(), "cert_file and key_file") {
		t.Fatalf("expected paired cert_file/key_file error, got %v", callbackErr)
	}
	if hits != beforeHits {
		t.Fatalf("expected no HTTP call on mismatched cert_file/key_file")
	}

	// 6. -extra_params passes compact JSON keys (password/cipher/utls_fingerprint).
	if err := fastH.Run(`FastAddInbound -target node-domain -protocol trojan -self_signed -extra_params {"password":"secret","utls_fingerprint":"chrome"}`); err != nil {
		t.Fatalf("Run extra_params failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr extra_params: %v", callbackErr)
	}
	extra, _ = lastBody["extra_params"].(map[string]any)
	if extra["password"] != "secret" || extra["utls_fingerprint"] != "chrome" {
		t.Fatalf("unexpected extra_params: %+v", extra)
	}

	// 7. IP-addressed node host is not backfilled as TLS domain; domain-named node host is preserved when no self_signed/cert_file.
	if err := fastH.Run("FastAddInbound -target node-ip -protocol trojan"); err != nil {
		t.Fatalf("Run node-ip failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr node-ip: %v", callbackErr)
	}
	if lastBody["domain"] != "" {
		t.Fatalf("node-ip: expected empty domain when host is IP, got %v", lastBody["domain"])
	}

	if err := fastH.Run("FastAddInbound -target node-domain -protocol trojan"); err != nil {
		t.Fatalf("Run node-domain failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("callbackErr node-domain: %v", callbackErr)
	}
	if lastBody["domain"] != "node-domain.example.com" {
		t.Fatalf("node-domain: expected domain=node-domain.example.com, got %v", lastBody["domain"])
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = origStdout }()

	fnErr := fn()
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), fnErr
}

func TestCLI_Profile_UsesProfileEndpointAndParsesResponse(t *testing.T) {
	var capturedMethod, capturedPath, capturedAuth string
	respPayload := `{"node-a":[{"name":"admin","role":"admin","expire_time":0,"auth_token":"pw-tok","uplink":1024,"downlink":2048,"traffic_limit":1048576,"traffic_used_uplink":1024,"traffic_used_downlink":2048,"inbounds":[{"node":"node-a","tag":"vless-tcp","container":"xray","port":20001}]}]}`

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"jwt-admin","expire":9999999999}`))
			return
		}
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respPayload))
	})
	globalConfig.Username = "admin"
	globalConfig.Password = "secret"
	globalConfig.Token = ""

	out, err := captureStdout(t, profile)
	if err != nil {
		t.Fatalf("profile failed: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/profile" {
		t.Fatalf("expected GET /api/profile, got %s %s", capturedMethod, capturedPath)
	}
	if capturedAuth != "Bearer jwt-admin" {
		t.Fatalf("expected Bearer jwt-admin, got %q", capturedAuth)
	}
	for _, want := range []string{"=== node-a ===", "admin", "role=admin", "auth_token=pw-tok", "[xray] vless-tcp port=20001"} {
		if !strings.Contains(out, want) {
			t.Fatalf("profile output missing %q:\n%s", want, out)
		}
	}

	// Empty {} response prints cleanly without error.
	respPayload = `{}`
	out, err = captureStdout(t, profile)
	if err != nil {
		t.Fatalf("profile empty failed: %v", err)
	}
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("expected {} output for empty profile, got %q", out)
	}
}

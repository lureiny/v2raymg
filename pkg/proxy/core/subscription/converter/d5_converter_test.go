package converter

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"gopkg.in/yaml.v3"
)

func roundTripSpecJSON(t *testing.T, specs []contracts.SubscriptionSpec) []contracts.SubscriptionSpec {
	t.Helper()
	raw, err := json.Marshal(specs)
	if err != nil {
		t.Fatalf("json.Marshal specs: %v", err)
	}
	var decoded []contracts.SubscriptionSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal specs: %v", err)
	}
	return decoded
}

func TestClash_D5_4_ShadowsocksPluginNormalizationAndOpts(t *testing.T) {
	c := &ClashConverter{}
	for _, plugin := range []string{"obfs-local", "simple-obfs", "obfs"} {
		p := c.convertShadowsocks(contracts.SubscriptionSpec{
			Protocol: contracts.ProtocolShadowsocks,
			Host:     "ss.example.com",
			Port:     8388,
			Password: "pw",
			Extensions: map[string]any{
				"method":      "aes-256-gcm",
				"plugin":      plugin,
				"plugin_mode": "tls",
				"plugin_host": "cdn.example.com",
			},
		})
		if p == nil || p.Plugin != "obfs" {
			t.Fatalf("plugin %q -> Plugin=%v, want obfs", plugin, p)
		}
		if p.PluginOpts == nil || p.PluginOpts.Mode != "tls" || p.PluginOpts.Host != "cdn.example.com" {
			t.Fatalf("plugin %q -> PluginOpts=%+v", plugin, p.PluginOpts)
		}
	}

	// shadow-tls strips :port from Host and handles JSON-roundtripped version/opts.
	specs := roundTripSpecJSON(t, []contracts.SubscriptionSpec{{
		Protocol: contracts.ProtocolShadowsocks,
		Host:     "ss.example.com",
		Port:     8388,
		Password: "pw",
		Extensions: map[string]any{
			"method":          "2022-blake3-aes-256-gcm",
			"plugin":          "shadow-tls",
			"plugin_password": "stls-secret",
			"plugin_version":  3,
			"plugin_host":     "sni.example.com:443",
			"udp":             "false",
		},
	}})
	p := c.convertShadowsocks(specs[0])
	if p == nil {
		t.Fatal("convertShadowsocks returned nil")
	}
	if p.Plugin != "shadow-tls" || p.UDP {
		t.Fatalf("unexpected Plugin=%q UDP=%v", p.Plugin, p.UDP)
	}
	if p.PluginOpts == nil || p.PluginOpts.Host != "sni.example.com" || p.PluginOpts.Version != 3 || p.PluginOpts.Password != "stls-secret" {
		t.Fatalf("unexpected PluginOpts after JSON roundtrip: %+v", p.PluginOpts)
	}
}

func TestClash_D5_5_VLessAndTrojanTransports(t *testing.T) {
	c := &ClashConverter{}

	// VLESS supports h2 / http with []string or JSON []any hosts.
	vlSpecs := roundTripSpecJSON(t, []contracts.SubscriptionSpec{{
		Protocol: contracts.ProtocolVLess,
		Host:     "vl.example.com",
		Port:     443,
		Password: "uuid",
		Extensions: map[string]any{
			"security":  "tls",
			"transport": "h2",
			"http_path": "/h2",
			"http_host": []string{"a.example.com", "b.example.com"},
		},
	}})
	p := c.convertVLess(vlSpecs[0])
	if p == nil || p.Network != "h2" || p.H2Opts == nil {
		t.Fatalf("VLESS h2 failed: %+v", p)
	}
	if p.H2Opts.Path != "/h2" || len(p.H2Opts.Host) != 2 || p.H2Opts.Host[0] != "a.example.com" {
		t.Fatalf("unexpected VLESS H2Opts: %+v", p.H2Opts)
	}

	for _, bad := range []string{"mkcp", "kcp", "quic", "httpupgrade"} {
		if got := c.convertVLess(contracts.SubscriptionSpec{
			Protocol:   contracts.ProtocolVLess,
			Host:       "vl.example.com",
			Port:       443,
			Password:   "uuid",
			Extensions: map[string]any{"transport": bad},
		}); got != nil {
			t.Errorf("VLESS %q should return nil, got %+v", bad, got)
		}
	}

	// Trojan rejects h2, http, mkcp, kcp, quic, httpupgrade, xhttp, splithttp; allows tcp/ws/grpc.
	for _, bad := range []string{"h2", "http", "mkcp", "kcp", "quic", "httpupgrade", "xhttp", "splithttp"} {
		if got := c.convertTrojan(contracts.SubscriptionSpec{
			Protocol:   contracts.ProtocolTrojan,
			Host:       "tr.example.com",
			Port:       443,
			Password:   "pw",
			Extensions: map[string]any{"transport": bad},
		}); got != nil {
			t.Errorf("Trojan %q should return nil, got %+v", bad, got)
		}
	}
	for _, good := range []string{"", "ws", "grpc"} {
		if got := c.convertTrojan(contracts.SubscriptionSpec{
			Protocol:   contracts.ProtocolTrojan,
			Host:       "tr.example.com",
			Port:       443,
			Password:   "pw",
			Extensions: map[string]any{"transport": good},
		}); got == nil {
			t.Errorf("Trojan %q returned nil, want proxy", good)
		}
	}
}

func TestClash_D5_6_RuleFormattingInLocalAndPatchedTemplates(t *testing.T) {
	c := &ClashConverter{}
	specs := []contracts.SubscriptionSpec{{
		Protocol:   contracts.ProtocolTrojan,
		Host:       "tr.example.com",
		Port:       443,
		Password:   "pw",
		InboundTag: "tr1",
	}}
	rNoResolve, err := ParseRuleParam("IP-CIDR,10.0.0.0/8,DIRECT,no-resolve")
	if err != nil {
		t.Fatal(err)
	}
	rMatch, err := ParseRuleParam("MATCH,,Proxy")
	if err != nil {
		t.Fatal(err)
	}

	orig := fetchClashTemplateFn
	fetchClashTemplateFn = func() (NodeMap, error) {
		return nil, http.ErrServerClosed
	}
	defer func() { fetchClashTemplateFn = orig }()

	out, err := c.ConvertWithOptions(specs, &subscription.ConvertOptions{
		ProxyGroups: []subscription.ProxyGroupConfig{
			{Name: "Proxy", Type: "select", Proxies: []string{"all"}},
		},
		Rules: []subscription.RuleConfig{*rNoResolve, *rMatch},
	})
	if err != nil {
		t.Fatalf("ConvertWithOptions failed: %v", err)
	}
	if !strings.Contains(out, "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve") {
		t.Errorf("missing 4-part rule in:\n%s", out)
	}
	if !strings.Contains(out, "MATCH,Proxy") || strings.Contains(out, "MATCH,,") {
		t.Errorf("bad MATCH formatting in:\n%s", out)
	}
}

func TestClash_D5_9_FetchClashTemplateRejectsYAMLWithoutProxies(t *testing.T) {
	origURLs := clashTemplateURLsSnapshot()
	defer SetClashTemplateURLs(origURLs)

	origHTTP := httpGetTemplateFn
	defer func() { httpGetTemplateFn = origHTTP }()

	SetClashTemplateURLs([]string{
		"https://bad.example/sub?url=%s",
		"https://good.example/sub?url=%s",
	})

	httpGetTemplateFn = func(_ context.Context, reqURL string) ([]byte, error) {
		if strings.HasPrefix(reqURL, "https://bad.example") {
			return []byte("error: rate limit exceeded\nmessage: try later\n"), nil
		}
		return []byte("proxies:\n  - {name: FakeSub, type: ss, server: 1.1.1.1, port: 443, cipher: aes-256-cfb, password: p}\nproxy-groups: []\nrules:\n  - MATCH,DIRECT\n"), nil
	}

	nm, err := fetchClashTemplate()
	if err != nil {
		t.Fatalf("fetchClashTemplate should fall through to second URL, got %v", err)
	}
	if _, ok := nm[clashProxiesKey]; !ok {
		t.Fatalf("returned NodeMap missing proxies key")
	}

	// Single bad URL -> must return error so ConvertWithOptions falls back locally.
	SetClashTemplateURLs([]string{"https://bad.example/sub?url=%s"})
	if _, err := fetchClashTemplate(); err == nil {
		t.Fatal("expected error when HTTP 200 YAML lacks proxies key")
	}
}

func TestClash_D5_12_And_D5_1_JSONRoundtripParity(t *testing.T) {
	c := &ClashConverter{}
	origSpecs := []contracts.SubscriptionSpec{
		{
			Protocol:   contracts.ProtocolVMess,
			Host:       "vm.example.com",
			Port:       443,
			Password:   "uuid-vm",
			InboundTag: "vm",
			Extensions: map[string]any{
				"cipher":             "chacha20-poly1305",
				"alter_id":           0,
				"security":           "reality",
				"server_name":        "cdn.example.com",
				"reality_public_key": "pub123",
				"reality_short_ids":  []string{"ab12"},
				"utls_fingerprint":   "chrome",
				"skip_cert_verify":   "true",
				"transport":          "h2",
				"http_path":          "/vmh2",
				"http_host":          []string{"h1.example.com", "h2.example.com"},
			},
		},
		{
			Protocol:   contracts.ProtocolHysteria2,
			Host:       "hy.example.com",
			Port:       443,
			Password:   "hy-pw",
			InboundTag: "hy",
			Extensions: map[string]any{
				"mport":            "40000-50000",
				"pinSHA256":        "sha256:DEADBEEF",
				"alpn":             []string{"h3"},
				"up":               "50 Mbps",
				"down":             "100 Mbps",
				"skip_cert_verify": "1",
				"masquerade":       "https://fake.example",
			},
		},
		{
			Protocol:   contracts.ProtocolTUIC,
			Host:       "tuic.example.com",
			Port:       443,
			Password:   "tuic-pw",
			InboundTag: "tuic",
			Extensions: map[string]any{
				"uuid":               "tuic-uuid",
				"zero_rtt_handshake": "1",
				"disable_sni":        "true",
				"skip_cert_verify":   "true",
				"heartbeat_interval": 15000,
			},
		},
		{
			Protocol:   contracts.ProtocolAnyTLS,
			Host:       "any.example.com",
			Port:       443,
			Password:   "any-pw",
			InboundTag: "any",
			Extensions: map[string]any{
				"skip_cert_verify":                    "1",
				"utls_fingerprint":                    "firefox",
				"fingerprint":                         "ignored-cert-pin",
				"idle_session_check_interval_seconds": 30,
				"idle_session_timeout_seconds":        60,
				"min_idle_session":                    2,
			},
		},
		{
			Protocol:   contracts.ProtocolShadowsocks,
			Host:       "ss.example.com",
			Port:       8388,
			Password:   "ss-pw",
			InboundTag: "ss",
			Extensions: map[string]any{
				"method": "aes-256-gcm",
				"plugin": "shadow-tls",
				"plugin_opts": map[string]string{
					"password": "stls",
					"host":     "edge.example.com:443",
				},
				"plugin_version": 3,
			},
		},
	}

	rtSpecs := roundTripSpecJSON(t, origSpecs)

	origYAML, err := c.Convert(origSpecs)
	if err != nil {
		t.Fatalf("Convert orig: %v", err)
	}
	rtYAML, err := c.Convert(rtSpecs)
	if err != nil {
		t.Fatalf("Convert roundtrip: %v", err)
	}
	if origYAML != rtYAML {
		t.Fatalf("JSON roundtrip changed Clash output:\n--- orig ---\n%s\n--- rt ---\n%s", origYAML, rtYAML)
	}

	var parsed struct {
		Proxies []ClashProxy `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(rtYAML), &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if len(parsed.Proxies) != 5 {
		t.Fatalf("got %d proxies, want 5", len(parsed.Proxies))
	}

	vm := parsed.Proxies[0]
	if vm.Cipher != "chacha20-poly1305" || !vm.SkipCertVerify || vm.H2Opts == nil || len(vm.H2Opts.Host) != 2 {
		t.Errorf("unexpected VMess after JSON roundtrip: %+v", vm)
	}
	hy := parsed.Proxies[1]
	if hy.Ports != "40000-50000" || hy.Fingerprint != "DEADBEEF" || len(hy.ALPN) != 1 || hy.ALPN[0] != "h3" || !hy.SkipCertVerify {
		t.Errorf("unexpected Hy2 after JSON roundtrip: %+v", hy)
	}
	tu := parsed.Proxies[2]
	if !tu.ReduceRTT || !tu.DisableSNI || !tu.SkipCertVerify || tu.HeartbeatInterval != 15000 {
		t.Errorf("unexpected TUIC after JSON roundtrip: %+v", tu)
	}
	an := parsed.Proxies[3]
	if !an.SkipCertVerify || an.ClientFingerprint != "firefox" || an.IdleSessionCheckInterval != 30 || an.IdleSessionTimeout != 60 || an.MinIdleSession != 2 {
		t.Errorf("unexpected AnyTLS after JSON roundtrip: %+v", an)
	}
	ss := parsed.Proxies[4]
	if ss.Plugin != "shadow-tls" || ss.PluginOpts == nil || ss.PluginOpts.Host != "edge.example.com" || ss.PluginOpts.Version != 3 {
		t.Errorf("unexpected SS after JSON roundtrip: %+v", ss)
	}
}

func TestSurge_D5_11_HardeningAndSanitization(t *testing.T) {
	c := &SurgeConverter{}
	specs := roundTripSpecJSON(t, []contracts.SubscriptionSpec{
		// Hostless / raw bare scheme must be ignored cleanly.
		{URI: "hysteria2://"},
		// Reality VMess must be skipped.
		{
			Protocol:   contracts.ProtocolVMess,
			Host:       "1.2.3.4",
			Port:       443,
			Password:   "uuid",
			Extensions: map[string]any{"security": "reality"},
		},
		// SS v2ray-plugin must be skipped.
		{
			Protocol:   contracts.ProtocolShadowsocks,
			Host:       "1.2.3.4",
			Port:       8388,
			Password:   "pw",
			Extensions: map[string]any{"plugin": "v2ray-plugin", "plugin_mode": "websocket"},
		},
		// SS shadow-tls missing password must be skipped.
		{
			Protocol:   contracts.ProtocolShadowsocks,
			Host:       "1.2.3.4",
			Port:       8388,
			Password:   "pw",
			Extensions: map[string]any{"plugin": "shadow-tls", "plugin_version": 3},
		},
		// Valid SS simple-obfs with `=` and `,` in NodeName.
		{
			Protocol: contracts.ProtocolShadowsocks,
			Host:     "ss1.example.com",
			Port:     8388,
			Password: "pw1",
			NodeName: "HK=01,fast",
			Extensions: map[string]any{
				"method":      "aes-256-gcm",
				"plugin":      "simple-obfs",
				"plugin_mode": "http",
				"plugin_host": "bing.com",
			},
		},
		// Valid SS shadow-tls stripping :port from SNI.
		{
			Protocol: contracts.ProtocolShadowsocks,
			Host:     "ss2.example.com",
			Port:     8388,
			Password: "pw2",
			NodeName: "SS-STLS",
			Extensions: map[string]any{
				"method":          "aes-256-gcm",
				"plugin":          "shadow-tls",
				"plugin_password": "secret",
				"plugin_version":  3,
				"plugin_host":     "edge.example.com:443",
			},
		},
		// Unknown Hy2 obfs must be skipped.
		{
			Protocol:   contracts.ProtocolHysteria2,
			Host:       "hybad.example.com",
			Port:       443,
			Password:   "pw",
			Extensions: map[string]any{"obfs": "custom-unknown", "obfs_password": "x"},
		},
	})

	out, err := c.Convert(specs)
	if err != nil {
		t.Fatalf("Surge Convert failed: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], "🌿 SS_HK 01 fast=ss,") || !strings.Contains(lines[0], "obfs=http, obfs-host=bing.com") {
		t.Errorf("unexpected simple-obfs / sanitized name line: %q", lines[0])
	}
	if !strings.Contains(lines[1], "shadow-tls-password=secret") || !strings.Contains(lines[1], "shadow-tls-version=3") || !strings.Contains(lines[1], "shadow-tls-sni=edge.example.com") {
		t.Errorf("unexpected shadow-tls line: %q", lines[1])
	}
	if strings.Contains(lines[1], ":443") {
		t.Errorf("shadow-tls-sni should strip :port in %q", lines[1])
	}
}

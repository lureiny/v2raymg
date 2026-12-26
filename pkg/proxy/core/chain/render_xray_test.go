package chain

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func decodeXrayJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v\n%s", err, raw)
	}
	if m["targetStrategy"] != "AsIs" {
		t.Errorf("targetStrategy = %v, want AsIs", m["targetStrategy"])
	}
	if _, legacy := m["domainStrategy"]; legacy {
		t.Errorf("unexpected legacy domainStrategy field in xray outbound: %v", m["domainStrategy"])
	}
	if settings, ok := m["settings"].(map[string]any); ok {
		if _, legacy := settings["vnext"]; legacy {
			t.Errorf("unexpected legacy settings.vnext in xray outbound: %v", settings["vnext"])
		}
		if _, legacy := settings["servers"]; legacy {
			t.Errorf("unexpected legacy settings.servers in xray outbound: %v", settings["servers"])
		}
	}
	return m
}

func TestRenderXrayOutbound_AllSupportedProtocols(t *testing.T) {
	t.Run("vless xhttp reality + encryption + spx", func(t *testing.T) {
		raw := "vless://uuid-1@home.ddns.example:443?security=reality&type=xhttp&path=%2Fxh&host=cdn.example.com&mode=auto&pbk=pk1&sid=ab12&spx=%2Fsp&fp=chrome&encryption=mlkem768x25519plus.native&sni=www.microsoft.com"
		spec, err := ParseURI(raw)
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b, err := RenderXrayOutbound("__chain_out__:t1", spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound: %v", err)
		}
		m := decodeXrayJSON(t, b)
		if m["tag"] != "__chain_out__:t1" || m["protocol"] != "vless" {
			t.Errorf("tag/protocol = %v/%v", m["tag"], m["protocol"])
		}
		settings := m["settings"].(map[string]any)
		if settings["address"] != "home.ddns.example" || settings["port"] != float64(443) {
			t.Errorf("address/port mismatch: %+v", settings)
		}
		if settings["encryption"] != "mlkem768x25519plus.native" || settings["id"] != "uuid-1" {
			t.Errorf("flat vless settings mismatch: %+v", settings)
		}
		ss := m["streamSettings"].(map[string]any)
		if ss["network"] != "xhttp" || ss["security"] != "reality" {
			t.Errorf("stream mismatch: %+v", ss)
		}
		sh := ss["splithttpSettings"].(map[string]any)
		if sh["path"] != "/xh" || sh["host"] != "cdn.example.com" || sh["mode"] != "auto" {
			t.Errorf("splithttpSettings mismatch: %+v", sh)
		}
		rs := ss["realitySettings"].(map[string]any)
		if rs["publicKey"] != "pk1" || rs["shortId"] != "ab12" || rs["spiderX"] != "/sp" {
			t.Errorf("realitySettings mismatch: %+v", rs)
		}
	})

	t.Run("vless httpupgrade tls", func(t *testing.T) {
		raw := "vless://uuid-2@100.64.0.5:443?security=tls&type=httpupgrade&path=%2Fup&host=up.example.com&sni=up.example.com&flow=xtls-rprx-vision"
		spec, err := ParseURI(raw)
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b, err := RenderXrayOutbound("hu-out", spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound: %v", err)
		}
		m := decodeXrayJSON(t, b)
		settings := m["settings"].(map[string]any)
		if settings["flow"] != "xtls-rprx-vision" || settings["id"] != "uuid-2" || settings["address"] != "100.64.0.5" {
			t.Errorf("flat vless httpupgrade settings mismatch: %+v", settings)
		}
		ss := m["streamSettings"].(map[string]any)
		if ss["network"] != "httpupgrade" {
			t.Errorf("network = %v, want httpupgrade", ss["network"])
		}
		hu := ss["httpupgradeSettings"].(map[string]any)
		if hu["path"] != "/up" || hu["host"] != "up.example.com" {
			t.Errorf("httpupgradeSettings mismatch: %+v", hu)
		}
	})

	t.Run("vmess ws tls scy alpn", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"ps": "VM", "add": "vm.ddns.example", "port": 8443,
			"id": "vm-id", "aid": 0, "scy": "chacha20-poly1305",
			"net": "ws", "path": "/vm", "host": "ws.example.com",
			"tls": "tls", "sni": "vm.ddns.example", "alpn": "h2,http/1.1",
		})
		spec, err := ParseURI("vmess://" + base64.StdEncoding.EncodeToString(body))
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b, err := RenderXrayOutbound("vm-out", spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound: %v", err)
		}
		m := decodeXrayJSON(t, b)
		if m["protocol"] != "vmess" {
			t.Errorf("protocol = %v", m["protocol"])
		}
		settings := m["settings"].(map[string]any)
		if settings["address"] != "vm.ddns.example" || settings["port"] != float64(8443) || settings["id"] != "vm-id" || settings["security"] != "chacha20-poly1305" {
			t.Errorf("flat vmess settings mismatch: %+v", settings)
		}
		if _, hasAlterID := settings["alterId"]; hasAlterID {
			t.Errorf("unexpected alterId in flat vmess settings: %+v", settings)
		}
		tlsSettings := m["streamSettings"].(map[string]any)["tlsSettings"].(map[string]any)
		alpn, _ := tlsSettings["alpn"].([]any)
		if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "http/1.1" {
			t.Errorf("alpn = %v, want [h2 http/1.1]", tlsSettings["alpn"])
		}
	})

	t.Run("vmess httpupgrade tls", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"ps": "VMHU", "add": "vmhu.ddns.example", "port": 443,
			"id": "vm-id-2", "aid": 0, "scy": "auto",
			"net": "httpupgrade", "path": "/vmup", "host": "hu.example.com",
			"tls": "tls", "sni": "vmhu.ddns.example",
		})
		spec, err := ParseURI("vmess://" + base64.StdEncoding.EncodeToString(body))
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b, err := RenderXrayOutbound("vmhu-out", spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound: %v", err)
		}
		m := decodeXrayJSON(t, b)
		ss := m["streamSettings"].(map[string]any)
		if ss["network"] != "httpupgrade" || ss["security"] != "tls" {
			t.Errorf("stream mismatch: %+v", ss)
		}
		hu := ss["httpupgradeSettings"].(map[string]any)
		if hu["path"] != "/vmup" || hu["host"] != "hu.example.com" {
			t.Errorf("httpupgradeSettings mismatch: %+v", hu)
		}
	})

	t.Run("trojan grpc tls", func(t *testing.T) {
		spec, err := ParseURI("trojan://tpw@tr.example.com:443?type=grpc&serviceName=trsvc&sni=tr.example.com")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b, err := RenderXrayOutbound("tr-out", spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound: %v", err)
		}
		m := decodeXrayJSON(t, b)
		if m["protocol"] != "trojan" {
			t.Errorf("protocol = %v", m["protocol"])
		}
		settings := m["settings"].(map[string]any)
		if settings["address"] != "tr.example.com" || settings["port"] != float64(443) || settings["password"] != "tpw" {
			t.Errorf("flat trojan settings mismatch: %+v", settings)
		}
		ss := m["streamSettings"].(map[string]any)
		if ss["network"] != "grpc" || ss["security"] != "tls" {
			t.Errorf("stream mismatch: %+v", ss)
		}
	})

	t.Run("shadowsocks aead and 2022 flat settings", func(t *testing.T) {
		key16 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
		key32 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
		aeadUI := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:aead-secret"))
		cases := []struct {
			name     string
			uri      string
			wantHost string
			wantPort float64
			wantMthd string
			wantPass string
		}{
			{
				name:     "aead",
				uri:      "ss://" + aeadUI + "@ss.example.com:8387",
				wantHost: "ss.example.com",
				wantPort: 8387,
				wantMthd: "aes-256-gcm",
				wantPass: "aead-secret",
			},
			{
				name:     "ss2022-128",
				uri:      "ss://2022-blake3-aes-128-gcm:" + url.QueryEscape(key16) + "@192.168.1.10:8388",
				wantHost: "192.168.1.10",
				wantPort: 8388,
				wantMthd: "2022-blake3-aes-128-gcm",
				wantPass: key16,
			},
			{
				name:     "ss2022-256",
				uri:      "ss://2022-blake3-aes-256-gcm:" + url.QueryEscape(key32) + "@192.168.1.11:8389",
				wantHost: "192.168.1.11",
				wantPort: 8389,
				wantMthd: "2022-blake3-aes-256-gcm",
				wantPass: key32,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec, err := ParseURI(tc.uri)
				if err != nil {
					t.Fatalf("ParseURI: %v", err)
				}
				b, err := RenderXrayOutbound("ss-out", spec)
				if err != nil {
					t.Fatalf("RenderXrayOutbound: %v", err)
				}
				m := decodeXrayJSON(t, b)
				if m["protocol"] != "shadowsocks" {
					t.Errorf("protocol = %v", m["protocol"])
				}
				settings := m["settings"].(map[string]any)
				if settings["address"] != tc.wantHost || settings["port"] != tc.wantPort ||
					settings["method"] != tc.wantMthd || settings["password"] != tc.wantPass {
					t.Errorf("flat shadowsocks settings mismatch: %+v", settings)
				}
			})
		}
	})

	t.Run("socks and https", func(t *testing.T) {
		s5Spec, err := ParseURI("socks5://alice:pwd@10.0.0.5:1080")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		b5, err := RenderXrayOutbound("s5-out", s5Spec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound socks: %v", err)
		}
		m5 := decodeXrayJSON(t, b5)
		if m5["protocol"] != "socks" {
			t.Errorf("protocol = %v, want socks", m5["protocol"])
		}
		s5Settings := m5["settings"].(map[string]any)
		if s5Settings["address"] != "10.0.0.5" || s5Settings["port"] != float64(1080) ||
			s5Settings["user"] != "alice" || s5Settings["pass"] != "pwd" {
			t.Errorf("flat socks5 auth settings mismatch: %+v", s5Settings)
		}

		s5NoAuthSpec, err := ParseURI("socks5://10.0.0.6:1081")
		if err != nil {
			t.Fatalf("ParseURI noauth: %v", err)
		}
		b5NoAuth, err := RenderXrayOutbound("s5-noauth-out", s5NoAuthSpec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound socks noauth: %v", err)
		}
		m5NoAuth := decodeXrayJSON(t, b5NoAuth)
		noAuthSettings := m5NoAuth["settings"].(map[string]any)
		if noAuthSettings["address"] != "10.0.0.6" || noAuthSettings["port"] != float64(1081) {
			t.Errorf("flat socks5 noauth settings mismatch: %+v", noAuthSettings)
		}
		if _, hasUser := noAuthSettings["user"]; hasUser {
			t.Errorf("unexpected user in socks5 noauth settings: %+v", noAuthSettings)
		}
		if _, hasPass := noAuthSettings["pass"]; hasPass {
			t.Errorf("unexpected pass in socks5 noauth settings: %+v", noAuthSettings)
		}

		httpsSpec, err := ParseURI("https://alice:pwd@proxy.example.com:443?sni=proxy.example.com")
		if err != nil {
			t.Fatalf("ParseURI: %v", err)
		}
		bh, err := RenderXrayOutbound("https-out", httpsSpec)
		if err != nil {
			t.Fatalf("RenderXrayOutbound https: %v", err)
		}
		mh := decodeXrayJSON(t, bh)
		if mh["protocol"] != "http" {
			t.Errorf("protocol = %v, want http", mh["protocol"])
		}
		httpSettings := mh["settings"].(map[string]any)
		if httpSettings["address"] != "proxy.example.com" || httpSettings["port"] != float64(443) ||
			httpSettings["user"] != "alice" || httpSettings["pass"] != "pwd" {
			t.Errorf("flat https settings mismatch: %+v", httpSettings)
		}
		ss := mh["streamSettings"].(map[string]any)
		if ss["security"] != "tls" {
			t.Errorf("https streamSettings security = %v, want tls", ss["security"])
		}
	})
}

func TestRenderXrayOutbound_UnsupportedSuggestsMihomo(t *testing.T) {
	ui := base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pwd"))
	plugin := url.QueryEscape("shadow-tls;host=bing.com;password=stls;version=3")
	vmessInsecureBody, _ := json.Marshal(map[string]any{
		"ps": "VM", "add": "vm.ddns.example", "port": 8443,
		"id": "vm-id", "aid": 0, "net": "ws", "tls": "tls", "allowInsecure": true,
	})
	cases := []struct {
		name      string
		uri       string
		wantExtra string
	}{
		{"hysteria2", "hy2://user:pass@home.example.com:443?sni=home.example.com", ""},
		{"tuic", "tuic://00112233-4455-6677-8899-aabbccddeeff:pwd@home.example.com:443", ""},
		{"anytls", "anytls://pwd@home.example.com:443?sni=home.example.com", ""},
		{"snell", "snell://psk@home.example.com:4005?version=5", "snell"},
		{"ss with plugin", "ss://" + ui + "@home.example.com:443?plugin=" + plugin, ""},
		{"vless tls insecure", "vless://uuid-1@home.example.com:443?security=tls&insecure=1", "allowinsecure"},
		{"trojan tls insecure", "trojan://tpw@home.example.com:443?insecure=1", "allowinsecure"},
		{"vmess allowInsecure", "vmess://" + base64.StdEncoding.EncodeToString(vmessInsecureBody), "allowinsecure"},
		{"https insecure", "https://alice:pwd@proxy.example.com:443?sni=proxy.example.com&insecure=1", "allowinsecure"},
		{"trojan h2 removed in xray 26", "trojan://tpw@tr.example.com:443?type=h2&path=%2Fh2&host=h2.example.com&sni=tr.example.com", "xhttp"},
		{"vless http transport removed in xray 26", "vless://uuid-1@home.example.com:443?security=tls&type=http", "xhttp"},
		{"vless xtls removed in xray 26", "vless://uuid-1@home.example.com:443?security=xtls&flow=xtls-rprx-direct", "xtls"},
		{"vless legacy flow xtls-rprx-direct removed in xray 26", "vless://uuid-1@home.example.com:443?security=tls&flow=xtls-rprx-direct", "xtls-rprx-vision"},
		{"vless legacy flow xtls-rprx-splice removed in xray 26", "vless://uuid-1@home.example.com:443?security=tls&flow=xtls-rprx-splice", "xtls-rprx-vision"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := ParseURI(tc.uri)
			if err != nil {
				t.Fatalf("ParseURI: %v", err)
			}
			_, err = RenderXrayOutbound("out", spec)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			lower := strings.ToLower(err.Error())
			if !strings.Contains(lower, "mihomo") {
				t.Errorf("error should suggest mihomo, got: %v", err)
			}
			if tc.wantExtra != "" && !strings.Contains(lower, tc.wantExtra) {
				t.Errorf("error should mention %q, got: %v", tc.wantExtra, err)
			}
		})
	}

	// Case-insensitive Security="TLS" on HTTP with SkipCertVerify must also be rejected.
	t.Run("http uppercase TLS insecure", func(t *testing.T) {
		_, err := RenderXrayOutbound("out", &OutboundSpec{
			Protocol:       "http",
			Host:           "proxy.example.com",
			Port:           443,
			Security:       "TLS",
			SkipCertVerify: true,
		})
		if err == nil {
			t.Fatal("expected error for HTTP uppercase TLS with SkipCertVerify")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "mihomo") {
			t.Errorf("expected mihomo suggestion, got: %v", err)
		}
	})
}

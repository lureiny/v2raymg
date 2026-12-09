package singbox

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/store"
)

func testRealityKeyPair(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey X25519: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.Bytes()),
		base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())
}

func TestSingboxInboundProtocolsRoundTripAndExtraRedaction(t *testing.T) {
	privKey, pubKey := testRealityKeyPair(t)
	cases := []struct {
		name            string
		tag             string
		params          map[string]any
		wantProto       contracts.Protocol
		wantTransport   contracts.Transport
		wantSecurity    contracts.Security
		forbiddenSecret []string
		wantExtraKeys   []string
	}{
		{
			name: "vless_reality",
			tag:  "in-vless",
			params: map[string]any{
				"protocol":              "vless",
				"port":                  uint32(10001),
				"uuid":                  "11111111-1111-1111-1111-111111111111",
				"flow":                  "xtls-rprx-vision",
				"transport":             "tcp",
				"security":              "reality",
				"reality_target":        "www.apple.com:443",
				"reality_server_names":  []string{"www.apple.com"},
				"reality_short_ids":     []string{"0123456789abcdef"},
				"reality_private_key":   privKey,
				"reality_public_key":    pubKey,
				"reality_max_time_diff": "60",
			},
			wantProto:       contracts.ProtocolVLess,
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityReality,
			forbiddenSecret: []string{"11111111-1111-1111-1111-111111111111", privKey},
			wantExtraKeys:   []string{"transport", "security", "flow", "reality_target", "reality_public_key"},
		},
		{
			name: "vmess_h2_tls",
			tag:  "in-vmess",
			params: map[string]any{
				"protocol":         "vmess",
				"port":             uint32(10002),
				"uuid":             "22222222-2222-2222-2222-222222222222",
				"alter_id":         2,
				"transport":        "h2",
				"http_path":        "/h2path",
				"http_host":        []string{"cdn.example.com"},
				"security":         "tls",
				"sni":              "cdn.example.com",
				"cert_file":        "/tmp/cert.pem",
				"key_file":         "/tmp/key.pem",
				"cert_source":      "self_signed",
				"skip_cert_verify": true,
			},
			wantProto:       contracts.ProtocolVMess,
			wantTransport:   contracts.Transport("h2"),
			wantSecurity:    contracts.SecurityTLS,
			forbiddenSecret: []string{"22222222-2222-2222-2222-222222222222", "/tmp/cert.pem", "/tmp/key.pem"},
			wantExtraKeys:   []string{"http_path", "http_host", "alter_id", "sni", "cert_source", "skip_cert_verify"},
		},
		{
			name: "trojan_ws_tls",
			tag:  "in-trojan",
			params: map[string]any{
				"protocol":  "trojan",
				"port":      uint32(10003),
				"password":  "trojan-secret-pass",
				"transport": "ws",
				"ws_path":   "/tr-ws",
				"ws_host":   "ws.example.com",
				"security":  "tls",
				"sni":       "ws.example.com",
				"cert_file": "/tmp/tr-cert.pem",
				"key_file":  "/tmp/tr-key.pem",
			},
			wantProto:       contracts.ProtocolTrojan,
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityTLS,
			forbiddenSecret: []string{"trojan-secret-pass", "/tmp/tr-cert.pem", "/tmp/tr-key.pem"},
			wantExtraKeys:   []string{"ws_path", "ws_host", "sni"},
		},
		{
			name: "shadowsocks_shadow_tls",
			tag:  "in-ss-stls",
			params: map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(10004),
				"cipher":          "2022-blake3-aes-128-gcm",
				"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"udp":             true,
				"plugin":          "shadow-tls",
				"plugin_host":     "cloud.example.com:443",
				"plugin_version":  "3",
				"plugin_password": "shadowtls-secret-password",
			},
			wantProto:       contracts.ProtocolShadowsocks,
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			forbiddenSecret: []string{"MTIzNDU2Nzg5MDEyMzQ1Ng==", "shadowtls-secret-password"},
			wantExtraKeys:   []string{"cipher", "udp", "plugin", "plugin_opts"},
		},
		{
			name: "hysteria2_salamander",
			tag:  "in-hy2",
			params: map[string]any{
				"protocol":                "hysteria2",
				"port":                    uint32(10005),
				"password":                "hy2-secret-pass",
				"obfs":                    "salamander",
				"obfs_password":           "salamander-secret-pass",
				"up":                      "100 Mbps",
				"down":                    "200M",
				"masquerade":              "https://example.com",
				"ignore_client_bandwidth": true,
				"cert_file":               "/tmp/hy2.crt",
				"key_file":                "/tmp/hy2.key",
				"sni":                     "hy2.example.com",
			},
			wantProto:       contracts.ProtocolHysteria2,
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			forbiddenSecret: []string{"hy2-secret-pass", "salamander-secret-pass", "/tmp/hy2.crt", "/tmp/hy2.key"},
			wantExtraKeys:   []string{"obfs", "up", "down", "masquerade", "ignore_client_bandwidth"},
		},
		{
			name: "tuic",
			tag:  "in-tuic",
			params: map[string]any{
				"protocol":              "tuic",
				"port":                  uint32(10006),
				"uuid":                  "33333333-3333-3333-3333-333333333333",
				"password":              "tuic-secret-pass",
				"congestion_controller": "bbr",
				"udp_relay_mode":        "native",
				"zero_rtt_handshake":    true,
				"heartbeat_interval":    "10s",
				"cert_file":             "/tmp/tuic.crt",
				"key_file":              "/tmp/tuic.key",
				"sni":                   "tuic.example.com",
			},
			wantProto:       contracts.ProtocolTUIC,
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			forbiddenSecret: []string{"33333333-3333-3333-3333-333333333333", "tuic-secret-pass", "/tmp/tuic.crt", "/tmp/tuic.key"},
			wantExtraKeys:   []string{"congestion_controller", "udp_relay_mode", "zero_rtt_handshake", "heartbeat_interval"},
		},
		{
			name: "anytls",
			tag:  "in-anytls",
			params: map[string]any{
				"protocol":                            "anytls",
				"port":                                uint32(10007),
				"password":                            "anytls-secret-pass",
				"padding_scheme":                      "stop=8\n0=30-30",
				"idle_session_check_interval_seconds": 30,
				"idle_session_timeout_seconds":        60,
				"min_idle_session":                    2,
				"cert_file":                           "/tmp/any.crt",
				"key_file":                            "/tmp/any.key",
				"sni":                                 "any.example.com",
			},
			wantProto:       contracts.ProtocolAnyTLS,
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			forbiddenSecret: []string{"anytls-secret-pass", "/tmp/any.crt", "/tmp/any.key"},
			wantExtraKeys:   []string{"padding_scheme", "idle_session_check_interval_seconds", "idle_session_timeout_seconds", "min_idle_session"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inb, err := fastAddBuildInbound(tc.tag, tc.params)
			if err != nil {
				t.Fatalf("fastAddBuildInbound(%q) failed: %v", tc.tag, err)
			}
			if inb.Protocol() != tc.wantProto {
				t.Fatalf("Protocol() = %q, want %q", inb.Protocol(), tc.wantProto)
			}
			if inb.Transport() != tc.wantTransport {
				t.Fatalf("Transport() = %q, want %q", inb.Transport(), tc.wantTransport)
			}
			if inb.Security() != tc.wantSecurity {
				t.Fatalf("Security() = %q, want %q", inb.Security(), tc.wantSecurity)
			}
			if inb.ListenAddr() != "127.0.0.1" {
				t.Fatalf("ListenAddr() = %q, want 127.0.0.1", inb.ListenAddr())
			}

			// Extra / Config defensive copy and secret redaction.
			extra := inb.Extra()
			cfg := inb.Config()
			if cfg == nil || cfg.Tag != tc.tag || cfg.Port != inb.Port() {
				t.Fatalf("Config() mismatch: %+v", cfg)
			}
			for _, k := range tc.wantExtraKeys {
				if _, ok := extra[k]; !ok {
					t.Fatalf("Extra() missing key %q: %+v", k, extra)
				}
			}
			rawExtra, _ := json.Marshal(extra)
			for _, secret := range tc.forbiddenSecret {
				if strings.Contains(string(rawExtra), secret) {
					t.Fatalf("Extra() leaked secret %q: %s", secret, string(rawExtra))
				}
			}
			extra["mutated"] = "yes"
			if _, ok := inb.Extra()["mutated"]; ok {
				t.Fatal("Extra() must return a fresh copy")
			}

			// ToNative / FromNative round trip and ParsePersistedPort.
			native, err := inb.ToNative()
			if err != nil {
				t.Fatalf("ToNative() failed: %v", err)
			}
			persistedPort, ok := container.ParsePersistedPort(&store.InboundRecord{NativeJSON: native})
			if !ok {
				t.Fatalf("ParsePersistedPort failed")
			}
			if persistedPort != inb.Port() {
				t.Fatalf("ParsePersistedPort = %d, want %d", persistedPort, inb.Port())
			}
			restored, err := FromNative(native)
			if err != nil {
				t.Fatalf("FromNative() failed: %v", err)
			}
			if restored.Tag() != inb.Tag() || restored.Port() != inb.Port() || restored.Protocol() != inb.Protocol() {
				t.Fatalf("FromNative mismatch: got (%s, %s, %d)", restored.Tag(), restored.Protocol(), restored.Port())
			}
		})
	}
}

func TestSingboxInboundValidationRejections(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]any
		wantErr error
		wantSub string
	}{
		{
			name:    "unsupported_protocol",
			params:  map[string]any{"protocol": "wireguard", "port": uint32(12000)},
			wantErr: ErrProtocolNotSupported,
		},
		{
			name: "vless_rejects_xhttp",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(12001),
				"uuid":      "11111111-1111-1111-1111-111111111111",
				"transport": "xhttp",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "xhttp",
		},
		{
			name: "vless_rejects_splithttp",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(12002),
				"uuid":      "11111111-1111-1111-1111-111111111111",
				"transport": "splithttp",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "splithttp",
		},
		{
			name: "vless_rejects_encryption",
			params: map[string]any{
				"protocol":   "vless",
				"port":       uint32(12003),
				"uuid":       "11111111-1111-1111-1111-111111111111",
				"decryption": "mlkem768x25519plus.native.0rtt",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "decryption",
		},
		{
			name: "vless_rejects_unsupported_flow",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(12004),
				"uuid":      "11111111-1111-1111-1111-111111111111",
				"flow":      "xtls-rprx-direct",
				"security":  "tls",
				"cert_file": "/tmp/c.pem",
				"key_file":  "/tmp/k.pem",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "flow",
		},
		{
			name: "vless_rejects_flow_over_ws",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(12005),
				"uuid":      "11111111-1111-1111-1111-111111111111",
				"flow":      "xtls-rprx-vision",
				"transport": "ws",
				"security":  "tls",
				"cert_file": "/tmp/c.pem",
				"key_file":  "/tmp/k.pem",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "tcp",
		},
		{
			name: "vless_tls_requires_cert_and_key",
			params: map[string]any{
				"protocol": "vless",
				"port":     uint32(12030),
				"uuid":     "11111111-1111-1111-1111-111111111111",
				"security": "tls",
			},
			wantErr: ErrMissingCredential,
			wantSub: "cert_file",
		},
		{
			name: "vless_rejects_reject_unknown_sni",
			params: map[string]any{
				"protocol":               "vless",
				"port":                   uint32(12031),
				"uuid":                   "11111111-1111-1111-1111-111111111111",
				"security":               "tls",
				"cert_file":              "/tmp/c.pem",
				"key_file":               "/tmp/k.pem",
				"tls_reject_unknown_sni": true,
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "reject_unknown_sni",
		},
		{
			name: "vless_rejects_reality_min_client_ver",
			params: map[string]any{
				"protocol":               "vless",
				"port":                   uint32(12032),
				"uuid":                   "11111111-1111-1111-1111-111111111111",
				"security":               "reality",
				"reality_target":         "www.apple.com:443",
				"reality_server_names":   []string{"www.apple.com"},
				"reality_short_ids":      []string{"0123456789abcdef"},
				"reality_private_key":    "SC9kQ1h6aXBrWm9oWl9oWm9oWl9oWm9oWl9oWm9oWms",
				"reality_public_key":     "SC9kQ1h6aXBrWm9oWl9oWm9oWl9oWm9oWl9oWm9oWms",
				"reality_min_client_ver": "1.8.0",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "reality_min_client_ver",
		},
		{
			name: "vless_rejects_multiple_reality_server_names",
			params: map[string]any{
				"protocol":             "vless",
				"port":                 uint32(12033),
				"uuid":                 "11111111-1111-1111-1111-111111111111",
				"security":             "reality",
				"reality_target":       "www.apple.com:443",
				"reality_server_names": []string{"www.apple.com", "itunes.apple.com"},
				"reality_short_ids":    []string{"0123456789abcdef"},
				"reality_private_key":  "SC9kQ1h6aXBrWm9oWl9oWm9oWl9oWm9oWl9oWm9oWms",
				"reality_public_key":   "SC9kQ1h6aXBrWm9oWl9oWm9oWl9oWm9oWl9oWm9oWms",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "single reality_server_name",
		},
		{
			name: "vless_rejects_flow_with_security_none",
			params: map[string]any{
				"protocol": "vless",
				"port":     uint32(12006),
				"uuid":     "11111111-1111-1111-1111-111111111111",
				"flow":     "xtls-rprx-vision",
				"security": "none",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "tls or reality",
		},
		{
			name: "vmess_rejects_xhttp",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(12007),
				"uuid":      "22222222-2222-2222-2222-222222222222",
				"transport": "xhttp",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "xhttp",
		},
		{
			name: "trojan_requires_tls_or_reality",
			params: map[string]any{
				"protocol": "trojan",
				"port":     uint32(12008),
				"password": "secret",
				"security": "none",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "tls or reality",
		},
		{
			name: "trojan_rejects_splithttp",
			params: map[string]any{
				"protocol":  "trojan",
				"port":      uint32(12009),
				"password":  "secret",
				"transport": "splithttp",
				"security":  "tls",
				"cert_file": "/tmp/c.pem",
				"key_file":  "/tmp/k.pem",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "splithttp",
		},
		{
			name: "trojan_tls_requires_cert_and_key",
			params: map[string]any{
				"protocol": "trojan",
				"port":     uint32(12034),
				"password": "secret",
				"security": "tls",
			},
			wantErr: ErrMissingCredential,
			wantSub: "cert_file",
		},
		{
			name: "ss_rejects_unsupported_cipher",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12010),
				"cipher":   "rc4-md5",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SS-2022-only",
		},
		{
			name: "ss_rejects_classic_aes_128_gcm",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12110),
				"cipher":   "aes-128-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SS-2022-only",
		},
		{
			name: "ss_rejects_classic_aes_256_gcm",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12111),
				"cipher":   "aes-256-gcm",
				"password": "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SS-2022-only",
		},
		{
			name: "ss_rejects_classic_chacha20",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12112),
				"cipher":   "chacha20-ietf-poly1305",
				"password": "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SS-2022-only",
		},
		{
			name: "ss_rejects_bad_2022_key_length",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12113),
				"cipher":   "2022-blake3-aes-256-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
			},
			wantSub: "32-byte base64 key",
		},
		{
			name: "ss_rejects_non_base64_2022_key",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12114),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": "not!valid!base64!key!!",
			},
			wantSub: "standard base64",
		},
		{
			name: "ss_rejects_obfs_local",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12011),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":   "obfs-local",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "sing-box shadowsocks inbound does not support SIP003 plugins",
		},
		{
			name: "ss_rejects_simple_obfs",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12012),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":   "simple-obfs",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SIP003 plugins",
		},
		{
			name: "ss_rejects_v2ray_plugin",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12013),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":   "v2ray-plugin",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SIP003 plugins",
		},
		{
			name: "ss_rejects_kcptun",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(12014),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":   "kcptun",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "SIP003 plugins",
		},
		{
			name: "shadow_tls_requires_host",
			params: map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(12015),
				"cipher":          "2022-blake3-aes-128-gcm",
				"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":          "shadow-tls",
				"plugin_version":  "3",
				"plugin_password": "stpwd",
			},
			wantErr: ErrMissingCredential,
			wantSub: "plugin_host",
		},
		{
			name: "shadow_tls_rejects_bad_version",
			params: map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(12016),
				"cipher":          "2022-blake3-aes-128-gcm",
				"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":          "shadow-tls",
				"plugin_host":     "example.com",
				"plugin_version":  "4",
				"plugin_password": "stpwd",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "plugin_version",
		},
		{
			name: "shadow_tls_v3_requires_password",
			params: map[string]any{
				"protocol":       "shadowsocks",
				"port":           uint32(12017),
				"cipher":         "2022-blake3-aes-128-gcm",
				"password":       "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":         "shadow-tls",
				"plugin_host":    "example.com",
				"plugin_version": "3",
			},
			wantErr: ErrMissingCredential,
			wantSub: "plugin_password",
		},
		{
			name: "shadow_tls_v2_requires_password",
			params: map[string]any{
				"protocol":       "shadowsocks",
				"port":           uint32(12018),
				"cipher":         "2022-blake3-aes-128-gcm",
				"password":       "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":         "shadow-tls",
				"plugin_host":    "example.com",
				"plugin_version": "2",
			},
			wantErr: ErrMissingCredential,
			wantSub: "plugin_password",
		},
		{
			name: "hy2_requires_cert_and_key",
			params: map[string]any{
				"protocol": "hysteria2",
				"port":     uint32(12019),
				"password": "secret",
			},
			wantErr: ErrMissingCredential,
			wantSub: "cert_file",
		},
		{
			name: "hy2_rejects_bad_obfs",
			params: map[string]any{
				"protocol":  "hysteria2",
				"port":      uint32(12020),
				"password":  "secret",
				"cert_file": "/tmp/c.pem",
				"key_file":  "/tmp/k.pem",
				"obfs":      "xor",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "obfs",
		},
		{
			name: "hy2_rejects_bad_masquerade",
			params: map[string]any{
				"protocol":   "hysteria2",
				"port":       uint32(12021),
				"password":   "secret",
				"cert_file":  "/tmp/c.pem",
				"key_file":   "/tmp/k.pem",
				"masquerade": "ftp://example.com",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "masquerade",
		},
		{
			name: "tuic_rejects_bad_uuid",
			params: map[string]any{
				"protocol":  "tuic",
				"port":      uint32(12022),
				"uuid":      "not-a-uuid",
				"password":  "secret",
				"cert_file": "/tmp/c.pem",
				"key_file":  "/tmp/k.pem",
			},
			wantErr: ErrMissingCredential,
			wantSub: "uuid",
		},
		{
			name: "tuic_rejects_bad_cc",
			params: map[string]any{
				"protocol":              "tuic",
				"port":                  uint32(12023),
				"uuid":                  "33333333-3333-3333-3333-333333333333",
				"password":              "secret",
				"cert_file":             "/tmp/c.pem",
				"key_file":              "/tmp/k.pem",
				"congestion_controller": "reno",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "congestion_controller",
		},
		{
			name: "tuic_rejects_bad_udp_relay_mode",
			params: map[string]any{
				"protocol":       "tuic",
				"port":           uint32(12024),
				"uuid":           "33333333-3333-3333-3333-333333333333",
				"password":       "secret",
				"cert_file":      "/tmp/c.pem",
				"key_file":       "/tmp/k.pem",
				"udp_relay_mode": "hybrid",
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "udp_relay_mode",
		},
		{
			name: "anytls_requires_cert_and_key",
			params: map[string]any{
				"protocol": "anytls",
				"port":     uint32(12025),
				"password": "secret",
			},
			wantErr: ErrMissingCredential,
			wantSub: "cert_file",
		},
		{
			name: "anytls_rejects_negative_min_idle_session",
			params: map[string]any{
				"protocol":         "anytls",
				"port":             uint32(12026),
				"password":         "secret",
				"cert_file":        "/tmp/c.pem",
				"key_file":         "/tmp/k.pem",
				"min_idle_session": -1,
			},
			wantErr: ErrProtocolNotSupported,
			wantSub: "min_idle_session",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fastAddBuildInbound("bad-inb", tc.params)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestSingboxInboundShadowTLSv1AllowsEmptyPassword(t *testing.T) {
	inb, err := fastAddBuildInbound("stls-v1", map[string]any{
		"protocol":       "shadowsocks",
		"port":           uint32(12050),
		"cipher":         "2022-blake3-aes-128-gcm",
		"password":       "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":         "shadow-tls",
		"plugin_host":    "example.com",
		"plugin_version": "1",
	})
	if err != nil {
		t.Fatalf("shadow-tls v1 without plugin_password failed: %v", err)
	}
	if inb.Protocol() != contracts.ProtocolShadowsocks {
		t.Fatalf("Protocol = %q", inb.Protocol())
	}
}

func TestSingboxInboundListenAddrAndCertCleanup(t *testing.T) {
	pp := &protocolparams.ProtocolParams{
		Tag:        "public-vmess",
		Protocol:   contracts.ProtocolVMess,
		Port:       12100,
		ListenAddr: "0.0.0.0",
		VMess: &protocolparams.VMessParams{
			UUID: "22222222-2222-2222-2222-222222222222",
		},
		Security: &protocolparams.SecuritySpec{
			Kind: contracts.SecurityTLS,
			TLS: &protocolparams.TLSSpec{
				CertFile:   "/tmp/owned.crt",
				KeyFile:    "/tmp/owned.key",
				CertSource: "self_signed",
			},
		},
	}
	inb, err := FromProtocolParams(pp)
	if err != nil {
		t.Fatalf("FromProtocolParams non-loopback direct failed: %v", err)
	}
	if inb.ListenAddr() != "0.0.0.0" {
		t.Fatalf("ListenAddr() = %q, want 0.0.0.0", inb.ListenAddr())
	}
	files := inb.cleanupCertFiles()
	if len(files) != 2 || files[0] != "/tmp/owned.crt" || files[1] != "/tmp/owned.key" {
		t.Fatalf("cleanupCertFiles = %v", files)
	}

	// Non-v2raymg-owned cert_source must not be cleaned up.
	pp.Security.TLS.CertSource = "acme"
	if got := inb.cleanupCertFiles(); len(got) != 0 {
		t.Fatalf("cleanupCertFiles for acme = %v, want empty", got)
	}
}

func TestSingboxInboundValidateAndBuildConfigRejectClassicSS(t *testing.T) {
	classic := NewSingboxInboundFromProtocolParams(&protocolparams.ProtocolParams{
		Tag:      "legacy-ss",
		Protocol: contracts.ProtocolShadowsocks,
		Port:     12101,
		SS: &protocolparams.SSParams{
			Cipher:   "aes-256-gcm",
			Password: "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=",
			UDP:      true,
		},
	})
	if err := classic.Validate(); !errors.Is(err, ErrProtocolNotSupported) {
		t.Fatalf("Validate classic SS err = %v, want ErrProtocolNotSupported", err)
	}
	if _, err := BuildConfig(SingboxConfig{}, []*SingboxInbound{classic}); !errors.Is(err, ErrProtocolNotSupported) {
		t.Fatalf("BuildConfig classic SS err = %v, want ErrProtocolNotSupported", err)
	}

	shortKey := NewSingboxInboundFromProtocolParams(&protocolparams.ProtocolParams{
		Tag:      "short-ss2022",
		Protocol: contracts.ProtocolShadowsocks,
		Port:     12102,
		SS: &protocolparams.SSParams{
			Cipher:   "2022-blake3-aes-256-gcm",
			Password: "MTIzNDU2Nzg5MDEyMzQ1Ng==", // 16B key for 32B cipher
			UDP:      true,
		},
	})
	if err := shortKey.Validate(); !errors.Is(err, protocolparams.ErrInvalidCombination) {
		t.Fatalf("Validate short 2022 key err = %v, want ErrInvalidCombination", err)
	}
	if _, err := BuildConfig(SingboxConfig{}, []*SingboxInbound{shortKey}); !errors.Is(err, protocolparams.ErrInvalidCombination) {
		t.Fatalf("BuildConfig short 2022 key err = %v, want ErrInvalidCombination", err)
	}
}

package singbox

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

func newTestSingboxSubEnv(t *testing.T) (*SingboxContainer, *usermanager.UserManager) {
	t.Helper()
	dir := t.TempDir()
	fwd, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: 31000, MaxPort: 32000})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	um := usermanager.NewUserManager(fwd, "node-sb")
	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, um
}

func TestSingboxSubscriptionAllProtocolsTransportsAndConverter(t *testing.T) {
	c, um := newTestSingboxSubEnv(t)
	certFile, keyFile := generateTestCertFiles(t, t.TempDir())
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	privB64 := base64.RawURLEncoding.EncodeToString(priv.Bytes())
	pubB64 := base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())

	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "p1", Group: "vip"}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "bob", Password: "p2", Group: "free"}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}

	defs := []struct {
		tag    string
		params map[string]any
		meta   contracts.InboundMeta
	}{
		{
			tag: "01-vless-reality",
			params: map[string]any{
				"protocol":             "vless",
				"port":                 uint32(16001),
				"uuid":                 "11111111-1111-1111-1111-111111111111",
				"flow":                 "xtls-rprx-vision",
				"security":             "reality",
				"reality_target":       "www.apple.com:443",
				"reality_server_names": []string{"www.apple.com"},
				"reality_short_ids":    []string{"0123456789abcdef"},
				"reality_private_key":  privB64,
				"reality_public_key":   pubB64,
			},
			meta: contracts.InboundMeta{
				InboundType:      contracts.InboundTypeChain,
				Groups:           []string{"vip"},
				ChainOutboundURI: "socks5://u:p@198.51.100.1:1080#exit1",
				Remark:           "US Chain",
			},
		},
		{
			tag: "02-vless-ws",
			params: map[string]any{
				"protocol":    "vless",
				"port":        uint32(16002),
				"uuid":        "11111111-1111-1111-1111-111111111111",
				"transport":   "ws",
				"ws_path":     "/vlessws",
				"ws_host":     "ws.example.com",
				"security":    "tls",
				"sni":         "ws.example.com",
				"cert_source": "self_signed",
				"cert_file":   certFile,
				"key_file":    keyFile,
			},
		},
		{
			tag: "03-vless-h2",
			params: map[string]any{
				"protocol":         "vless",
				"port":             uint32(16003),
				"uuid":             "11111111-1111-1111-1111-111111111111",
				"transport":        "h2",
				"http_path":        "/h2",
				"http_host":        []string{"h2.example.com"},
				"security":         "tls",
				"sni":              "h2.example.com",
				"skip_cert_verify": true,
				"cert_file":        certFile,
				"key_file":         keyFile,
			},
		},
		{
			tag: "04-vmess-httpupgrade",
			params: map[string]any{
				"protocol":         "vmess",
				"port":             uint32(16004),
				"uuid":             "22222222-2222-2222-2222-222222222222",
				"alter_id":         2,
				"transport":        "httpupgrade",
				"httpupgrade_path": "/hu",
				"httpupgrade_host": "hu.example.com",
				"security":         "tls",
				"sni":              "hu.example.com",
				"cert_file":        certFile,
				"key_file":         keyFile,
			},
		},
		{
			tag: "05-trojan-grpc",
			params: map[string]any{
				"protocol":          "trojan",
				"port":              uint32(16005),
				"password":          "trojan-pass",
				"transport":         "grpc",
				"grpc_service_name": "TrojanGrpc",
				"security":          "tls",
				"sni":               "tr.example.com",
				"skip_cert_verify":  true,
				"cert_file":         certFile,
				"key_file":          keyFile,
			},
		},
		{
			tag: "06-ss-shadowtls",
			params: map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(16006),
				"cipher":          "2022-blake3-aes-128-gcm",
				"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"udp":             true,
				"plugin":          "shadow-tls",
				"plugin_host":     "stls.example.com:443",
				"plugin_version":  "3",
				"plugin_password": "stls-password",
			},
		},
		{
			tag: "07-hy2",
			params: map[string]any{
				"protocol":      "hysteria2",
				"port":          uint32(16007),
				"password":      "hy2-pass",
				"obfs":          "salamander",
				"obfs_password": "sal",
				"cert_file":     certFile,
				"key_file":      keyFile,
				"cert_source":   "self_signed",
				"sni":           "hy2.example.com",
			},
		},
		{
			tag: "08-tuic",
			params: map[string]any{
				"protocol":              "tuic",
				"port":                  uint32(16008),
				"uuid":                  "33333333-3333-3333-3333-333333333333",
				"password":              "tuic-pass",
				"congestion_controller": "bbr",
				"udp_relay_mode":        "native",
				"zero_rtt_handshake":    true,
				"heartbeat_interval":    "10s",
				"cert_file":             certFile,
				"key_file":              keyFile,
				"sni":                   "tuic.example.com",
				"skip_cert_verify":      true,
			},
		},
		{
			tag: "09-anytls",
			params: map[string]any{
				"protocol":         "anytls",
				"port":             uint32(16009),
				"password":         "any-pass",
				"padding_scheme":   "stop=8\n0=30-30",
				"cert_file":        certFile,
				"key_file":         keyFile,
				"sni":              "any.example.com",
				"utls_fingerprint": "firefox",
			},
		},
		{
			tag: "10-vmess-h2",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(16010),
				"uuid":      "22222222-2222-2222-2222-222222222222",
				"alter_id":  3,
				"transport": "h2",
				"http_path": "/vmess-h2",
				"http_host": []string{"vmess.example.com"},
				"security":  "tls",
				"sni":       "vmess.example.com",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
		},
	}

	for _, d := range defs {
		inb, err := fastAddBuildInbound(d.tag, d.params)
		if err != nil {
			t.Fatalf("fastAddBuildInbound(%q): %v", d.tag, err)
		}
		if d.meta.InboundType != "" || len(d.meta.Groups) > 0 || d.meta.Remark != "" {
			inb.SetMeta(d.meta)
		}
		if err := c.addInboundLocked(d.tag, inb); err != nil {
			t.Fatalf("addInboundLocked(%q): %v", d.tag, err)
		}
		inb.SetUserManager(um)
		if _, err := inb.AddUser("alice", &contracts.User{Username: "alice", Group: "vip"}); err != nil {
			t.Fatalf("inb(%q).AddUser alice: %v", d.tag, err)
		}
		if d.tag != "01-vless-reality" {
			if _, err := inb.AddUser("bob", &contracts.User{Username: "bob", Group: "free"}); err != nil {
				t.Fatalf("inb(%q).AddUser bob: %v", d.tag, err)
			}
		}
	}

	// Missing username / host validation.
	if _, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{Host: "1.2.3.4"}); err == nil {
		t.Fatal("expected error for missing username")
	}
	if _, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{User: contracts.User{Username: "alice"}}); err == nil {
		t.Fatal("expected error for missing host")
	}

	aliceSpecs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.User{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "edge-1",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(alice): %v", err)
	}
	if len(aliceSpecs) != len(defs) {
		t.Fatalf("len(aliceSpecs) = %d, want %d", len(aliceSpecs), len(defs))
	}

	bobSpecs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.User{Username: "bob"},
		Host:     "edge.example.com",
		NodeName: "edge-1",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(bob): %v", err)
	}
	// 01-vless-reality is restricted to group "vip", so bob gets 8 specs.
	if len(bobSpecs) != len(defs)-1 {
		t.Fatalf("len(bobSpecs) = %d, want %d", len(bobSpecs), len(defs)-1)
	}

	byTag := make(map[string]contracts.SubscriptionSpec, len(aliceSpecs))
	for _, s := range aliceSpecs {
		byTag[s.InboundTag] = s
	}

	// Verify VLESS Reality chain naming + decode + converter.
	s1 := byTag["01-vless-reality"]
	if !strings.Contains(s1.NodeName, "US Chain") {
		t.Fatalf("chain NodeName = %q, want Remark included", s1.NodeName)
	}
	decodedVLess, err := codec.DecodeVLess(s1.URI)
	if err != nil {
		t.Fatalf("DecodeVLess: %v", err)
	}
	if decodedVLess.Flow != "xtls-rprx-vision" || decodedVLess.RealityPublicKey != pubB64 || decodedVLess.RealityShortID != "0123456789abcdef" {
		t.Fatalf("unexpected decoded vless reality: %+v", decodedVLess)
	}
	if cp := converter.ConvertVLessForTest(s1); cp == nil || cp.RealityOpts == nil || cp.RealityOpts.PublicKey != pubB64 {
		t.Fatalf("ConvertVLessForTest mismatch: %+v", cp)
	}

	// Verify VLESS WS with self_signed -> SkipCertVerify = true
	s2 := byTag["02-vless-ws"]
	if skip, _ := s2.Extensions["skip_cert_verify"].(bool); !skip {
		t.Fatalf("02-vless-ws expected skip_cert_verify=true for self_signed cert")
	}
	if cp := converter.ConvertVLessForTest(s2); cp == nil || cp.Network != "ws" || cp.WSOpts == nil || cp.WSOpts.Path != "/vlessws" {
		t.Fatalf("ConvertVLessForTest ws mismatch: %+v", cp)
	}

	// Verify VLESS h2 URI codec + extensions (ClashConverter VLESS does not map h2, VMess/URI does).
	s3 := byTag["03-vless-h2"]
	if s3.Extensions["transport"] != "h2" || s3.Extensions["http_path"] != "/h2" {
		t.Fatalf("03-vless-h2 extensions = %+v", s3.Extensions)
	}
	decodedVLessH2, err := codec.DecodeVLess(s3.URI)
	if err != nil {
		t.Fatalf("DecodeVLess(h2): %v", err)
	}
	if decodedVLessH2.Transport != "h2" || decodedVLessH2.H2Path != "/h2" || decodedVLessH2.H2Host != "h2.example.com" {
		t.Fatalf("unexpected decoded vless h2: %+v", decodedVLessH2)
	}

	// Verify VMess httpupgrade (codec decodes it; Clash converter returns nil as Mihomo lacks support).
	s4 := byTag["04-vmess-httpupgrade"]
	decodedVMess, err := codec.DecodeVMess(s4.URI)
	if err != nil {
		t.Fatalf("DecodeVMess: %v", err)
	}
	if decodedVMess.AlterId != 2 || decodedVMess.Transport != "httpupgrade" || decodedVMess.HTTPUpgradePath != "/hu" {
		t.Fatalf("unexpected decoded vmess: %+v", decodedVMess)
	}
	if cp := converter.ConvertVMessForTest(s4); cp != nil {
		t.Fatalf("expected ConvertVMessForTest(httpupgrade) nil, got %+v", cp)
	}

	// Verify VMess h2 + alter_id + Clash converter.
	s10 := byTag["10-vmess-h2"]
	if cp := converter.ConvertVMessForTest(s10); cp == nil || cp.AlterId == nil || *cp.AlterId != 3 || cp.Network != "h2" || cp.H2Opts == nil || cp.H2Opts.Path != "/vmess-h2" {
		t.Fatalf("ConvertVMessForTest(h2) mismatch: %+v", cp)
	}

	// Verify Trojan gRPC + converter.
	s5 := byTag["05-trojan-grpc"]
	decodedTrojan, err := codec.DecodeTrojan(s5.URI)
	if err != nil {
		t.Fatalf("DecodeTrojan: %v", err)
	}
	if decodedTrojan.Transport != "grpc" || decodedTrojan.GRPCServiceName != "TrojanGrpc" || !decodedTrojan.SkipCertVerify {
		t.Fatalf("unexpected decoded trojan: %+v", decodedTrojan)
	}
	if cp := converter.ConvertTrojanForTest(s5); cp == nil || cp.Network != "grpc" || cp.GrpcOpts == nil || cp.GrpcOpts.GrpcServiceName != "TrojanGrpc" {
		t.Fatalf("ConvertTrojanForTest mismatch: %+v", cp)
	}

	// Verify Shadowsocks shadow-tls + converter (D4-10: strip :port from plugin_host).
	s6 := byTag["06-ss-shadowtls"]
	if s6.Extensions["plugin_host"] != "stls.example.com" {
		t.Fatalf("06-ss-shadowtls Extensions[plugin_host] = %v, want stls.example.com", s6.Extensions["plugin_host"])
	}
	decodedSS, err := codec.DecodeShadowsocks(s6.URI)
	if err != nil {
		t.Fatalf("DecodeShadowsocks: %v", err)
	}
	if decodedSS.Plugin != "shadow-tls" || decodedSS.PluginOpts["host"] != "stls.example.com" || decodedSS.PluginOpts["password"] != "stls-password" {
		t.Fatalf("unexpected decoded ss: %+v", decodedSS)
	}
	if cp := converter.ConvertSSForTest(s6); cp == nil || cp.Plugin != "shadow-tls" {
		t.Fatalf("ConvertSSForTest mismatch: %+v", cp)
	}

	// Verify Hysteria2 + converter.
	s7 := byTag["07-hy2"]
	decodedHy2, err := codec.DecodeHysteria2(s7.URI)
	if err != nil {
		t.Fatalf("DecodeHysteria2: %v", err)
	}
	if decodedHy2.Obfs != "salamander" || decodedHy2.ObfsPassword != "sal" || !decodedHy2.SkipCertVerify {
		t.Fatalf("unexpected decoded hy2: %+v", decodedHy2)
	}
	if cp := converter.ConvertHysteria2ForTest(s7); cp == nil || cp.Obfs != "salamander" {
		t.Fatalf("ConvertHysteria2ForTest mismatch: %+v", cp)
	}

	// Verify TUIC + converter.
	s8 := byTag["08-tuic"]
	decodedTuic, err := codec.DecodeTuic(s8.URI)
	if err != nil {
		t.Fatalf("DecodeTuic: %v", err)
	}
	if decodedTuic.UUID != "33333333-3333-3333-3333-333333333333" || decodedTuic.CongestionControl != "bbr" || !decodedTuic.SkipCertVerify {
		t.Fatalf("unexpected decoded tuic: %+v", decodedTuic)
	}
	if cp := converter.ConvertTuicForTest(s8); cp == nil || cp.UUID != "33333333-3333-3333-3333-333333333333" {
		t.Fatalf("ConvertTuicForTest mismatch: %+v", cp)
	}

	// Verify AnyTLS + converter (D4-4: URI omits hpkp=, keeps utls_fingerprint in Extensions).
	s9 := byTag["09-anytls"]
	if strings.Contains(s9.URI, "hpkp=") {
		t.Fatalf("AnyTLS URI must not emit hpkp=: %s", s9.URI)
	}
	decodedAny, err := codec.DecodeAnyTLS(s9.URI)
	if err != nil {
		t.Fatalf("DecodeAnyTLS: %v", err)
	}
	if decodedAny.Password != "any-pass" || decodedAny.SNI != "any.example.com" || decodedAny.Fingerprint != "" {
		t.Fatalf("unexpected decoded anytls: %+v", decodedAny)
	}
	if s9.Extensions["utls_fingerprint"] != "firefox" {
		t.Fatalf("09-anytls missing utls_fingerprint extension: %+v", s9.Extensions)
	}
	if cp := converter.ConvertAnyTLSForTest(s9); cp == nil || cp.Password != "any-pass" {
		t.Fatalf("ConvertAnyTLSForTest mismatch: %+v", cp)
	}
}

func TestSingboxSubscriptionShadowTLSHostStripVariants(t *testing.T) {
	cases := []struct {
		name     string
		rawHost  string
		wantHost string
	}{
		{name: "host_port", rawHost: "cloud.example.com:443", wantHost: "cloud.example.com"},
		{name: "bare_host", rawHost: "bare.example.com", wantHost: "bare.example.com"},
		{name: "ipv6_with_port", rawHost: "[2001:db8::1]:8443", wantHost: "2001:db8::1"},
		{name: "ipv6_bare", rawHost: "2001:db8::1", wantHost: "2001:db8::1"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, um := newTestSingboxSubEnv(t)
			if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "p1"}); err != nil {
				t.Fatalf("AddUser(alice): %v", err)
			}
			inb, err := fastAddBuildInbound("ss-stls-host", map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(16100 + i),
				"cipher":          "2022-blake3-aes-128-gcm",
				"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"plugin":          "shadow-tls",
				"plugin_host":     tc.rawHost,
				"plugin_version":  "3",
				"plugin_password": "stls-password",
			})
			if err != nil {
				t.Fatalf("fastAddBuildInbound: %v", err)
			}
			if err := c.addInboundLocked("ss-stls-host", inb); err != nil {
				t.Fatalf("addInboundLocked: %v", err)
			}
			inb.SetUserManager(um)
			if _, err := inb.AddUser("alice", &contracts.User{Username: "alice"}); err != nil {
				t.Fatalf("AddUser: %v", err)
			}
			specs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
				User: contracts.User{Username: "alice"},
				Host: "edge.example.com",
			})
			if err != nil || len(specs) != 1 {
				t.Fatalf("GetUserSubscriptions specs=%v err=%v", specs, err)
			}
			if got := specs[0].Extensions["plugin_host"]; got != tc.wantHost {
				t.Fatalf("Extensions[plugin_host] = %v, want %q", got, tc.wantHost)
			}
			decoded, err := codec.DecodeShadowsocks(specs[0].URI)
			if err != nil {
				t.Fatalf("DecodeShadowsocks: %v", err)
			}
			if got := decoded.PluginOpts["host"]; got != tc.wantHost {
				t.Fatalf("decoded PluginOpts[host] = %q, want %q (URI=%s)", got, tc.wantHost, specs[0].URI)
			}
		})
	}
}

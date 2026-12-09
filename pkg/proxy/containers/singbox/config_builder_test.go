package singbox

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
)

func findSingboxBinary(t *testing.T) string {
	t.Helper()
	candidates := []string{
		"/workspace/v2raymg/tmp/singbox-bin/sing-box",
		filepath.Join("..", "..", "..", "..", "tmp", "singbox-bin", "sing-box"),
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	t.Skip("sing-box binary not found at tmp/singbox-bin/sing-box")
	return ""
}

func generateTestCertFiles(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test.example.com"},
		DNSNames:     []string{"test.example.com", "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate failed: %v", err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

func generateTestRealityKeypair(t *testing.T, binPath string) (string, string) {
	t.Helper()
	out, err := exec.Command(binPath, "generate", "reality-keypair").CombinedOutput()
	if err != nil {
		t.Fatalf("sing-box generate reality-keypair failed: %v\n%s", err, string(out))
	}
	var priv, pub string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "PrivateKey:") {
			priv = strings.TrimSpace(strings.TrimPrefix(line, "PrivateKey:"))
		}
		if strings.HasPrefix(line, "PublicKey:") {
			pub = strings.TrimSpace(strings.TrimPrefix(line, "PublicKey:"))
		}
	}
	if priv == "" || pub == "" {
		t.Fatalf("unexpected reality-keypair output:\n%s", string(out))
	}
	return priv, pub
}

func assertSingboxCheckPasses(t *testing.T, binPath string, dataDir string, cfgBytes []byte) {
	t.Helper()
	cfgPath := filepath.Join(dataDir, "check-config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0600); err != nil {
		t.Fatalf("write check config: %v", err)
	}
	out, err := exec.Command(binPath, "check", "-c", cfgPath, "-D", dataDir).CombinedOutput()
	if err != nil {
		t.Fatalf("sing-box check failed: %v\noutput:\n%s\nconfig:\n%s", err, string(out), string(cfgBytes))
	}
}

func TestBuildConfigDeterministicOrderAndStructure(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)

	privKey, pubKey := func() (string, string) {
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("X25519 GenerateKey: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(k.Bytes()),
			base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
	}()

	zInb, err := fastAddBuildInbound("z-vless", map[string]any{
		"protocol":              "vless",
		"port":                  uint32(14001),
		"uuid":                  "11111111-1111-1111-1111-111111111111",
		"flow":                  "xtls-rprx-vision",
		"security":              "reality",
		"reality_target":        "www.apple.com:443",
		"reality_server_names":  []string{"www.apple.com"},
		"reality_short_ids":     []string{"0123456789abcdef"},
		"reality_private_key":   privKey,
		"reality_public_key":    pubKey,
		"reality_max_time_diff": "60",
	})
	if err != nil {
		t.Fatalf("build zInb: %v", err)
	}

	aInb, err := fastAddBuildInbound("a-stls", map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(14002),
		"cipher":          "2022-blake3-aes-128-gcm",
		"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":          "shadow-tls",
		"plugin_host":     "cdn.example.com:443",
		"plugin_version":  "3",
		"plugin_password": "stls-pass",
	})
	if err != nil {
		t.Fatalf("build aInb: %v", err)
	}
	aInb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://user:pass@198.51.100.10:1080#exit",
	})

	mInb, err := fastAddBuildInbound("m-anytls", map[string]any{
		"protocol":       "anytls",
		"port":           uint32(14003),
		"password":       "any-pass",
		"cert_file":      certFile,
		"key_file":       keyFile,
		"padding_scheme": "stop=8\n\n0=30-30\n",
	})
	if err != nil {
		t.Fatalf("build mInb: %v", err)
	}

	var sc SingboxConfig
	_ = sc.Decode(map[string]any{"log_level": "warn", "config_file_path": filepath.Join(dir, "sb.json"), "data_dir": dir})

	cfgA, err := BuildConfig(sc, []*SingboxInbound{zInb, mInb, aInb})
	if err != nil {
		t.Fatalf("BuildConfig failed: %v", err)
	}
	cfgB, err := BuildConfig(sc, []*SingboxInbound{aInb, zInb, mInb})
	if err != nil {
		t.Fatalf("BuildConfig(reordered) failed: %v", err)
	}
	if string(cfgA) != string(cfgB) {
		t.Fatalf("BuildConfig output not deterministic across input order")
	}

	var parsed struct {
		Log struct {
			Level     string `json:"level"`
			Timestamp bool   `json:"timestamp"`
		} `json:"log"`
		DNS struct {
			Servers []map[string]any `json:"servers"`
		} `json:"dns"`
		Inbounds  []map[string]any `json:"inbounds"`
		Outbounds []map[string]any `json:"outbounds"`
		Route     struct {
			DefaultDomainResolver string           `json:"default_domain_resolver"`
			Final                 string           `json:"final"`
			Rules                 []map[string]any `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal(cfgA, &parsed); err != nil {
		t.Fatalf("unmarshal built config: %v", err)
	}

	if parsed.Log.Level != "warn" || !parsed.Log.Timestamp {
		t.Fatalf("unexpected log section: %+v", parsed.Log)
	}
	if len(parsed.DNS.Servers) != 1 || parsed.DNS.Servers[0]["type"] != "local" || parsed.DNS.Servers[0]["tag"] != "local" {
		t.Fatalf("unexpected dns servers: %+v", parsed.DNS.Servers)
	}
	if parsed.Route.DefaultDomainResolver != "local" || parsed.Route.Final != "direct" {
		t.Fatalf("unexpected route defaults: %+v", parsed.Route)
	}
	// Expect 4 rendered inbounds sorted by tag: a-stls, a-stls__ss, m-anytls, z-vless
	if len(parsed.Inbounds) != 4 {
		t.Fatalf("len(Inbounds) = %d, want 4", len(parsed.Inbounds))
	}
	if parsed.Inbounds[0]["tag"] != "a-stls" || parsed.Inbounds[0]["type"] != "shadowtls" ||
		parsed.Inbounds[1]["tag"] != "a-stls__ss" || parsed.Inbounds[1]["type"] != "shadowsocks" ||
		parsed.Inbounds[2]["tag"] != "m-anytls" || parsed.Inbounds[2]["type"] != "anytls" ||
		parsed.Inbounds[3]["tag"] != "z-vless" || parsed.Inbounds[3]["type"] != "vless" {
		t.Fatalf("unexpected inbound ordering/types: %+v", parsed.Inbounds)
	}
	if parsed.Inbounds[1]["listen"] != "127.0.0.1" || parsed.Inbounds[1]["network"] != "tcp" {
		t.Fatalf("inner shadow-tls ss inbound must bind 127.0.0.1/tcp, got %+v", parsed.Inbounds[1])
	}
	// Verify no legacy sniff field is emitted on any inbound.
	for _, inbObj := range parsed.Inbounds {
		if _, hasSniff := inbObj["sniff"]; hasSniff {
			t.Fatalf("inbound %v unexpectedly has removed legacy sniff field", inbObj["tag"])
		}
	}
	// Reality TLS must not contain certificate_path or key_path.
	zTLS, _ := parsed.Inbounds[3]["tls"].(map[string]any)
	if _, hasCert := zTLS["certificate_path"]; hasCert {
		t.Fatal("reality tls block must not include certificate_path")
	}
	// AnyTLS padding_scheme must be a []string with blank lines stripped.
	ps, ok := parsed.Inbounds[2]["padding_scheme"].([]any)
	if !ok || len(ps) != 2 || ps[0] != "stop=8" || ps[1] != "0=30-30" {
		t.Fatalf("unexpected anytls padding_scheme: %#v", parsed.Inbounds[2]["padding_scheme"])
	}
	// Chain route rule for a-stls must include both a-stls and a-stls__ss.
	if len(parsed.Route.Rules) != 1 {
		t.Fatalf("len(Route.Rules) = %d, want 1", len(parsed.Route.Rules))
	}
	ruleInbs, _ := parsed.Route.Rules[0]["inbound"].([]any)
	if len(ruleInbs) != 2 || ruleInbs[0] != "a-stls" || ruleInbs[1] != "a-stls__ss" {
		t.Fatalf("chain route rule inbound list = %#v, want [a-stls a-stls__ss]", ruleInbs)
	}
	if parsed.Route.Rules[0]["action"] != "route" || parsed.Route.Rules[0]["outbound"] != "__chain_out__:a-stls" {
		t.Fatalf("unexpected chain route rule: %#v", parsed.Route.Rules[0])
	}
	if len(parsed.Outbounds) < 2 || parsed.Outbounds[0]["tag"] != "direct" || parsed.Outbounds[1]["tag"] != "__chain_out__:a-stls" {
		t.Fatalf("unexpected outbounds: %+v", parsed.Outbounds)
	}
}

func TestBuildConfigFailClosedChainInvariants(t *testing.T) {
	dir := t.TempDir()
	var sc SingboxConfig
	_ = sc.Decode(map[string]any{"config_file_path": filepath.Join(dir, "sb.json"), "data_dir": dir})

	// 1. Chain inbound listening on non-127.0.0.1 must fail.
	pp := &protocolparams.ProtocolParams{
		Tag:        "bad-chain-listen",
		Protocol:   contracts.ProtocolVMess,
		Port:       14100,
		ListenAddr: "0.0.0.0",
		VMess:      &protocolparams.VMessParams{UUID: "22222222-2222-2222-2222-222222222222"},
	}
	inb, err := FromProtocolParams(pp)
	if err != nil {
		t.Fatalf("FromProtocolParams: %v", err)
	}
	inb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://198.51.100.1:1080",
	})
	if _, err := BuildConfig(sc, []*SingboxInbound{inb}); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("expected non-127.0.0.1 chain error, got: %v", err)
	}

	// 2. Empty chain_outbound_uri must fail.
	inb2, err := fastAddBuildInbound("empty-chain-uri", map[string]any{
		"protocol": "vmess",
		"port":     uint32(14101),
		"uuid":     "22222222-2222-2222-2222-222222222222",
	})
	if err != nil {
		t.Fatalf("build inb2: %v", err)
	}
	inb2.SetMeta(contracts.InboundMeta{InboundType: contracts.InboundTypeChain})
	if _, err := BuildConfig(sc, []*SingboxInbound{inb2}); err == nil || !strings.Contains(err.Error(), "empty chain_outbound_uri") {
		t.Fatalf("expected empty chain_outbound_uri error, got: %v", err)
	}

	// 3. Invalid/unrenderable chain_outbound_uri must fail closed.
	inb2.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "not-a-valid-uri",
	})
	if _, err := BuildConfig(sc, []*SingboxInbound{inb2}); err == nil {
		t.Fatal("expected invalid chain_outbound_uri error, got nil")
	}
}

func TestBuildConfigSingboxBinarySchemaCheck(t *testing.T) {
	binPath := findSingboxBinary(t)
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)
	privKey, pubKey := generateTestRealityKeypair(t, binPath)

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      binPath,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"log_level":        "info",
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}

	// Empty config check.
	emptyCfg, err := BuildConfig(sc, nil)
	if err != nil {
		t.Fatalf("BuildConfig(nil): %v", err)
	}
	assertSingboxCheckPasses(t, binPath, dir, emptyCfg)

	var inbounds []*SingboxInbound
	add := func(tag string, params map[string]any, meta *contracts.InboundMeta) {
		t.Helper()
		inb, err := fastAddBuildInbound(tag, params)
		if err != nil {
			t.Fatalf("fastAddBuildInbound(%q): %v", tag, err)
		}
		if meta != nil {
			inb.SetMeta(*meta)
		}
		inbounds = append(inbounds, inb)
	}

	// VLESS + Reality + vision
	add("vless-reality", map[string]any{
		"protocol":              "vless",
		"port":                  uint32(15001),
		"uuid":                  "11111111-1111-1111-1111-111111111111",
		"flow":                  "xtls-rprx-vision",
		"security":              "reality",
		"reality_target":        "www.apple.com:443",
		"reality_server_names":  []string{"www.apple.com"},
		"reality_short_ids":     []string{"0123456789abcdef"},
		"reality_private_key":   privKey,
		"reality_public_key":    pubKey,
		"reality_max_time_diff": "60",
	}, nil)

	// VLESS + ws / grpc / httpupgrade / h2
	add("vless-ws-tls", map[string]any{
		"protocol":  "vless",
		"port":      uint32(15002),
		"uuid":      "11111111-1111-1111-1111-111111111111",
		"transport": "ws",
		"ws_path":   "/ws",
		"ws_host":   "test.example.com",
		"security":  "tls",
		"sni":       "test.example.com",
		"cert_file": certFile,
		"key_file":  keyFile,
	}, nil)
	add("vless-grpc", map[string]any{
		"protocol":          "vless",
		"port":              uint32(15003),
		"uuid":              "11111111-1111-1111-1111-111111111111",
		"transport":         "grpc",
		"grpc_service_name": "GunService",
		"security":          "tls",
		"cert_file":         certFile,
		"key_file":          keyFile,
	}, nil)
	add("vless-httpupgrade", map[string]any{
		"protocol":         "vless",
		"port":             uint32(15004),
		"uuid":             "11111111-1111-1111-1111-111111111111",
		"transport":        "httpupgrade",
		"httpupgrade_path": "/upgrade",
		"httpupgrade_host": "test.example.com",
	}, nil)
	add("vless-h2-tls", map[string]any{
		"protocol":  "vless",
		"port":      uint32(15005),
		"uuid":      "11111111-1111-1111-1111-111111111111",
		"transport": "h2",
		"http_path": "/h2",
		"http_host": []string{"test.example.com"},
		"security":  "tls",
		"cert_file": certFile,
		"key_file":  keyFile,
	}, nil)

	// VMess across transports & alterId
	add("vmess-ws", map[string]any{
		"protocol":  "vmess",
		"port":      uint32(15006),
		"uuid":      "22222222-2222-2222-2222-222222222222",
		"alter_id":  1,
		"transport": "ws",
		"ws_path":   "/vmess-ws",
	}, nil)
	add("vmess-h2-reality", map[string]any{
		"protocol":             "vmess",
		"port":                 uint32(15007),
		"uuid":                 "22222222-2222-2222-2222-222222222222",
		"transport":            "h2",
		"http_path":            "/vmess-h2",
		"security":             "reality",
		"reality_target":       "www.apple.com:443",
		"reality_server_names": []string{"www.apple.com"},
		"reality_short_ids":    []string{"abcdef0123456789"},
		"reality_private_key":  privKey,
		"reality_public_key":   pubKey,
	}, nil)

	// Trojan + tls / reality / grpc
	add("trojan-grpc-tls", map[string]any{
		"protocol":          "trojan",
		"port":              uint32(15008),
		"password":          "trojan-pass",
		"transport":         "grpc",
		"grpc_service_name": "TrojanSvc",
		"security":          "tls",
		"min_version":       "1.2",
		"cert_file":         certFile,
		"key_file":          keyFile,
	}, nil)

	// Shadowsocks SS-2022 (all 3 ciphers) + shadow-tls v1/v2/v3
	add("ss-plain", map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(15009),
		"cipher":   "2022-blake3-chacha20-poly1305",
		"password": "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=",
		"udp":      false,
	}, nil)
	// 2022-blake3-aes-128-gcm requires 16-byte base64 key.
	add("ss-2022", map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(15010),
		"cipher":   "2022-blake3-aes-128-gcm",
		"password": "AAAAAAAAAAAAAAAAAAAAAA==",
		"udp":      true,
	}, nil)
	add("ss-stls-v1", map[string]any{
		"protocol":       "shadowsocks",
		"port":           uint32(15011),
		"cipher":         "2022-blake3-aes-128-gcm",
		"password":       "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":         "shadow-tls",
		"plugin_host":    "www.apple.com:443",
		"plugin_version": "1",
	}, nil)
	add("ss-stls-v2", map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(15012),
		"cipher":          "2022-blake3-aes-256-gcm",
		"password":        "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=",
		"plugin":          "shadow-tls",
		"plugin_host":     "www.apple.com:443",
		"plugin_version":  "2",
		"plugin_password": "stls-v2-password",
	}, nil)
	add("ss-stls-v3-chain", map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(15013),
		"cipher":          "2022-blake3-aes-128-gcm",
		"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":          "shadow-tls",
		"plugin_host":     "www.apple.com:443",
		"plugin_version":  "3",
		"plugin_password": "stls-v3-password",
	}, &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://user:pass@198.51.100.11:1080#exit1",
	})

	// Hysteria2 URL / file / proxy masquerade
	masqDir := filepath.Join(dir, "masq")
	if err := os.MkdirAll(masqDir, 0755); err != nil {
		t.Fatalf("mkdir masq: %v", err)
	}
	add("hy2-url", map[string]any{
		"protocol":                "hysteria2",
		"port":                    uint32(15014),
		"password":                "hy2-pass",
		"obfs":                    "salamander",
		"obfs_password":           "sal-pass",
		"up":                      "100 Mbps",
		"down":                    "200M",
		"masquerade":              "https://example.com",
		"ignore_client_bandwidth": true,
		"cert_file":               certFile,
		"key_file":                keyFile,
	}, nil)
	add("hy2-file", map[string]any{
		"protocol":   "hysteria2",
		"port":       uint32(15015),
		"password":   "hy2-pass-2",
		"masquerade": "file:" + masqDir,
		"cert_file":  certFile,
		"key_file":   keyFile,
	}, nil)
	add("hy2-proxy-chain", map[string]any{
		"protocol":   "hysteria2",
		"port":       uint32(15016),
		"password":   "hy2-pass-3",
		"masquerade": "proxy:https://example.com",
		"cert_file":  certFile,
		"key_file":   keyFile,
	}, &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "http://user:pass@198.51.100.12:8080#http-exit",
	})

	// TUIC with numeric ms heartbeat & snell/socks5 chain
	add("tuic-1", map[string]any{
		"protocol":              "tuic",
		"port":                  uint32(15017),
		"uuid":                  "33333333-3333-3333-3333-333333333333",
		"password":              "tuic-pass",
		"congestion_controller": "bbr",
		"zero_rtt_handshake":    true,
		"heartbeat_interval":    "10000",
		"cert_file":             certFile,
		"key_file":              keyFile,
	}, &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "snell://snell-psk@198.51.100.13:8443?version=4#snell-exit",
	})

	// AnyTLS with multi-line padding_scheme
	add("anytls-1", map[string]any{
		"protocol":       "anytls",
		"port":           uint32(15018),
		"password":       "any-pass",
		"padding_scheme": "stop=8\n0=30-30\n1=100-400",
		"cert_file":      certFile,
		"key_file":       keyFile,
	}, nil)

	fullCfg, err := BuildConfig(sc, inbounds)
	if err != nil {
		t.Fatalf("BuildConfig(full): %v", err)
	}
	assertSingboxCheckPasses(t, binPath, dir, fullCfg)
}

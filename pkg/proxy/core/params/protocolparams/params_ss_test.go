package protocolparams

import (
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func testSS2022Key(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestParseSS_Basic(t *testing.T) {
	key32 := testSS2022Key(32)
	pp, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": key32,
		"cipher":   "2022-blake3-aes-256-gcm",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.Protocol != contracts.ProtocolShadowsocks {
		t.Errorf("Protocol = %q, want shadowsocks", pp.Protocol)
	}
	if pp.SS == nil {
		t.Fatal("SS is nil")
	}
	if pp.SS.Password != key32 {
		t.Errorf("Password = %q", pp.SS.Password)
	}
	if pp.SS.Cipher != "2022-blake3-aes-256-gcm" {
		t.Errorf("Cipher = %q", pp.SS.Cipher)
	}
	if !pp.SS.UDP {
		t.Error("UDP should default to true")
	}
	if pp.Transport != nil {
		t.Error("Transport should be nil for SS")
	}
	if pp.Security != nil {
		t.Error("Security should be nil for SS")
	}
}

func TestParseSS_Alias_ss_and_method(t *testing.T) {
	key16 := testSS2022Key(16)
	raw := map[string]any{
		"protocol": "ss",
		"port":     uint32(8388),
		"password": key16,
		"method":   "2022-blake3-aes-128-gcm",
	}
	before := map[string]any{
		"protocol": "ss",
		"port":     uint32(8388),
		"password": key16,
		"method":   "2022-blake3-aes-128-gcm",
	}
	pp, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse with alias ss + method: %v", err)
	}
	if pp.Protocol != contracts.ProtocolShadowsocks {
		t.Errorf("Protocol = %q, want shadowsocks", pp.Protocol)
	}
	if pp.SS.Cipher != "2022-blake3-aes-128-gcm" {
		t.Errorf("Cipher = %q, want 2022-blake3-aes-128-gcm", pp.SS.Cipher)
	}
	if !reflect.DeepEqual(raw, before) {
		t.Errorf("Parse mutated raw map")
	}
}

func TestParseSS_AllSS2022Ciphers(t *testing.T) {
	cases := []struct {
		cipher string
		key    string
	}{
		{"2022-blake3-aes-128-gcm", testSS2022Key(16)},
		{"2022-blake3-aes-256-gcm", testSS2022Key(32)},
		{"2022-blake3-chacha20-poly1305", testSS2022Key(32)},
	}
	for _, tc := range cases {
		t.Run(tc.cipher, func(t *testing.T) {
			pp, err := Parse(map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(8388),
				"password": tc.key,
				"cipher":   tc.cipher,
			})
			if err != nil {
				t.Fatalf("Parse(%s): %v", tc.cipher, err)
			}
			if pp.SS.Cipher != tc.cipher || pp.SS.Password != tc.key {
				t.Fatalf("unexpected SS params: %+v", pp.SS)
			}
		})
	}
}

func TestParseSS_RejectsClassicAndInvalidCiphers(t *testing.T) {
	for _, badCipher := range []string{
		"aes-256-gcm",
		"aes-128-gcm",
		"chacha20-ietf-poly1305",
		"xchacha20-ietf-poly1305",
		"none",
		"2022-blake3-aes-256-gcm ", // exact match only
	} {
		t.Run(badCipher, func(t *testing.T) {
			_, err := Parse(map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(8388),
				"password": testSS2022Key(32),
				"cipher":   badCipher,
			})
			if !errors.Is(err, ErrProtocolNotSupported) {
				t.Fatalf("cipher %q: err = %v, want ErrProtocolNotSupported", badCipher, err)
			}
			if !strings.Contains(err.Error(), "SS-2022-only") {
				t.Fatalf("cipher %q: err should mention SS-2022-only, got %v", badCipher, err)
			}
		})
	}
}

func TestParseSS_RejectsConflictingCipherAndMethod(t *testing.T) {
	_, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": testSS2022Key(32),
		"cipher":   "2022-blake3-aes-256-gcm",
		"method":   "2022-blake3-aes-128-gcm",
	})
	if !errors.Is(err, ErrInvalidCombination) {
		t.Fatalf("expected ErrInvalidCombination, got %v", err)
	}
}

func TestParseSS_RejectsInvalid2022Password(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cipher string
		pw     string
	}{
		{"invalid_base64", "2022-blake3-aes-256-gcm", "not-base64!"},
		{"too_short_for_256", "2022-blake3-aes-256-gcm", testSS2022Key(16)},
		{"too_long_for_128", "2022-blake3-aes-128-gcm", testSS2022Key(32)},
		{"too_short_for_chacha", "2022-blake3-chacha20-poly1305", testSS2022Key(16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(8388),
				"password": tc.pw,
				"cipher":   tc.cipher,
			})
			if !errors.Is(err, ErrInvalidCombination) {
				t.Fatalf("expected ErrInvalidCombination, got %v", err)
			}
		})
	}
}

func TestParseSS_UDP_False(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": testSS2022Key(32),
		"cipher":   "2022-blake3-aes-256-gcm",
		"udp":      false,
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.UDP {
		t.Error("UDP should be false when explicitly set to false")
	}
}

func TestParseSS_UDP_StringFalse(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": testSS2022Key(32),
		"cipher":   "2022-blake3-aes-256-gcm",
		"udp":      "false",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.UDP {
		t.Error("UDP should be false when set to string false")
	}
}

func TestParseSS_MissingPassword(t *testing.T) {
	_, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"cipher":   "2022-blake3-aes-256-gcm",
	})
	if !errors.Is(err, ErrMissingRequired) {
		t.Errorf("expected ErrMissingRequired, got %v", err)
	}
}

func TestParseSS_MissingCipher(t *testing.T) {
	_, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": testSS2022Key(32),
	})
	if !errors.Is(err, ErrMissingRequired) {
		t.Errorf("expected ErrMissingRequired, got %v", err)
	}
}

func TestParseSS_Plugin_ObfsLocal(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol":    "shadowsocks",
		"port":        uint32(8388),
		"password":    testSS2022Key(32),
		"cipher":      "2022-blake3-aes-256-gcm",
		"plugin":      "obfs",
		"plugin_mode": "http",
		"plugin_host": "cdn.example.com",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.Plugin != "obfs" {
		t.Errorf("Plugin = %q, want obfs", pp.SS.Plugin)
	}
	if pp.SS.PluginOpts["mode"] != "http" {
		t.Errorf("PluginOpts[mode] = %q, want http", pp.SS.PluginOpts["mode"])
	}
	if pp.SS.PluginOpts["host"] != "cdn.example.com" {
		t.Errorf("PluginOpts[host] = %q", pp.SS.PluginOpts["host"])
	}
}

func TestParseSS_Plugin_V2RayPlugin(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol":    "shadowsocks",
		"port":        uint32(8388),
		"password":    testSS2022Key(32),
		"cipher":      "2022-blake3-aes-256-gcm",
		"plugin":      "v2ray-plugin",
		"plugin_mode": "websocket",
		"plugin_path": "/ws",
		"plugin_host": "cdn.example.com",
		"plugin_tls":  true,
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.Plugin != "v2ray-plugin" {
		t.Errorf("Plugin = %q", pp.SS.Plugin)
	}
	if pp.SS.PluginOpts["mode"] != "websocket" {
		t.Errorf("PluginOpts[mode] = %q", pp.SS.PluginOpts["mode"])
	}
	if pp.SS.PluginOpts["path"] != "/ws" {
		t.Errorf("PluginOpts[path] = %q", pp.SS.PluginOpts["path"])
	}
	if pp.SS.PluginOpts["tls"] != "true" {
		t.Errorf("PluginOpts[tls] = %q, want true", pp.SS.PluginOpts["tls"])
	}
}

func TestParseSS_Plugin_ShadowTLS(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(8388),
		"password":        testSS2022Key(32),
		"cipher":          "2022-blake3-aes-256-gcm",
		"plugin":          "shadow-tls",
		"plugin_host":     "www.microsoft.com",
		"plugin_password": "shadow-password",
		"plugin_version":  "3",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.Plugin != "shadow-tls" {
		t.Errorf("Plugin = %q", pp.SS.Plugin)
	}
	if pp.SS.PluginOpts["host"] != "www.microsoft.com" {
		t.Errorf("PluginOpts[host] = %q", pp.SS.PluginOpts["host"])
	}
	if pp.SS.PluginOpts["password"] != "shadow-password" {
		t.Errorf("PluginOpts[password] = %q", pp.SS.PluginOpts["password"])
	}
	if pp.SS.PluginOpts["version"] != "3" {
		t.Errorf("PluginOpts[version] = %q", pp.SS.PluginOpts["version"])
	}
}

func TestParseSS_NoPlugin_PluginOptsNil(t *testing.T) {
	pp, err := Parse(map[string]any{
		"protocol": "shadowsocks",
		"port":     uint32(8388),
		"password": testSS2022Key(32),
		"cipher":   "2022-blake3-aes-256-gcm",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pp.SS.Plugin != "" {
		t.Errorf("Plugin should be empty when not set, got %q", pp.SS.Plugin)
	}
	if pp.SS.PluginOpts != nil {
		t.Errorf("PluginOpts should be nil when no plugin, got %v", pp.SS.PluginOpts)
	}
}

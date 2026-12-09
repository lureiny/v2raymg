package mihomo

import (
	"errors"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestFromParams_Vmess(t *testing.T) {
	inb, err := FromParams("vmess-a", map[string]any{
		"protocol": "vmess",
		"port":     10001,
		"uuid":     "some-uuid",
	})
	if err != nil {
		t.Fatalf("FromParams: %v", err)
	}
	if inb.Protocol() != contracts.ProtocolVMess || inb.Port() != 10001 || inb.SharedCred.UUID != "some-uuid" {
		t.Errorf("unexpected inbound: %+v", inb)
	}
	if inb.ListenAddr() != "127.0.0.1" {
		t.Errorf("default listen_addr should be 127.0.0.1, got %q", inb.ListenAddr())
	}
}

func TestFromParams_Trojan(t *testing.T) {
	inb, err := FromParams("trojan-a", map[string]any{
		"protocol": "trojan",
		"port":     10002,
		"password": "pw",
	})
	if err != nil {
		t.Fatalf("FromParams: %v", err)
	}
	if inb.Protocol() != contracts.ProtocolTrojan || inb.SharedCred.Password != "pw" {
		t.Errorf("unexpected inbound: %+v", inb)
	}
}

func TestFromParams_Shadowsocks(t *testing.T) {
	inb, err := FromParams("ss-a", map[string]any{
		"protocol": "shadowsocks",
		"port":     10003,
		"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"cipher":   "2022-blake3-aes-128-gcm",
	})
	if err != nil {
		t.Fatalf("FromParams: %v", err)
	}
	if inb.SharedCred.Password != "MTIzNDU2Nzg5MDEyMzQ1Ng==" || inb.SharedCred.Cipher != "2022-blake3-aes-128-gcm" {
		t.Errorf("unexpected cred: %+v", inb.SharedCred)
	}
}

func TestFastAddBuildInbound_NormalizesSSAlias(t *testing.T) {
	for _, rawProto := range []string{"ss", "SS"} {
		t.Run(rawProto, func(t *testing.T) {
			inb, err := fastAddBuildInbound("ss-alias", map[string]any{
				"protocol": rawProto,
				"port":     uint32(10004),
				"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
				"cipher":   "2022-blake3-aes-128-gcm",
			})
			if err != nil {
				t.Fatalf("fastAddBuildInbound(%q): %v", rawProto, err)
			}
			if inb.Protocol() != contracts.ProtocolShadowsocks || inb.ProtocolParams == nil || inb.ProtocolParams.SS == nil {
				t.Fatalf("unexpected inbound from ss alias: proto=%q pp=%+v", inb.Protocol(), inb.ProtocolParams)
			}
		})
	}
}

func TestFromParams_RejectsClassicSS(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cipher string
		pw     string
	}{
		{"aes-128-gcm", "aes-128-gcm", "MTIzNDU2Nzg5MDEyMzQ1Ng=="},
		{"aes-256-gcm", "aes-256-gcm", "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE="},
		{"chacha20-ietf-poly1305", "chacha20-ietf-poly1305", "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE="},
		{"short-key-2022-256", "2022-blake3-aes-256-gcm", "MTIzNDU2Nzg5MDEyMzQ1Ng=="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FromParams("ss-bad", map[string]any{
				"protocol": "shadowsocks",
				"port":     10003,
				"password": tc.pw,
				"cipher":   tc.cipher,
			}); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestFromParams_ListenAddrOverride(t *testing.T) {
	inb, err := FromParams("t", map[string]any{
		"protocol":    "vmess",
		"port":        10001,
		"uuid":        "u",
		"listen_addr": "0.0.0.0",
	})
	if err != nil {
		t.Fatalf("FromParams: %v", err)
	}
	if inb.ListenAddr() != "0.0.0.0" {
		t.Errorf("listen_addr override not applied: got %q", inb.ListenAddr())
	}
}

func TestFromParams_ErrorPaths(t *testing.T) {
	tests := []struct {
		name       string
		params     map[string]any
		wantErr    error
		wantSubstr string
	}{
		{
			name:       "missing protocol",
			params:     map[string]any{"port": 10001, "uuid": "u"},
			wantSubstr: `"protocol" required`,
		},
		{
			// Phase 7 wired AnyTLS — every contracts.Protocol now has a
			// container path, so there's no remaining built-in protocol
			// that triggers ErrProtocolNotSupported. Use an unrecognised
			// scheme string instead.
			name:    "unknown protocol",
			params:  map[string]any{"protocol": "nonesuch", "port": 10001, "password": "pw"},
			wantErr: ErrProtocolNotSupported,
		},
		{
			name:       "missing port",
			params:     map[string]any{"protocol": "vmess", "uuid": "u"},
			wantSubstr: `"port" required`,
		},
		{
			name:       "port out of range (too high)",
			params:     map[string]any{"protocol": "vmess", "port": 70000, "uuid": "u"},
			wantSubstr: `out of range`,
		},
		{
			name:       "port negative",
			params:     map[string]any{"protocol": "vmess", "port": -1, "uuid": "u"},
			wantSubstr: `out of range`,
		},
		{
			name:       "port not numeric",
			params:     map[string]any{"protocol": "vmess", "port": "10001", "uuid": "u"},
			wantSubstr: `must be numeric`,
		},
		{
			name:       "port fractional float",
			params:     map[string]any{"protocol": "vmess", "port": 10001.5, "uuid": "u"},
			wantSubstr: `must be integer`,
		},
		{
			name:       "vmess missing uuid",
			params:     map[string]any{"protocol": "vmess", "port": 10001},
			wantSubstr: `"uuid" required`,
		},
		{
			name:       "vmess empty uuid",
			params:     map[string]any{"protocol": "vmess", "port": 10001, "uuid": ""},
			wantSubstr: `must not be empty`,
		},
		{
			name:       "trojan missing password",
			params:     map[string]any{"protocol": "trojan", "port": 10001},
			wantSubstr: `"password" required`,
		},
		{
			name:       "shadowsocks missing cipher",
			params:     map[string]any{"protocol": "shadowsocks", "port": 10001, "password": "pw"},
			wantSubstr: `"cipher" required`,
		},
		{
			name: "port below [100, 65535] fails final Validate",
			// port=50 decodes fine from requirePort but trips
			// DefaultInbound.Validate's 100..65535 bound.
			params:     map[string]any{"protocol": "vmess", "port": 50, "uuid": "u"},
			wantSubstr: `port`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromParams("tag", tc.params)
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("err should wrap %v, got: %v", tc.wantErr, err)
			}
			if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("err should contain %q, got: %v", tc.wantSubstr, err)
			}
		})
	}
}

func TestFromParams_PortAcceptsAllNumericShapes(t *testing.T) {
	// int32 in particular is the shape produced by proto-generated structs
	// (pkg/rpc/proto/rpc_server.pb.go FastAddInboundReq.Port is int32); a
	// regression that drops it would silently break the RPC dispatch path
	// when stage 5/6 wires mihomo into getContainerByType.
	shapes := map[string]any{
		"uint32":  uint32(10001),
		"uint16":  uint16(10001),
		"uint":    uint(10001),
		"int":     int(10001),
		"int32":   int32(10001),
		"int64":   int64(10001),
		"float64": float64(10001),
	}
	for name, portVal := range shapes {
		t.Run(name, func(t *testing.T) {
			inb, err := FromParams("t", map[string]any{
				"protocol": "vmess",
				"port":     portVal,
				"uuid":     "u",
			})
			if err != nil {
				t.Fatalf("FromParams: %v", err)
			}
			if inb.Port() != 10001 {
				t.Errorf("port = %d, want 10001", inb.Port())
			}
		})
	}
}

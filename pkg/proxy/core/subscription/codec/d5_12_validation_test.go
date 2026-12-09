package codec

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestHostPort_PreventsDoubleBracketsOnIPv6(t *testing.T) {
	if got := hostPort("2001:db8::1", 443); got != "[2001:db8::1]:443" {
		t.Fatalf("unbracketed IPv6 = %q, want [2001:db8::1]:443", got)
	}
	if got := hostPort("[2001:db8::1]", 443); got != "[2001:db8::1]:443" {
		t.Fatalf("already-bracketed IPv6 = %q, want [2001:db8::1]:443", got)
	}
	if got := hostPort("example.com", 443); got != "example.com:443" {
		t.Fatalf("hostname = %q, want example.com:443", got)
	}
}

func TestDecode_RejectsInvalidPortsAndMalformedHosts(t *testing.T) {
	badURIs := []struct {
		name string
		uri  string
	}{
		{"vless port > 65535", "vless://uuid@example.com:70000#n"},
		{"vless empty host", "vless://uuid@:443#n"},
		{"vless non-ip bracketed", "vless://uuid@[not-an-ip]:443#n"},
		{"vless double bracketed", "vless://uuid@[[::1]]:443#n"},
		{"trojan port > 65535", "trojan://pass@example.com:65536#n"},
		{"trojan empty host", "trojan://pass@:443#n"},
		{"ss port > 65535", "ss://" + base64.URLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + "@example.com:65536#n"},
		{"ss full b64 port > 65535", "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:pw@example.com:70000")) + "#n"},
		{"ss full b64 bracketed non-ip", "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:pw@[not-ip]:8388")) + "#n"},
		{"ss empty host", "ss://" + base64.URLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + "@:8388#n"},
		{"hy2 port > 65535", "hy2://pass@example.com:65536#n"},
		{"hy2 empty host", "hy2://pass@:443#n"},
		{"tuic port > 65535", "tuic://uuid:pass@example.com:65536#n"},
		{"tuic empty host", "tuic://uuid:pass@:443#n"},
		{"anytls port > 65535", "anytls://pass@example.com:65536#n"},
		{"anytls empty host", "anytls://pass@:443#n"},
		{"snell port > 65535", "snell://psk@example.com:65536?version=5#n"},
		{"snell empty host", "snell://psk@:443?version=5#n"},
		{"http bracketed non-ip", "http://u:p@[not-ip]:8080#n"},
		{"socks5 bracketed non-ip", "socks5://u:p@[not-ip]:1080#n"},
	}
	for _, tc := range badURIs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Decode(tc.uri); err == nil {
				t.Errorf("Decode(%q) succeeded, expected error", tc.uri)
			}
		})
	}

	// Port 65535 boundary must still succeed.
	n, err := Decode("vless://11111111-1111-1111-1111-111111111111@example.com:65535#max")
	if err != nil {
		t.Fatalf("Decode port 65535 failed: %v", err)
	}
	if vl := n.(*VLessNode); vl.Port != 65535 {
		t.Fatalf("Port = %d, want 65535", vl.Port)
	}
}

func TestDecodeVMess_PortAndIPv6Validation(t *testing.T) {
	makeVMess := func(payload map[string]any) string {
		raw, _ := json.Marshal(payload)
		return "vmess://" + base64.StdEncoding.EncodeToString(raw)
	}

	badPayloads := []map[string]any{
		{"v": "2", "add": "example.com", "port": 70000, "id": "uuid"},
		{"v": "2", "add": "example.com", "port": "65536", "id": "uuid"},
		{"v": "2", "add": "example.com", "port": float64(-1), "id": "uuid"},
		{"v": "2", "add": "example.com", "port": float64(443.5), "id": "uuid"},
		{"v": "2", "add": "[[::1]]", "port": 443, "id": "uuid"},
		{"v": "2", "add": "[not-an-ip]", "port": 443, "id": "uuid"},
		{"v": "2", "add": "2001::1::2", "port": 443, "id": "uuid"},
		{"v": "2", "add": "1.2.3.4:443", "port": 443, "id": "uuid"},
	}
	for i, p := range badPayloads {
		if _, err := DecodeVMess(makeVMess(p)); err == nil {
			t.Errorf("case %d (%v): expected error, got nil", i, p)
		}
	}

	// Bracketed IPv6 in add unwraps cleanly to canonical bare IPv6 literal.
	node, err := DecodeVMess(makeVMess(map[string]any{
		"v": "2", "ps": "v6", "add": "[2001:db8::1]", "port": "65535", "id": "uuid",
	}))
	if err != nil {
		t.Fatalf("DecodeVMess valid bracketed IPv6 failed: %v", err)
	}
	if node.Host != "2001:db8::1" || node.Port != 65535 {
		t.Fatalf("got Host=%q Port=%d, want 2001:db8::1 / 65535", node.Host, node.Port)
	}
	if strings.Contains(node.Encode(), "[[") {
		t.Fatalf("unexpected double brackets in %s", node.Encode())
	}
}

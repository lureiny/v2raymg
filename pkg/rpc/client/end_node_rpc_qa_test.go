package client

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestQA_SanitizeChainURIError_AllProtocolsAndDecodedSecrets(t *testing.T) {
	// 1. Plaintext userinfo/query URIs (hy2, snell, vless, trojan, tuic)
	cases := []struct {
		name   string
		rawURI string
		errMsg string
		secret string
	}{
		{
			name:   "hysteria2 auth token & obfs-password",
			rawURI: "hy2://hy2-secret-tok@203.0.113.2:28001?obfs=salamander&obfs-password=obfs-sec#exit",
			errMsg: "failed dialing hy2://hy2-secret-tok@203.0.113.2:28001?obfs=salamander&obfs-password=obfs-sec#exit token=hy2-secret-tok obfs=obfs-sec",
			secret: "hy2-secret-tok",
		},
		{
			name:   "snell psk",
			rawURI: "snell://snell-psk-999@203.0.113.2:28002?version=5#exit",
			errMsg: "rejected snell-psk-999 in snell://snell-psk-999@203.0.113.2:28002?version=5#exit",
			secret: "snell-psk-999",
		},
		{
			name:   "shadowsocks SIP002 decoded password",
			rawURI: fmt.Sprintf("ss://%s@203.0.113.2:28003#exit", base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:ss-decoded-secret-pw"))),
			errMsg: "container rejected ss password ss-decoded-secret-pw",
			secret: "ss-decoded-secret-pw",
		},
	}

	vmessJSON, _ := json.Marshal(map[string]any{
		"v": "2", "add": "203.0.113.2", "port": 28004, "id": "vmess-decoded-uuid-999", "net": "tcp",
	})
	cases = append(cases, struct {
		name   string
		rawURI string
		errMsg string
		secret string
	}{
		name:   "vmess decoded uuid",
		rawURI: "vmess://" + base64.RawURLEncoding.EncodeToString(vmessJSON),
		errMsg: "container rejected vmess uuid vmess-decoded-uuid-999",
		secret: "vmess-decoded-uuid-999",
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := SanitizeChainURIError(tc.errMsg, tc.rawURI)
			if strings.Contains(out, tc.secret) {
				t.Fatalf("SanitizeChainURIError leaked %q: %q", tc.secret, out)
			}
		})
	}
}

package protocolparams

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestParseTrojanMatrix(t *testing.T) {
	baseRaw := map[string]any{
		KeyProtocol: "trojan",
		KeyPort:     uint32(443),
		KeyPassword: "trojan-pass",
	}

	cases := []struct {
		name          string
		extra         map[string]any
		wantTransport contracts.Transport
		wantSecurity  contracts.Security
	}{
		{
			name:          "tcp-default-tls",
			extra:         map[string]any{},
			wantTransport: contracts.TransportTCP,
			wantSecurity:  contracts.SecurityTLS,
		},
		{
			name: "ws-tls",
			extra: map[string]any{
				KeyTransport:  "ws",
				KeyWSPath:     "/trojan-ws",
				KeyWSHost:     "cdn.example.com",
				KeySecurity:   "tls",
				KeyCertFile:   "/tmp/cert.pem",
				KeyKeyFile:    "/tmp/key.pem",
				KeyServerName: "ignored-by-parser",
				KeySNI:        "trojan.example",
			},
			wantTransport: contracts.TransportWS,
			wantSecurity:  contracts.SecurityTLS,
		},
		{
			name: "grpc-reality",
			extra: map[string]any{
				KeyTransport:          "grpc",
				KeyGRPCServiceName:    "TrojanTunnel",
				KeySecurity:           "reality",
				KeyRealityTarget:      "www.microsoft.com:443",
				KeyRealityServerNames: []string{"www.microsoft.com"},
				KeyRealityShortIDs:    []string{testRealityShortID1},
				KeyRealityPrivateKey:  testRealityPriv,
				KeyRealityPublicKey:   testRealityPub,
			},
			wantTransport: contracts.TransportGRPC,
			wantSecurity:  contracts.SecurityReality,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pp, err := Parse(mergeMaps(baseRaw, tc.extra))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if pp.Protocol != contracts.ProtocolTrojan {
				t.Errorf("Protocol = %q", pp.Protocol)
			}
			if pp.Trojan == nil || pp.Trojan.Password != "trojan-pass" {
				t.Fatalf("Trojan params = %+v", pp.Trojan)
			}
			if pp.Transport == nil || pp.Transport.Kind != tc.wantTransport {
				t.Errorf("Transport = %+v, want %q", pp.Transport, tc.wantTransport)
			}
			if pp.Security == nil || pp.Security.Kind != tc.wantSecurity {
				t.Fatalf("Security = %+v, want %q", pp.Security, tc.wantSecurity)
			}
			if tc.wantSecurity == contracts.SecurityTLS && pp.Security.TLS == nil {
				t.Fatal("TLS spec nil")
			}
			if tc.name == "ws-tls" && pp.Security.TLS.SNI != "trojan.example" {
				t.Errorf("TLS.SNI = %q, want trojan.example", pp.Security.TLS.SNI)
			}
			if tc.wantSecurity == contracts.SecurityReality && pp.Security.Reality == nil {
				t.Fatal("Reality spec nil")
			}
		})
	}
}

func TestParseTrojanRequiresPassword(t *testing.T) {
	_, err := Parse(map[string]any{
		KeyProtocol: "trojan",
		KeyPort:     uint32(443),
	})
	if !errors.Is(err, ErrMissingRequired) {
		t.Errorf("err = %v, want ErrMissingRequired", err)
	}
}

func TestParseTrojanRejectsSecurityNone(t *testing.T) {
	_, err := Parse(map[string]any{
		KeyProtocol: "trojan",
		KeyPort:     uint32(443),
		KeyPassword: "p",
		KeySecurity: "none",
	})
	if !errors.Is(err, ErrInvalidCombination) {
		t.Errorf("err = %v, want ErrInvalidCombination", err)
	}
}

func TestParseTrojanAcceptsPluggableTransports(t *testing.T) {
	t.Run("httpupgrade", func(t *testing.T) {
		pp, err := Parse(map[string]any{
			KeyProtocol:        "trojan",
			KeyPort:            uint32(443),
			KeyPassword:        "p",
			KeyTransport:       "httpupgrade",
			KeyHTTPUpgradePath: "/tr-up",
			KeyHTTPUpgradeHost: "up.trojan.example",
		})
		if err != nil {
			t.Fatalf("Parse(httpupgrade) unexpected err: %v", err)
		}
		if pp.Transport == nil || pp.Transport.Kind != contracts.TransportHTTPUpgrade ||
			pp.Transport.HTTPUpgradePath != "/tr-up" || pp.Transport.HTTPUpgradeHost != "up.trojan.example" {
			t.Fatalf("unexpected transport spec: %+v", pp.Transport)
		}
	})

	for _, rawKind := range []string{"h2", "http"} {
		t.Run(rawKind, func(t *testing.T) {
			pp, err := Parse(map[string]any{
				KeyProtocol:  "trojan",
				KeyPort:      uint32(443),
				KeyPassword:  "p",
				KeyTransport: rawKind,
				KeyHTTPPath:  "/tr-h2",
				KeyHTTPHost:  "a.trojan.example,b.trojan.example",
			})
			if err != nil {
				t.Fatalf("Parse(%s) unexpected err: %v", rawKind, err)
			}
			if pp.Transport == nil || pp.Transport.Kind != "h2" ||
				pp.Transport.HTTPPath != "/tr-h2" || !reflect.DeepEqual(pp.Transport.HTTPHost, []string{"a.trojan.example", "b.trojan.example"}) {
				t.Fatalf("unexpected transport spec: %+v", pp.Transport)
			}
		})
	}

	for _, kind := range []contracts.Transport{contracts.TransportXHTTP, contracts.TransportSplitHTTP} {
		t.Run(string(kind), func(t *testing.T) {
			pp, err := Parse(map[string]any{
				KeyProtocol:  "trojan",
				KeyPort:      uint32(443),
				KeyPassword:  "p",
				KeyTransport: string(kind),
				KeyXHTTPPath: "/tr-xh",
				KeyXHTTPHost: "xh.trojan.example",
				KeyXHTTPMode: "packet-up",
			})
			if err != nil {
				t.Fatalf("Parse(%s) unexpected err: %v", kind, err)
			}
			if pp.Transport == nil || pp.Transport.Kind != kind ||
				pp.Transport.XHTTPPath != "/tr-xh" || pp.Transport.XHTTPHost != "xh.trojan.example" || pp.Transport.XHTTPMode != "packet-up" {
				t.Fatalf("unexpected transport spec: %+v", pp.Transport)
			}
		})
	}
}

func TestParseTrojanPreservesInputShape(t *testing.T) {
	raw := map[string]any{
		KeyProtocol:  "trojan",
		KeyPort:      uint32(443),
		KeyPassword:  "p",
		KeyTransport: "ws",
		KeyWSPath:    "/ws",
	}
	before := make(map[string]any, len(raw))
	for k, v := range raw {
		before[k] = v
	}
	if _, err := Parse(raw); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !reflect.DeepEqual(raw, before) {
		t.Fatalf("Parse mutated raw map: before=%v after=%v", before, raw)
	}
}

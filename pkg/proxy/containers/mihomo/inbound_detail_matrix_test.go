package mihomo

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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
)

type mihomoMatrixCase struct {
	name              string
	tag               string
	params            map[string]any
	wantProtocol      contracts.Protocol
	wantListenAddr    string
	wantTransport     contracts.Transport
	wantSecurity      contracts.Security
	wantInboundType   contracts.InboundType
	wantAccessTags    []string
	wantRemark        string
	wantChainProtocol string
	wantChainTarget   string
	wantExtKeys       map[string]any
	wantAbsentKeys    []string
	secretStrings     []string
	chainSecrets      []string
	mutatableKeys     []string
}

func writeMihomoTestCertPair(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mihomo-matrix.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"mihomo-matrix.example.com", "localhost"},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certFile, keyFile
}

func generateMihomoRealityKeyPair(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ecdh X25519 GenerateKey: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.Bytes()),
		base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())
}

func TestMihomoInboundDetail_FastAddMatrix(t *testing.T) {
	certFile, keyFile := writeMihomoTestCertPair(t)
	realityPriv, realityPub := generateMihomoRealityKeyPair(t)

	ss2022Key16 := base64.StdEncoding.EncodeToString([]byte("0123456789012345"))
	ss2022Key32 := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))

	const (
		chainUser = "mihomouser"
		chainPass = "mihomo-chain-s3cr3t"
		chainURI  = "socks5://mihomouser:mihomo-chain-s3cr3t@127.0.0.1:1080#MihomoChain"
	)

	const (
		testUUID       = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		trojanPass     = "mihomo-trojan-secret"
		ssPass         = "mihomo-ss-secret"
		stlsPluginPass = "mihomo-shadowtls-secret"
		hy2Pass        = "mihomo-hy2-secret"
		hy2ObfsPass    = "mihomo-hy2-obfs-secret"
		tuicPass       = "mihomo-tuic-secret"
		anytlsPass     = "mihomo-anytls-secret"
		shortID        = "0123456789abcdef"
	)

	cases := []mihomoMatrixCase{
		// ---- VLESS (10) ----
		{
			name: "vless/tcp+tls",
			tag:  "mh-vless-tcp-tls",
			params: map[string]any{
				"protocol":               "vless",
				"port":                   uint32(25101),
				"transport":              "tcp",
				"security":               "tls",
				"uuid":                   testUUID,
				"sni":                    "vless-tls.example.com",
				"alpn":                   []string{"h2", "http/1.1"},
				"cert_file":              certFile,
				"key_file":               keyFile,
				"cert_source":            "file",
				"skip_cert_verify":       true,
				"tls_min_version":        "1.2",
				"tls_reject_unknown_sni": true,
				"utls_fingerprint":       "chrome",
				"access_tags":            []string{"vip"},
				"remark":                 "Mihomo VLESS TLS",
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantAccessTags:  []string{"vip"},
			wantRemark:      "Mihomo VLESS TLS",
			wantExtKeys: map[string]any{
				"sni":                "vless-tls.example.com",
				"alpn":               []string{"h2", "http/1.1"},
				"cert_source":        "file",
				"skip_cert_verify":   true,
				"min_version":        "1.2",
				"reject_unknown_sni": true,
				"utls_fingerprint":   "chrome",
				"inbound_type":       "direct",
			},
			secretStrings: []string{testUUID},
			mutatableKeys: []string{"alpn"},
		},
		{
			name: "vless/tcp+reality",
			tag:  "mh-vless-tcp-reality",
			params: map[string]any{
				"protocol":             "vless",
				"port":                 uint32(25102),
				"transport":            "tcp",
				"security":             "reality",
				"uuid":                 testUUID,
				"flow":                 "xtls-rprx-vision",
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com", "microsoft.com"},
				"reality_short_ids":    []string{shortID},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityReality,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"flow":                 "xtls-rprx-vision",
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com", "microsoft.com"},
				"reality_short_ids":    []string{shortID},
				"reality_public_key":   realityPub,
			},
			secretStrings: []string{testUUID, realityPriv},
			mutatableKeys: []string{"reality_server_names", "reality_short_ids"},
		},
		{
			name: "vless/tcp+none",
			tag:  "mh-vless-tcp-none",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(25103),
				"transport": "tcp",
				"security":  "none",
				"uuid":      testUUID,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			secretStrings:   []string{testUUID},
		},
		{
			name: "vless/ws+tls",
			tag:  "mh-vless-ws-tls",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(25104),
				"transport": "ws",
				"security":  "tls",
				"uuid":      testUUID,
				"ws_path":   "/mh-vless-ws",
				"ws_host":   "ws.example.com",
				"sni":       "ws.example.com",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"ws_path": "/mh-vless-ws",
				"ws_host": "ws.example.com",
				"sni":     "ws.example.com",
			},
			secretStrings: []string{testUUID},
		},
		{
			name: "vless/ws+none",
			tag:  "mh-vless-ws-none",
			params: map[string]any{
				"protocol":  "vless",
				"port":      uint32(25105),
				"transport": "ws",
				"security":  "none",
				"uuid":      testUUID,
				"ws_path":   "/mh-vless-plain",
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"ws_path": "/mh-vless-plain"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vless/grpc+tls",
			tag:  "mh-vless-grpc-tls",
			params: map[string]any{
				"protocol":          "vless",
				"port":              uint32(25106),
				"transport":         "grpc",
				"security":          "tls",
				"uuid":              testUUID,
				"grpc_service_name": "mhvlessgrpc",
				"cert_file":         certFile,
				"key_file":          keyFile,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"grpc_service_name": "mhvlessgrpc"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vless/grpc+reality",
			tag:  "mh-vless-grpc-reality",
			params: map[string]any{
				"protocol":             "vless",
				"port":                 uint32(25107),
				"transport":            "grpc",
				"security":             "reality",
				"uuid":                 testUUID,
				"grpc_service_name":    "mhrealitygrpc",
				"reality_target":       "www.apple.com:443",
				"reality_server_names": []string{"www.apple.com"},
				"reality_short_ids":    []string{shortID},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityReality,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"grpc_service_name":  "mhrealitygrpc",
				"reality_target":     "www.apple.com:443",
				"reality_public_key": realityPub,
			},
			secretStrings: []string{testUUID, realityPriv},
		},
		{
			name: "vless/xhttp+tls",
			tag:  "mh-vless-xhttp-tls",
			params: map[string]any{
				"protocol":   "vless",
				"port":       uint32(25108),
				"transport":  "xhttp",
				"security":   "tls",
				"uuid":       testUUID,
				"xhttp_path": "/mh-xhttp",
				"xhttp_host": "xhttp.example.com",
				"xhttp_mode": "auto",
				"cert_file":  certFile,
				"key_file":   keyFile,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportXHTTP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"xhttp_path": "/mh-xhttp",
				"xhttp_host": "xhttp.example.com",
				"xhttp_mode": "auto",
			},
			secretStrings: []string{testUUID},
		},
		{
			name: "vless/splithttp+tls",
			tag:  "mh-vless-splithttp-tls",
			params: map[string]any{
				"protocol":   "vless",
				"port":       uint32(25109),
				"transport":  "splithttp",
				"security":   "tls",
				"uuid":       testUUID,
				"xhttp_path": "/mh-split",
				"cert_file":  certFile,
				"key_file":   keyFile,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportSplitHTTP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"xhttp_path": "/mh-split"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vless/chain",
			tag:  "mh-vless-chain",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(25110),
				"transport":    "tcp",
				"security":     "tls",
				"uuid":         testUUID,
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
				"access_tags":  []string{"vip", "team-b"},
			},
			wantProtocol:      contracts.ProtocolVLess,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantAccessTags:    []string{"team-b", "vip"},
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			wantExtKeys:       map[string]any{"inbound_type": "chain"},
			secretStrings:     []string{testUUID},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- VMess (9 via FastAddInbound; legacy SharedCred tested separately) ----
		{
			name: "vmess/tcp+none",
			tag:  "mh-vmess-tcp-none",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(25201),
				"transport": "tcp",
				"security":  "none",
				"uuid":      testUUID,
				"alter_id":  2,
				"cipher":    "aes-128-gcm",
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"alter_id": 2, "cipher": "aes-128-gcm"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/tcp+tls",
			tag:  "mh-vmess-tcp-tls",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(25202),
				"transport": "tcp",
				"security":  "tls",
				"uuid":      testUUID,
				"sni":       "vmess-tls.example.com",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"sni": "vmess-tls.example.com"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/tcp+reality",
			tag:  "mh-vmess-tcp-reality",
			params: map[string]any{
				"protocol":             "vmess",
				"port":                 uint32(25203),
				"transport":            "tcp",
				"security":             "reality",
				"uuid":                 testUUID,
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{shortID},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityReality,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"reality_public_key": realityPub},
			secretStrings:   []string{testUUID, realityPriv},
		},
		{
			name: "vmess/ws+none",
			tag:  "mh-vmess-ws-none",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(25204),
				"transport": "ws",
				"security":  "none",
				"uuid":      testUUID,
				"ws_path":   "/vmess-plain",
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"ws_path": "/vmess-plain"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/ws+tls",
			tag:  "mh-vmess-ws-tls",
			params: map[string]any{
				"protocol":  "vmess",
				"port":      uint32(25205),
				"transport": "ws",
				"security":  "tls",
				"uuid":      testUUID,
				"ws_path":   "/vmess-tls",
				"ws_host":   "vmess-ws.example.com",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"ws_path": "/vmess-tls", "ws_host": "vmess-ws.example.com"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/grpc+none",
			tag:  "mh-vmess-grpc-none",
			params: map[string]any{
				"protocol":          "vmess",
				"port":              uint32(25206),
				"transport":         "grpc",
				"security":          "none",
				"uuid":              testUUID,
				"grpc_service_name": "vmessgrpc",
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"grpc_service_name": "vmessgrpc"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/grpc+tls",
			tag:  "mh-vmess-grpc-tls",
			params: map[string]any{
				"protocol":          "vmess",
				"port":              uint32(25207),
				"transport":         "grpc",
				"security":          "tls",
				"uuid":              testUUID,
				"grpc_service_name": "vmessgrpctls",
				"cert_file":         certFile,
				"key_file":          keyFile,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"grpc_service_name": "vmessgrpctls"},
			secretStrings:   []string{testUUID},
		},
		{
			name: "vmess/grpc+reality",
			tag:  "mh-vmess-grpc-reality",
			params: map[string]any{
				"protocol":             "vmess",
				"port":                 uint32(25208),
				"transport":            "grpc",
				"security":             "reality",
				"uuid":                 testUUID,
				"grpc_service_name":    "vmessgrpcreality",
				"reality_target":       "www.apple.com:443",
				"reality_server_names": []string{"www.apple.com"},
				"reality_short_ids":    []string{shortID},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityReality,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"grpc_service_name": "vmessgrpcreality", "reality_public_key": realityPub},
			secretStrings:   []string{testUUID, realityPriv},
		},
		{
			name: "vmess/chain",
			tag:  "mh-vmess-chain",
			params: map[string]any{
				"protocol":     "vmess",
				"port":         uint32(25209),
				"transport":    "ws",
				"security":     "tls",
				"uuid":         testUUID,
				"ws_path":      "/vmess-chain",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolVMess,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportWS,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			wantExtKeys:       map[string]any{"ws_path": "/vmess-chain"},
			secretStrings:     []string{testUUID},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- Trojan (5 via FastAddInbound; legacy SharedCred tested separately) ----
		{
			name: "trojan/tcp+tls",
			tag:  "mh-trojan-tcp-tls",
			params: map[string]any{
				"protocol":  "trojan",
				"port":      uint32(25301),
				"transport": "tcp",
				"security":  "tls",
				"password":  trojanPass,
				"sni":       "trojan.example.com",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"sni": "trojan.example.com"},
			secretStrings:   []string{trojanPass},
		},
		{
			name: "trojan/tcp+reality",
			tag:  "mh-trojan-tcp-reality",
			params: map[string]any{
				"protocol":             "trojan",
				"port":                 uint32(25302),
				"transport":            "tcp",
				"security":             "reality",
				"password":             trojanPass,
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{shortID},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityReality,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"reality_public_key": realityPub},
			secretStrings:   []string{trojanPass, realityPriv},
		},
		{
			name: "trojan/ws+tls",
			tag:  "mh-trojan-ws-tls",
			params: map[string]any{
				"protocol":  "trojan",
				"port":      uint32(25303),
				"transport": "ws",
				"security":  "tls",
				"password":  trojanPass,
				"ws_path":   "/trojan-ws",
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportWS,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"ws_path": "/trojan-ws"},
			secretStrings:   []string{trojanPass},
		},
		{
			name: "trojan/grpc+tls",
			tag:  "mh-trojan-grpc-tls",
			params: map[string]any{
				"protocol":          "trojan",
				"port":              uint32(25304),
				"transport":         "grpc",
				"security":          "tls",
				"password":          trojanPass,
				"grpc_service_name": "trojangrpc",
				"cert_file":         certFile,
				"key_file":          keyFile,
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportGRPC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"grpc_service_name": "trojangrpc"},
			secretStrings:   []string{trojanPass},
		},
		{
			name: "trojan/chain",
			tag:  "mh-trojan-chain",
			params: map[string]any{
				"protocol":     "trojan",
				"port":         uint32(25305),
				"transport":    "tcp",
				"security":     "tls",
				"password":     trojanPass,
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
				"remark":       "Custom Trojan Chain",
			},
			wantProtocol:      contracts.ProtocolTrojan,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "Custom Trojan Chain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{trojanPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- Shadowsocks (10 via FastAddInbound; legacy SharedCred tested separately) ----
		{
			name: "ss/aes-256-gcm",
			tag:  "mh-ss-aes256",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25401),
				"cipher":   "aes-256-gcm",
				"password": ssPass,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "aes-256-gcm", "udp": true},
			secretStrings:   []string{ssPass},
		},
		{
			name: "ss/aes-128-gcm",
			tag:  "mh-ss-aes128",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25402),
				"cipher":   "aes-128-gcm",
				"password": ssPass,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "aes-128-gcm", "udp": true},
			secretStrings:   []string{ssPass},
		},
		{
			name: "ss/chacha20-ietf-poly1305",
			tag:  "mh-ss-chacha20",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25403),
				"cipher":   "chacha20-ietf-poly1305",
				"password": ssPass,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "chacha20-ietf-poly1305", "udp": true},
			secretStrings:   []string{ssPass},
		},
		{
			name: "ss/2022-blake3-aes-128-gcm",
			tag:  "mh-ss-2022-128",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25404),
				"cipher":   "2022-blake3-aes-128-gcm",
				"password": ss2022Key16,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "2022-blake3-aes-128-gcm", "udp": true},
			secretStrings:   []string{ss2022Key16},
		},
		{
			name: "ss/2022-blake3-aes-256-gcm",
			tag:  "mh-ss-2022-256",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25405),
				"cipher":   "2022-blake3-aes-256-gcm",
				"password": ss2022Key32,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "2022-blake3-aes-256-gcm", "udp": true},
			secretStrings:   []string{ss2022Key32},
		},
		{
			name: "ss/udp_true",
			tag:  "mh-ss-udp",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25406),
				"cipher":   "aes-256-gcm",
				"password": ssPass,
				"udp":      true,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "aes-256-gcm", "udp": true},
			secretStrings:   []string{ssPass},
		},
		{
			name: "ss/udp_false",
			tag:  "mh-ss-udp-false",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     uint32(25411),
				"cipher":   "aes-256-gcm",
				"password": ssPass,
				"udp":      false,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"cipher": "aes-256-gcm", "udp": false},
			secretStrings:   []string{ssPass},
		},
		{
			name: "ss/obfs-local",
			tag:  "mh-ss-obfs",
			params: map[string]any{
				"protocol":    "shadowsocks",
				"port":        uint32(25407),
				"cipher":      "aes-256-gcm",
				"password":    ssPass,
				"plugin":      "obfs-local",
				"plugin_mode": "http",
				"plugin_host": "cdn.example.com",
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"plugin":      "obfs-local",
				"plugin_opts": map[string]string{"mode": "http", "host": "cdn.example.com"},
			},
			secretStrings: []string{ssPass},
			mutatableKeys: []string{"plugin_opts"},
		},
		{
			name: "ss/v2ray-plugin",
			tag:  "mh-ss-v2p",
			params: map[string]any{
				"protocol":    "shadowsocks",
				"port":        uint32(25408),
				"cipher":      "aes-256-gcm",
				"password":    ssPass,
				"plugin":      "v2ray-plugin",
				"plugin_mode": "websocket",
				"plugin_host": "v2p.example.com",
				"plugin_path": "/v2p",
				"plugin_tls":  true,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"plugin": "v2ray-plugin",
				"plugin_opts": map[string]string{
					"mode": "websocket",
					"host": "v2p.example.com",
					"path": "/v2p",
					"tls":  "true",
				},
			},
			secretStrings: []string{ssPass},
			mutatableKeys: []string{"plugin_opts"},
		},
		{
			name: "ss/shadow-tls",
			tag:  "mh-ss-stls",
			params: map[string]any{
				"protocol":        "shadowsocks",
				"port":            uint32(25409),
				"cipher":          "aes-256-gcm",
				"password":        ssPass,
				"plugin":          "shadow-tls",
				"plugin_host":     "stls.example.com",
				"plugin_password": stlsPluginPass,
				"plugin_version":  "3",
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"plugin": "shadow-tls",
				"plugin_opts": map[string]string{
					"host":     "stls.example.com",
					"password": stlsPluginPass,
					"version":  "3",
				},
			},
			secretStrings: []string{ssPass, stlsPluginPass},
			mutatableKeys: []string{"plugin_opts"},
		},
		{
			name: "ss/chain",
			tag:  "mh-ss-chain",
			params: map[string]any{
				"protocol":     "shadowsocks",
				"port":         uint32(25410),
				"cipher":       "aes-256-gcm",
				"password":     ssPass,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolShadowsocks,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityNone,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{ssPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- Hysteria2 (3) ----
		{
			name: "hysteria2/basic",
			tag:  "mh-hy2-basic",
			params: map[string]any{
				"protocol":  "hysteria2",
				"port":      uint32(25501),
				"password":  hy2Pass,
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolHysteria2,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			secretStrings:   []string{hy2Pass},
		},
		{
			name: "hysteria2/obfs+bandwidth+masquerade+alpn",
			tag:  "mh-hy2-full",
			params: map[string]any{
				"protocol":                "hysteria2",
				"port":                    uint32(25502),
				"password":                hy2Pass,
				"obfs":                    "salamander",
				"obfs_password":           hy2ObfsPass,
				"up":                      "50 Mbps",
				"down":                    "100 Mbps",
				"ignore_client_bandwidth": true,
				"masquerade":              "https://bing.com",
				"sni":                     "hy2.example.com",
				"alpn":                    []string{"h3"},
				"cert_file":               certFile,
				"key_file":                keyFile,
			},
			wantProtocol:    contracts.ProtocolHysteria2,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"obfs":                    "salamander",
				"up":                      "50 Mbps",
				"down":                    "100 Mbps",
				"ignore_client_bandwidth": true,
				"masquerade":              "https://bing.com",
				"sni":                     "hy2.example.com",
				"alpn":                    []string{"h3"},
			},
			wantAbsentKeys: []string{"obfs_password"},
			secretStrings:  []string{hy2Pass, hy2ObfsPass},
			mutatableKeys:  []string{"alpn"},
		},
		{
			name: "hysteria2/chain",
			tag:  "mh-hy2-chain",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(25503),
				"password":     hy2Pass,
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolHysteria2,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportQUIC,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{hy2Pass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- TUIC (4) ----
		{
			name: "tuic/default",
			tag:  "mh-tuic-default",
			params: map[string]any{
				"protocol":  "tuic",
				"port":      uint32(25601),
				"uuid":      testUUID,
				"password":  tuicPass,
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolTUIC,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			secretStrings:   []string{testUUID, tuicPass},
		},
		{
			name: "tuic/default_bbr",
			tag:  "mh-tuic-bbr",
			params: map[string]any{
				"protocol":              "tuic",
				"port":                  uint32(25604),
				"uuid":                  testUUID,
				"password":              tuicPass,
				"congestion_controller": "bbr",
				"cert_file":             certFile,
				"key_file":              keyFile,
			},
			wantProtocol:    contracts.ProtocolTUIC,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"congestion_controller": "bbr",
			},
			secretStrings: []string{testUUID, tuicPass},
		},
		{
			name: "tuic/custom_cc+udp_relay_mode+0rtt+heartbeat",
			tag:  "mh-tuic-custom",
			params: map[string]any{
				"protocol":              "tuic",
				"port":                  uint32(25602),
				"uuid":                  testUUID,
				"password":              tuicPass,
				"congestion_controller": "cubic",
				"udp_relay_mode":        "quic",
				"zero_rtt_handshake":    true,
				"heartbeat_interval":    "10s",
				"disable_sni":           true,
				"cert_file":             certFile,
				"key_file":              keyFile,
			},
			wantProtocol:    contracts.ProtocolTUIC,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportQUIC,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"congestion_controller": "cubic",
				"udp_relay_mode":        "quic",
				"zero_rtt_handshake":    true,
				"heartbeat_interval":    "10s",
				"disable_sni":           true,
			},
			secretStrings: []string{testUUID, tuicPass},
		},
		{
			name: "tuic/chain",
			tag:  "mh-tuic-chain",
			params: map[string]any{
				"protocol":     "tuic",
				"port":         uint32(25603),
				"uuid":         testUUID,
				"password":     tuicPass,
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolTUIC,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportQUIC,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{testUUID, tuicPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},

		// ---- AnyTLS (3) ----
		{
			name: "anytls/default",
			tag:  "mh-anytls-default",
			params: map[string]any{
				"protocol":  "anytls",
				"port":      uint32(25701),
				"password":  anytlsPass,
				"cert_file": certFile,
				"key_file":  keyFile,
			},
			wantProtocol:    contracts.ProtocolAnyTLS,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			secretStrings:   []string{anytlsPass},
		},
		{
			name: "anytls/padding_scheme+idle_session",
			tag:  "mh-anytls-full",
			params: map[string]any{
				"protocol":                            "anytls",
				"port":                                uint32(25702),
				"password":                            anytlsPass,
				"padding_scheme":                      "stop=8\n0=30-30\n1=100-400",
				"idle_session_check_interval_seconds": 30,
				"idle_session_timeout_seconds":        60,
				"min_idle_session":                    4,
				"cert_file":                           certFile,
				"key_file":                            keyFile,
			},
			wantProtocol:    contracts.ProtocolAnyTLS,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"padding_scheme":                      "stop=8\n0=30-30\n1=100-400",
				"idle_session_check_interval_seconds": 30,
				"idle_session_timeout_seconds":        60,
				"min_idle_session":                    4,
			},
			secretStrings: []string{anytlsPass},
		},
		{
			name: "anytls/chain",
			tag:  "mh-anytls-chain",
			params: map[string]any{
				"protocol":     "anytls",
				"port":         uint32(25703),
				"password":     anytlsPass,
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolAnyTLS,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "MihomoChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{anytlsPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
		},
	}

	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := c.FastAddInbound(tc.tag, tc.params); err != nil {
				t.Fatalf("FastAddInbound(%q): %v", tc.tag, err)
			}
			rawInb, err := c.GetInboundConfig(tc.tag)
			if err != nil {
				t.Fatalf("GetInboundConfig(%q): %v", tc.tag, err)
			}
			inb, ok := rawInb.(*MihomoInbound)
			if !ok {
				t.Fatalf("expected *MihomoInbound, got %T", rawInb)
			}
			meta, ok := c.GetInboundMeta(tc.tag)
			if !ok {
				t.Fatalf("GetInboundMeta(%q) missing", tc.tag)
			}

			verifyMihomoInboundDetail(t, inb, &meta, tc, false)

			// Verify ToNative -> FromNative round-trip preserves Transport, Security, Config, Extra, BuildDetail.
			nativeBytes, err := inb.ToNative()
			if err != nil {
				t.Fatalf("ToNative: %v", err)
			}
			var nativeMap map[string]any
			if err := json.Unmarshal(nativeBytes, &nativeMap); err != nil {
				t.Fatalf("ToNative invalid JSON: %v", err)
			}
			if _, hasPP := nativeMap["protocol_params"]; !hasPP {
				t.Fatalf("Phase 1+ ToNative missing protocol_params: %s", string(nativeBytes))
			}

			rt, err := FromNative(nativeBytes)
			if err != nil {
				t.Fatalf("FromNative: %v", err)
			}
			rtMeta := contracts.InboundMeta{
				InboundType:      meta.InboundType,
				AccessTags:       meta.AccessTags,
				ChainOutboundURI: meta.ChainOutboundURI,
				Remark:           meta.Remark,
			}
			rt.SetMeta(rtMeta)
			verifyMihomoInboundDetail(t, rt, &rtMeta, tc, false)
		})
	}
}

func TestMihomoInboundDetail_LegacySharedCredAndFromNative(t *testing.T) {
	certFile, keyFile := writeMihomoTestCertPair(t)

	const (
		legacyUUID = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
		trojanPass = "legacy-trojan-secret"
		ssPass     = "legacy-ss-secret"
	)

	cases := []mihomoMatrixCase{
		{
			name: "legacy/vmess_shared_cred",
			tag:  "legacy-vmess",
			params: map[string]any{
				"protocol": "vmess",
				"port":     26101,
				"uuid":     legacyUUID,
			},
			wantProtocol:    contracts.ProtocolVMess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"legacy_shared_cred": true},
			secretStrings:   []string{legacyUUID},
		},
		{
			name: "legacy/trojan_with_cert_shared_cred",
			tag:  "legacy-trojan-tls",
			params: map[string]any{
				"protocol":    "trojan",
				"port":        26102,
				"password":    trojanPass,
				"cert_file":   certFile,
				"key_file":    keyFile,
				"cert_source": "file",
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"legacy_shared_cred": true, "cert_source": "file"},
			secretStrings:   []string{trojanPass},
		},
		{
			name: "legacy/trojan_no_cert_shared_cred",
			tag:  "legacy-trojan-plain",
			params: map[string]any{
				"protocol": "trojan",
				"port":     26103,
				"password": trojanPass,
			},
			wantProtocol:    contracts.ProtocolTrojan,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"legacy_shared_cred": true},
			secretStrings:   []string{trojanPass},
		},
		{
			name: "legacy/shadowsocks_shared_cred",
			tag:  "legacy-ss",
			params: map[string]any{
				"protocol": "shadowsocks",
				"port":     26104,
				"cipher":   "aes-256-gcm",
				"password": ssPass,
			},
			wantProtocol:    contracts.ProtocolShadowsocks,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys:     map[string]any{"legacy_shared_cred": true, "cipher": "aes-256-gcm"},
			secretStrings:   []string{ssPass},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inb, err := FromParams(tc.tag, tc.params)
			if err != nil {
				t.Fatalf("FromParams(%q): %v", tc.tag, err)
			}
			meta := contracts.InboundMeta{InboundType: contracts.InboundTypeDirect}
			verifyMihomoInboundDetail(t, inb, &meta, tc, true)

			nativeBytes, err := inb.ToNative()
			if err != nil {
				t.Fatalf("ToNative: %v", err)
			}
			var nativeMap map[string]any
			if err := json.Unmarshal(nativeBytes, &nativeMap); err != nil {
				t.Fatalf("ToNative invalid JSON: %v", err)
			}
			if _, hasPP := nativeMap["protocol_params"]; hasPP {
				t.Fatalf("legacy SharedCred ToNative must omit protocol_params, got %s", string(nativeBytes))
			}

			rt, err := FromNative(nativeBytes)
			if err != nil {
				t.Fatalf("FromNative: %v", err)
			}
			if rt.ProtocolParams != nil {
				t.Fatalf("legacy round-trip should keep ProtocolParams == nil")
			}
			verifyMihomoInboundDetail(t, rt, &meta, tc, true)
		})
	}
}

func verifyMihomoInboundDetail(t *testing.T, inb *MihomoInbound, meta *contracts.InboundMeta, tc mihomoMatrixCase, isLegacy bool) {
	t.Helper()

	var tsp inbound.TransportSecurityProvider = inb
	if inb.Tag() != tc.tag {
		t.Fatalf("Tag() = %q, want %q", inb.Tag(), tc.tag)
	}
	if inb.Protocol() != tc.wantProtocol {
		t.Fatalf("Protocol() = %q, want %q", inb.Protocol(), tc.wantProtocol)
	}
	if inb.ListenAddr() != tc.wantListenAddr {
		t.Fatalf("ListenAddr() = %q, want %q", inb.ListenAddr(), tc.wantListenAddr)
	}
	if tsp.Transport() != tc.wantTransport {
		t.Fatalf("Transport() = %q, want %q", tsp.Transport(), tc.wantTransport)
	}
	if tsp.Security() != tc.wantSecurity {
		t.Fatalf("Security() = %q, want %q", tsp.Security(), tc.wantSecurity)
	}

	// Config() and Extra() assertions & defensive cloning.
	cfg1 := inb.Config()
	if cfg1 == nil {
		t.Fatal("Config() returned nil")
	}
	if cfg1.Tag != tc.tag || cfg1.Protocol != tc.wantProtocol || cfg1.Port != inb.Port() || cfg1.ListenAddr != tc.wantListenAddr {
		t.Fatalf("Config() mismatch: %+v", cfg1)
	}
	ext1 := inb.Extra()
	if ext1["transport"] != string(tc.wantTransport) || cfg1.Extensions["transport"] != string(tc.wantTransport) {
		t.Fatalf("transport mismatch: ext=%v cfg=%v want=%q", ext1["transport"], cfg1.Extensions["transport"], tc.wantTransport)
	}
	if ext1["security"] != string(tc.wantSecurity) || cfg1.Extensions["security"] != string(tc.wantSecurity) {
		t.Fatalf("security mismatch: ext=%v cfg=%v want=%q", ext1["security"], cfg1.Extensions["security"], tc.wantSecurity)
	}

	// Never expose secrets or chain_outbound_uri in Extra() or Config().Extensions.
	alwaysForbidden := append([]string{
		"uuid", "password", "private_key", "reality_private_key", "obfs_password",
		"cert_file", "key_file", "chain_outbound_uri", "chain_uri",
	}, tc.wantAbsentKeys...)
	for _, key := range alwaysForbidden {
		if _, exists := ext1[key]; exists {
			t.Fatalf("Extra() must not contain sensitive key %q", key)
		}
		if _, exists := cfg1.Extensions[key]; exists {
			t.Fatalf("Config().Extensions must not contain sensitive key %q", key)
		}
	}

	for key, wantVal := range tc.wantExtKeys {
		assertAnyEqualMihomo(t, key, ext1[key], wantVal)
		assertAnyEqualMihomo(t, key, cfg1.Extensions[key], wantVal)
	}
	if isLegacy {
		if ext1["legacy_shared_cred"] != true {
			t.Fatalf("legacy_shared_cred = %v, want true", ext1["legacy_shared_cred"])
		}
	} else {
		if _, hasLegacy := ext1["legacy_shared_cred"]; hasLegacy {
			t.Fatalf("non-legacy inbound must not set legacy_shared_cred")
		}
	}

	// Mutate Config and Extra aggressively (top-level + nested maps/slices).
	cfg1.Tag = "MUTATED"
	cfg1.ListenAddr = "9.9.9.9"
	cfg1.Port = 1
	cfg1.Extensions["injected"] = "bad"
	cfg1.Extensions["transport"] = "bad"
	ext1["injected"] = "bad"
	ext1["security"] = "bad"
	mutateMihomoMapNested(cfg1.Extensions)
	mutateMihomoMapNested(ext1)

	cfg2 := inb.Config()
	ext2 := inb.Extra()
	if cfg2.Tag != tc.tag || cfg2.ListenAddr != tc.wantListenAddr || cfg2.Port != inb.Port() {
		t.Fatalf("Config() scalar mutation leaked back: %+v", cfg2)
	}
	if _, leaked := cfg2.Extensions["injected"]; leaked {
		t.Fatal("Config().Extensions top-level mutation leaked back")
	}
	if _, leaked := ext2["injected"]; leaked {
		t.Fatal("Extra() top-level mutation leaked back")
	}
	if ext2["transport"] != string(tc.wantTransport) || cfg2.Extensions["security"] != string(tc.wantSecurity) {
		t.Fatalf("Config()/Extra() overwritten: ext=%v cfg=%v", ext2, cfg2.Extensions)
	}
	for key, wantVal := range tc.wantExtKeys {
		assertAnyEqualMihomo(t, "after-mutation/"+key, ext2[key], wantVal)
		assertAnyEqualMihomo(t, "after-mutation/"+key, cfg2.Extensions[key], wantVal)
	}

	// BuildDetail assertions.
	detail, err := inbound.BuildDetail(contracts.ContainerMihomo, inb, meta, chain.SummarizeURI)
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}
	if detail.Container != contracts.ContainerMihomo || detail.Tag != tc.tag || detail.Protocol != tc.wantProtocol ||
		detail.Port != inb.Port() || detail.ListenAddr != tc.wantListenAddr ||
		detail.Transport != tc.wantTransport || detail.Security != tc.wantSecurity ||
		detail.InboundType != tc.wantInboundType || detail.Remark != tc.wantRemark ||
		detail.ChainProtocol != tc.wantChainProtocol || detail.ChainTarget != tc.wantChainTarget {
		t.Fatalf("Detail mismatch: %+v", detail)
	}
	if !equalStringSlices(detail.AccessTags, tc.wantAccessTags) {
		t.Fatalf("AccessTags = %v, want %v", detail.AccessTags, tc.wantAccessTags)
	}

	httpBytes, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("json.Marshal(detail): %v", err)
	}
	httpJSON := string(httpBytes)
	httpSnapshot := httpJSON

	// Chain credentials must never appear in HTTP JSON or Detail.
	for _, secret := range tc.chainSecrets {
		if containsString(httpJSON, secret) {
			t.Fatalf("chain secret %q leaked into Detail HTTP JSON: %s", secret, httpJSON)
		}
	}
	// HTTP Admin JSON preserves native fields (and plugin_opts) verbatim.
	for _, secret := range tc.secretStrings {
		if !containsString(httpJSON, secret) {
			t.Fatalf("HTTP Detail JSON missing verbatim secret %q: %s", secret, httpJSON)
		}
	}

	// SanitizeDetailJSONForMCP scrubs all secrets without altering HTTP JSON.
	mcpJSON := inbound.SanitizeDetailJSONForMCP(httpJSON)
	if httpJSON != httpSnapshot {
		t.Fatal("SanitizeDetailJSONForMCP altered input HTTP string")
	}
	var mcpObj map[string]any
	if err := json.Unmarshal([]byte(mcpJSON), &mcpObj); err != nil {
		t.Fatalf("MCP JSON invalid: %v (%s)", err, mcpJSON)
	}
	for _, secret := range tc.secretStrings {
		if containsString(mcpJSON, secret) {
			t.Fatalf("MCP JSON leaked secret %q: %s", secret, mcpJSON)
		}
	}
	for _, secret := range tc.chainSecrets {
		if containsString(mcpJSON, secret) {
			t.Fatalf("MCP JSON leaked chain secret %q: %s", secret, mcpJSON)
		}
	}
	if mcpObj["tag"] != tc.tag || mcpObj["protocol"] != string(tc.wantProtocol) ||
		mcpObj["transport"] != string(tc.wantTransport) || mcpObj["security"] != string(tc.wantSecurity) ||
		mcpObj["inbound_type"] != string(tc.wantInboundType) {
		t.Fatalf("MCP JSON corrupted metadata: %v", mcpObj)
	}
	if tc.wantChainProtocol != "" {
		if mcpObj["chain_protocol"] != tc.wantChainProtocol || mcpObj["chain_target"] != tc.wantChainTarget {
			t.Fatalf("MCP JSON missing chain summary: %v", mcpObj)
		}
	}
}

func mutateMihomoMapNested(m map[string]any) {
	for _, v := range m {
		switch typed := v.(type) {
		case []string:
			if len(typed) > 0 {
				typed[0] = "MUTATED"
			}
		case map[string]string:
			typed["mutated"] = "true"
		case map[string]any:
			typed["mutated"] = "true"
		}
	}
}

func assertAnyEqualMihomo(t *testing.T, label string, got, want any) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s = %s (%T), want %s (%T)", label, gotJSON, got, wantJSON, want)
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsString(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	return len(haystack) >= len(needle) && (haystack == needle || indexString(haystack, needle) >= 0)
}

func indexString(s, substr string) int {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

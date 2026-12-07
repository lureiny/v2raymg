package xray

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray/profilegen"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type xrayMatrixCase struct {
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
	wantExtPresent    []string
	secretStrings     []string
	chainSecrets      []string
	expectNativeCred  bool
}

func TestXrayInboundDetail_FastAddMatrix(t *testing.T) {
	certFile, keyFile := generateTempSelfSignedCert(t)
	realityPriv, realityPub, err := profilegen.GenerateRealityKeyPairWithPublic()
	require.NoError(t, err)

	ss2022Key32 := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	ss2022Key16 := base64.StdEncoding.EncodeToString([]byte("0123456789012345"))

	const (
		chainUser = "chainuser"
		chainPass = "chains3cr3t"
		chainURI  = "socks5://chainuser:chains3cr3t@127.0.0.1:1080#XrayChain"
	)

	const (
		vlessUUID  = "11111111-1111-4111-8111-111111111111"
		trojanPass = "trojan-secret-password"
		ssPass     = "ss-legacy-secret-pass"
	)

	cases := []xrayMatrixCase{
		// ---- VLESS ----
		{
			name: "vless/tcp+tls",
			tag:  "vless-tcp-tls",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "tcp",
				"security":        "tls",
				"uuid":            vlessUUID,
				"server_name":     "vless-tls.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
				"access_tags":     []string{"vip"},
				"remark":          "VLESS TCP TLS",
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantAccessTags:   []string{"vip"},
			wantRemark:       "VLESS TCP TLS",
			wantExtKeys:      map[string]any{"server_name": "vless-tls.example.com", "cert_source": "file"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/tcp+tls+vision+alpn+ocsp+sniffing",
			tag:  "vless-tcp-tls-adv",
			params: map[string]any{
				"protocol":               "vless",
				"transport":              "tcp",
				"security":               "tls",
				"uuid":                   vlessUUID,
				"flow":                   "xtls-rprx-vision",
				"server_name":            "vless-adv.example.com",
				"certificateFile":        certFile,
				"keyFile":                keyFile,
				"alpn":                   []string{"h2", "http/1.1"},
				"ocsp_stapling":          3600,
				"tls_min_version":        "1.3",
				"tls_reject_unknown_sni": true,
				"sniffing_enabled":       true,
				"sniffing_dest_override": []string{"http", "tls"},
				"sniffing_route_only":    true,
			},
			wantProtocol:    contracts.ProtocolVLess,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityTLS,
			wantInboundType: contracts.InboundTypeDirect,
			wantExtKeys: map[string]any{
				"flow":                   "xtls-rprx-vision",
				"alpn":                   []string{"h2", "http/1.1"},
				"sniffing_enabled":       true,
				"sniffing_dest_override": []string{"http", "tls"},
				"sniffing_route_only":    true,
			},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/tcp+reality",
			tag:  "vless-tcp-reality",
			params: map[string]any{
				"protocol":             "vless",
				"transport":            "tcp",
				"security":             "reality",
				"uuid":                 vlessUUID,
				"server_name":          "www.microsoft.com",
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{"abcd1234abcd1234"},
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
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{"abcd1234abcd1234"},
				"reality_public_key":   realityPub,
			},
			secretStrings:    []string{vlessUUID, realityPriv},
			expectNativeCred: true,
		},
		{
			name: "vless/ws+tls",
			tag:  "vless-ws-tls",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "ws",
				"security":        "tls",
				"uuid":            vlessUUID,
				"ws_path":         "/vless-ws",
				"server_name":     "ws.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportWS,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"ws_path": "/vless-ws"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/grpc+tls",
			tag:  "vless-grpc-tls",
			params: map[string]any{
				"protocol":          "vless",
				"transport":         "grpc",
				"security":          "tls",
				"uuid":              vlessUUID,
				"grpc_service_name": "vlessgrpc",
				"server_name":       "grpc.example.com",
				"certificateFile":   certFile,
				"keyFile":           keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportGRPC,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"grpc_service_name": "vlessgrpc"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/grpc+reality",
			tag:  "vless-grpc-reality",
			params: map[string]any{
				"protocol":             "vless",
				"transport":            "grpc",
				"security":             "reality",
				"uuid":                 vlessUUID,
				"grpc_service_name":    "realitygrpc",
				"server_name":          "www.apple.com",
				"reality_target":       "www.apple.com:443",
				"reality_server_names": []string{"www.apple.com"},
				"reality_short_ids":    []string{"1122334455667788"},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportGRPC,
			wantSecurity:     contracts.SecurityReality,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"grpc_service_name": "realitygrpc", "reality_public_key": realityPub},
			secretStrings:    []string{vlessUUID, realityPriv},
			expectNativeCred: true,
		},
		{
			name: "vless/httpupgrade+tls",
			tag:  "vless-httpupgrade-tls",
			params: map[string]any{
				"protocol":         "vless",
				"transport":        "httpupgrade",
				"security":         "tls",
				"uuid":             vlessUUID,
				"httpupgrade_path": "/upgrade",
				"httpupgrade_host": "hu.example.com",
				"server_name":      "hu.example.com",
				"certificateFile":  certFile,
				"keyFile":          keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportHTTPUpgrade,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"httpupgrade_path": "/upgrade", "httpupgrade_host": "hu.example.com"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/xhttp+tls",
			tag:  "vless-xhttp-tls",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "xhttp",
				"security":        "tls",
				"uuid":            vlessUUID,
				"xhttp_path":      "/xh",
				"xhttp_host":      []string{"xh.example.com"},
				"xhttp_mode":      "auto",
				"server_name":     "xh.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportXHTTP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"xhttp_path": "/xh", "xhttp_host": []string{"xh.example.com"}, "xhttp_mode": "auto"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/xhttp+reality",
			tag:  "vless-xhttp-reality",
			params: map[string]any{
				"protocol":             "vless",
				"transport":            "xhttp",
				"security":             "reality",
				"uuid":                 vlessUUID,
				"xhttp_path":           "/xr",
				"xhttp_host":           []string{"www.cloudflare.com"},
				"xhttp_mode":           "packet-up",
				"server_name":          "www.cloudflare.com",
				"reality_target":       "www.cloudflare.com:443",
				"reality_server_names": []string{"www.cloudflare.com"},
				"reality_short_ids":    []string{"deadbeefcafebabe"},
				"reality_private_key":  realityPriv,
				"reality_public_key":   realityPub,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportXHTTP,
			wantSecurity:     contracts.SecurityReality,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"xhttp_path": "/xr", "xhttp_mode": "packet-up", "reality_public_key": realityPub},
			secretStrings:    []string{vlessUUID, realityPriv},
			expectNativeCred: true,
		},
		{
			name: "vless/splithttp+tls_normalized_to_xhttp",
			tag:  "vless-splithttp-tls",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "splithttp",
				"security":        "tls",
				"uuid":            vlessUUID,
				"xhttp_path":      "/split",
				"server_name":     "split.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportXHTTP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"xhttp_path": "/split"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "vless/tcp+none",
			tag:  "vless-tcp-none",
			params: map[string]any{
				"protocol":  "vless",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			expectNativeCred: true,
		},
		{
			name: "vless/chain",
			tag:  "vless-chain",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "tcp",
				"security":        "tls",
				"uuid":            vlessUUID,
				"server_name":     "vless-chain.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
				"inbound_type":    "chain",
				"chain_uri":       chainURI,
				"access_tags":     []string{"vip", "team-a"},
			},
			wantProtocol:      contracts.ProtocolVLess,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantAccessTags:    []string{"team-a", "vip"},
			wantRemark:        "XrayChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{vlessUUID},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
			expectNativeCred:  true,
		},

		// ---- VMess ----
		{
			name: "vmess/tcp+tls",
			tag:  "vmess-tcp-tls",
			params: map[string]any{
				"protocol":        "vmess",
				"transport":       "tcp",
				"security":        "tls",
				"server_name":     "vmess.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVMess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"server_name": "vmess.example.com"},
			expectNativeCred: true,
		},
		{
			name: "vmess/ws+tls",
			tag:  "vmess-ws-tls",
			params: map[string]any{
				"protocol":        "vmess",
				"transport":       "ws",
				"security":        "tls",
				"ws_path":         "/vmess-ws",
				"server_name":     "vmess-ws.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVMess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportWS,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"ws_path": "/vmess-ws"},
			expectNativeCred: true,
		},
		{
			name: "vmess/h2+tls",
			tag:  "vmess-h2-tls",
			params: map[string]any{
				"protocol":        "vmess",
				"transport":       "h2",
				"security":        "tls",
				"http_path":       "/h2path",
				"http_host":       []string{"h2.example.com"},
				"server_name":     "h2.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVMess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.Transport("h2"),
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"http_path": "/h2path", "http_host": []string{"h2.example.com"}},
			expectNativeCred: true,
		},
		{
			name: "vmess/tcp+none",
			tag:  "vmess-tcp-none",
			params: map[string]any{
				"protocol":  "vmess",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:     contracts.ProtocolVMess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			expectNativeCred: true,
		},
		{
			name: "vmess/chain",
			tag:  "vmess-chain",
			params: map[string]any{
				"protocol":        "vmess",
				"transport":       "ws",
				"security":        "tls",
				"ws_path":         "/chain-ws",
				"server_name":     "vmess-chain.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
				"inbound_type":    "chain",
				"chain_uri":       chainURI,
			},
			wantProtocol:      contracts.ProtocolVMess,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportWS,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "XrayChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			chainSecrets:      []string{chainURI, chainUser, chainPass},
			expectNativeCred:  true,
		},

		// ---- Trojan ----
		{
			name: "trojan/tcp+tls",
			tag:  "trojan-tcp-tls",
			params: map[string]any{
				"protocol":        "trojan",
				"transport":       "tcp",
				"security":        "tls",
				"password":        trojanPass,
				"server_name":     "trojan.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolTrojan,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			secretStrings:    []string{trojanPass},
			expectNativeCred: true,
		},
		{
			name: "trojan/grpc+tls",
			tag:  "trojan-grpc-tls",
			params: map[string]any{
				"protocol":          "trojan",
				"transport":         "grpc",
				"security":          "tls",
				"password":          trojanPass,
				"grpc_service_name": "trojangrpc",
				"server_name":       "trojan-grpc.example.com",
				"certificateFile":   certFile,
				"keyFile":           keyFile,
			},
			wantProtocol:     contracts.ProtocolTrojan,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportGRPC,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"grpc_service_name": "trojangrpc"},
			secretStrings:    []string{trojanPass},
			expectNativeCred: true,
		},
		{
			name: "trojan/tcp+none",
			tag:  "trojan-tcp-none",
			params: map[string]any{
				"protocol":  "trojan",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:     contracts.ProtocolTrojan,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			expectNativeCred: true,
		},
		{
			name: "trojan/chain",
			tag:  "trojan-chain",
			params: map[string]any{
				"protocol":        "trojan",
				"transport":       "tcp",
				"security":        "tls",
				"password":        trojanPass,
				"server_name":     "trojan-chain.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
				"inbound_type":    "chain",
				"chain_uri":       chainURI,
				"remark":          "Trojan Chain",
			},
			wantProtocol:      contracts.ProtocolTrojan,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "Trojan Chain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			secretStrings:     []string{trojanPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
			expectNativeCred:  true,
		},

		// ---- Shadowsocks ----
		{
			name: "ss/2022-blake3-aes-256-gcm",
			tag:  "ss-2022-256",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "2022-blake3-aes-256-gcm",
				"password": ss2022Key32,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "2022-blake3-aes-256-gcm"},
			secretStrings:    []string{ss2022Key32},
			expectNativeCred: true,
		},
		{
			name: "ss/2022-blake3-aes-128-gcm",
			tag:  "ss-2022-128",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "2022-blake3-aes-128-gcm",
				"password": ss2022Key16,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "2022-blake3-aes-128-gcm"},
			secretStrings:    []string{ss2022Key16},
			expectNativeCred: true,
		},
		{
			name: "ss/2022-blake3-chacha20-poly1305",
			tag:  "ss-2022-chacha",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "2022-blake3-chacha20-poly1305",
				"password": ss2022Key32,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "2022-blake3-chacha20-poly1305"},
			secretStrings:    []string{ss2022Key32},
			expectNativeCred: true,
		},
		{
			name: "ss/aes-256-gcm",
			tag:  "ss-aes256",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "aes-256-gcm",
				"password": ssPass,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "aes-256-gcm"},
			secretStrings:    []string{ssPass},
			expectNativeCred: true,
		},
		{
			name: "ss/aes-128-gcm",
			tag:  "ss-aes128",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "aes-128-gcm",
				"password": ssPass,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "aes-128-gcm"},
			secretStrings:    []string{ssPass},
			expectNativeCred: true,
		},
		{
			name: "ss/chacha20-ietf-poly1305",
			tag:  "ss-chacha20",
			params: map[string]any{
				"protocol": "shadowsocks",
				"method":   "chacha20-ietf-poly1305",
				"password": ssPass,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportTCP,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "chacha20-ietf-poly1305"},
			secretStrings:    []string{ssPass},
			expectNativeCred: true,
		},
		{
			name: "ss/ws+none",
			tag:  "ss-ws-none",
			params: map[string]any{
				"protocol":  "shadowsocks",
				"transport": "ws",
				"method":    "2022-blake3-aes-256-gcm",
				"password":  ss2022Key32,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportWS,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "2022-blake3-aes-256-gcm"},
			secretStrings:    []string{ss2022Key32},
			expectNativeCred: true,
		},
		{
			name: "ss/grpc+none",
			tag:  "ss-grpc-none",
			params: map[string]any{
				"protocol":  "shadowsocks",
				"transport": "grpc",
				"method":    "2022-blake3-aes-256-gcm",
				"password":  ss2022Key32,
			},
			wantProtocol:     contracts.ProtocolShadowsocks,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportGRPC,
			wantSecurity:     contracts.SecurityNone,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"method": "2022-blake3-aes-256-gcm", "grpc_service_name": "grpc"},
			secretStrings:    []string{ss2022Key32},
			expectNativeCred: true,
		},
		{
			name: "ss/chain",
			tag:  "ss-chain",
			params: map[string]any{
				"protocol":     "shadowsocks",
				"method":       "aes-256-gcm",
				"password":     ssPass,
				"inbound_type": "chain",
				"chain_uri":    chainURI,
			},
			wantProtocol:      contracts.ProtocolShadowsocks,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportTCP,
			wantSecurity:      contracts.SecurityNone,
			wantInboundType:   contracts.InboundTypeChain,
			wantRemark:        "XrayChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:1080",
			wantExtKeys:       map[string]any{"method": "aes-256-gcm"},
			secretStrings:     []string{ssPass},
			chainSecrets:      []string{chainURI, chainUser, chainPass},
			expectNativeCred:  true,
		},

		// ---- SOCKS5 & HTTP ----
		{
			name: "socks5/tcp+none",
			tag:  "socks5-tcp-none",
			params: map[string]any{
				"protocol":  "socks5",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:    contracts.ProtocolSOCKS5,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
		},
		{
			name: "http/tcp+none",
			tag:  "http-tcp-none",
			params: map[string]any{
				"protocol":  "http",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:    contracts.ProtocolHTTP,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
		},
	}

	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, exec.EnsureConfig())

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, exec.FastAddInbound(tc.tag, tc.params))
			verifyXrayInboundDetail(t, exec, tc)
		})
	}
}

func TestXrayInboundDetail_AddInboundNativeAndRestore(t *testing.T) {
	realityPriv, realityPub, err := profilegen.GenerateRealityKeyPairWithPublic()
	require.NoError(t, err)
	certFile, keyFile := generateTempSelfSignedCert(t)

	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, exec.EnsureConfig())

	const vlessUUID = "22222222-2222-4222-8222-222222222222"

	// 1. Raw AddInboundNative: ws+tls
	rawWS := map[string]any{
		"tag":      "native-vless-ws-tls",
		"protocol": "vless",
		"listen":   "127.0.0.1",
		"port":     24101,
		"settings": map[string]any{
			"clients": []any{
				map[string]any{"id": vlessUUID, "level": 0},
			},
			"decryption": "none",
		},
		"streamSettings": map[string]any{
			"network":  "ws",
			"security": "tls",
			"wsSettings": map[string]any{
				"path":    "/native-ws",
				"headers": map[string]any{"Host": "native-ws.example.com"},
			},
			"tlsSettings": map[string]any{
				"serverName": "native-ws.example.com",
				"alpn":       []string{"http/1.1"},
				"certificates": []any{
					map[string]any{"certificateFile": certFile, "keyFile": keyFile},
				},
			},
		},
	}
	rawWSJSON, err := json.Marshal(rawWS)
	require.NoError(t, err)
	require.NoError(t, exec.AddInboundNative(rawWSJSON))
	verifyXrayInboundDetail(t, exec, xrayMatrixCase{
		name:            "native/vless-ws-tls",
		tag:             "native-vless-ws-tls",
		wantProtocol:    contracts.ProtocolVLess,
		wantListenAddr:  "127.0.0.1",
		wantTransport:   contracts.TransportWS,
		wantSecurity:    contracts.SecurityTLS,
		wantInboundType: contracts.InboundTypeDirect,
		wantExtKeys: map[string]any{
			"ws_path":     "/native-ws",
			"ws_host":     "native-ws.example.com",
			"server_name": "native-ws.example.com",
			"alpn":        []string{"http/1.1"},
		},
		secretStrings:    []string{vlessUUID},
		expectNativeCred: true,
	})

	// 2. Raw AddInboundNative: reality
	rawReality := map[string]any{
		"tag":      "native-vless-reality",
		"protocol": "vless",
		"listen":   "127.0.0.1",
		"port":     24102,
		"settings": map[string]any{
			"clients": []any{
				map[string]any{"id": vlessUUID, "flow": "xtls-rprx-vision", "level": 0},
			},
			"decryption": "none",
		},
		"streamSettings": map[string]any{
			"network":  "tcp",
			"security": "reality",
			"realitySettings": map[string]any{
				"target":      "www.bing.com:443",
				"serverNames": []string{"www.bing.com"},
				"privateKey":  realityPriv,
				"shortIds":    []string{"cafe0123"},
			},
		},
	}
	rawRealityJSON, err := json.Marshal(rawReality)
	require.NoError(t, err)
	require.NoError(t, exec.AddInboundNative(rawRealityJSON))
	verifyXrayInboundDetail(t, exec, xrayMatrixCase{
		name:            "native/vless-reality",
		tag:             "native-vless-reality",
		wantProtocol:    contracts.ProtocolVLess,
		wantListenAddr:  "127.0.0.1",
		wantTransport:   contracts.TransportTCP,
		wantSecurity:    contracts.SecurityReality,
		wantInboundType: contracts.InboundTypeDirect,
		wantExtKeys: map[string]any{
			"flow":                 "xtls-rprx-vision",
			"reality_target":       "www.bing.com:443",
			"reality_server_names": []string{"www.bing.com"},
			"reality_short_ids":    []string{"cafe0123"},
			"reality_public_key":   realityPub,
		},
		secretStrings:    []string{vlessUUID, realityPriv},
		expectNativeCred: true,
	})

	// 3. Raw AddInboundNative: omitted streamSettings -> defaults to tcp + none
	rawOmitted := []byte(`{"tag":"native-socks-omitted","protocol":"socks","listen":"127.0.0.1","port":24103,"settings":{"auth":"noauth"}}`)
	require.NoError(t, exec.AddInboundNative(rawOmitted))
	verifyXrayInboundDetail(t, exec, xrayMatrixCase{
		name:            "native/socks-omitted-streamSettings",
		tag:             "native-socks-omitted",
		wantProtocol:    contracts.ProtocolSOCKS5,
		wantListenAddr:  "127.0.0.1",
		wantTransport:   contracts.TransportTCP,
		wantSecurity:    contracts.SecurityNone,
		wantInboundType: contracts.InboundTypeDirect,
	})

	// 4. Raw AddInboundNative: blank streamSettings.network / security -> defaults to tcp + none
	rawEmptySS := []byte(`{"tag":"native-socks-empty-ss","protocol":"socks","listen":"127.0.0.1","port":24104,"settings":{"auth":"noauth"},"streamSettings":{"network":"","security":""}}`)
	require.NoError(t, exec.AddInboundNative(rawEmptySS))
	verifyXrayInboundDetail(t, exec, xrayMatrixCase{
		name:            "native/socks-empty-streamSettings",
		tag:             "native-socks-empty-ss",
		wantProtocol:    contracts.ProtocolSOCKS5,
		wantListenAddr:  "127.0.0.1",
		wantTransport:   contracts.TransportTCP,
		wantSecurity:    contracts.SecurityNone,
		wantInboundType: contracts.InboundTypeDirect,
	})

	// 5. Store Restore round-trip on a fresh Executor backed by same StoreManager (simulating process restart)
	hRestore := newChainTestHarness(t, false)
	execPreRestart := hRestore.newExecutor(t, "", "")
	require.NoError(t, execPreRestart.EnsureConfig())

	const chainPass = "restore-secret-pw"
	const chainURI = "socks5://restoreuser:restore-secret-pw@127.0.0.1:2080#RestoredChain"
	restoreSpecs := []xrayMatrixCase{
		{
			name: "restore/vless-reality",
			tag:  "restore-vless-reality",
			params: map[string]any{
				"protocol":             "vless",
				"transport":            "tcp",
				"security":             "reality",
				"uuid":                 vlessUUID,
				"server_name":          "www.microsoft.com",
				"reality_target":       "www.microsoft.com:443",
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{"abcd9999abcd9999"},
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
				"reality_server_names": []string{"www.microsoft.com"},
				"reality_short_ids":    []string{"abcd9999abcd9999"},
				"reality_public_key":   realityPub,
			},
			secretStrings:    []string{vlessUUID, realityPriv},
			expectNativeCred: true,
		},
		{
			name: "restore/vless-splithttp-tls",
			tag:  "restore-vless-splithttp",
			params: map[string]any{
				"protocol":        "vless",
				"transport":       "splithttp",
				"security":        "tls",
				"uuid":            vlessUUID,
				"xhttp_path":      "/restored-split",
				"server_name":     "split-restore.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
			wantProtocol:     contracts.ProtocolVLess,
			wantListenAddr:   "127.0.0.1",
			wantTransport:    contracts.TransportXHTTP,
			wantSecurity:     contracts.SecurityTLS,
			wantInboundType:  contracts.InboundTypeDirect,
			wantExtKeys:      map[string]any{"xhttp_path": "/restored-split"},
			secretStrings:    []string{vlessUUID},
			expectNativeCred: true,
		},
		{
			name: "restore/vmess-ws-tls-chain",
			tag:  "restore-vmess-chain",
			params: map[string]any{
				"protocol":        "vmess",
				"transport":       "ws",
				"security":        "tls",
				"ws_path":         "/restore-ws",
				"server_name":     "restore.example.com",
				"certificateFile": certFile,
				"keyFile":         keyFile,
				"inbound_type":    "chain",
				"chain_uri":       chainURI,
				"access_tags":     []string{"vip"},
			},
			wantProtocol:      contracts.ProtocolVMess,
			wantListenAddr:    "127.0.0.1",
			wantTransport:     contracts.TransportWS,
			wantSecurity:      contracts.SecurityTLS,
			wantInboundType:   contracts.InboundTypeChain,
			wantAccessTags:    []string{"vip"},
			wantRemark:        "RestoredChain",
			wantChainProtocol: "socks5",
			wantChainTarget:   "127.0.0.1:2080",
			wantExtKeys:       map[string]any{"ws_path": "/restore-ws", "server_name": "restore.example.com"},
			chainSecrets:      []string{chainURI, "restoreuser", chainPass},
			expectNativeCred:  true,
		},
		{
			name: "restore/socks5-tcp-none",
			tag:  "restore-socks5",
			params: map[string]any{
				"protocol":  "socks5",
				"transport": "tcp",
				"security":  "none",
			},
			wantProtocol:    contracts.ProtocolSOCKS5,
			wantListenAddr:  "127.0.0.1",
			wantTransport:   contracts.TransportTCP,
			wantSecurity:    contracts.SecurityNone,
			wantInboundType: contracts.InboundTypeDirect,
		},
	}

	var releasePorts []uint32
	for _, tc := range restoreSpecs {
		require.NoError(t, execPreRestart.FastAddInbound(tc.tag, tc.params))
		inb, err := execPreRestart.GetInboundConfig(tc.tag)
		require.NoError(t, err)
		releasePorts = append(releasePorts, inb.Port())
	}

	// Simulate fresh xray process restart on same SQLite store.
	hRestore.mu.Lock()
	clear(hRestore.grpcInbounds)
	hRestore.mu.Unlock()
	for _, p := range releasePorts {
		hRestore.fm.ReleasePort(p)
	}

	execRestored := hRestore.newExecutor(t, "", "")
	require.NoError(t, execRestored.EnsureConfig())
	require.NoError(t, execRestored.Restore(context.Background()))

	for _, tc := range restoreSpecs {
		t.Run(tc.name, func(t *testing.T) {
			verifyXrayInboundDetail(t, execRestored, tc)
		})
	}
}

func verifyXrayInboundDetail(t *testing.T, exec *Executor, tc xrayMatrixCase) {
	t.Helper()

	inb, err := exec.GetInboundConfig(tc.tag)
	require.NoError(t, err)
	require.NotNil(t, inb)

	tsp, ok := inb.(inbound.TransportSecurityProvider)
	require.True(t, ok, "XrayInbound must implement inbound.TransportSecurityProvider")

	assert.Equal(t, tc.tag, inb.Tag())
	assert.Equal(t, tc.wantProtocol, inb.Protocol())
	assert.GreaterOrEqual(t, inb.Port(), uint32(100))
	assert.Equal(t, tc.wantListenAddr, inb.ListenAddr())
	assert.Equal(t, tc.wantTransport, tsp.Transport())
	assert.Equal(t, tc.wantSecurity, tsp.Security())

	// 1. ToNative returns valid JSON and a defensive clone.
	nativeBytes, err := inb.ToNative()
	require.NoError(t, err)
	var nativeObj map[string]any
	require.NoError(t, json.Unmarshal(nativeBytes, &nativeObj))
	nativeOriginal := string(nativeBytes)
	if len(nativeBytes) > 0 {
		nativeBytes[0] = 'X'
	}
	nativeBytes2, err := inb.ToNative()
	require.NoError(t, err)
	assert.Equal(t, nativeOriginal, string(nativeBytes2))

	// 2. Config() & Extra() never leak reality_private_key / chain_uri and return fresh defensive clones.
	cfg1 := inb.Config()
	require.NotNil(t, cfg1)
	assert.Equal(t, tc.tag, cfg1.Tag)
	assert.Equal(t, tc.wantProtocol, cfg1.Protocol)
	assert.Equal(t, inb.Port(), cfg1.Port)
	assert.Equal(t, tc.wantListenAddr, cfg1.ListenAddr)
	assert.Equal(t, string(tc.wantTransport), cfg1.Extensions["transport"])
	assert.Equal(t, string(tc.wantSecurity), cfg1.Extensions["security"])

	for _, forbidden := range []string{"reality_private_key", "chain_uri", "chain_outbound_uri"} {
		_, inCfg := cfg1.Extensions[forbidden]
		assert.False(t, inCfg, "Config().Extensions must not contain %s", forbidden)
	}

	ext1 := inb.Extra()
	if ext1 != nil {
		for _, forbidden := range []string{"reality_private_key", "chain_uri", "chain_outbound_uri"} {
			_, inExt := ext1[forbidden]
			assert.False(t, inExt, "Extra() must not contain %s", forbidden)
		}
	}

	for key, wantVal := range tc.wantExtKeys {
		assert.Equal(t, wantVal, cfg1.Extensions[key], "Config().Extensions[%q]", key)
		if ext1 != nil {
			assert.Equal(t, wantVal, ext1[key], "Extra()[%q]", key)
		}
	}

	// Mutate returned Config, Extensions, and Extra (top-level + nested slices/maps).
	cfg1.Tag = "mutated-tag"
	cfg1.ListenAddr = "9.9.9.9"
	cfg1.Port = 1
	cfg1.Extensions["injected"] = "should-not-persist"
	cfg1.Extensions["transport"] = "mutated-transport"
	mutateMapNestedValues(cfg1.Extensions)
	if ext1 != nil {
		ext1["injected"] = "should-not-persist"
		mutateMapNestedValues(ext1)
	}

	cfg2 := inb.Config()
	ext2 := inb.Extra()
	assert.Equal(t, tc.tag, cfg2.Tag)
	assert.Equal(t, tc.wantListenAddr, cfg2.ListenAddr)
	assert.Equal(t, inb.Port(), cfg2.Port)
	assert.Equal(t, string(tc.wantTransport), cfg2.Extensions["transport"])
	_, leakedCfg := cfg2.Extensions["injected"]
	assert.False(t, leakedCfg)
	if ext2 != nil {
		_, leakedExt := ext2["injected"]
		assert.False(t, leakedExt)
	}
	for key, wantVal := range tc.wantExtKeys {
		assert.Equal(t, wantVal, cfg2.Extensions[key], "Config() must remain isolated for key %q", key)
		if ext2 != nil {
			assert.Equal(t, wantVal, ext2[key], "Extra() must remain isolated for key %q", key)
		}
	}

	// 3. BuildDetail assertions.
	meta, metaOK := exec.GetInboundMeta(tc.tag)
	require.True(t, metaOK)
	detail, err := inbound.BuildDetail(contracts.ContainerXray, inb, &meta, chain.SummarizeURI)
	require.NoError(t, err)
	require.NotNil(t, detail)

	assert.Equal(t, contracts.ContainerXray, detail.Container)
	assert.Equal(t, tc.tag, detail.Tag)
	assert.Equal(t, tc.wantProtocol, detail.Protocol)
	assert.Equal(t, inb.Port(), detail.Port)
	assert.Equal(t, tc.wantListenAddr, detail.ListenAddr)
	assert.Equal(t, tc.wantTransport, detail.Transport)
	assert.Equal(t, tc.wantSecurity, detail.Security)
	assert.Equal(t, tc.wantInboundType, detail.InboundType)
	assert.Equal(t, tc.wantAccessTags, detail.AccessTags)
	assert.Equal(t, tc.wantRemark, detail.Remark)
	assert.Equal(t, tc.wantChainProtocol, detail.ChainProtocol)
	assert.Equal(t, tc.wantChainTarget, detail.ChainTarget)

	for _, forbidden := range []string{"reality_private_key", "chain_uri", "chain_outbound_uri"} {
		_, exists := detail.Extensions[forbidden]
		assert.False(t, exists, "detail.Extensions must never expose %s", forbidden)
	}

	// 4. HTTP JSON vs SanitizeDetailJSONForMCP assertions.
	httpBytes, err := json.Marshal(detail)
	require.NoError(t, err)
	httpJSON := string(httpBytes)
	httpSnapshot := httpJSON

	// Raw chain URI credentials must NEVER leak in HTTP or Detail.
	for _, secret := range tc.chainSecrets {
		assert.NotContains(t, httpJSON, secret, "raw chain secret leaked into Detail HTTP JSON")
	}

	// HTTP JSON keeps native credentials verbatim.
	if tc.expectNativeCred {
		assert.NotEmpty(t, detail.Native)
		for _, secret := range tc.secretStrings {
			assert.Contains(t, httpJSON, secret, "HTTP Detail JSON should preserve native fields verbatim")
		}
	}

	mcpJSON := inbound.SanitizeDetailJSONForMCP(httpJSON)
	assert.Equal(t, httpSnapshot, httpJSON, "SanitizeDetailJSONForMCP must not alter input HTTP JSON")

	var mcpObj map[string]any
	require.NoError(t, json.Unmarshal([]byte(mcpJSON), &mcpObj))
	assert.Equal(t, tc.tag, mcpObj["tag"])
	assert.Equal(t, string(tc.wantProtocol), mcpObj["protocol"])
	assert.Equal(t, string(tc.wantTransport), mcpObj["transport"])
	assert.Equal(t, string(tc.wantSecurity), mcpObj["security"])
	assert.Equal(t, string(tc.wantInboundType), mcpObj["inbound_type"])
	if tc.wantChainProtocol != "" {
		assert.Equal(t, tc.wantChainProtocol, mcpObj["chain_protocol"])
		assert.Equal(t, tc.wantChainTarget, mcpObj["chain_target"])
	}

	// Secrets must be completely scrubbed from MCP JSON.
	for _, secret := range tc.secretStrings {
		assert.NotContains(t, mcpJSON, secret, "MCP JSON leaked raw secret")
	}
	for _, secret := range tc.chainSecrets {
		assert.NotContains(t, mcpJSON, secret, "MCP JSON leaked chain secret")
	}
	assertXrayMCPSecretsRedacted(t, mcpObj, tc.wantProtocol, tc.wantSecurity)
}

func mutateMapNestedValues(m map[string]any) {
	for k, v := range m {
		switch typed := v.(type) {
		case []string:
			if len(typed) > 0 {
				typed[0] = "MUTATED"
			}
		case []map[string]any:
			if len(typed) > 0 && typed[0] != nil {
				typed[0]["mutated"] = true
			}
		case map[string]string:
			typed["mutated"] = "true"
		case map[string]any:
			typed["mutated"] = "true"
		default:
			_ = k
		}
	}
}

func assertXrayMCPSecretsRedacted(t *testing.T, mcpObj map[string]any, proto contracts.Protocol, sec contracts.Security) {
	t.Helper()
	native, _ := mcpObj["native"].(map[string]any)
	if native == nil {
		return
	}
	if settings, ok := native["settings"].(map[string]any); ok {
		if pw, has := settings["password"].(string); has && pw != "" {
			assert.Equal(t, "[REDACTED]", pw)
		}
		if clients, ok := settings["clients"].([]any); ok {
			for _, rawC := range clients {
				c, _ := rawC.(map[string]any)
				if c == nil {
					continue
				}
				if id, has := c["id"].(string); has && id != "" {
					assert.Equal(t, "[REDACTED]", id)
				}
				if pw, has := c["password"].(string); has && pw != "" {
					assert.Equal(t, "[REDACTED]", pw)
				}
			}
		}
	}
	if sec == contracts.SecurityReality {
		ss, _ := native["streamSettings"].(map[string]any)
		rs, _ := ss["realitySettings"].(map[string]any)
		if rs != nil {
			if pk, has := rs["privateKey"].(string); has && pk != "" {
				assert.Equal(t, "[REDACTED]", pk)
			}
		}
	}
	_ = proto
}

func TestXrayExtra_SensitiveKeysDeepCloneAndToNativeSOCKS5(t *testing.T) {
	assert.True(t, isSensitiveXrayExtraKey("reality_mldsa65_seed"))
	assert.True(t, isSensitiveXrayExtraKey("reality_private_key"))
	assert.True(t, isSensitiveXrayExtraKey("chain_uri"))
	assert.True(t, isSensitiveXrayExtraKey("chain_outbound_uri"))

	srcExtra := map[string]any{
		"reality_mldsa65_seed": "secret-seed",
		"reality_private_key":  "secret-priv",
		"public_key":           "pub-key",
		"nested": map[string]any{
			"reality_mldsa65_seed": "nested-secret",
			"sni":                  "example.com",
		},
	}
	clonedExtra := cloneExtraMap(srcExtra)
	assert.NotContains(t, clonedExtra, "reality_mldsa65_seed")
	assert.NotContains(t, clonedExtra, "reality_private_key")
	assert.Equal(t, "pub-key", clonedExtra["public_key"])
	nestedMap, ok := clonedExtra["nested"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, nestedMap, "reality_mldsa65_seed")
	assert.Equal(t, "example.com", nestedMap["sni"])

	origFallbacks := []FallbackSpec{
		{Name: "fb1", Type: "tcp", Dest: "127.0.0.1:8080", Xver: 1},
	}
	clonedAny := deepCloneAny(origFallbacks)
	clonedFallbacks, ok := clonedAny.([]FallbackSpec)
	require.True(t, ok)
	require.Len(t, clonedFallbacks, 1)
	clonedFallbacks[0].Dest = "127.0.0.1:9999"
	assert.Equal(t, "127.0.0.1:8080", origFallbacks[0].Dest, "deepCloneAny must not alias []FallbackSpec backing array")

	inb := &XrayInbound{
		tag:        "socks-test",
		protocol:   contracts.ProtocolSOCKS5,
		port:       1080,
		listenAddr: "127.0.0.1",
	}
	raw, err := inb.ToNative()
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, "socks", decoded["protocol"])
	assert.Equal(t, "socks-test", decoded["tag"])
}

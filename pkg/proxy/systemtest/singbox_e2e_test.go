//go:build integration

package systemtest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter"
)

func mustRandomUUID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	_, err := rand.Read(b[:])
	require.NoError(t, err)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func mustRandomBase64Key(t *testing.T, numBytes int) string {
	t.Helper()
	buf := make([]byte, numBytes)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(buf)
}

func TestSingbox_ProtocolMatrix_AllSevenFamilies(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()

	rig := startSingboxContainer(t, tmpDir, singboxBin)
	echoSrv := newChainEchoServer(t)
	udpEchoSrv := newUDPEchoServer(t)
	tlsSrv := newLocalTLS13Server(t, "localhost")

	certPath, keyPath, _, _, err := writeTempCert(tmpDir)
	require.NoError(t, err)

	privReality, pubReality := mustGenerateRealityKeyPair(t)
	const realityShortID = "aabbccddeeff0011"

	const user = "sb-matrix-user"
	addSingboxUserWithGroup(t, rig, user, "matrix-pass-1234", "default")

	type matrixCase struct {
		name      string
		proto     string
		isUDP     bool
		params    map[string]any
		buildOutb func(fwdPort int) []map[string]any
	}

	uuidVlessReality := mustRandomUUID(t)
	uuidVlessWS := mustRandomUUID(t)
	uuidVlessHTTPUpgrade := mustRandomUUID(t)
	uuidVlessH2 := mustRandomUUID(t)
	uuidVMessTCP := mustRandomUUID(t)
	uuidVMessGRPC := mustRandomUUID(t)
	uuidTUIC := mustRandomUUID(t)
	tuicPass := "tuic-pass-1234"
	trojanTLSPass := "trojan-tls-pass"
	trojanRealityPass := "trojan-reality-pass"
	ss2022Key := mustRandomBase64Key(t, 32)
	ssShadowTLSPass := mustRandomBase64Key(t, 32)
	stlsPass := "shadowtls-v3-secret"
	hy2Pass := "hy2-pass-1234"
	hy2ObfsPass := "salamander-secret-1234"
	anyTLSPass := "anytls-pass-1234"

	cases := []matrixCase{
		{
			name:  "vless_reality_tcp",
			proto: "vless",
			params: map[string]any{
				protocolparams.KeyUUID:               uuidVlessReality,
				protocolparams.KeyTransport:          "tcp",
				protocolparams.KeySecurity:           "reality",
				protocolparams.KeyFlow:               "xtls-rprx-vision",
				protocolparams.KeyRealityTarget:      fmt.Sprintf("127.0.0.1:%d", tlsSrv.Port()),
				protocolparams.KeyRealityServerNames: []string{"localhost"},
				protocolparams.KeyRealityShortIDs:    []string{realityShortID},
				protocolparams.KeyRealityPrivateKey:  privReality,
				protocolparams.KeyRealityPublicKey:   pubReality,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":            "vless",
					"tag":             "proxy",
					"server":          "127.0.0.1",
					"server_port":     fwdPort,
					"uuid":            uuidVlessReality,
					"flow":            "xtls-rprx-vision",
					"packet_encoding": "xudp",
					"tls": map[string]any{
						"enabled":     true,
						"server_name": "localhost",
						"utls":        map[string]any{"enabled": true, "fingerprint": "chrome"},
						"reality":     map[string]any{"enabled": true, "public_key": pubReality, "short_id": realityShortID},
					},
				}}
			},
		},
		{
			name:  "vless_tls_ws",
			proto: "vless",
			params: map[string]any{
				protocolparams.KeyUUID:      uuidVlessWS,
				protocolparams.KeyTransport: "ws",
				protocolparams.KeyWSPath:    "/sb-ws",
				protocolparams.KeyWSHost:    "localhost",
				protocolparams.KeySecurity:  "tls",
				protocolparams.KeySNI:       "localhost",
				protocolparams.KeyCertFile:  certPath,
				protocolparams.KeyKeyFile:   keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "vless",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"uuid":        uuidVlessWS,
					"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
					"transport": map[string]any{
						"type":    "ws",
						"path":    "/sb-ws",
						"headers": map[string]string{"Host": "localhost"},
					},
				}}
			},
		},
		{
			name:  "vless_tls_httpupgrade",
			proto: "vless",
			params: map[string]any{
				protocolparams.KeyUUID:            uuidVlessHTTPUpgrade,
				protocolparams.KeyTransport:       "httpupgrade",
				protocolparams.KeyHTTPUpgradePath: "/sb-hu",
				protocolparams.KeyHTTPUpgradeHost: "localhost",
				protocolparams.KeySecurity:        "tls",
				protocolparams.KeySNI:             "localhost",
				protocolparams.KeyCertFile:        certPath,
				protocolparams.KeyKeyFile:         keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "vless",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"uuid":        uuidVlessHTTPUpgrade,
					"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
					"transport": map[string]any{
						"type": "httpupgrade",
						"path": "/sb-hu",
						"host": "localhost",
					},
				}}
			},
		},
		{
			name:  "vless_tls_h2",
			proto: "vless",
			params: map[string]any{
				protocolparams.KeyUUID:      uuidVlessH2,
				protocolparams.KeyTransport: "h2",
				protocolparams.KeyHTTPPath:  "/sb-h2",
				protocolparams.KeyHTTPHost:  "localhost",
				protocolparams.KeySecurity:  "tls",
				protocolparams.KeySNI:       "localhost",
				protocolparams.KeyALPN:      "h2",
				protocolparams.KeyCertFile:  certPath,
				protocolparams.KeyKeyFile:   keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "vless",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"uuid":        uuidVlessH2,
					"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true, "alpn": []string{"h2"}},
					"transport": map[string]any{
						"type": "http",
						"path": "/sb-h2",
						"host": []string{"localhost"},
					},
				}}
			},
		},
		{
			name:  "vmess_tcp",
			proto: "vmess",
			params: map[string]any{
				protocolparams.KeyUUID:      uuidVMessTCP,
				protocolparams.KeyAlterID:   0,
				protocolparams.KeyTransport: "tcp",
				protocolparams.KeySecurity:  "none",
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "vmess",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"uuid":        uuidVMessTCP,
					"security":    "auto",
					"alter_id":    0,
				}}
			},
		},
		{
			name:  "vmess_tls_grpc",
			proto: "vmess",
			params: map[string]any{
				protocolparams.KeyUUID:            uuidVMessGRPC,
				protocolparams.KeyAlterID:         0,
				protocolparams.KeyTransport:       "grpc",
				protocolparams.KeyGRPCServiceName: "sbgrpc",
				protocolparams.KeySecurity:        "tls",
				protocolparams.KeySNI:             "localhost",
				protocolparams.KeyCertFile:        certPath,
				protocolparams.KeyKeyFile:         keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "vmess",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"uuid":        uuidVMessGRPC,
					"security":    "auto",
					"alter_id":    0,
					"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true, "alpn": []string{"h2"}},
					"transport": map[string]any{
						"type":         "grpc",
						"service_name": "sbgrpc",
					},
				}}
			},
		},
		{
			name:  "trojan_tls",
			proto: "trojan",
			params: map[string]any{
				protocolparams.KeyPassword: trojanTLSPass,
				protocolparams.KeySecurity: "tls",
				protocolparams.KeySNI:      "localhost",
				protocolparams.KeyCertFile: certPath,
				protocolparams.KeyKeyFile:  keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "trojan",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"password":    trojanTLSPass,
					"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
				}}
			},
		},
		{
			name:  "trojan_reality",
			proto: "trojan",
			params: map[string]any{
				protocolparams.KeyPassword:           trojanRealityPass,
				protocolparams.KeyTransport:          "tcp",
				protocolparams.KeySecurity:           "reality",
				protocolparams.KeyRealityTarget:      fmt.Sprintf("127.0.0.1:%d", tlsSrv.Port()),
				protocolparams.KeyRealityServerNames: []string{"localhost"},
				protocolparams.KeyRealityShortIDs:    []string{realityShortID},
				protocolparams.KeyRealityPrivateKey:  privReality,
				protocolparams.KeyRealityPublicKey:   pubReality,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "trojan",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"password":    trojanRealityPass,
					"tls": map[string]any{
						"enabled":     true,
						"server_name": "localhost",
						"utls":        map[string]any{"enabled": true, "fingerprint": "chrome"},
						"reality":     map[string]any{"enabled": true, "public_key": pubReality, "short_id": realityShortID},
					},
				}}
			},
		},
		{
			name:  "ss_aead_2022",
			proto: "ss",
			params: map[string]any{
				protocolparams.KeyCipher:   "2022-blake3-aes-256-gcm",
				protocolparams.KeyPassword: ss2022Key,
				protocolparams.KeyUDP:      true,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "shadowsocks",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"method":      "2022-blake3-aes-256-gcm",
					"password":    ss2022Key,
				}}
			},
		},
		{
			name:  "ss_shadowtls_v3",
			proto: "ss",
			params: map[string]any{
				protocolparams.KeyCipher:         "2022-blake3-aes-256-gcm",
				protocolparams.KeyPassword:       ssShadowTLSPass,
				protocolparams.KeyPlugin:         "shadow-tls",
				protocolparams.KeyPluginHost:     fmt.Sprintf("127.0.0.1:%d", tlsSrv.Port()),
				protocolparams.KeyPluginVersion:  "3",
				protocolparams.KeyPluginPassword: stlsPass,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{
					{
						"type":     "shadowsocks",
						"tag":      "proxy",
						"detour":   "stls-detour",
						"method":   "2022-blake3-aes-256-gcm",
						"password": ssShadowTLSPass,
					},
					{
						"type":        "shadowtls",
						"tag":         "stls-detour",
						"server":      "127.0.0.1",
						"server_port": fwdPort,
						"version":     3,
						"password":    stlsPass,
						"tls": map[string]any{
							"enabled":     true,
							"server_name": "localhost",
							"insecure":    true,
						},
					},
				}
			},
		},
		{
			name:  "hysteria2_salamander",
			proto: "hysteria2",
			isUDP: true,
			params: map[string]any{
				protocolparams.KeyPassword:     hy2Pass,
				protocolparams.KeyObfs:         "salamander",
				protocolparams.KeyObfsPassword: hy2ObfsPass,
				protocolparams.KeySecurity:     "tls",
				protocolparams.KeySNI:          "localhost",
				protocolparams.KeyCertFile:     certPath,
				protocolparams.KeyKeyFile:      keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "hysteria2",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"password":    hy2Pass,
					"obfs": map[string]any{
						"type":     "salamander",
						"password": hy2ObfsPass,
					},
					"tls": map[string]any{
						"enabled":     true,
						"server_name": "localhost",
						"insecure":    true,
						"alpn":        []string{"h3"},
					},
				}}
			},
		},
		{
			name:  "tuic_tls",
			proto: "tuic",
			isUDP: true,
			params: map[string]any{
				protocolparams.KeyUUID:                 uuidTUIC,
				protocolparams.KeyPassword:             tuicPass,
				protocolparams.KeyCongestionController: "bbr",
				protocolparams.KeySecurity:             "tls",
				protocolparams.KeySNI:                  "localhost",
				protocolparams.KeyCertFile:             certPath,
				protocolparams.KeyKeyFile:              keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":               "tuic",
					"tag":                "proxy",
					"server":             "127.0.0.1",
					"server_port":        fwdPort,
					"uuid":               uuidTUIC,
					"password":           tuicPass,
					"congestion_control": "bbr",
					"udp_relay_mode":     "native",
					"tls": map[string]any{
						"enabled":     true,
						"server_name": "localhost",
						"insecure":    true,
						"alpn":        []string{"h3"},
					},
				}}
			},
		},
		{
			name:  "anytls_tls_padding",
			proto: "anytls",
			params: map[string]any{
				protocolparams.KeyPassword:      anyTLSPass,
				protocolparams.KeyPaddingScheme: "stop=8\n0=30-30\n1=100-400",
				protocolparams.KeySecurity:      "tls",
				protocolparams.KeySNI:           "localhost",
				protocolparams.KeyCertFile:      certPath,
				protocolparams.KeyKeyFile:       keyPath,
			},
			buildOutb: func(fwdPort int) []map[string]any {
				return []map[string]any{{
					"type":        "anytls",
					"tag":         "proxy",
					"server":      "127.0.0.1",
					"server_port": fwdPort,
					"password":    anyTLSPass,
					"tls": map[string]any{
						"enabled":     true,
						"server_name": "localhost",
						"insecure":    true,
					},
				}}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var listenPort int
			if tc.isUDP {
				listenPort = freeUDPPort(t)
			} else {
				var pErr error
				listenPort, pErr = freeTCPPort()
				require.NoError(t, pErr)
			}

			tag := "matrix-" + tc.name
			rawParams := make(map[string]any, len(tc.params)+4)
			for k, v := range tc.params {
				rawParams[k] = v
			}
			rawParams[protocolparams.KeyProtocol] = tc.proto
			rawParams[protocolparams.KeyPort] = listenPort
			rawParams[protocolparams.KeyListenAddr] = "127.0.0.1"

			require.NoError(t, params.FillDefaults(rawParams, tc.proto, nil, rig.container.CertScratchDir()), "FillDefaults(%s)", tc.name)
			require.NoError(t, rig.container.FastAddInbound(tag, rawParams), "FastAddInbound(%s)", tc.name)
			defer func() {
				_ = rig.container.RemoveInboundConfig(tag)
			}()

			fwdPort := waitSingboxInboundForwardPort(t, rig, tag, user, !tc.isUDP)
			clientSocksPort, stopClient := spawnSingboxClient(t, tc.name, singboxBin, tc.buildOutb(fwdPort))
			defer stopClient()

			socksAddr := fmt.Sprintf("127.0.0.1:%d", clientSocksPort)
			tcpHitsBefore := echoSrv.Hits()
			var tcpEcho string
			eventually(t, tc.name+" TCP echo via ForwardManager", 8*time.Second, func() bool {
				resp, echoErr := sendEchoViaSocks5(socksAddr, "127.0.0.1", echoSrv.Port(), "hello-"+tc.name)
				if echoErr != nil {
					return false
				}
				tcpEcho = resp
				return strings.Contains(tcpEcho, "hello-"+tc.name)
			})
			require.Greater(t, echoSrv.Hits(), tcpHitsBefore, "%s must hit TCP echo server", tc.name)

			if tc.isUDP {
				udpHitsBefore := udpEchoSrv.Hits()
				var udpEcho string
				eventually(t, tc.name+" UDP echo via ForwardManager UDP relay", 8*time.Second, func() bool {
					resp, udpErr := sendUDPEchoViaSocks5(socksAddr, udpEchoSrv.Port(), "udp-"+tc.name)
					if udpErr != nil {
						return false
					}
					udpEcho = resp
					return udpEcho == "udp-echo:udp-"+tc.name
				})
				require.Greater(t, udpEchoSrv.Hits(), udpHitsBefore, "%s must hit UDP echo server", tc.name)
			}
		})
	}
}

func TestSingbox_FastAddRollback_And_RefCountedCertCleanup(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()

	rig := startSingboxContainer(t, tmpDir, singboxBin)
	echoSrv := newChainEchoServer(t)

	const user = "sb-rollback-user"
	addSingboxUserWithGroup(t, rig, user, "rollback-pass-1234", "default")

	// 1. Bring up a live inbound and keep a persistent SOCKS5 TCP connection open across rollback.
	livePort, err := freeTCPPort()
	require.NoError(t, err)
	ssKey := mustRandomBase64Key(t, 32)
	require.NoError(t, rig.container.FastAddInbound("live-ss", map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       livePort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   ssKey,
	}))
	liveFwdPort := waitSingboxInboundForwardPort(t, rig, "live-ss", user, true)

	clientSocksPort, stopClient := spawnSingboxClient(t, "rollback-client", singboxBin, []map[string]any{{
		"type":        "shadowsocks",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": liveFwdPort,
		"method":      "2022-blake3-aes-256-gcm",
		"password":    ssKey,
	}})
	defer stopClient()

	socksAddr := fmt.Sprintf("127.0.0.1:%d", clientSocksPort)
	conn, err := dialSocks5Target(socksAddr, "127.0.0.1", echoSrv.Port())
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.Write([]byte("before-rollback\n"))
	require.NoError(t, err)
	buf := make([]byte, 128)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "before-rollback\n", string(buf[:n]))

	pidBefore := readSingboxPID(t, rig.container)

	// 2. Attempt FastAddInbound with invalid SS-2022 PSK ("bad-key" passes Validate/BuildConfig, fails `sing-box check`).
	badPort, err := freeTCPPort()
	require.NoError(t, err)
	err = rig.container.FastAddInbound("bad-ss", map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       badPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   "invalid-non-32-byte-key",
	})
	require.Error(t, err, "expected sing-box check rollback error on invalid 2022 PSK")
	_, getErr := rig.container.GetInboundConfig("bad-ss")
	require.Error(t, getErr, "rolled-back inbound must not remain registered")

	// Live process and persistent connection must remain uninterrupted.
	require.Equal(t, pidBefore, readSingboxPID(t, rig.container), "failed FastAddInbound rollback must keep live sing-box PID")
	_, err = conn.Write([]byte("after-rollback\n"))
	require.NoError(t, err)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = conn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "after-rollback\n", string(buf[:n]))
	_ = conn.Close()

	// 3. Ref-counted shared PEM cert cleanup: two inbounds sharing same certificate/key PEM via FillDefaults.
	_, _, certPEM, keyPEM, err := writeTempCert(tmpDir)
	require.NoError(t, err)

	portA, err := freeTCPPort()
	require.NoError(t, err)
	paramsA := map[string]any{
		protocolparams.KeyProtocol:       "trojan",
		protocolparams.KeyPort:           portA,
		protocolparams.KeyListenAddr:     "127.0.0.1",
		protocolparams.KeyPassword:       "pem-pass-a",
		protocolparams.KeySecurity:       "tls",
		protocolparams.KeySNI:            "localhost",
		protocolparams.KeyCertificatePEM: certPEM,
		protocolparams.KeyKeyPEM:         keyPEM,
	}
	require.NoError(t, params.FillDefaults(paramsA, "trojan", nil, rig.container.CertScratchDir()))
	certFileA, _ := paramsA[protocolparams.KeyCertFile].(string)
	keyFileA, _ := paramsA[protocolparams.KeyKeyFile].(string)
	require.NotEmpty(t, certFileA)
	require.Equal(t, "pem", paramsA[protocolparams.KeyCertSource])
	require.NoError(t, rig.container.FastAddInbound("pem-a", paramsA))

	portB, err := freeTCPPort()
	require.NoError(t, err)
	uuidB := mustRandomUUID(t)
	paramsB := map[string]any{
		protocolparams.KeyProtocol:       "vless",
		protocolparams.KeyPort:           portB,
		protocolparams.KeyListenAddr:     "127.0.0.1",
		protocolparams.KeyUUID:           uuidB,
		protocolparams.KeyTransport:      "ws",
		protocolparams.KeyWSPath:         "/pem-b",
		protocolparams.KeySecurity:       "tls",
		protocolparams.KeySNI:            "localhost",
		protocolparams.KeyCertificatePEM: certPEM,
		protocolparams.KeyKeyPEM:         keyPEM,
	}
	require.NoError(t, params.FillDefaults(paramsB, "vless", nil, rig.container.CertScratchDir()))
	require.Equal(t, certFileA, paramsB[protocolparams.KeyCertFile], "second inbound with identical PEM should reuse deterministic file")
	require.Equal(t, keyFileA, paramsB[protocolparams.KeyKeyFile])
	require.NoError(t, rig.container.FastAddInbound("pem-b", paramsB))

	// Removing pem-a must preserve shared PEM files while pem-b still uses them, and pem-b must keep serving.
	require.NoError(t, rig.container.RemoveInboundConfig("pem-a"))
	_, certStatErr := os.Stat(certFileA)
	require.NoError(t, certStatErr, "shared PEM cert must stay on disk while pem-b references it")
	_, keyStatErr := os.Stat(keyFileA)
	require.NoError(t, keyStatErr, "shared PEM key must stay on disk while pem-b references it")

	fwdB := waitSingboxInboundForwardPort(t, rig, "pem-b", user, true)
	socksB, stopB := spawnSingboxClient(t, "pem-b-client", singboxBin, []map[string]any{{
		"type":        "vless",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": fwdB,
		"uuid":        uuidB,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
		"transport":   map[string]any{"type": "ws", "path": "/pem-b"},
	}})
	defer stopB()
	respB, err := sendEchoViaSocks5(fmt.Sprintf("127.0.0.1:%d", socksB), "127.0.0.1", echoSrv.Port(), "pem-b-live")
	require.NoError(t, err)
	require.Equal(t, "pem-b-live", respB)

	// Removing last inbound using the shared PEM files cleans both up from disk.
	require.NoError(t, rig.container.RemoveInboundConfig("pem-b"))
	_, certStatAfter := os.Stat(certFileA)
	require.True(t, os.IsNotExist(certStatAfter), "shared PEM cert should be removed after last user inbound is deleted")
	_, keyStatAfter := os.Stat(keyFileA)
	require.True(t, os.IsNotExist(keyStatAfter), "shared PEM key should be removed after last user inbound is deleted")
}

func TestSingbox_SetInboundGroups_ZeroRestart_And_StrictClusterVisibility(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()

	// EnableClusterSync with EMPTY node.groups -> fail-closed baseline.
	rig := startSingboxContainer(t, tmpDir, singboxBin, singboxRigOpts{
		EnableClusterSync: true,
		InitialNodeGroups: nil,
	})
	echoSrv := newChainEchoServer(t)

	addSingboxUserWithGroup(t, rig, "vip-alice", "alice-pass-1234", "vip")
	addSingboxUserWithGroup(t, rig, "free-bob", "bob-pass-1234", "free")

	certPath, keyPath, _, _, err := writeTempCert(tmpDir)
	require.NoError(t, err)

	port1, err := freeTCPPort()
	require.NoError(t, err)
	uuid1 := mustRandomUUID(t)
	require.NoError(t, rig.container.FastAddInbound("closed-vless", map[string]any{
		protocolparams.KeyProtocol:   "vless",
		protocolparams.KeyPort:       port1,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyUUID:       uuid1,
		protocolparams.KeyTransport:  "ws",
		protocolparams.KeyWSPath:     "/groups-ws",
		protocolparams.KeySecurity:   "tls",
		protocolparams.KeySNI:        "localhost",
		protocolparams.KeyCertFile:   certPath,
		protocolparams.KeyKeyFile:    keyPath,
	}))

	// 1. Fail-closed: empty node.groups + empty inbound groups denies ALL users in forward ports AND subscriptions.
	_, aliceHas := getSingboxInboundForwardPort(rig, "closed-vless", "vip-alice")
	_, bobHas := getSingboxInboundForwardPort(rig, "closed-vless", "free-bob")
	require.False(t, aliceHas, "empty node.groups + empty inbound groups must deny vip-alice")
	require.False(t, bobHas, "empty node.groups + empty inbound groups must deny free-bob")

	aliceUser, uErr := rig.userMgr.GetUser("vip-alice")
	require.NoError(t, uErr)
	specsAlice, err := rig.container.GetUserSubscriptions(contracts.SubscriptionRequest{User: *aliceUser, Host: "127.0.0.1"})
	require.NoError(t, err)
	require.Empty(t, specsAlice, "fail-closed must omit subscription for vip-alice")

	// 2. Non-empty inbound groups overrides empty node.groups WITHOUT restarting sing-box.
	pidBefore := readSingboxPID(t, rig.container)
	cfgBefore, err := os.ReadFile(rig.container.ConfigFile())
	require.NoError(t, err)

	require.NoError(t, rig.container.SetInboundGroups("closed-vless", []string{"vip"}))
	require.Equal(t, pidBefore, readSingboxPID(t, rig.container), "SetInboundGroups must not restart sing-box")
	cfgAfter, err := os.ReadFile(rig.container.ConfigFile())
	require.NoError(t, err)
	require.Equal(t, cfgBefore, cfgAfter, "SetInboundGroups must not rewrite sing-box.json")

	alicePort := waitSingboxInboundForwardPort(t, rig, "closed-vless", "vip-alice", true)
	_, bobHasAfterGrant := getSingboxInboundForwardPort(rig, "closed-vless", "free-bob")
	require.False(t, bobHasAfterGrant, "free-bob must remain denied when inbound groups=[vip]")

	aliceSocks, stopAlice := spawnSingboxClient(t, "alice-vip", singboxBin, []map[string]any{{
		"type":        "vless",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": alicePort,
		"uuid":        uuid1,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
		"transport":   map[string]any{"type": "ws", "path": "/groups-ws"},
	}})
	defer stopAlice()

	// Hold an active TCP stream on vip-alice while live-updating groups.
	aliceConn, err := dialSocks5Target(fmt.Sprintf("127.0.0.1:%d", aliceSocks), "127.0.0.1", echoSrv.Port())
	require.NoError(t, err)
	defer aliceConn.Close()
	_, err = aliceConn.Write([]byte("alice-pre-group-update\n"))
	require.NoError(t, err)
	buf := make([]byte, 128)
	_ = aliceConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := aliceConn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "alice-pre-group-update\n", string(buf[:n]))

	// 3. Grant free-bob live without restarting sing-box or dropping vip-alice's active connection.
	require.NoError(t, rig.container.SetInboundGroups("closed-vless", []string{"vip", "free"}))
	require.Equal(t, pidBefore, readSingboxPID(t, rig.container), "granting free group must preserve sing-box PID")

	_, err = aliceConn.Write([]byte("alice-post-group-update\n"))
	require.NoError(t, err)
	_ = aliceConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = aliceConn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "alice-post-group-update\n", string(buf[:n]))
	_ = aliceConn.Close()

	bobPort := waitSingboxInboundForwardPort(t, rig, "closed-vless", "free-bob", true)
	bobSocks, stopBob := spawnSingboxClient(t, "bob-free", singboxBin, []map[string]any{{
		"type":        "vless",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": bobPort,
		"uuid":        uuid1,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
		"transport":   map[string]any{"type": "ws", "path": "/groups-ws"},
	}})
	defer stopBob()
	bobEcho, err := sendEchoViaSocks5(fmt.Sprintf("127.0.0.1:%d", bobSocks), "127.0.0.1", echoSrv.Port(), "bob-granted")
	require.NoError(t, err)
	require.Equal(t, "bob-granted", bobEcho)

	// 4. Revoke free-bob live: forward port is torn down and traffic fails without restarting sing-box.
	require.NoError(t, rig.container.SetInboundGroups("closed-vless", []string{"vip"}))
	require.Equal(t, pidBefore, readSingboxPID(t, rig.container), "revoking free group must preserve sing-box PID")
	eventually(t, "free-bob forward port revoked", 5*time.Second, func() bool {
		_, stillAllocated := getSingboxInboundForwardPort(rig, "closed-vless", "free-bob")
		return !stillAllocated && !isPortOpen(fmt.Sprintf("127.0.0.1:%d", bobPort))
	})
	_, bobErrAfterRevoke := sendEchoViaSocks5(fmt.Sprintf("127.0.0.1:%d", bobSocks), "127.0.0.1", echoSrv.Port(), "bob-revoked")
	require.Error(t, bobErrAfterRevoke, "revoked user free-bob must fail to pass traffic")

	// 5. Non-empty node.groups=["other"] still overridden by explicit inbound groups=["vip"].
	require.NoError(t, rig.userMgr.SetNodeGroups([]string{"other"}))
	port2, err := freeTCPPort()
	require.NoError(t, err)
	ssPass := mustRandomBase64Key(t, 32)
	require.NoError(t, rig.container.FastAddInbound("inherit-vs-override", map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       port2,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   ssPass,
	}))
	_, aliceOnOther := getSingboxInboundForwardPort(rig, "inherit-vs-override", "vip-alice")
	require.False(t, aliceOnOther, "node.groups=[other] must deny vip-alice when inbound groups is empty")

	require.NoError(t, rig.container.SetInboundGroups("inherit-vs-override", []string{"vip"}))
	overridePort := waitSingboxInboundForwardPort(t, rig, "inherit-vs-override", "vip-alice", true)
	specsAlice, err = rig.container.GetUserSubscriptions(contracts.SubscriptionRequest{User: *aliceUser, Host: "127.0.0.1"})
	require.NoError(t, err)
	require.Len(t, specsAlice, 2, "vip-alice should receive subscriptions for both vip-authorized inbounds")
	_ = overridePort
}

func TestSingbox_StopStartPersistence_And_RestoreIdempotency(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "persist.db")
	echoSrv := newChainEchoServer(t)
	certPath, keyPath, _, _, err := writeTempCert(tmpDir)
	require.NoError(t, err)

	// Boot 1: add user + persist two inbounds.
	rig1 := startSingboxContainer(t, filepath.Join(tmpDir, "run1"), singboxBin, singboxRigOpts{
		StoreDSN:   dbPath,
		FwdMinPort: 23000,
		FwdMaxPort: 23499,
	})
	const user = "persist-user"
	addSingboxUserWithGroup(t, rig1, user, "persist-pass-1234", "default")

	ssPort, err := freeTCPPort()
	require.NoError(t, err)
	ssKey := mustRandomBase64Key(t, 32)
	require.NoError(t, rig1.container.FastAddInbound("persist-ss", map[string]any{
		protocolparams.KeyProtocol:   "ss",
		protocolparams.KeyPort:       ssPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
		protocolparams.KeyPassword:   ssKey,
	}))

	trPort, err := freeTCPPort()
	require.NoError(t, err)
	trPass := "persist-trojan-pass"
	require.NoError(t, rig1.container.FastAddInbound("persist-trojan", map[string]any{
		protocolparams.KeyProtocol:   "trojan",
		protocolparams.KeyPort:       trPort,
		protocolparams.KeyListenAddr: "127.0.0.1",
		protocolparams.KeyPassword:   trPass,
		protocolparams.KeySecurity:   "tls",
		protocolparams.KeySNI:        "localhost",
		protocolparams.KeyCertFile:   certPath,
		protocolparams.KeyKeyFile:    keyPath,
	}))

	_ = waitSingboxInboundForwardPort(t, rig1, "persist-ss", user, true)
	_ = waitSingboxInboundForwardPort(t, rig1, "persist-trojan", user, true)

	// Shut down Boot 1 completely (container + forward manager + store) before starting Boot 2.
	require.NoError(t, rig1.container.Stop())
	rig1.container.Close()
	_ = rig1.forwardMgr.Close()
	_ = rig1.storeMgr.Close()

	eventually(t, "first sing-box process stopped", 5*time.Second, func() bool {
		return tryReadSingboxPID(rig1.container) == 0
	})

	// Boot 2: fresh SingboxContainer pointing at same SQLite store.
	rig2 := startSingboxContainer(t, filepath.Join(tmpDir, "run2"), singboxBin, singboxRigOpts{
		StoreDSN:   dbPath,
		FwdMinPort: 23500,
		FwdMaxPort: 23999,
	})

	inbs := rig2.container.ListInboundConfigs()
	require.Len(t, inbs, 2, "persisted inbounds must survive Stop/Start against same SQLite store")

	pid2 := readSingboxPID(t, rig2.container)

	// Calling Restore() when rendered config is already in sync must NOT restart sing-box.
	require.NoError(t, rig2.container.Restore(context.Background()))
	require.Equal(t, pid2, readSingboxPID(t, rig2.container), "idempotent Restore must keep same sing-box PID")

	// Verify restored inbounds actively serve encrypted traffic through Boot 2's ForwardManager.
	fwdSS := waitSingboxInboundForwardPort(t, rig2, "persist-ss", user, true)
	socksSS, stopSS := spawnSingboxClient(t, "persist-ss-client", singboxBin, []map[string]any{{
		"type":        "shadowsocks",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": fwdSS,
		"method":      "2022-blake3-aes-256-gcm",
		"password":    ssKey,
	}})
	defer stopSS()
	echoSS, err := sendEchoViaSocks5(fmt.Sprintf("127.0.0.1:%d", socksSS), "127.0.0.1", echoSrv.Port(), "restored-ss")
	require.NoError(t, err)
	require.Equal(t, "restored-ss", echoSS)

	fwdTr := waitSingboxInboundForwardPort(t, rig2, "persist-trojan", user, true)
	socksTr, stopTr := spawnSingboxClient(t, "persist-tr-client", singboxBin, []map[string]any{{
		"type":        "trojan",
		"tag":         "proxy",
		"server":      "127.0.0.1",
		"server_port": fwdTr,
		"password":    trPass,
		"tls":         map[string]any{"enabled": true, "server_name": "localhost", "insecure": true},
	}})
	defer stopTr()
	echoTr, err := sendEchoViaSocks5(fmt.Sprintf("127.0.0.1:%d", socksTr), "127.0.0.1", echoSrv.Port(), "restored-trojan")
	require.NoError(t, err)
	require.Equal(t, "restored-trojan", echoTr)
}

func TestSingbox_GetUserSubscriptions_And_ClashConverter(t *testing.T) {
	singboxBin := requireSingboxBin(t)
	tmpDir := t.TempDir()

	rig := startSingboxContainer(t, tmpDir, singboxBin)
	tlsSrv := newLocalTLS13Server(t, "localhost")
	certPath, keyPath, _, _, err := writeTempCert(tmpDir)
	require.NoError(t, err)
	privReality, pubReality := mustGenerateRealityKeyPair(t)

	const user = "sub-user"
	addSingboxUserWithGroup(t, rig, user, "sub-pass-1234", "default")

	type subInboundDef struct {
		tag           string
		proto         string
		isUDP         bool
		expectClash   bool
		expectScheme  string
		params        map[string]any
		extraVerifyFn func(*testing.T, contracts.SubscriptionSpec)
	}

	defs := []subInboundDef{
		{
			tag:          "sub-vless-reality",
			proto:        "vless",
			expectClash:  true,
			expectScheme: "vless://",
			params: map[string]any{
				protocolparams.KeyUUID:               mustRandomUUID(t),
				protocolparams.KeyTransport:          "tcp",
				protocolparams.KeySecurity:           "reality",
				protocolparams.KeyFlow:               "xtls-rprx-vision",
				protocolparams.KeyRealityTarget:      fmt.Sprintf("127.0.0.1:%d", tlsSrv.Port()),
				protocolparams.KeyRealityServerNames: []string{"localhost"},
				protocolparams.KeyRealityShortIDs:    []string{"0102030405060708"},
				protocolparams.KeyRealityPrivateKey:  privReality,
				protocolparams.KeyRealityPublicKey:   pubReality,
			},
		},
		{
			tag:          "sub-vless-ws",
			proto:        "vless",
			expectClash:  true,
			expectScheme: "vless://",
			params: map[string]any{
				protocolparams.KeyUUID:      mustRandomUUID(t),
				protocolparams.KeyTransport: "ws",
				protocolparams.KeyWSPath:    "/sub-ws",
				protocolparams.KeySecurity:  "tls",
				protocolparams.KeySNI:       "localhost",
				protocolparams.KeyCertFile:  certPath,
				protocolparams.KeyKeyFile:   keyPath,
			},
		},
		{
			tag:          "sub-vless-httpupgrade",
			proto:        "vless",
			expectClash:  false, // ClashConverter ConvertVLessForTest returns nil for httpupgrade
			expectScheme: "vless://",
			params: map[string]any{
				protocolparams.KeyUUID:            mustRandomUUID(t),
				protocolparams.KeyTransport:       "httpupgrade",
				protocolparams.KeyHTTPUpgradePath: "/sub-hu",
				protocolparams.KeySecurity:        "tls",
				protocolparams.KeySNI:             "localhost",
				protocolparams.KeyCertFile:        certPath,
				protocolparams.KeyKeyFile:         keyPath,
			},
		},
		{
			tag:          "sub-vmess-tcp",
			proto:        "vmess",
			expectClash:  true,
			expectScheme: "vmess://",
			params: map[string]any{
				protocolparams.KeyUUID:      mustRandomUUID(t),
				protocolparams.KeyAlterID:   0,
				protocolparams.KeyTransport: "tcp",
				protocolparams.KeySecurity:  "none",
			},
		},
		{
			tag:          "sub-vmess-grpc",
			proto:        "vmess",
			expectClash:  true,
			expectScheme: "vmess://",
			params: map[string]any{
				protocolparams.KeyUUID:            mustRandomUUID(t),
				protocolparams.KeyAlterID:         0,
				protocolparams.KeyTransport:       "grpc",
				protocolparams.KeyGRPCServiceName: "subgrpc",
				protocolparams.KeySecurity:        "tls",
				protocolparams.KeySNI:             "localhost",
				protocolparams.KeyCertFile:        certPath,
				protocolparams.KeyKeyFile:         keyPath,
			},
		},
		{
			tag:          "sub-trojan-tls",
			proto:        "trojan",
			expectClash:  true,
			expectScheme: "trojan://",
			params: map[string]any{
				protocolparams.KeyPassword: "sub-trojan-pass",
				protocolparams.KeySecurity: "tls",
				protocolparams.KeySNI:      "localhost",
				protocolparams.KeyCertFile: certPath,
				protocolparams.KeyKeyFile:  keyPath,
			},
		},
		{
			tag:          "sub-ss-shadowtls",
			proto:        "ss",
			expectClash:  true,
			expectScheme: "ss://",
			params: map[string]any{
				protocolparams.KeyCipher:         "2022-blake3-aes-256-gcm",
				protocolparams.KeyPassword:       mustRandomBase64Key(t, 32),
				protocolparams.KeyPlugin:         "shadow-tls",
				protocolparams.KeyPluginHost:     "example.com",
				protocolparams.KeyPluginVersion:  "3",
				protocolparams.KeyPluginPassword: "sub-stls-pass",
			},
		},
		{
			tag:          "sub-hy2-salamander",
			proto:        "hysteria2",
			isUDP:        true,
			expectClash:  true,
			expectScheme: "hysteria2://",
			params: map[string]any{
				protocolparams.KeyPassword:     "sub-hy2-pass",
				protocolparams.KeyObfs:         "salamander",
				protocolparams.KeyObfsPassword: "sub-sal-pass",
				protocolparams.KeySecurity:     "tls",
				protocolparams.KeySNI:          "localhost",
				protocolparams.KeyCertFile:     certPath,
				protocolparams.KeyKeyFile:      keyPath,
			},
		},
		{
			tag:          "sub-tuic-tls",
			proto:        "tuic",
			isUDP:        true,
			expectClash:  true,
			expectScheme: "tuic://",
			params: map[string]any{
				protocolparams.KeyUUID:                 mustRandomUUID(t),
				protocolparams.KeyPassword:             "sub-tuic-pass",
				protocolparams.KeyCongestionController: "bbr",
				protocolparams.KeySecurity:             "tls",
				protocolparams.KeySNI:                  "localhost",
				protocolparams.KeyCertFile:             certPath,
				protocolparams.KeyKeyFile:              keyPath,
			},
		},
		{
			tag:          "sub-anytls-tls",
			proto:        "anytls",
			expectClash:  true,
			expectScheme: "anytls://",
			params: map[string]any{
				protocolparams.KeyPassword:      "sub-anytls-pass",
				protocolparams.KeyPaddingScheme: "stop=8\n0=30-30",
				protocolparams.KeySecurity:      "tls",
				protocolparams.KeySNI:           "localhost",
				protocolparams.KeyCertFile:      certPath,
				protocolparams.KeyKeyFile:       keyPath,
			},
		},
	}

	expectedPorts := make(map[string]int, len(defs))
	for _, d := range defs {
		var p int
		if d.isUDP {
			p = freeUDPPort(t)
		} else {
			var pErr error
			p, pErr = freeTCPPort()
			require.NoError(t, pErr)
		}
		raw := make(map[string]any, len(d.params)+4)
		for k, v := range d.params {
			raw[k] = v
		}
		raw[protocolparams.KeyProtocol] = d.proto
		raw[protocolparams.KeyPort] = p
		raw[protocolparams.KeyListenAddr] = "127.0.0.1"
		require.NoError(t, params.FillDefaults(raw, d.proto, nil, rig.container.CertScratchDir()))
		require.NoError(t, rig.container.FastAddInbound(d.tag, raw))
		expectedPorts[d.tag] = waitSingboxInboundForwardPort(t, rig, d.tag, user, !d.isUDP)
	}

	u, uErr := rig.userMgr.GetUser(user)
	require.NoError(t, uErr)
	specs, err := rig.container.GetUserSubscriptions(contracts.SubscriptionRequest{
		User: *u,
		Host: "127.0.0.1",
	})
	require.NoError(t, err)
	require.Len(t, specs, len(defs))

	byTag := make(map[string]contracts.SubscriptionSpec, len(specs))
	for _, sp := range specs {
		byTag[sp.InboundTag] = sp
	}

	expectedClashCount := 0
	for _, d := range defs {
		sp, exists := byTag[d.tag]
		require.True(t, exists, "missing SubscriptionSpec for %s", d.tag)
		require.True(t, strings.HasPrefix(sp.URI, d.expectScheme), "%s URI %q must start with %s", d.tag, sp.URI, d.expectScheme)
		require.Equal(t, uint32(expectedPorts[d.tag]), sp.Port, "%s SubscriptionSpec.Port must match forward port", d.tag)

		_, decErr := codec.Decode(sp.URI)
		require.NoError(t, decErr, "codec.Decode(%s): %s", d.tag, sp.URI)
		parsedURI, parseErr := chain.ParseURI(sp.URI)
		require.NoError(t, parseErr, "chain.ParseURI(%s): %s", d.tag, sp.URI)
		require.Equal(t, "127.0.0.1", parsedURI.Host)
		require.Equal(t, uint32(expectedPorts[d.tag]), parsedURI.Port)

		if d.expectClash {
			expectedClashCount++
		}
		if d.extraVerifyFn != nil {
			d.extraVerifyFn(t, sp)
		}
	}

	clashYAML, err := (&converter.ClashConverter{}).Convert(specs)
	require.NoError(t, err, "ClashConverter.Convert")
	var parsedClash struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(clashYAML), &parsedClash))
	require.Len(t, parsedClash.Proxies, expectedClashCount, "ClashConverter proxy count mismatch:\n%s", clashYAML)

	clashByPort := make(map[int]map[string]any, len(parsedClash.Proxies))
	for _, p := range parsedClash.Proxies {
		portVal, _ := p["port"].(int)
		clashByPort[portVal] = p
	}
	for _, d := range defs {
		if !d.expectClash {
			continue
		}
		cp, has := clashByPort[expectedPorts[d.tag]]
		require.True(t, has, "Clash YAML missing proxy for %s (port %d)", d.tag, expectedPorts[d.tag])
		require.Equal(t, "127.0.0.1", cp["server"])
		if d.tag == "sub-ss-shadowtls" {
			require.Equal(t, "shadow-tls", cp["plugin"])
		}
		if d.tag == "sub-hy2-salamander" {
			require.Equal(t, "hysteria2", cp["type"])
			require.Equal(t, "salamander", cp["obfs"])
		}
		if d.tag == "sub-tuic-tls" {
			require.Equal(t, "tuic", cp["type"])
		}
		if d.tag == "sub-anytls-tls" {
			require.Equal(t, "anytls", cp["type"])
		}
	}
}

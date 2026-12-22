//go:build integration

package systemtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// rrSocks5Server is an RFC 1928/1929 auth SOCKS5 mock server that records exact
// (ATYP, Host, Port) requests and rewrites hosts ending with rewriteSuffix to
// 127.0.0.1 when dialing upstream so synthetic domains can be exercised with
// zero external DNS dependency.
type rrSocks5Server struct {
	ln            net.Listener
	username      string
	password      string
	rewriteSuffix string

	mu     sync.Mutex
	dials  []chainSocksDialRecord
	conns  map[net.Conn]struct{}
	closed atomic.Bool
}

func newRRSocks5Server(t *testing.T, username, password, rewriteSuffix string) *rrSocks5Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &rrSocks5Server{
		ln:            ln,
		username:      username,
		password:      password,
		rewriteSuffix: strings.ToLower(rewriteSuffix),
		conns:         make(map[net.Conn]struct{}),
	}
	t.Cleanup(func() { _ = s.Close() })
	go s.serve()
	return s
}

func (s *rrSocks5Server) Port() int {
	_, portStr, _ := net.SplitHostPort(s.ln.Addr().String())
	p, _ := strconv.Atoi(portStr)
	return p
}

func (s *rrSocks5Server) DialCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dials)
}

func (s *rrSocks5Server) LastRecord() (chainSocksDialRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dials) == 0 {
		return chainSocksDialRecord{}, false
	}
	return s.dials[len(s.dials)-1], true
}

func (s *rrSocks5Server) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	err := s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.conns = make(map[net.Conn]struct{})
	s.mu.Unlock()
	return err
}

func (s *rrSocks5Server) trackConn(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *rrSocks5Server) untrackConn(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	_ = c.Close()
}

func (s *rrSocks5Server) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		if !s.trackConn(c) {
			_ = c.Close()
			return
		}
		go s.handleConn(c)
	}
}

func (s *rrSocks5Server) handleConn(c net.Conn) {
	defer s.untrackConn(c)
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))

	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	supportsAuth := false
	for _, m := range methods {
		if m == 0x02 {
			supportsAuth = true
			break
		}
	}
	if !supportsAuth {
		_, _ = c.Write([]byte{0x05, 0xFF})
		return
	}
	if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
		return
	}

	authHdr := make([]byte, 2)
	if _, err := io.ReadFull(c, authHdr); err != nil || authHdr[0] != 0x01 {
		return
	}
	uname := make([]byte, int(authHdr[1]))
	if _, err := io.ReadFull(c, uname); err != nil {
		return
	}
	plen := make([]byte, 1)
	if _, err := io.ReadFull(c, plen); err != nil {
		return
	}
	passwd := make([]byte, int(plen[0]))
	if _, err := io.ReadFull(c, passwd); err != nil {
		return
	}
	if string(uname) != s.username || string(passwd) != s.password {
		_, _ = c.Write([]byte{0x01, 0x01})
		return
	}
	if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
		return
	}

	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(c, reqHdr); err != nil || reqHdr[0] != 0x05 {
		return
	}
	if reqHdr[1] != 0x01 {
		_, _ = c.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	atyp := reqHdr[3]
	var host string
	switch atyp {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		dom := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		_, _ = c.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(c, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)

	dialHost := host
	if atyp == 0x03 && s.rewriteSuffix != "" && strings.HasSuffix(strings.ToLower(host), s.rewriteSuffix) {
		dialHost = "127.0.0.1"
	}

	rec := chainSocksDialRecord{ATYP: atyp, Host: host, Port: port}
	if s.closed.Load() {
		return
	}
	upstream, err := net.DialTimeout("tcp", net.JoinHostPort(dialHost, strconv.Itoa(int(port))), 3*time.Second)
	if err != nil {
		rec.Err = err.Error()
		s.mu.Lock()
		s.dials = append(s.dials, rec)
		s.mu.Unlock()
		_, _ = c.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if !s.trackConn(upstream) {
		_ = upstream.Close()
		return
	}
	defer s.untrackConn(upstream)

	s.mu.Lock()
	s.dials = append(s.dials, rec)
	s.mu.Unlock()

	if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, c)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, upstream)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

// rrTLSEchoServer terminates TLS with a self-signed cert and echoes payloads.
type rrTLSEchoServer struct {
	ln   net.Listener
	hits atomic.Int64

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed atomic.Bool
}

func newRRTLSEchoServer(t *testing.T, listenAddr, dnsName string) *rrTLSEchoServer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
	}

	ln, err := tls.Listen("tcp", listenAddr, tlsCfg)
	require.NoError(t, err, "listen TLS echo on %s", listenAddr)
	s := &rrTLSEchoServer{
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
	}
	t.Cleanup(func() { _ = s.Close() })
	go s.serve()
	return s
}

func (s *rrTLSEchoServer) Port() uint16 {
	_, portStr, _ := net.SplitHostPort(s.ln.Addr().String())
	p, _ := strconv.Atoi(portStr)
	return uint16(p)
}

func (s *rrTLSEchoServer) Hits() int64 { return s.hits.Load() }

func (s *rrTLSEchoServer) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	err := s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.conns = make(map[net.Conn]struct{})
	s.mu.Unlock()
	return err
}

func (s *rrTLSEchoServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.hits.Add(1)
		s.mu.Lock()
		if s.closed.Load() {
			s.mu.Unlock()
			_ = c.Close()
			return
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		go func(conn net.Conn) {
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
				_ = conn.Close()
			}()
			_, _ = io.Copy(conn, conn)
		}(c)
	}
}

func sendTLSEchoViaSocks5(socksAddr, connectIP string, port uint16, serverName, payload string) (string, error) {
	rawConn, err := dialSocks5Target(socksAddr, connectIP, port)
	if err != nil {
		return "", err
	}
	_ = rawConn.SetDeadline(time.Now().Add(8 * time.Second))
	tlsConn := tls.Client(rawConn, &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true, // test-only self-signed local echo server
	})
	defer tlsConn.Close()
	if err := tlsConn.Handshake(); err != nil {
		return "", fmt.Errorf("tls handshake: %w", err)
	}
	if _, err := tlsConn.Write([]byte(payload)); err != nil {
		return "", fmt.Errorf("tls write: %w", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(tlsConn, buf); err != nil {
		return "", fmt.Errorf("tls read: %w", err)
	}
	return string(buf), nil
}

type rrKernelHarness struct {
	name              string
	cont              container.Container
	obMgr             container.OutboundManager
	ruleMgr           container.RoutingRuleManager
	tlsListenAddr     string
	addSSInbound      func(t *testing.T, tag string, port int, key string, inboundType contracts.InboundType, outboundTag string)
	removeInbound     func(t *testing.T, tag string)
	restartAndRestore func(t *testing.T)
	assertSniffState  func(t *testing.T, wantEnabled bool)
}

func buildXrayRRHarness(t *testing.T, tmpDir string, fwdMin, fwdMax int) *rrKernelHarness {
	t.Helper()
	xrayBin := resolveChainBinary(t, "XRAY_BIN", defaultXrayChainBin, "xray")
	ctx := context.Background()

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: uint32(fwdMin), MaxPort: uint32(fwdMax), UseRandom: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "xray-rr.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "xray-rr-test")
	require.NoError(t, err)

	grpcPort, err := freeTCPPort()
	require.NoError(t, err)
	cfgPath := filepath.Join(tmpDir, "xray.json")
	writeChainXrayInitConfig(t, cfgPath, grpcPort)

	execCont, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:        xrayBin,
		ConfigFilePath:    cfgPath,
		GRPCAPIAddress:    fmt.Sprintf("127.0.0.1:%d", grpcPort),
		PortClaimer:       fm,
		StoreMgr:          sm,
		UserManager:       um,
		ReconcileInterval: 30 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, execCont.Start())
	t.Cleanup(func() { _ = execCont.Stop() })
	require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))

	return &rrKernelHarness{
		name:          "xray",
		cont:          execCont,
		obMgr:         execCont,
		ruleMgr:       execCont,
		tlsListenAddr: "127.0.0.1:0",
		addSSInbound: func(t *testing.T, tag string, port int, key string, inboundType contracts.InboundType, outboundTag string) {
			t.Helper()
			params := map[string]any{
				"protocol":     "shadowsocks",
				"method":       "2022-blake3-aes-256-gcm",
				"password":     key,
				"port":         port,
				"listen":       "127.0.0.1",
				"inbound_type": string(inboundType),
			}
			if outboundTag != "" {
				params["outbound_tag"] = outboundTag
			}
			require.NoError(t, execCont.FastAddInbound(tag, params))
		},
		removeInbound: func(t *testing.T, tag string) {
			t.Helper()
			require.NoError(t, execCont.RemoveInboundConfig(tag))
		},
		restartAndRestore: func(t *testing.T) {
			t.Helper()
			require.NoError(t, execCont.Stop())
			require.NoError(t, execCont.Start())
			require.NoError(t, waitPort(fmt.Sprintf("127.0.0.1:%d", grpcPort), 10*time.Second))
			require.NoError(t, execCont.Restore(ctx))
		},
		assertSniffState: func(t *testing.T, wantEnabled bool) {
			t.Helper()
			// Auto route-only sniffing must never mutate persisted native_json.
			inb, err := execCont.GetInboundConfig("in-a")
			require.NoError(t, err)
			raw, err := inb.ToNative()
			require.NoError(t, err)
			var cfg map[string]any
			require.NoError(t, json.Unmarshal(raw, &cfg))
			if sn, ok := cfg["sniffing"].(map[string]any); ok {
				en, _ := sn["enabled"].(bool)
				require.False(t, en, "xray persisted native_json must not have auto-injected sniffing enabled (wantRuntimeEnabled=%v)", wantEnabled)
			}
		},
	}
}

func buildMihomoRRHarness(t *testing.T, tmpDir string, fwdMin, fwdMax int) *rrKernelHarness {
	t.Helper()
	mihomoBin := resolveChainBinary(t, "MIHOMO_BIN", defaultMihomoChainBin, "mihomo")

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{MinPort: uint32(fwdMin), MaxPort: uint32(fwdMax), UseRandom: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	sm, err := store.NewStoreManager(filepath.Join(tmpDir, "mihomo-rr.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "mihomo-rr-test")
	require.NoError(t, err)

	apiPort, err := freeTCPPort()
	require.NoError(t, err)
	apiAddr := fmt.Sprintf("127.0.0.1:%d", apiPort)
	cfgPath := filepath.Join(tmpDir, "mihomo.yaml")
	dataDir := filepath.Join(tmpDir, "mihomo-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	mc, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
		BinaryPath:         mihomoBin,
		ConfigFilePath:     cfgPath,
		DataDir:            dataDir,
		ExternalController: apiAddr,
		Secret:             "mihomo-rr-secret",
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm), mihomo.WithUserManager(um))
	require.NoError(t, err)
	require.NoError(t, mc.Start())
	t.Cleanup(func() {
		_ = mc.Stop()
		mc.Close()
	})
	require.NoError(t, waitPort(apiAddr, 10*time.Second))

	return &rrKernelHarness{
		name:          "mihomo",
		cont:          mc,
		obMgr:         mc,
		ruleMgr:       mc,
		tlsListenAddr: "127.0.0.1:8443", // BuildMihomoSnifferConfig sniffs TLS on 443 and 8443
		addSSInbound: func(t *testing.T, tag string, port int, key string, inboundType contracts.InboundType, outboundTag string) {
			t.Helper()
			params := map[string]any{
				"protocol":     "shadowsocks",
				"cipher":       "2022-blake3-aes-256-gcm",
				"password":     key,
				"port":         port,
				"listen":       "127.0.0.1",
				"inbound_type": string(inboundType),
			}
			if outboundTag != "" {
				params["outbound_tag"] = outboundTag
			}
			require.NoError(t, mc.FastAddInbound(tag, params))
		},
		removeInbound: func(t *testing.T, tag string) {
			t.Helper()
			require.NoError(t, mc.RemoveInboundConfig(tag))
		},
		restartAndRestore: func(t *testing.T) {
			t.Helper()
			require.NoError(t, mc.Stop())
			require.NoError(t, mc.Start())
			require.NoError(t, waitPort(apiAddr, 10*time.Second))
		},
		assertSniffState: func(t *testing.T, wantEnabled bool) {
			t.Helper()
			// Mihomo applies updates in-memory via PUT /configs (leaving initial
			// bootstrap mihomo.yaml untouched), so inspect live GET /configs.
			req, err := http.NewRequest(http.MethodGet, "http://"+apiAddr+"/configs", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer mihomo-rr-secret")
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, "GET /configs body=%s", string(body))
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(body, &parsed))
			if v, ok := parsed["sniffing"]; ok {
				require.Equal(t, wantEnabled, v, "mihomo GET /configs sniffing mismatch (body=%s)", string(body))
			} else {
				t.Logf("mihomo GET /configs has no sniffing key; relying on live TLS SNI probe (keys=%d)", len(parsed))
			}
		},
	}
}

func buildSingboxRRHarness(t *testing.T, tmpDir string, fwdMin, fwdMax int) *rrKernelHarness {
	t.Helper()
	singboxBin := requireSingboxBin(t)
	rig := startSingboxContainer(t, tmpDir, singboxBin, singboxRigOpts{
		FwdMinPort: fwdMin,
		FwdMaxPort: fwdMax,
	})
	cfgPath := filepath.Join(tmpDir, "singbox-config.json")

	return &rrKernelHarness{
		name:          "singbox",
		cont:          rig.container,
		obMgr:         rig.container,
		ruleMgr:       rig.container,
		tlsListenAddr: "127.0.0.1:0",
		addSSInbound: func(t *testing.T, tag string, port int, key string, inboundType contracts.InboundType, outboundTag string) {
			t.Helper()
			params := map[string]any{
				protocolparams.KeyProtocol:   "ss",
				protocolparams.KeyPort:       port,
				protocolparams.KeyListenAddr: "127.0.0.1",
				protocolparams.KeyCipher:     "2022-blake3-aes-256-gcm",
				protocolparams.KeyPassword:   key,
				"inbound_type":               string(inboundType),
			}
			if outboundTag != "" {
				params["outbound_tag"] = outboundTag
			}
			require.NoError(t, rig.container.FastAddInbound(tag, params))
		},
		removeInbound: func(t *testing.T, tag string) {
			t.Helper()
			require.NoError(t, rig.container.RemoveInboundConfig(tag))
		},
		restartAndRestore: func(t *testing.T) {
			t.Helper()
			require.NoError(t, rig.container.Stop())
			require.NoError(t, rig.container.Start())
			require.True(t, rig.container.IsRunning())
		},
		assertSniffState: func(t *testing.T, wantEnabled bool) {
			t.Helper()
			data, err := os.ReadFile(cfgPath)
			require.NoError(t, err)
			var parsed struct {
				Route struct {
					Rules []map[string]any `json:"rules"`
				} `json:"route"`
			}
			require.NoError(t, json.Unmarshal(data, &parsed))
			sniffIdx := -1
			for i, r := range parsed.Route.Rules {
				if r["action"] == "sniff" {
					sniffIdx = i
					break
				}
			}
			if wantEnabled {
				require.GreaterOrEqual(t, sniffIdx, 0, "sing-box config missing action:sniff rule:\n%s", string(data))
			} else {
				require.Equal(t, -1, sniffIdx, "sing-box config must omit action:sniff when no enabled domain rule exists:\n%s", string(data))
			}
		},
	}
}

func TestRoutingRules_RealBinaries_EndToEnd(t *testing.T) {
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restoreSSRF)

	singboxBin := requireSingboxBin(t)

	kernels := []struct {
		name   string
		fwdMin int
		fwdMax int
		build  func(t *testing.T, tmpDir string, fwdMin, fwdMax int) *rrKernelHarness
	}{
		{"xray", 33000, 33199, buildXrayRRHarness},
		{"mihomo", 33200, 33399, buildMihomoRRHarness},
		{"singbox", 33400, 33599, buildSingboxRRHarness},
	}

	for _, kc := range kernels {
		t.Run(kc.name, func(t *testing.T) {
			ctx := context.Background()
			tmpDir := t.TempDir()
			h := kc.build(t, tmpDir, kc.fwdMin, kc.fwdMax)

			echoMain := newChainEchoServer(t)
			echoBlocked := newChainEchoServer(t)
			echoPin := newChainEchoServer(t)
			tlsEcho := newRRTLSEchoServer(t, h.tlsListenAddr, "sniffed.example.test")

			socksA := newRRSocks5Server(t, "ua", "pa", ".example.test")
			socksB := newRRSocks5Server(t, "ub", "pb", ".example.test")
			socksChain := newRRSocks5Server(t, "uc", "pc", ".example.test")

			require.NoError(t, h.obMgr.AddOutbound(ctx, contracts.OutboundSpec{
				Tag: "ob-a", URI: fmt.Sprintf("socks5://ua:pa@127.0.0.1:%d#BackendA", socksA.Port()),
			}))
			require.NoError(t, h.obMgr.AddOutbound(ctx, contracts.OutboundSpec{
				Tag: "ob-b", URI: fmt.Sprintf("socks5://ub:pb@127.0.0.1:%d#BackendB", socksB.Port()),
			}))
			require.NoError(t, h.obMgr.AddOutbound(ctx, contracts.OutboundSpec{
				Tag: "ob-chain", URI: fmt.Sprintf("socks5://uc:pc@127.0.0.1:%d#BackendChain", socksChain.Port()),
			}))

			portA, err := freeTCPPort()
			require.NoError(t, err)
			portB, err := freeTCPPort()
			require.NoError(t, err)
			keyA := randBase64Key(32)
			keyB := randBase64Key(32)
			h.addSSInbound(t, "in-a", portA, keyA, contracts.InboundTypeDirect, "")
			h.addSSInbound(t, "in-b", portB, keyB, contracts.InboundTypeDirect, "")

			cAPort, stopCA := spawnSingboxClient(t, kc.name+"-in-a", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": portA,
				"method": "2022-blake3-aes-256-gcm", "password": keyA,
			}})
			defer stopCA()
			cBPort, stopCB := spawnSingboxClient(t, kc.name+"-in-b", singboxBin, []map[string]any{{
				"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": portB,
				"method": "2022-blake3-aes-256-gcm", "password": keyB,
			}})
			defer stopCB()
			clientA := fmt.Sprintf("127.0.0.1:%d", cAPort)
			clientB := fmt.Sprintf("127.0.0.1:%d", cBPort)

			// ---------------------------------------------------- 1. live matrix
			t.Run("live_matrix", func(t *testing.T) {
				blockedPortStr := strconv.Itoa(int(echoBlocked.Port()))
				cleanupTags := []string{"r-domain", "r-block-dom", "r-block-port", "r-prio-10", "r-prio-20", "r-scope-a", "r-scope-all"}
				t.Cleanup(func() {
					for _, tag := range cleanupTags {
						_ = h.ruleMgr.RemoveRoutingRule(ctx, tag)
					}
				})

				_, err := h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-domain", Priority: 10, Enabled: true, OutboundTag: "ob-a",
					DomainSuffix: []string{"routed.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-block-dom", Priority: 10, Enabled: true, OutboundTag: "block",
					DomainSuffix: []string{"blocked.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-block-port", Priority: 10, Enabled: true, OutboundTag: "block",
					Ports: []string{blockedPortStr},
				})
				require.NoError(t, err)

				// 1a. domain_suffix -> routed through socksA.
				dA0, dB0 := socksA.DialCount(), socksB.DialCount()
				got, err := sendEchoViaSocks5(clientA, "foo.routed.example.test", echoMain.Port(), "via-ob-a")
				require.NoError(t, err)
				require.Equal(t, "via-ob-a", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "domain_suffix rule must hit socksA")
				require.Equal(t, dB0, socksB.DialCount())
				rec, ok := socksA.LastRecord()
				require.True(t, ok)
				require.Equal(t, byte(0x03), rec.ATYP)
				require.Equal(t, "foo.routed.example.test", rec.Host)

				// 1b. block rule (domain & reachable port) drops without hitting direct or SOCKS5 outbounds.
				dA0, dB0, blkH0 := socksA.DialCount(), socksB.DialCount(), echoBlocked.Hits()
				_, blkErr := sendEchoViaSocks5(clientA, "x.blocked.example.test", echoBlocked.Port(), "should-drop")
				require.Error(t, blkErr, "domain block rule must fail/drop")
				_, blkErr = sendEchoViaSocks5(clientA, "127.0.0.1", echoBlocked.Port(), "should-drop-port")
				require.Error(t, blkErr, "port block rule must fail/drop")
				require.Equal(t, dA0, socksA.DialCount(), "blocked traffic must not hit socksA")
				require.Equal(t, dB0, socksB.DialCount(), "blocked traffic must not hit socksB")
				require.Equal(t, blkH0, echoBlocked.Hits(), "blocked traffic must not reach direct target")

				// 1c. Non-matching target goes direct (hits echoMain directly, NOT SOCKS5 outbounds).
				dA0, dB0, mainH0 := socksA.DialCount(), socksB.DialCount(), echoMain.Hits()
				got, err = sendEchoViaSocks5(clientA, "127.0.0.1", echoMain.Port(), "direct-ok")
				require.NoError(t, err)
				require.Equal(t, "direct-ok", got)
				require.Equal(t, mainH0+1, echoMain.Hits(), "non-matching traffic must hit target directly")
				require.Equal(t, dA0, socksA.DialCount(), "non-matching traffic must not hit socksA")
				require.Equal(t, dB0, socksB.DialCount(), "non-matching traffic must not hit socksB")

				// 1d. priority ordering (10 beats 20).
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-prio-20", Priority: 20, Enabled: true, OutboundTag: "ob-a",
					DomainSuffix: []string{"prio.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-prio-10", Priority: 10, Enabled: true, OutboundTag: "ob-b",
					DomainSuffix: []string{"prio.example.test"},
				})
				require.NoError(t, err)
				dA0, dB0 = socksA.DialCount(), socksB.DialCount()
				got, err = sendEchoViaSocks5(clientA, "p.prio.example.test", echoMain.Port(), "prio-10")
				require.NoError(t, err)
				require.Equal(t, "prio-10", got)
				require.Equal(t, dB0+1, socksB.DialCount(), "priority=10 rule must beat priority=20")
				require.Equal(t, dA0, socksA.DialCount())

				// 1e. enabled=false toggle falls through to priority=20 and unblocks port rule.
				_, err = h.ruleMgr.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-prio-10", Priority: 10, Enabled: false, OutboundTag: "ob-b",
					DomainSuffix: []string{"prio.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-block-port", Priority: 10, Enabled: false, OutboundTag: "block",
					Ports: []string{blockedPortStr},
				})
				require.NoError(t, err)
				dA0, dB0, blkH0 = socksA.DialCount(), socksB.DialCount(), echoBlocked.Hits()
				got, err = sendEchoViaSocks5(clientA, "p.prio.example.test", echoMain.Port(), "prio-fallback-20")
				require.NoError(t, err)
				require.Equal(t, "prio-fallback-20", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "disabling priority=10 must fall through to priority=20")
				require.Equal(t, dB0, socksB.DialCount())
				got, err = sendEchoViaSocks5(clientA, "127.0.0.1", echoBlocked.Port(), "unblocked-direct")
				require.NoError(t, err)
				require.Equal(t, "unblocked-direct", got)
				require.Equal(t, blkH0+1, echoBlocked.Hits(), "disabling port block rule must allow direct traffic")

				// 1f. inbounds scoping (rule scoped to in-a does NOT apply to in-b).
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-scope-a", Priority: 5, Enabled: true, OutboundTag: "ob-b",
					Inbounds: []string{"in-a"}, DomainSuffix: []string{"scoped.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-scope-all", Priority: 50, Enabled: true, OutboundTag: "ob-a",
					DomainSuffix: []string{"scoped.example.test"},
				})
				require.NoError(t, err)
				dA0, dB0 = socksA.DialCount(), socksB.DialCount()
				got, err = sendEchoViaSocks5(clientA, "s.scoped.example.test", echoMain.Port(), "from-in-a")
				require.NoError(t, err)
				require.Equal(t, "from-in-a", got)
				require.Equal(t, dB0+1, socksB.DialCount(), "in-a must match r-scope-a -> socksB")
				require.Equal(t, dA0, socksA.DialCount())

				dA0, dB0 = socksA.DialCount(), socksB.DialCount()
				got, err = sendEchoViaSocks5(clientB, "s.scoped.example.test", echoMain.Port(), "from-in-b")
				require.NoError(t, err)
				require.Equal(t, "from-in-b", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "in-b must NOT match r-scope-a; should hit r-scope-all -> socksA")
				require.Equal(t, dB0, socksB.DialCount())
			})

			// -------------------------------------------- 2. chain top-pinning
			t.Run("chain_top_pinning", func(t *testing.T) {
				t.Cleanup(func() {
					_ = h.ruleMgr.RemoveRoutingRule(ctx, "pin-before-blk")
					_ = h.ruleMgr.RemoveRoutingRule(ctx, "pin-before-dir")
					_ = h.ruleMgr.RemoveRoutingRule(ctx, "pin-after-blk")
					h.removeInbound(t, "chain-pin")
				})

				// High-priority custom rules added BEFORE chain inbound.
				_, err := h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "pin-before-blk", Priority: 1, Enabled: true, OutboundTag: "block",
					DomainSuffix: []string{"pin.example.test"},
				})
				require.NoError(t, err)
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "pin-before-dir", Priority: 1, Enabled: true, OutboundTag: "direct",
					IPCIDR: []string{"127.0.0.1/32"}, Ports: []string{strconv.Itoa(int(echoPin.Port()))},
				})
				require.NoError(t, err)

				chainPort, err := freeTCPPort()
				require.NoError(t, err)
				chainKey := randBase64Key(32)
				h.addSSInbound(t, "chain-pin", chainPort, chainKey, contracts.InboundTypeChain, "ob-chain")

				// High-priority custom rule added AFTER chain inbound already exists.
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "pin-after-blk", Priority: 0, Enabled: true, OutboundTag: "block",
					DomainSuffix: []string{"pin2.example.test"},
				})
				require.NoError(t, err)

				cChainPort, stopChain := spawnSingboxClient(t, kc.name+"-chain-pin", singboxBin, []map[string]any{{
					"type": "shadowsocks", "tag": "proxy", "server": "127.0.0.1", "server_port": chainPort,
					"method": "2022-blake3-aes-256-gcm", "password": chainKey,
				}})
				defer stopChain()
				clientChain := fmt.Sprintf("127.0.0.1:%d", cChainPort)

				// Confirm custom rule really blocks direct inbound in-a.
				_, dirErr := sendEchoViaSocks5(clientA, "x.pin.example.test", echoPin.Port(), "blocked-on-direct")
				require.Error(t, dirErr, "direct inbound must be blocked by pin-before-blk")

				// Chain inbound traffic MUST stay 100% pinned to socksChain across all 3 probes.
				dC0, dA0, dB0 := socksChain.DialCount(), socksA.DialCount(), socksB.DialCount()
				for _, probe := range []struct {
					host, payload string
				}{
					{"x.pin.example.test", "chain-beats-before-blk"},
					{"127.0.0.1", "chain-beats-before-dir"},
					{"y.pin2.example.test", "chain-beats-after-blk"},
				} {
					got, pErr := sendEchoViaSocks5(clientChain, probe.host, echoPin.Port(), probe.payload)
					require.NoError(t, pErr, "chain probe %s leaked to custom rule", probe.host)
					require.Equal(t, probe.payload, got)
				}
				require.Equal(t, dC0+3, socksChain.DialCount(), "all 3 chain probes must transit socksChain")
				require.Equal(t, dA0, socksA.DialCount())
				require.Equal(t, dB0, socksB.DialCount())
			})

			// ------------------------------------------- 3. route-only sniffing
			t.Run("route_only_sniffing", func(t *testing.T) {
				t.Cleanup(func() {
					_ = h.ruleMgr.RemoveRoutingRule(ctx, "r-sniff")
				})

				// Baseline: no enabled domain rule -> sniffing off, TLS to raw IP goes direct.
				h.assertSniffState(t, false)
				dA0, tlsH0 := socksA.DialCount(), tlsEcho.Hits()
				got, err := sendTLSEchoViaSocks5(clientA, "127.0.0.1", tlsEcho.Port(), "sniffed.example.test", "pre-sniff-direct")
				require.NoError(t, err)
				require.Equal(t, "pre-sniff-direct", got)
				require.Equal(t, tlsH0+1, tlsEcho.Hits())
				require.Equal(t, dA0, socksA.DialCount(), "baseline TLS over raw IP must go direct")

				// Enable domain_suffix rule -> sniffing turns on (route-only).
				_, err = h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-sniff", Priority: 10, Enabled: true, OutboundTag: "ob-a",
					DomainSuffix: []string{"sniffed.example.test"},
				})
				require.NoError(t, err)
				h.assertSniffState(t, true)

				dA0 = socksA.DialCount()
				got, err = sendTLSEchoViaSocks5(clientA, "127.0.0.1", tlsEcho.Port(), "sniffed.example.test", "sniffed-routed")
				require.NoError(t, err)
				require.Equal(t, "sniffed-routed", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "TLS SNI must match domain_suffix rule and route to socksA")
				rec, ok := socksA.LastRecord()
				require.True(t, ok)
				require.Equal(t, byte(0x01), rec.ATYP, "route-only sniffing must preserve IPv4 destination ATYP")
				require.Equal(t, "127.0.0.1", rec.Host, "route-only sniffing must NOT override destination IP with SNI")
				require.Equal(t, tlsEcho.Port(), rec.Port)

				// Disable rule -> sniffing turns off, TLS over raw IP returns to direct.
				_, err = h.ruleMgr.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-sniff", Priority: 10, Enabled: false, OutboundTag: "ob-a",
					DomainSuffix: []string{"sniffed.example.test"},
				})
				require.NoError(t, err)
				h.assertSniffState(t, false)
				dA0, tlsH0 = socksA.DialCount(), tlsEcho.Hits()
				got, err = sendTLSEchoViaSocks5(clientA, "127.0.0.1", tlsEcho.Port(), "sniffed.example.test", "post-disable-direct")
				require.NoError(t, err)
				require.Equal(t, "post-disable-direct", got)
				require.Equal(t, tlsH0+1, tlsEcho.Hits())
				require.Equal(t, dA0, socksA.DialCount(), "disabling domain rule must turn off sniffing")

				// Re-enable then RemoveRoutingRule -> sniffing turns off cleanly again.
				_, err = h.ruleMgr.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-sniff", Priority: 10, Enabled: true, OutboundTag: "ob-a",
					DomainSuffix: []string{"sniffed.example.test"},
				})
				require.NoError(t, err)
				h.assertSniffState(t, true)
				require.NoError(t, h.ruleMgr.RemoveRoutingRule(ctx, "r-sniff"))
				h.assertSniffState(t, false)
			})

			// -------------------------------------------- 4. remote_url lifecycle
			t.Run("remote_url_lifecycle", func(t *testing.T) {
				t.Cleanup(func() {
					_ = h.ruleMgr.RemoveRoutingRule(ctx, "r-remote")
				})

				const v1List = "payload:\n  - DOMAIN-SUFFIX,remote1.example.test\n"
				const v2List = "payload:\n  - DOMAIN-SUFFIX,remote1.example.test\n  - DOMAIN-SUFFIX,remote2.example.test\n"
				var content atomic.Value
				content.Store(v1List)

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/yaml")
					_, _ = io.WriteString(w, content.Load().(string))
				}))
				srvAddr := srv.Listener.Addr().String()
				srvURL := srv.URL + "/rules.list"
				srvClosed := false
				t.Cleanup(func() {
					if !srvClosed {
						srv.Close()
					}
				})

				// 4a. Add rule with remote_url -> verify metadata + live routing.
				added, err := h.ruleMgr.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag: "r-remote", Priority: 15, Enabled: true, OutboundTag: "ob-a",
					RemoteURL: srvURL,
				})
				require.NoError(t, err)
				require.Equal(t, 1, added.RemoteEntryCount)
				require.NotEmpty(t, added.RemoteHash)
				require.Empty(t, added.RemoteLastError)
				require.Greater(t, added.RemoteUpdatedAt, int64(0))
				firstHash := added.RemoteHash

				dA0 := socksA.DialCount()
				got, err := sendEchoViaSocks5(clientA, "a.remote1.example.test", echoMain.Port(), "remote-v1")
				require.NoError(t, err)
				require.Equal(t, "remote-v1", got)
				require.Equal(t, dA0+1, socksA.DialCount())

				// 4b. Shut down remote server -> restart/restore -> cache fallback keeps routing alive and sets RemoteLastError.
				srv.Close()
				srvClosed = true
				h.restartAndRestore(t)

				afterRestart, ok := h.ruleMgr.GetRoutingRule("r-remote")
				require.True(t, ok, "remote rule missing after restart")
				require.NotEmpty(t, afterRestart.RemoteLastError, "offline restore must record RemoteLastError")
				require.Equal(t, 1, afterRestart.RemoteEntryCount, "cache fallback must preserve entry count")
				require.Equal(t, firstHash, afterRestart.RemoteHash, "cache fallback must preserve hash")

				dA0 = socksA.DialCount()
				got, err = sendEchoViaSocks5(clientA, "a.remote1.example.test", echoMain.Port(), "remote-cache-fallback")
				require.NoError(t, err)
				require.Equal(t, "remote-cache-fallback", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "disk cache fallback must keep routing remote1 traffic")

				// 4c. Bring server back on the exact same URL with identical content -> Refresh returns (false, nil).
				ln, err := net.Listen("tcp", srvAddr)
				require.NoError(t, err)
				srv2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/yaml")
					_, _ = io.WriteString(w, content.Load().(string))
				}))
				srv2.Listener = ln
				srv2.Start()
				t.Cleanup(srv2.Close)

				changed, err := h.ruleMgr.RefreshRemoteRoutingRules(ctx, "r-remote")
				require.NoError(t, err)
				require.False(t, changed, "identical remote content must return changed=false")
				refreshedSame, ok := h.ruleMgr.GetRoutingRule("r-remote")
				require.True(t, ok)
				require.Empty(t, refreshedSame.RemoteLastError)
				require.Equal(t, firstHash, refreshedSame.RemoteHash)

				// 4d. Serve updated content -> Refresh returns (true, nil) and routes remote2.example.test.
				content.Store(v2List)
				changed, err = h.ruleMgr.RefreshRemoteRoutingRules(ctx, "r-remote")
				require.NoError(t, err)
				require.True(t, changed, "updated remote content must return changed=true")
				refreshedV2, ok := h.ruleMgr.GetRoutingRule("r-remote")
				require.True(t, ok)
				require.Equal(t, 2, refreshedV2.RemoteEntryCount)
				require.NotEqual(t, firstHash, refreshedV2.RemoteHash)
				require.Empty(t, refreshedV2.RemoteLastError)

				dA0 = socksA.DialCount()
				got, err = sendEchoViaSocks5(clientA, "b.remote2.example.test", echoMain.Port(), "remote-v2")
				require.NoError(t, err)
				require.Equal(t, "remote-v2", got)
				require.Equal(t, dA0+1, socksA.DialCount(), "updated remote rule must route remote2.example.test to socksA")
			})
		})
	}
}

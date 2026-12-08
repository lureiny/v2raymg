//go:build integration

package systemtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/singbox"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// requireSingboxBin reads SINGBOX_BIN and skips cleanly if unset. If set to a
// missing or invalid path, the test fails fast so misconfigured environments
// cannot silently pass.
func requireSingboxBin(t *testing.T) string {
	t.Helper()
	bin := strings.TrimSpace(os.Getenv("SINGBOX_BIN"))
	if bin == "" {
		t.Skip("SINGBOX_BIN not set")
	}
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatalf("SINGBOX_BIN=%s not usable: %v", bin, err)
	}
	if info.IsDir() {
		t.Fatalf("SINGBOX_BIN=%s points to a directory", bin)
	}
	return bin
}

// optionalEnvBin returns the binary path pointed to by envKey if set (failing
// if invalid), or "" when unset.
func optionalEnvBin(t *testing.T, envKey string) string {
	t.Helper()
	bin := strings.TrimSpace(os.Getenv(envKey))
	if bin == "" {
		return ""
	}
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatalf("%s=%s not usable: %v", envKey, bin, err)
	}
	if info.IsDir() {
		t.Fatalf("%s=%s points to a directory", envKey, bin)
	}
	return bin
}

type singboxRigOpts struct {
	EnableClusterSync bool
	InitialNodeGroups []string
	FwdMinPort        int
	FwdMaxPort        int
	StoreDSN          string
	ReuseStore        bool
}

type singboxTestRig struct {
	tmpDir     string
	binaryPath string
	container  *singbox.SingboxContainer
	userMgr    *usermanager.UserManager
	forwardMgr forward.ForwardManager
	storeMgr   *store.StoreManager
}

func startSingboxContainer(t *testing.T, tmpDir, binaryPath string, opts ...singboxRigOpts) *singboxTestRig {
	t.Helper()

	var opt singboxRigOpts
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.FwdMinPort == 0 {
		opt.FwdMinPort = 22000
	}
	if opt.FwdMaxPort == 0 {
		opt.FwdMaxPort = 22999
	}

	fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: uint32(opt.FwdMinPort),
		MaxPort: uint32(opt.FwdMaxPort),
	})
	require.NoError(t, err, "NewDefaultForwardManager")
	t.Cleanup(func() { _ = fwdMgr.Close() })

	dsn := opt.StoreDSN
	if dsn == "" {
		dsn = filepath.Join(tmpDir, "singbox-test.db")
	}
	sm, err := store.NewStoreManager(dsn, migrations.All)
	require.NoError(t, err, "NewStoreManager")
	t.Cleanup(func() { _ = sm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fwdMgr, sm, "singbox-integration-test")
	require.NoError(t, err, "NewUserManagerWithStore")

	if opt.EnableClusterSync {
		um.EnableClusterSync("default", &chainMemNodeGroupsStore{groups: opt.InitialNodeGroups})
	}

	cfg := singbox.SingboxConfig{
		BinaryPath:     binaryPath,
		ConfigFilePath: filepath.Join(tmpDir, "singbox-config.json"),
		DataDir:        filepath.Join(tmpDir, "singbox-data"),
		AutoDownload:   false,
		LogLevel:       "info",
	}
	c, err := singbox.NewSingboxContainer(cfg,
		singbox.WithStoreMgr(sm),
		singbox.WithUserManager(um),
	)
	require.NoError(t, err, "NewSingboxContainer")

	require.NoError(t, c.Start(), "SingboxContainer.Start")
	t.Cleanup(func() {
		_ = c.Stop()
		c.Close()
	})

	return &singboxTestRig{
		tmpDir:     tmpDir,
		binaryPath: binaryPath,
		container:  c,
		userMgr:    um,
		forwardMgr: fwdMgr,
		storeMgr:   sm,
	}
}

func addSingboxUserWithGroup(t *testing.T, rig *singboxTestRig, username, password, group string) {
	t.Helper()
	err := rig.userMgr.AddUser(usermanager.AddUserRequest{
		Username: username,
		Password: password,
		Role:     "normal",
		Group:    group,
	})
	require.NoError(t, err, "AddUser(%s)", username)
}

func getSingboxInboundForwardPort(rig *singboxTestRig, tag, username string) (int, bool) {
	inb, err := rig.container.GetInboundConfig(tag)
	if err != nil {
		return 0, false
	}
	fwdPort, ok := rig.userMgr.GetUserPortByDst(username, inb.Port())
	if !ok || fwdPort == 0 {
		return 0, false
	}
	return int(fwdPort), true
}

func waitSingboxInboundForwardPort(t *testing.T, rig *singboxTestRig, tag, username string, checkTCP bool) int {
	t.Helper()
	var port int
	eventually(t, fmt.Sprintf("forward port for %s on inbound %s", username, tag), 8*time.Second, func() bool {
		p, ok := getSingboxInboundForwardPort(rig, tag, username)
		if !ok {
			return false
		}
		if checkTCP && !isPortOpen(fmt.Sprintf("127.0.0.1:%d", p)) {
			return false
		}
		port = p
		return true
	})
	return port
}

func addSingboxUserAndWaitForPort(t *testing.T, rig *singboxTestRig, tag, username, password, group string, checkTCP bool) int {
	t.Helper()
	addSingboxUserWithGroup(t, rig, username, password, group)
	return waitSingboxInboundForwardPort(t, rig, tag, username, checkTCP)
}

// tryReadSingboxPID inspects /proc to find the live sing-box child PID owned
// by the current test process whose command line specifies `-c <c.ConfigFile()>`.
// Returns 0 when no matching live (non-zombie) child process is running.
func tryReadSingboxPID(c *singbox.SingboxContainer) int {
	cfgPath := c.ConfigFile()
	if cfgPath == "" {
		return 0
	}
	selfPID := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}

		statBytes, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		statStr := string(statBytes)
		rparen := strings.LastIndex(statStr, ")")
		if rparen < 0 || rparen+2 >= len(statStr) {
			continue
		}
		fields := strings.Fields(statStr[rparen+2:])
		// fields[0] = state, fields[1] = ppid
		if len(fields) < 2 || fields[0] == "Z" {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid != selfPID {
			continue
		}

		cmdBytes, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(cmdBytes), "\x00"), "\x00")
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" && args[i+1] == cfgPath {
				return pid
			}
		}
	}
	return 0
}

// readSingboxPID asserts that a live sing-box child process is running for c
// and returns its PID.
func readSingboxPID(t *testing.T, c *singbox.SingboxContainer) int {
	t.Helper()
	var pid int
	eventually(t, "sing-box child PID", 5*time.Second, func() bool {
		pid = tryReadSingboxPID(c)
		return pid > 0
	})
	return pid
}

// localTLS13Server runs a self-signed TLS 1.3 server on 127.0.0.1:0 so Reality
// and ShadowTLS v3 tests remain completely offline and deterministic.
type localTLS13Server struct {
	ln     net.Listener
	port   int
	closed atomic.Bool
}

func newLocalTLS13Server(t *testing.T, sni string) *localTLS13Server {
	t.Helper()
	if sni == "" {
		sni = "localhost"
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: sni},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{sni},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := rawLn.Addr().(*net.TCPAddr).Port

	srv := &localTLS13Server{
		ln:   rawLn,
		port: port,
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
	}

	t.Cleanup(func() { srv.Close() })

	go func() {
		for {
			c, err := rawLn.Accept()
			if err != nil {
				return
			}
			go func(rawConn net.Conn) {
				defer rawConn.Close()
				tc := tls.Server(rawConn, tlsCfg)
				_ = tc.SetDeadline(time.Now().Add(15 * time.Second))
				if err := tc.Handshake(); err != nil {
					return
				}
				// Hold TLS session open briefly so Reality/ShadowTLS can read/close cleanly.
				buf := make([]byte, 1024)
				for {
					if _, err := tc.Read(buf); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	return srv
}

func (s *localTLS13Server) Port() int {
	return s.port
}

func (s *localTLS13Server) Close() {
	if s.closed.CompareAndSwap(false, true) {
		_ = s.ln.Close()
	}
}

// udpEchoServer is a lightweight local UDP echo server on 127.0.0.1:0.
type udpEchoServer struct {
	pc     net.PacketConn
	port   uint16
	hits   atomic.Int64
	closed atomic.Bool
}

func newUDPEchoServer(t *testing.T) *udpEchoServer {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	s := &udpEchoServer{pc: pc, port: port}
	t.Cleanup(func() { s.Close() })
	go func() {
		buf := make([]byte, 8192)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			s.hits.Add(1)
			resp := append([]byte("udp-echo:"), buf[:n]...)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return s
}

func (s *udpEchoServer) Port() uint16 { return s.port }
func (s *udpEchoServer) Hits() int64  { return s.hits.Load() }
func (s *udpEchoServer) Close() {
	if s.closed.CompareAndSwap(false, true) {
		_ = s.pc.Close()
	}
}

// sendUDPEchoViaSocks5 sends one UDP datagram to 127.0.0.1:<dstPort> through a
// SOCKS5 server's UDP ASSOCIATE command and returns the echoed payload.
func sendUDPEchoViaSocks5(socksAddr string, dstPort uint16, payload string) (string, error) {
	tcpConn, err := net.DialTimeout("tcp", socksAddr, 5*time.Second)
	if err != nil {
		return "", fmt.Errorf("dial socks5 tcp %s: %w", socksAddr, err)
	}
	defer tcpConn.Close()
	_ = tcpConn.SetDeadline(time.Now().Add(8 * time.Second))

	// SOCKS5 no-auth greeting
	if _, err := tcpConn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", err
	}
	greet := make([]byte, 2)
	if _, err := io.ReadFull(tcpConn, greet); err != nil {
		return "", err
	}
	if greet[0] != 0x05 || greet[1] != 0x00 {
		return "", fmt.Errorf("unexpected socks5 greeting reply: %v", greet)
	}

	// UDP ASSOCIATE 0.0.0.0:0
	req := []byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if _, err := tcpConn.Write(req); err != nil {
		return "", err
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(tcpConn, hdr); err != nil {
		return "", err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return "", fmt.Errorf("socks5 UDP ASSOCIATE failed: rep=%d", hdr[1])
	}

	var relayIP net.IP
	switch hdr[3] {
	case 0x01:
		ip4 := make([]byte, 4)
		if _, err := io.ReadFull(tcpConn, ip4); err != nil {
			return "", err
		}
		relayIP = net.IP(ip4)
	case 0x04:
		ip6 := make([]byte, 16)
		if _, err := io.ReadFull(tcpConn, ip6); err != nil {
			return "", err
		}
		relayIP = net.IP(ip6)
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(tcpConn, l); err != nil {
			return "", err
		}
		dom := make([]byte, int(l[0]))
		if _, err := io.ReadFull(tcpConn, dom); err != nil {
			return "", err
		}
		relayIP = net.ParseIP("127.0.0.1")
	default:
		return "", fmt.Errorf("unsupported ATYP %d", hdr[3])
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(tcpConn, portBuf); err != nil {
		return "", err
	}
	relayPort := int(binary.BigEndian.Uint16(portBuf))
	if relayIP == nil || relayIP.IsUnspecified() {
		socksHost, _, _ := net.SplitHostPort(socksAddr)
		relayIP = net.ParseIP(socksHost)
		if relayIP == nil {
			relayIP = net.ParseIP("127.0.0.1")
		}
	}

	udpConn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: relayIP, Port: relayPort})
	if err != nil {
		return "", fmt.Errorf("dial socks5 udp relay %s:%d: %w", relayIP, relayPort, err)
	}
	defer udpConn.Close()
	_ = udpConn.SetDeadline(time.Now().Add(6 * time.Second))

	pkt := make([]byte, 0, 10+len(payload))
	pkt = append(pkt, 0x00, 0x00, 0x00, 0x01, 127, 0, 0, 1, byte(dstPort>>8), byte(dstPort))
	pkt = append(pkt, []byte(payload)...)
	if _, err := udpConn.Write(pkt); err != nil {
		return "", err
	}

	buf := make([]byte, 8192)
	n, err := udpConn.Read(buf)
	if err != nil {
		return "", err
	}
	if n < 10 {
		return "", fmt.Errorf("short socks5 udp response (%d bytes)", n)
	}
	offset := 4
	switch buf[3] {
	case 0x01:
		offset += 4 + 2
	case 0x04:
		offset += 16 + 2
	case 0x03:
		if n < 5 {
			return "", fmt.Errorf("malformed socks5 domain header")
		}
		offset += 1 + int(buf[4]) + 2
	default:
		return "", fmt.Errorf("unexpected udp response atyp %d", buf[3])
	}
	if n < offset {
		return "", fmt.Errorf("truncated socks5 udp reply")
	}
	return string(buf[offset:n]), nil
}

// spawnSingboxClient boots an ephemeral client sing-box instance configured with
// a local SOCKS5 inbound routed to outbounds[0] (all accompanying outbounds like
// detour targets may follow in outbounds). Validates via `sing-box check` first.
func spawnSingboxClient(t *testing.T, label, binaryPath string, outbounds []map[string]any) (socksPort int, stopFn func()) {
	t.Helper()
	require.NotEmpty(t, outbounds, "outbounds cannot be empty")

	primaryTag, _ := outbounds[0]["tag"].(string)
	if primaryTag == "" {
		primaryTag = "proxy"
		outbounds[0]["tag"] = primaryTag
	}

	allOutbounds := make([]map[string]any, 0, len(outbounds)+1)
	allOutbounds = append(allOutbounds, outbounds...)
	hasDirect := false
	for _, ob := range outbounds {
		if ob["tag"] == "direct" {
			hasDirect = true
			break
		}
	}
	if !hasDirect {
		allOutbounds = append(allOutbounds, map[string]any{
			"type": "direct",
			"tag":  "direct",
		})
	}

	port, err := freeTCPPort()
	require.NoError(t, err)

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	cfgPath := filepath.Join(dir, "client.json")

	cfg := map[string]any{
		"log": map[string]any{
			"level":     "warn",
			"timestamp": false,
		},
		"dns": map[string]any{
			"servers": []map[string]any{
				{"type": "local", "tag": "local"},
			},
		},
		"inbounds": []map[string]any{
			{
				"type":        "socks",
				"tag":         "socks-in",
				"listen":      "127.0.0.1",
				"listen_port": port,
			},
		},
		"outbounds": allOutbounds,
		"route": map[string]any{
			"default_domain_resolver": "local",
			"rules": []map[string]any{
				{
					"inbound":  []string{"socks-in"},
					"action":   "route",
					"outbound": primaryTag,
				},
			},
			"final": primaryTag,
		},
	}

	raw, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, raw, 0o600))

	checkOut, checkErr := exec.Command(binaryPath, "check", "-c", cfgPath, "-D", dataDir).CombinedOutput()
	require.NoError(t, checkErr, "sing-box client check (%s) failed: %s\nconfig:\n%s", label, string(checkOut), string(raw))

	logs := &syncBuffer{}
	cmd := exec.Command(binaryPath, "run", "-c", cfgPath, "-D", dataDir)
	cmd.Stdout = logs
	cmd.Stderr = logs
	require.NoError(t, cmd.Start(), "start client sing-box (%s)", label)

	var stopOnce sync.Once
	stopFn = func() {
		stopOnce.Do(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
			if t.Failed() && logs.String() != "" {
				t.Logf("singbox client (%s) logs:\n%s", label, truncate(logs.String(), 4000))
			}
		})
	}
	t.Cleanup(stopFn)

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if err := waitPort(addr, 8*time.Second); err != nil {
		t.Fatalf("client sing-box (%s) never listened on %s: %v\nlogs:\n%s", label, addr, err, truncate(logs.String(), 4000))
	}
	return port, stopFn
}

// addSingboxEndNode appends a cluster end node whose config includes a `singbox`
// container entry (initially enabled or disabled based on singboxEnabled), and
// disables `xray`/`mihomo` in config when their test binary env vars are unset so
// tests never trigger online auto_download.
func addSingboxEndNode(t *testing.T, c *e2eCluster, singboxBin string, singboxEnabled bool) *e2eServer {
	t.Helper()

	idx := len(c.ends) + 1
	name := fmt.Sprintf("e2e-end-%d", idx)
	dir := filepath.Join(c.tmpDir, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	mihomoDataDir := filepath.Join(dir, "mihomo-data")
	require.NoError(t, os.MkdirAll(mihomoDataDir, 0o755))
	singboxDataDir := filepath.Join(dir, "singbox-data")
	require.NoError(t, os.MkdirAll(singboxDataDir, 0o755))

	ports := make([]int, 0, 4)
	for i := 0; i < 4; i++ {
		p, err := freeTCPPort()
		require.NoError(t, err)
		ports = append(ports, p)
	}
	httpPort, rpcPort, xrayGRPCPort, mihomoAPIPort := ports[0], ports[1], ports[2], ports[3]
	fwdBase := 25000 + idx*600

	var staticPeers []staticPeer
	if len(c.ends) > 0 {
		seed := c.ends[0]
		staticPeers = []staticPeer{{
			Host: "127.0.0.1", Port: seed.rpcPort,
		}}
	}

	xrayConfFile := filepath.Join(dir, "xray.json")
	require.NoError(t, writeMinimalXrayConfig(xrayConfFile, xrayGRPCPort))

	serverOpts := e2eServerOpts{
		Dir:                      dir,
		NodeName:                 name,
		HttpPort:                 httpPort,
		RpcPort:                  rpcPort,
		ClusterToken:             e2eClusterToken,
		StaticPeers:              staticPeers,
		LogLevel:                 "debug",
		HeartbeatIntervalSec:     c.opts.HeartbeatIntervalSec,
		NodeSumSync:              c.opts.NodeSumSync,
		ClusterUserEnabled:       true,
		EnablePrometheus:         true,
		EnableMCP:                true,
		AllowLoopbackChainTarget: c.opts.AllowLoopbackChainTarget,
		XrayBin:                  c.opts.XrayBin,
		XrayGRPCPort:             xrayGRPCPort,
		XrayConfFile:             xrayConfFile,
		MihomoBin:                c.opts.MihomoBin,
		MihomoAPIPort:            mihomoAPIPort,
		MihomoDataDir:            mihomoDataDir,
		MihomoConf:               filepath.Join(dir, "mihomo.yaml"),
		FwdMinPort:               fwdBase,
		FwdMaxPort:               fwdBase + 500,
	}
	configPath := generateE2EConfig(t, serverOpts)

	// Patch generated YAML cleanly: disable xray/mihomo if binaries were omitted,
	// and inject singbox container configuration.
	rawYAML, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal(rawYAML, &doc))

	containersSec, _ := doc["containers"].(map[string]any)
	rawList, _ := containersSec["containers"].([]any)
	patchedList := make([]any, 0, len(rawList)+1)
	for _, item := range rawList {
		entry, _ := item.(map[string]any)
		switch entry["type"] {
		case "xray":
			if c.opts.XrayBin == "" {
				entry["enabled"] = false
				if cfgMap, ok := entry["config"].(map[string]any); ok {
					cfgMap["auto_download"] = false
				}
			}
		case "mihomo":
			if c.opts.MihomoBin == "" {
				entry["enabled"] = false
				if cfgMap, ok := entry["config"].(map[string]any); ok {
					cfgMap["auto_download"] = false
				}
			}
		}
		patchedList = append(patchedList, entry)
	}
	patchedList = append(patchedList, map[string]any{
		"type":    "singbox",
		"enabled": singboxEnabled,
		"config": map[string]any{
			"binary_path":      singboxBin,
			"config_file_path": filepath.Join(dir, "singbox.json"),
			"data_dir":         singboxDataDir,
			"auto_download":    false,
			"log_level":        "info",
		},
	})
	containersSec["containers"] = patchedList

	updatedYAML, err := yaml.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, updatedYAML, 0o600))

	logs := &syncBuffer{}
	cmd := exec.Command(c.bin, "server", "--conf", configPath)
	cmd.Stdout = logs
	cmd.Stderr = logs
	require.NoError(t, cmd.Start(), "start %s", name)

	srv := &e2eServer{
		cmd:           cmd,
		baseURL:       fmt.Sprintf("http://127.0.0.1:%d", httpPort),
		token:         e2eHTTPToken,
		dir:           dir,
		name:          name,
		rpcPort:       rpcPort,
		xrayGRPCPort:  xrayGRPCPort,
		mihomoAPIPort: mihomoAPIPort,
		cfgPath:       configPath,
		logs:          logs,
	}
	c.ends = append(c.ends, srv)

	t.Cleanup(func() {
		srv.shutdown()
		if t.Failed() {
			t.Logf("%s logs:\n%s", name, truncate(logs.String(), 8000))
		}
	})

	if err := srv.waitReady(60 * time.Second); err != nil {
		t.Fatalf("%s never became ready: %v\nlogs:\n%s", name, err, truncate(logs.String(), 6000))
	}
	t.Logf("%s ready at %s (rpc %d, singboxEnabled=%v)", name, srv.baseURL, rpcPort, singboxEnabled)
	return srv
}

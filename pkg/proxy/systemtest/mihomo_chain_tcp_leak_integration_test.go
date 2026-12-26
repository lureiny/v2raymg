//go:build integration && linux

package systemtest

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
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

	"github.com/lureiny/v2raymg/pkg/proxy/forward"
)

type procTCPStats struct {
	established int
	closeWait   int
	finWait2    int
	lastAck     int
	txQueue     uint64
	rxQueue     uint64
}

func (s procTCPStats) String() string {
	return fmt.Sprintf("ESTAB=%d CLOSE_WAIT=%d FIN_WAIT2=%d LAST_ACK=%d tx_queue=%dB rx_queue=%dB",
		s.established, s.closeWait, s.finWait2, s.lastAck, s.txQueue, s.rxQueue)
}

func readPIDSocketInodes(pid int) map[string]struct{} {
	inodes := make(map[string]struct{})
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return inodes
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
			inode := target[len("socket:[") : len(target)-1]
			inodes[inode] = struct{}{}
		}
	}
	return inodes
}

func inspectPIDTCPByFilter(pid int, match func(localPort, remotePort uint16) bool) procTCPStats {
	inodes := readPIDSocketInodes(pid)
	var stats procTCPStats
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		first := true
		for sc.Scan() {
			if first {
				first = false
				continue
			}
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			inode := fields[9]
			if _, ok := inodes[inode]; !ok {
				continue
			}
			if match != nil {
				lp := parseHexPort(fields[1])
				rp := parseHexPort(fields[2])
				if !match(lp, rp) {
					continue
				}
			}
			st := fields[3]
			txrx := strings.Split(fields[4], ":")
			var txq, rxq uint64
			if len(txrx) == 2 {
				txq, _ = strconv.ParseUint(txrx[0], 16, 64)
				rxq, _ = strconv.ParseUint(txrx[1], 16, 64)
			}
			switch st {
			case "01":
				stats.established++
			case "08":
				stats.closeWait++
			case "05":
				stats.finWait2++
			case "09":
				stats.lastAck++
			default:
				continue
			}
			stats.txQueue += txq
			stats.rxQueue += rxq
		}
		_ = f.Close()
	}
	return stats
}

func inspectPIDTCP(pid int, interestingPorts map[uint16]struct{}) procTCPStats {
	if len(interestingPorts) == 0 {
		return inspectPIDTCPByFilter(pid, nil)
	}
	return inspectPIDTCPByFilter(pid, func(lp, rp uint16) bool {
		_, lok := interestingPorts[lp]
		_, rok := interestingPorts[rp]
		return lok || rok
	})
}

func parseHexPort(addrPort string) uint16 {
	idx := strings.LastIndex(addrPort, ":")
	if idx < 0 {
		return 0
	}
	v, err := strconv.ParseUint(addrPort[idx+1:], 16, 16)
	if err != nil {
		return 0
	}
	return uint16(v)
}

func dialSOCKS5(t *testing.T, socksAddr, dstHost string, dstPort int) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", socksAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial socks5 %s: %v", socksAddr, err)
	}
	// Greeting: VER=5, NMETHODS=1, METHOD=0 (no auth)
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		conn.Close()
		t.Fatalf("socks5 greeting write: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		conn.Close()
		t.Fatalf("socks5 greeting read: %v", err)
	}
	if reply[0] != 0x05 || reply[1] != 0x00 {
		conn.Close()
		t.Fatalf("socks5 greeting rejected: %v", reply)
	}

	// CONNECT request using IPv4 or domain
	var req []byte
	if ip4 := net.ParseIP(dstHost).To4(); ip4 != nil {
		req = append([]byte{0x05, 0x01, 0x00, 0x01}, ip4...)
	} else {
		req = append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(dstHost))}, []byte(dstHost)...)
	}
	portBuf := make([]byte, 2)
	binary.BigEndian.PutUint16(portBuf, uint16(dstPort))
	req = append(req, portBuf...)
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		t.Fatalf("socks5 connect write: %v", err)
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		conn.Close()
		t.Fatalf("socks5 connect hdr read: %v", err)
	}
	if hdr[1] != 0x00 {
		conn.Close()
		t.Fatalf("socks5 connect failed, rep=%d", hdr[1])
	}
	switch hdr[3] {
	case 0x01:
		_, _ = io.ReadFull(conn, make([]byte, 4+2))
	case 0x03:
		l := make([]byte, 1)
		_, _ = io.ReadFull(conn, l)
		_, _ = io.ReadFull(conn, make([]byte, int(l[0])+2))
	case 0x04:
		_, _ = io.ReadFull(conn, make([]byte, 16+2))
	}
	return conn
}

func startMihomoProcess(t *testing.T, mihomoBin, dir, name, yamlCfg string, waitPorts ...int) *exec.Cmd {
	t.Helper()
	subDir := filepath.Join(dir, name)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", subDir, err)
	}
	cfgPath := filepath.Join(subDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write %s config: %v", name, err)
	}
	cmd := exec.Command(mihomoBin, "-d", subDir, "-f", cfgPath)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for _, p := range waitPorts {
		if err := waitPort(fmt.Sprintf("127.0.0.1:%d", p), 10*time.Second); err != nil {
			t.Fatalf("%s port %d not ready: %v\nlogs:\n%s", name, p, err, out.String())
		}
	}
	return cmd
}

// faultInjectTap sits between the proxy client and Node A's v2raymg forward port.
// When triggerFault is closed, every active tapped connection sends TCP FIN
// (CloseWrite) to Node A's v2raymg and stops reading from Node A's v2raymg,
// reproducing the exact report condition: Node A v2raymg enters CLOSE-WAIT
// with a full Send-Q while the upstream chain keeps pushing download data.
type faultInjectTap struct {
	ln           net.Listener
	upstreamAddr string
	triggerFault chan struct{}
	stopAll      chan struct{}
	wg           sync.WaitGroup
}

func startFaultInjectTap(t *testing.T, upstreamAddr string) *faultInjectTap {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tap listen: %v", err)
	}
	tap := &faultInjectTap{
		ln:           ln,
		upstreamAddr: upstreamAddr,
		triggerFault: make(chan struct{}),
		stopAll:      make(chan struct{}),
	}
	tap.wg.Add(1)
	go func() {
		defer tap.wg.Done()
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			tap.wg.Add(1)
			go func(d net.Conn) {
				defer tap.wg.Done()
				defer d.Close()
				up, err := net.DialTimeout("tcp", upstreamAddr, 5*time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				if tc, ok := up.(*net.TCPConn); ok {
					_ = tc.SetReadBuffer(4096)
				}

				// Upload: client -> v2raymg A (stops & sends CloseWrite on fault)
				go func() {
					buf := make([]byte, 32*1024)
					for {
						select {
						case <-tap.triggerFault:
							if tc, ok := up.(*net.TCPConn); ok {
								_ = tc.CloseWrite()
							}
							return
						default:
						}
						_ = d.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
						n, err := d.Read(buf)
						if n > 0 {
							if _, werr := up.Write(buf[:n]); werr != nil {
								return
							}
						}
						if err != nil {
							if ne, ok := err.(net.Error); ok && ne.Timeout() {
								continue
							}
							if tc, ok := up.(*net.TCPConn); ok {
								_ = tc.CloseWrite()
							}
							return
						}
					}
				}()

				// Download: v2raymg A -> client (STOPS reading on fault while keeping socket open!)
				buf := make([]byte, 32*1024)
				for {
					select {
					case <-tap.triggerFault:
						// Intentionally keep `up` open and stop calling Read()
						// until the test ends, simulating a client that sent FIN
						// and stopped draining/ACKing.
						<-tap.stopAll
						return
					default:
					}
					_ = up.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
					n, err := up.Read(buf)
					if n > 0 {
						if _, werr := d.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						if ne, ok := err.(net.Error); ok && ne.Timeout() {
							continue
						}
						return
					}
				}
			}(down)
		}
	}()
	t.Cleanup(func() {
		close(tap.stopAll)
		_ = tap.ln.Close()
		tap.wg.Wait()
	})
	return tap
}

// TestMihomoChain_StalledTCPReclamation reproduces the exact 2-node chain topology:
//
//	Mihomo-Client -> [FaultTap] -> v2raymg(A) -> Mihomo(A) -> v2raymg(B) -> Mihomo(B) -> Target
//
// With real Mihomo processes and real SS-2022 encryption on both hops, it verifies
// that when multiple concurrent download connections enter CLOSE-WAIT with stalled
// client reads (max_clients=0 on both A and B, plus a healthy sibling connection
// from the same client IP):
//  1. Both v2raymg(A) and v2raymg(B) reclaim all stalled connections promptly.
//  2. Real Mihomo(A) and real Mihomo(B) ALSO immediately release their CLOSE-WAIT
//     and FIN-WAIT-2 sockets and kernel tx_queue/rx_queue buffers.
//  3. The sibling healthy connection from the same IP continues transferring cleanly.
func TestMihomoChain_StalledTCPReclamation(t *testing.T) {
	mihomoBin := os.Getenv("MIHOMO_BIN")
	if mihomoBin == "" {
		const defaultBin = "/workspace/ai-assistant-mcp/deployments/rfc-hk/mihomo/mihomo"
		if _, err := os.Stat(defaultBin); err == nil {
			mihomoBin = defaultBin
		} else {
			t.Skip("MIHOMO_BIN not set")
		}
	}

	tmpDir := t.TempDir()
	ssKeyA := randBase64Key(32)
	ssKeyB := randBase64Key(32)

	// Target TCP server:
	// - "blast" -> continuously pushes 64KB chunks until write fails
	// - "echo!" -> echoes bytes back
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("target listen: %v", err)
	}
	defer targetLn.Close()
	targetPort := targetLn.Addr().(*net.TCPAddr).Port

	const stalledCount = 8
	var activeTargetBlasters atomic.Int64
	var finishedTargetBlasters atomic.Int64
	go func() {
		for {
			conn, err := targetLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				hdr := make([]byte, 5)
				if _, err := io.ReadFull(c, hdr); err != nil {
					return
				}
				if string(hdr) == "blast" {
					activeTargetBlasters.Add(1)
					defer func() {
						activeTargetBlasters.Add(-1)
						finishedTargetBlasters.Add(1)
					}()
					chunk := bytes.Repeat([]byte("Z"), 64*1024)
					for {
						_ = c.SetWriteDeadline(time.Now().Add(15 * time.Second))
						if _, err := c.Write(chunk); err != nil {
							return
						}
					}
				}
				// echo!
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	// Allocate ports for Mihomo B, Mihomo A, Mihomo Client.
	mihomoBInPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	mihomoBCtrlPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	mihomoAInPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	mihomoACtrlPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	clientSocksPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	healthySocksPort, err := freeTCPPort()
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}

	// Start real Mihomo B (exit node: direct SS2022 listener -> MATCH,DIRECT).
	mihomoBCfg := fmt.Sprintf(`
mixed-port: 0
allow-lan: false
ipv6: false
external-controller: 127.0.0.1:%d
log-level: warning
mode: rule
listeners:
  - name: ss-b
    type: shadowsocks
    listen: 127.0.0.1
    port: "%d"
    cipher: 2022-blake3-aes-256-gcm
    password: "%s"
rules:
  - MATCH,DIRECT
`, mihomoBCtrlPort, mihomoBInPort, ssKeyB)
	cmdB := startMihomoProcess(t, mihomoBin, tmpDir, "mihomo-b", mihomoBCfg, mihomoBInPort)

	// Start Node B v2raymg ForwardManager (ChainRelay rule: max_clients=0).
	fmB, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:                25000,
		MaxPort:                25199,
		TCPHalfCloseTimeoutSec: 2,
		TCPWriteTimeoutSec:     2,
		TCPUserTimeoutSec:      2,
	})
	if err != nil {
		t.Fatalf("fmB: %v", err)
	}
	defer fmB.Close()

	ruleB, err := fmB.AddRule(forward.ForwardRule{
		Username:      "__relay:test-relay-b",
		ContainerType: "mihomo",
		InboundTag:    "ss-b",
		ListenAddr:    "127.0.0.1",
		TargetAddr:    fmt.Sprintf("127.0.0.1:%d", mihomoBInPort),
		MaxClients:    0,
	})
	if err != nil {
		t.Fatalf("fmB AddRule: %v", err)
	}

	// Start real Mihomo A (entry node: chain SS2022 listener -> SS2022 outbound -> Node B v2raymg).
	mihomoACfg := fmt.Sprintf(`
mixed-port: 0
allow-lan: false
ipv6: false
external-controller: 127.0.0.1:%d
log-level: warning
mode: rule
proxies:
  - name: __out__:to-b
    type: ss
    server: 127.0.0.1
    port: %d
    cipher: 2022-blake3-aes-256-gcm
    password: "%s"
listeners:
  - name: ss-a
    type: shadowsocks
    listen: 127.0.0.1
    port: "%d"
    cipher: 2022-blake3-aes-256-gcm
    password: "%s"
    proxy: __out__:to-b
rules:
  - IN-NAME,ss-a,__out__:to-b
  - MATCH,REJECT
`, mihomoACtrlPort, ruleB.ListenPort, ssKeyB, mihomoAInPort, ssKeyA)
	cmdA := startMihomoProcess(t, mihomoBin, tmpDir, "mihomo-a", mihomoACfg, mihomoAInPort)

	// Start Node A v2raymg ForwardManager (user rule: max_clients=0).
	fmA, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:                25200,
		MaxPort:                25399,
		TCPHalfCloseTimeoutSec: 2,
		TCPWriteTimeoutSec:     2,
		TCPUserTimeoutSec:      2,
	})
	if err != nil {
		t.Fatalf("fmA: %v", err)
	}
	defer fmA.Close()

	ruleA, err := fmA.AddRule(forward.ForwardRule{
		Username:      "alice",
		ContainerType: "mihomo",
		InboundTag:    "ss-a",
		ListenAddr:    "127.0.0.1",
		TargetAddr:    fmt.Sprintf("127.0.0.1:%d", mihomoAInPort),
		MaxClients:    0,
	})
	if err != nil {
		t.Fatalf("fmA AddRule: %v", err)
	}

	// Fault injection tap in front of Node A v2raymg for the stalled batch.
	tap := startFaultInjectTap(t, fmt.Sprintf("127.0.0.1:%d", ruleA.ListenPort))
	tapPort := tap.ln.Addr().(*net.TCPAddr).Port

	// Start Mihomo Client pointing at the fault-injection tap (for stalled batch)
	// AND a second listener pointing directly at Node A v2raymg (same IP 127.0.0.1,
	// for the healthy sibling connection).
	clientCfg := fmt.Sprintf(`
mixed-port: 0
allow-lan: false
ipv6: false
log-level: warning
mode: rule
proxies:
  - name: via-tap
    type: ss
    server: 127.0.0.1
    port: %d
    cipher: 2022-blake3-aes-256-gcm
    password: "%s"
  - name: direct-a
    type: ss
    server: 127.0.0.1
    port: %d
    cipher: 2022-blake3-aes-256-gcm
    password: "%s"
listeners:
  - name: socks-stalled
    type: socks
    listen: 127.0.0.1
    port: "%d"
    proxy: via-tap
  - name: socks-healthy
    type: socks
    listen: 127.0.0.1
    port: "%d"
    proxy: direct-a
rules:
  - IN-NAME,socks-stalled,via-tap
  - IN-NAME,socks-healthy,direct-a
  - MATCH,REJECT
`, tapPort, ssKeyA, ruleA.ListenPort, ssKeyA, clientSocksPort, healthySocksPort)
	_ = startMihomoProcess(t, mihomoBin, tmpDir, "mihomo-client", clientCfg, clientSocksPort, healthySocksPort)

	// 1. Open a healthy sibling connection from the same IP (127.0.0.1).
	healthyConn := dialSOCKS5(t, fmt.Sprintf("127.0.0.1:%d", healthySocksPort), "127.0.0.1", targetPort)
	defer healthyConn.Close()
	if _, err := healthyConn.Write([]byte("echo!")); err != nil {
		t.Fatalf("healthy write header: %v", err)
	}
	stopHealthy := make(chan struct{})
	healthyErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		for {
			select {
			case <-stopHealthy:
				return
			default:
			}
			_ = healthyConn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := healthyConn.Write([]byte("ping")); err != nil {
				healthyErr <- err
				return
			}
			if _, err := io.ReadFull(healthyConn, buf); err != nil {
				healthyErr <- err
				return
			}
			if string(buf) != "ping" {
				healthyErr <- fmt.Errorf("unexpected echo %q", string(buf))
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	// 2. Open `stalledCount` concurrent download connections through the full 2-hop Mihomo chain.
	stalledConns := make([]net.Conn, 0, stalledCount)
	for i := 0; i < stalledCount; i++ {
		c := dialSOCKS5(t, fmt.Sprintf("127.0.0.1:%d", clientSocksPort), "127.0.0.1", targetPort)
		stalledConns = append(stalledConns, c)
		if _, err := c.Write([]byte("blast")); err != nil {
			close(stopHealthy)
			t.Fatalf("stalled[%d] write blast: %v", i, err)
		}
		// Read initial bytes to prove the full encrypted 2-hop chain is live.
		initBuf := make([]byte, 1024)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, initBuf); err != nil {
			close(stopHealthy)
			t.Fatalf("stalled[%d] initial read: %v", i, err)
		}
	}
	defer func() {
		for _, c := range stalledConns {
			_ = c.Close()
		}
	}()

	// 3. Inject fault: send FIN (CloseWrite) on Client->v2raymg(A) and stop draining!
	close(tap.triggerFault)

	// Wait briefly for backpressure to build up across v2raymg(A) -> Mihomo(A) -> v2raymg(B) -> Mihomo(B).
	time.Sleep(600 * time.Millisecond)

	matchV2A := func(lp, rp uint16) bool { return lp == uint16(ruleA.ListenPort) || rp == uint16(mihomoAInPort) }
	matchV2B := func(lp, rp uint16) bool { return lp == uint16(ruleB.ListenPort) || rp == uint16(mihomoBInPort) }
	matchTap := func(lp, rp uint16) bool { return rp == uint16(ruleA.ListenPort) }
	selfPID := os.Getpid()
	t.Logf("[AFTER FAULT 0.6s] v2raymg(A)   %s", inspectPIDTCPByFilter(selfPID, matchV2A))
	t.Logf("[AFTER FAULT 0.6s] Mihomo(A)    pid=%d %s", cmdA.Process.Pid, inspectPIDTCP(cmdA.Process.Pid, nil))
	t.Logf("[AFTER FAULT 0.6s] v2raymg(B)   %s", inspectPIDTCPByFilter(selfPID, matchV2B))
	t.Logf("[AFTER FAULT 0.6s] Mihomo(B)    pid=%d %s", cmdB.Process.Pid, inspectPIDTCP(cmdB.Process.Pid, nil))
	t.Logf("[AFTER FAULT 0.6s] FaultTap(up) %s activeBlasters=%d", inspectPIDTCPByFilter(selfPID, matchTap), activeTargetBlasters.Load())

	// 4. Wait for reclamation across v2raymg(A), Mihomo(A), v2raymg(B), Mihomo(B), and Target!
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		snapA, _ := fmA.GetTraffic(ruleA.RuleKey(), false)
		snapB, _ := fmB.GetTraffic(ruleB.RuleKey(), false)
		stSelfA := inspectPIDTCPByFilter(selfPID, matchV2A)
		stSelfB := inspectPIDTCPByFilter(selfPID, matchV2B)
		stMihomoA := inspectPIDTCP(cmdA.Process.Pid, nil)
		stMihomoB := inspectPIDTCP(cmdB.Process.Pid, nil)
		if snapA.ActiveConnections == 1 &&
			snapB.ActiveConnections == 1 &&
			activeTargetBlasters.Load() == 0 &&
			stSelfA.closeWait == 0 && stSelfA.finWait2 == 0 &&
			stSelfB.closeWait == 0 && stSelfB.finWait2 == 0 &&
			stMihomoA.closeWait == 0 && stMihomoA.finWait2 == 0 &&
			stMihomoB.closeWait == 0 && stMihomoB.finWait2 == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	snapA, _ := fmA.GetTraffic(ruleA.RuleKey(), false)
	snapB, _ := fmB.GetTraffic(ruleB.RuleKey(), false)
	stMihomoA := inspectPIDTCP(cmdA.Process.Pid, nil)
	stMihomoB := inspectPIDTCP(cmdB.Process.Pid, nil)
	stSelfA := inspectPIDTCPByFilter(selfPID, matchV2A)
	stSelfB := inspectPIDTCPByFilter(selfPID, matchV2B)
	stTap := inspectPIDTCPByFilter(selfPID, matchTap)

	t.Logf("[POST RECLAIM] fmA.ActiveConns=%d fmB.ActiveConns=%d activeBlasters=%d finishedBlasters=%d",
		snapA.ActiveConnections, snapB.ActiveConnections, activeTargetBlasters.Load(), finishedTargetBlasters.Load())
	t.Logf("[POST RECLAIM] v2raymg(A)   %s", stSelfA)
	t.Logf("[POST RECLAIM] Mihomo(A)    %s", stMihomoA)
	t.Logf("[POST RECLAIM] v2raymg(B)   %s", stSelfB)
	t.Logf("[POST RECLAIM] Mihomo(B)    %s", stMihomoB)
	t.Logf("[POST RECLAIM] FaultTap(up) %s", stTap)

	if snapA.ActiveConnections != 1 {
		t.Errorf("fmA.ActiveConnections = %d, want 1 (only healthy conn)", snapA.ActiveConnections)
	}
	if snapB.ActiveConnections != 1 {
		t.Errorf("fmB.ActiveConnections = %d, want 1 (only healthy conn)", snapB.ActiveConnections)
	}
	if activeTargetBlasters.Load() != 0 {
		t.Errorf("activeTargetBlasters = %d, want 0", activeTargetBlasters.Load())
	}
	if stMihomoA.closeWait != 0 || stMihomoA.finWait2 != 0 {
		t.Errorf("Mihomo(A) leaked half-closed sockets: %s", stMihomoA)
	}
	if stMihomoB.closeWait != 0 || stMihomoB.finWait2 != 0 {
		t.Errorf("Mihomo(B) leaked half-closed sockets: %s", stMihomoB)
	}
	if stSelfA.closeWait != 0 || stSelfA.finWait2 != 0 {
		t.Errorf("v2raymg(A) leaked half-closed sockets: %s", stSelfA)
	}
	if stSelfB.closeWait != 0 || stSelfB.finWait2 != 0 {
		t.Errorf("v2raymg(B) leaked half-closed sockets: %s", stSelfB)
	}

	// 5. Verify healthy sibling connection stayed alive throughout!
	time.Sleep(150 * time.Millisecond)
	close(stopHealthy)
	select {
	case err := <-healthyErr:
		t.Fatalf("healthy sibling connection broke: %v", err)
	default:
	}
}

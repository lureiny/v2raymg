package collecter

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/collecter/ping"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
)

func newTestCollector(m map[string]pingResults) *PingCollector {
	return &PingCollector{pingResultMap: m}
}

// TestCleanupStaleResults_KeepsDomainICMPNode covers finding #2: a domain-
// configured ICMP node's result is keyed by its RESOLVED IP, which never equals
// the configured domain — cleanup must keep it (before the fix it was deleted,
// resetting the 100-sample ring buffer, on every reload).
func TestCleanupStaleResults_KeepsDomainICMPNode(t *testing.T) {
	r := ping.NewPingResult("cn", "ct", "1.2.3.4", "icmp_ping")
	for i := 0; i < 50; i++ {
		r.Update(10) // advance the ring buffer
	}
	pc := newTestCollector(map[string]pingResults{
		"icmp_ping": {"cn_ct_1.2.3.4": r},
	})

	pc.cleanupStaleResults([]*ping.PingNodeInfo{
		{Host: "a.example.com", Geo: "cn", ISP: "ct"}, // domain node
	})

	got, ok := pc.pingResultMap["icmp_ping"]["cn_ct_1.2.3.4"]
	if !ok {
		t.Fatal("domain-node ICMP result was wrongly deleted")
	}
	if got.GetIndex() != 50 {
		t.Fatalf("ring buffer was reset: GetIndex=%d, want 50", got.GetIndex())
	}
}

// TestCleanupStaleResults_KeepsTCPIPNode guards against the port-stripping
// regression: a TCP node's result is keyed "ip:port" and must still match a
// current IP node.
func TestCleanupStaleResults_KeepsTCPIPNode(t *testing.T) {
	pc := newTestCollector(map[string]pingResults{
		"tcp_ping": {"us_att_1.2.3.4:80": ping.NewPingResult("us", "att", "1.2.3.4:80", "tcp_ping")},
	})

	pc.cleanupStaleResults([]*ping.PingNodeInfo{
		{Host: "1.2.3.4", Geo: "us", ISP: "att", Port: 80},
	})

	if _, ok := pc.pingResultMap["tcp_ping"]["us_att_1.2.3.4:80"]; !ok {
		t.Fatal("TCP IP-node result was wrongly deleted (port-stripping regression)")
	}
}

// TestCleanupStaleResults_DeletesRemovedIPNode confirms genuinely removed IP
// nodes are still cleaned up.
func TestCleanupStaleResults_DeletesRemovedIPNode(t *testing.T) {
	pc := newTestCollector(map[string]pingResults{
		"icmp_ping": {"us_att_5.6.7.8": ping.NewPingResult("us", "att", "5.6.7.8", "icmp_ping")},
	})

	// Current node set no longer contains 5.6.7.8, and no domain node in us/att.
	pc.cleanupStaleResults([]*ping.PingNodeInfo{
		{Host: "1.2.3.4", Geo: "cn", ISP: "ct"},
	})

	if _, ok := pc.pingResultMap["icmp_ping"]["us_att_5.6.7.8"]; ok {
		t.Fatal("removed IP-node result should have been cleaned up")
	}
}

func TestNewPingCollector_DisabledSkipsCheckersAndLoaders(t *testing.T) {
	pc := NewPingCollector(PingCollectorConfig{
		Host:           "127.0.0.1",
		EnableICMPPing: false,
		EnableTCPPing:  false,
		NodeSources: []appconfig.PingNodeSource{
			{Type: "file", Source: filepath.Join(t.TempDir(), "nonexistent.yaml")},
		},
	})
	defer pc.StopPing()

	if pc.nodeManager != nil {
		t.Fatal("disabled PingCollector must not initialize NodeManager or load sources")
	}
	if len(pc.pingCheckers) != 0 {
		t.Fatalf("disabled PingCollector must have 0 checkers, got %d", len(pc.pingCheckers))
	}
	if res := pc.GetPingResults(); len(res) != 0 {
		t.Fatalf("disabled PingCollector must return 0 results, got %d", len(res))
	}
}

func TestPingCollector_DynamicStartStopLifecycle(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	yamlPath := filepath.Join(t.TempDir(), "nodes.yaml")
	yamlBody := fmt.Sprintf("nodes:\n  - host: 127.0.0.1\n    port: %d\n    geo: local\n    isp: test\n    usage:\n      - tcp\n", port)
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0600); err != nil {
		t.Fatalf("write yaml failed: %v", err)
	}

	pc := NewPingCollector(PingCollectorConfig{
		Host:            "127.0.0.1",
		EnableICMPPing:  false,
		EnableTCPPing:   false,
		TCPPingInterval: 1,
		TCPPingTimeout:  1,
		NodeSources: []appconfig.PingNodeSource{
			{Type: "file", Source: yamlPath},
		},
	})
	defer pc.StopPing()

	if pc.IsRunning() {
		t.Fatal("expected disabled PingCollector to start with IsRunning == false")
	}

	waitForResults := func() {
		t.Helper()
		wantIP := fmt.Sprintf("127.0.0.1:%d", port)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if res := pc.GetPingResults(); len(res) > 0 {
				if res[0].PingChecker != "tcp_ping" || res[0].PingIp != wantIP || res[0].Loss != 0 {
					t.Fatalf("unexpected PingResult: checker=%q ip=%q loss=%v",
						res[0].PingChecker, res[0].PingIp, res[0].Loss)
				}
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("timed out waiting for non-empty GetPingResults after StartPing")
	}

	// First dynamic start (plus idempotent repeat).
	pc.StartPing()
	pc.StartPing()
	if !pc.IsRunning() {
		t.Fatal("expected IsRunning == true after StartPing")
	}
	waitForResults()

	// Stop (plus idempotent repeat) must clear results and stop producing samples.
	pc.StopPing()
	pc.StopPing()
	if pc.IsRunning() {
		t.Fatal("expected IsRunning == false after StopPing")
	}
	if res := pc.GetPingResults(); len(res) != 0 {
		t.Fatalf("expected 0 results after StopPing, got %d", len(res))
	}
	time.Sleep(50 * time.Millisecond)
	if res := pc.GetPingResults(); len(res) != 0 {
		t.Fatalf("expected 0 results to remain cleared after StopPing, got %d", len(res))
	}

	// Second start must restart cleanly and emit fresh results.
	pc.StartPing()
	if !pc.IsRunning() {
		t.Fatal("expected IsRunning == true after second StartPing")
	}
	waitForResults()

	pc.StopPing()
	if pc.IsRunning() {
		t.Fatal("expected IsRunning == false after final StopPing")
	}
	if res := pc.GetPingResults(); len(res) != 0 {
		t.Fatalf("expected 0 results after final StopPing, got %d", len(res))
	}
}

func TestPingCollector_RestartPreservesTCPOnlyMode(t *testing.T) {
	pc := NewPingCollector(PingCollectorConfig{
		Host:            "127.0.0.1",
		EnableICMPPing:  false,
		EnableTCPPing:   true,
		TCPPingInterval: 5,
		TCPPingTimeout:  1,
	})
	defer pc.StopPing()

	assertTCPOnly := func(stage string) {
		t.Helper()
		pc.lifecycleMu.Lock()
		defer pc.lifecycleMu.Unlock()
		if !pc.running {
			t.Fatalf("%s: expected running == true", stage)
		}
		if _, ok := pc.pingCheckers["tcp_ping"]; !ok {
			t.Fatalf("%s: expected tcp_ping checker", stage)
		}
		if _, ok := pc.pingCheckers["icmp_ping"]; ok {
			t.Fatalf("%s: expected no icmp_ping checker in TCP-only mode", stage)
		}
		if len(pc.pingCheckers) != 1 {
			t.Fatalf("%s: expected 1 checker, got %d", stage, len(pc.pingCheckers))
		}
	}

	assertTCPOnly("boot")

	pc.StopPing()
	if pc.IsRunning() {
		t.Fatal("expected IsRunning == false after StopPing")
	}

	pc.StartPing()
	assertTCPOnly("restart")
}

func TestPingCollector_BootDisabledStartPingEnablesBothCheckers(t *testing.T) {
	pc := NewPingCollector(PingCollectorConfig{
		Host:           "127.0.0.1",
		EnableICMPPing: false,
		EnableTCPPing:  false,
	})
	defer pc.StopPing()

	if pc.IsRunning() {
		t.Fatal("expected IsRunning == false when booted disabled")
	}

	pc.StartPing()

	pc.lifecycleMu.Lock()
	running := pc.running
	_, hasICMP := pc.pingCheckers["icmp_ping"]
	_, hasTCP := pc.pingCheckers["tcp_ping"]
	checkerCount := len(pc.pingCheckers)
	pc.lifecycleMu.Unlock()

	if !running {
		t.Fatal("expected IsRunning == true after StartPing")
	}
	if !hasICMP || !hasTCP || checkerCount != 2 {
		t.Fatalf("expected both icmp_ping and tcp_ping checkers, got hasICMP=%v hasTCP=%v count=%d",
			hasICMP, hasTCP, checkerCount)
	}
}

func TestExtractHostFromNodeName_IPv6(t *testing.T) {
	if got := extractHostFromNodeName("us_att_[2001:db8::1]:443", "tcp_ping"); got != "2001:db8::1" {
		t.Fatalf("tcp_ping IPv6 host = %q, want 2001:db8::1", got)
	}
	if got := extractHostFromNodeName("us_att_1.2.3.4:80", "tcp_ping"); got != "1.2.3.4" {
		t.Fatalf("tcp_ping IPv4 host = %q, want 1.2.3.4", got)
	}
	if got := extractHostFromNodeName("cn_ct_2001:db8::1", "icmp_ping"); got != "2001:db8::1" {
		t.Fatalf("icmp_ping IPv6 host = %q, want 2001:db8::1", got)
	}
}

func TestCleanupStaleResults_IPv6TCPNode(t *testing.T) {
	pc := newTestCollector(map[string]pingResults{
		"tcp_ping": {
			"us_att_[2001:db8::1]:443": ping.NewPingResult("us", "att", "[2001:db8::1]:443", "tcp_ping"),
			"us_att_[2001:db8::2]:443": ping.NewPingResult("us", "att", "[2001:db8::2]:443", "tcp_ping"),
		},
	})

	pc.cleanupStaleResults([]*ping.PingNodeInfo{
		{Host: "2001:db8::1", Geo: "us", ISP: "att", Port: 443},
	})

	if _, ok := pc.pingResultMap["tcp_ping"]["us_att_[2001:db8::1]:443"]; !ok {
		t.Fatal("active IPv6 TCP node result was wrongly deleted")
	}
	if _, ok := pc.pingResultMap["tcp_ping"]["us_att_[2001:db8::2]:443"]; ok {
		t.Fatal("removed IPv6 TCP node result should have been deleted")
	}
}

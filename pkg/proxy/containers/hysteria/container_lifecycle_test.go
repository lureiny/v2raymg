package hysteria

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	certmgmtdomain "github.com/lureiny/v2raymg/pkg/certmgmt/domain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// ---- test infrastructure -------------------------------------------------

// writeFakeHysteriaBinary writes a shell script that records its PID and
// sleeps, standing in for the real hysteria binary so lifecycle tests never
// touch the network. The recorded PID lets tests assert whether a process
// outlived Stop.
func writeFakeHysteriaBinary(t *testing.T, dir string) (binPath, pidFile string) {
	t.Helper()
	pidFile = filepath.Join(dir, "started.pid")
	binPath = filepath.Join(dir, "fake-hysteria")
	script := "#!/bin/sh\necho $$ > " + pidFile + "\nexec sleep 60\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	t.Cleanup(func() {
		if pid, ok := readPidFile(pidFile); ok {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return binPath, pidFile
}

func readPidFile(pidFile string) (int, bool) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func waitPidAlive(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pid, ok := readPidFile(pidFile); ok && processAlive(pid) {
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("hysteria process did not start in time")
	return 0
}

func waitProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still alive", pid)
}

func newLifecycleTestConfig(dir, bin string) HysteriaConfig {
	return HysteriaConfig{
		BinaryPath:     bin,
		ConfigFilePath: filepath.Join(dir, "hysteria.yaml"),
		Port:           4443,
		Domain:         "test.local",
		Version:        "app/v0.0.0-test",
	}
}

// gateCertReader blocks GetCertFiles until the test releases it with a
// verdict, letting tests pin the "certificate becomes ready" moment
// precisely against a concurrent Stop/Start. After the first true verdict
// the reader stays open and answers immediately (matching a cert that,
// once issued, stays on disk).
type gateCertReader struct {
	entered chan struct{} // one signal per GetCertFiles entry
	gate    chan bool     // one verdict per blocked call; true = cert ready
	mu      sync.Mutex
	open    bool
	cert    string
	key     string
}

func newGateCertReader(dir string) *gateCertReader {
	return &gateCertReader{
		entered: make(chan struct{}, 16),
		gate:    make(chan bool),
		cert:    filepath.Join(dir, "cert.pem"),
		key:     filepath.Join(dir, "key.pem"),
	}
}

func (r *gateCertReader) GetCertFiles(string) (string, string, bool) {
	r.entered <- struct{}{}
	r.mu.Lock()
	open := r.open
	r.mu.Unlock()
	if open {
		return r.cert, r.key, true
	}
	ok := <-r.gate
	if ok {
		r.mu.Lock()
		r.open = true
		r.mu.Unlock()
	}
	return r.cert, r.key, ok
}

func waitEntered(t *testing.T, r *gateCertReader, what string) {
	t.Helper()
	select {
	case <-r.entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
	}
}

func sendVerdict(t *testing.T, r *gateCertReader, ok bool) {
	t.Helper()
	select {
	case r.gate <- ok:
	case <-time.After(5 * time.Second):
		t.Fatal("no GetCertFiles call consumed the verdict")
	}
}

// ---- regression tests ----------------------------------------------------

// TestStopDuringCertWait_NoOrphanProcess pins the P0: the certificate
// becomes ready while (or right after) Stop runs. Before the fix, Stop did
// not wait for the cert-wait goroutine, which then happily called
// startProcess — leaving a live hysteria process behind a "stopped"
// container. The invariant is: after Stop has returned, no hysteria process
// may be left alive, no matter how the cert-ready wakeup interleaved.
func TestStopDuringCertWait_NoOrphanProcess(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	reader := newGateCertReader(dir)

	hc, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin), WithCertReader(reader))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}

	if err := hc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	// The cert-wait goroutine is now blocked inside GetCertFiles.
	waitEntered(t, reader, "GetCertFiles entry")

	stopDone := make(chan error, 1)
	go func() { stopDone <- hc.Stop() }()

	// Let Stop progress as far as it can (after the fix it blocks waiting
	// for the cert-wait goroutine), then declare the certificate ready.
	time.Sleep(200 * time.Millisecond)
	sendVerdict(t, reader, true)

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return within 5s")
	}

	// Watch for a late orphan: before the fix the process is started only
	// after Stop has already returned.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pid, ok := readPidFile(pidFile); ok && processAlive(pid) {
			t.Fatalf("orphan hysteria process alive after Stop returned (pid=%d)", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestStopStartCycle_CertWaitNoRace drives a full Stop→Start generation swap
// while the first generation's cert-wait goroutine is still alive. Before
// the fix, -race reports the unsynchronized certWaitStopCh field accesses
// across generations; after the fix each goroutine only holds its own
// session context by value, and the second generation must still bring the
// process up normally.
func TestStopStartCycle_CertWaitNoRace(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	reader := newGateCertReader(dir)

	hc, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin), WithCertReader(reader))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}

	// Generation 1: blocked waiting for the certificate.
	if err := hc.Start(); err != nil {
		t.Fatalf("start gen1: %v", err)
	}
	waitEntered(t, reader, "gen1 GetCertFiles entry")

	stopDone := make(chan error, 1)
	go func() { stopDone <- hc.Stop() }()
	time.Sleep(100 * time.Millisecond)
	// Release gen1 with "cert not ready": it must terminate via its stop
	// signal instead of starting anything.
	sendVerdict(t, reader, false)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop gen1: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop gen1 did not return within 5s")
	}

	// Generation 2: strictly after Stop returned, start again and let the
	// certificate become ready this time.
	if err := hc.Start(); err != nil {
		t.Fatalf("start gen2: %v", err)
	}
	waitEntered(t, reader, "gen2 GetCertFiles entry")
	sendVerdict(t, reader, true)

	pid := waitPidAlive(t, pidFile, 5*time.Second)

	if err := hc.Stop(); err != nil {
		t.Fatalf("stop gen2: %v", err)
	}
	waitProcessDead(t, pid, 5*time.Second)
}

// TestUpdatePath_UserEventsSurviveRestart covers the Stop→Start skeleton of
// the Update() path. Before the fix, Stop closed userEventCh and set it to
// nil, so after a restart the container had no event handler and no channel
// — user event handling was permanently dead.
func TestUpdatePath_UserEventsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)

	cfg := newLifecycleTestConfig(dir, bin)
	// Direct cert path: waitForCertAndStart starts the process immediately.
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	hc, err := NewHysteriaContainer(cfg)
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	// The constructor only creates userEventCh when a UserManager is
	// injected; wire the channel directly (before any Start, mirroring the
	// constructor) to keep the test free of a full UserManager.
	// handleUserEvent is a no-op with a nil userMgr, so consumption is
	// observable purely via the channel draining.
	hc.userEventCh = make(chan usermanager.UserEvent, 100)

	if err := hc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid1 := waitPidAlive(t, pidFile, 5*time.Second)
	if err := hc.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitProcessDead(t, pid1, 5*time.Second)

	// Restart — the skeleton of the Update() path.
	if err := hc.Start(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer func() { _ = hc.Stop() }()

	if hc.UserEventChannel() == nil {
		t.Fatal("user event channel is nil after restart: user event handling is permanently dead")
	}
	hc.userEventCh <- usermanager.UserEvent{Type: usermanager.UserEventAdd, Username: "u1"}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(hc.userEventCh) == 0 {
			return // handler consumed the event — it survived the restart
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("event not consumed after restart: handler goroutine not running")
}

// TestConcurrentStopWithEventForward_NoPanic hammers Start/Stop cycles while
// a producer goroutine keeps offering events exactly the way
// forwardUserEvents does (nil check + non-blocking send). Before the fix,
// the producer's reads of hc.userEventCh race with the close/nil writes in
// closeUserEventCh (-race reports; a send-on-closed panic is possible).
// After the fix the field is immutable and never closed.
func TestConcurrentStopWithEventForward_NoPanic(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeHysteriaBinary(t, dir)

	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	hc, err := NewHysteriaContainer(cfg)
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	hc.userEventCh = make(chan usermanager.UserEvent, 100)

	stopProducer := make(chan struct{})
	var producerWg sync.WaitGroup
	producerWg.Add(1)
	go func() {
		defer producerWg.Done()
		for i := 0; ; i++ {
			select {
			case <-stopProducer:
				return
			default:
			}
			// Mirror forwardUserEvents' send pattern.
			if hc.userEventCh != nil {
				select {
				case hc.userEventCh <- usermanager.UserEvent{
					Type:     usermanager.UserEventAdd,
					Username: fmt.Sprintf("u%d", i),
				}:
				default:
				}
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	for i := 0; i < 30; i++ {
		if err := hc.Start(); err != nil {
			t.Fatalf("start #%d: %v", i, err)
		}
		if err := hc.Stop(); err != nil {
			t.Fatalf("stop #%d: %v", i, err)
		}
	}

	close(stopProducer)
	producerWg.Wait()
}

type missingCertReader struct{}

func (missingCertReader) GetCertFiles(string) (string, string, bool) {
	return "", "", false
}

type blockingCertIssuer struct{}

func (blockingCertIssuer) GetCertFiles(string) (string, string, bool) {
	return "", "", false
}

func (blockingCertIssuer) Issue(ctx context.Context, _ []string) (*certmgmtdomain.CertificateRecord, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func waitGoroutinesSettled(t *testing.T, baseline int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.Gosched()
		if runtime.NumGoroutine() <= baseline {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: baseline=%d, current=%d", baseline, runtime.NumGoroutine())
}

func TestHysteriaConfig_PortMethods(t *testing.T) {
	var nilCfg *HysteriaConfig
	if got := nilCfg.ManagementPorts(); got != nil {
		t.Fatalf("nil ManagementPorts = %v, want nil", got)
	}
	if got := nilCfg.FixedInboundPorts(); got != nil {
		t.Fatalf("nil FixedInboundPorts = %v, want nil", got)
	}

	cfg := &HysteriaConfig{Port: 9443, TrafficStatsPort: 9999}
	if got := cfg.ManagementPorts(); len(got) != 1 || got[0] != 9999 {
		t.Fatalf("ManagementPorts = %v, want [9999]", got)
	}
	if got := cfg.FixedInboundPorts(); len(got) != 1 || got[0] != 9443 {
		t.Fatalf("FixedInboundPorts = %v, want [9443]", got)
	}

	for _, invalid := range []int{0, -1, 65536} {
		bad := &HysteriaConfig{Port: invalid, TrafficStatsPort: invalid}
		if got := bad.ManagementPorts(); got != nil {
			t.Fatalf("ManagementPorts(%d) = %v, want nil", invalid, got)
		}
		if got := bad.FixedInboundPorts(); got != nil {
			t.Fatalf("FixedInboundPorts(%d) = %v, want nil", invalid, got)
		}
	}
}

func TestHysteriaLifecycle_CloseNilUserMgrAndRepeatedConcurrent(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeHysteriaBinary(t, dir)

	hcNil, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	hcNil.Close()
	hcNil.Close()

	um := usermanager.NewUserManager(nil, "node-test")
	hc, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
	if err != nil {
		t.Fatalf("new container with userMgr: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hc.Close()
		}()
	}
	wg.Wait()

	if hc.userMgrSubCh != nil {
		t.Fatal("userMgrSubCh should be nil after Close")
	}
}

func TestHysteriaLifecycle_RepeatedStartStopClose_MissingCert_NoLeak(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeHysteriaBinary(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	// Warm up once before measuring baseline.
	warm, err := NewHysteriaContainer(
		newLifecycleTestConfig(dir, bin),
		WithUserManager(um),
		WithCertReader(missingCertReader{}),
	)
	if err != nil {
		t.Fatalf("warm new container: %v", err)
	}
	if err := warm.Start(); err != nil {
		t.Fatalf("warm start: %v", err)
	}
	if err := warm.Stop(); err != nil {
		t.Fatalf("warm stop: %v", err)
	}
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 10; i++ {
		opts := []HysteriaOption{WithUserManager(um)}
		if i%2 == 0 {
			opts = append(opts, WithCertReader(missingCertReader{}))
		} else {
			opts = append(opts, WithCertManager(blockingCertIssuer{}))
		}
		hc, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin), opts...)
		if err != nil {
			t.Fatalf("iter %d new container: %v", i, err)
		}

		if err := hc.Start(); err != nil {
			t.Fatalf("iter %d start: %v", i, err)
		}
		// Immediately Stop while waitForCertAndStart is waiting in ticker loop.
		stopDone := make(chan error, 1)
		go func() { stopDone <- hc.Stop() }()
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("iter %d stop: %v", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d Stop hung during cert wait", i)
		}

		hc.Close()
		if hc.userMgrSubCh != nil {
			t.Fatalf("iter %d userMgrSubCh still non-nil after Close", i)
		}

		for len(hc.userEventCh) > 0 {
			<-hc.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("post-missing-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(hc.userEventCh) != 0 {
			t.Fatalf("iter %d received event after Close", i)
		}
	}

	waitGoroutinesSettled(t, baseline)
}

func TestHysteriaLifecycle_RepeatedStartStopClose_Normal_NoLeak(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	warm, err := NewHysteriaContainer(cfg, WithUserManager(um))
	if err != nil {
		t.Fatalf("warm new container: %v", err)
	}
	if err := warm.Start(); err != nil {
		t.Fatalf("warm start: %v", err)
	}
	pid := waitPidAlive(t, pidFile, 5*time.Second)
	if err := warm.Stop(); err != nil {
		t.Fatalf("warm stop: %v", err)
	}
	waitProcessDead(t, pid, 5*time.Second)
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 10; i++ {
		_ = os.Remove(pidFile)
		hc, err := NewHysteriaContainer(cfg, WithUserManager(um))
		if err != nil {
			t.Fatalf("iter %d new container: %v", i, err)
		}
		if err := hc.Start(); err != nil {
			t.Fatalf("iter %d start: %v", i, err)
		}
		p := waitPidAlive(t, pidFile, 5*time.Second)

		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("hy-live-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d AddUser: %v", i, err)
		}

		if err := hc.Stop(); err != nil {
			t.Fatalf("iter %d stop: %v", i, err)
		}
		waitProcessDead(t, p, 5*time.Second)
		hc.Close()

		for len(hc.userEventCh) > 0 {
			<-hc.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("hy-after-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(hc.userEventCh) != 0 {
			t.Fatalf("iter %d received event after Close", i)
		}
	}

	waitGoroutinesSettled(t, baseline)
}

func TestHysteriaConfig_Decode_PortAndPathValidation(t *testing.T) {
	t.Run("accepts numeric types and zero default", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			port      any
			statsPort any
			wantPort  int
			wantStats int
		}{
			{name: "int64", port: int64(19443), statsPort: int64(19999), wantPort: 19443, wantStats: 19999},
			{name: "uint64", port: uint64(29443), statsPort: uint64(29999), wantPort: 29443, wantStats: 29999},
			{name: "whole float64", port: float64(39443), statsPort: float64(39999), wantPort: 39443, wantStats: 39999},
			{name: "json number", port: json.Number("49443"), statsPort: json.Number("49999"), wantPort: 49443, wantStats: 49999},
			{name: "zero keeps default", port: 0, statsPort: 0, wantPort: 9443, wantStats: 9999},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cfg HysteriaConfig
				err := cfg.Decode(map[string]any{
					"port":               tc.port,
					"traffic_stats_port": tc.statsPort,
				})
				if err != nil {
					t.Fatalf("Decode unexpected error: %v", err)
				}
				if cfg.Port != tc.wantPort {
					t.Fatalf("Port = %d, want %d", cfg.Port, tc.wantPort)
				}
				if cfg.TrafficStatsPort != tc.wantStats {
					t.Fatalf("TrafficStatsPort = %d, want %d", cfg.TrafficStatsPort, tc.wantStats)
				}
			})
		}
	})

	t.Run("rejects invalid ports and paths", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  map[string]any
		}{
			{name: "negative port", raw: map[string]any{"port": -1}},
			{name: "over 65535 port", raw: map[string]any{"port": 70000}},
			{name: "fractional float port", raw: map[string]any{"port": 1234.5}},
			{name: "string port", raw: map[string]any{"port": "9443"}},
			{name: "negative stats port", raw: map[string]any{"traffic_stats_port": -1}},
			{name: "over 65535 stats port", raw: map[string]any{"traffic_stats_port": uint64(65536)}},
			{name: "whitespace binary_path", raw: map[string]any{"binary_path": "   "}},
			{name: "non-string binary_path", raw: map[string]any{"binary_path": 123}},
			{name: "whitespace config_file_path", raw: map[string]any{"config_file_path": "\t"}},
			{name: "non-string config_file_path", raw: map[string]any{"config_file_path": true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cfg HysteriaConfig
				if err := cfg.Decode(tc.raw); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("empty string path keeps default", func(t *testing.T) {
		var cfg HysteriaConfig
		if err := cfg.Decode(map[string]any{"binary_path": "", "config_file_path": ""}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.BinaryPath == "" || cfg.ConfigFilePath == "" {
			t.Fatalf("defaults overwritten by empty string: %+v", cfg)
		}
	})
}

func TestHysteriaProcess_ConfigFilePermissions0600(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")
	cfg.TrafficStatsSecret = "top-secret-token"

	hc, err := NewHysteriaContainer(cfg)
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	if err := hc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitPidAlive(t, pidFile, 5*time.Second)
	defer func() { _ = hc.Stop(); hc.Close() }()

	info, err := os.Stat(cfg.ConfigFilePath)
	if err != nil {
		t.Fatalf("stat config file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config file mode = %#o, want 0600", perm)
	}
}

type gatedCertIssuer struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatedCertIssuer) GetCertFiles(string) (string, string, bool) {
	return "", "", false
}

func (g *gatedCertIssuer) Issue(ctx context.Context, _ []string) (*certmgmtdomain.CertificateRecord, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return nil, ctx.Err()
}

func TestStop_WaitsForCertIssueGoroutine(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeHysteriaBinary(t, dir)
	issuer := &gatedCertIssuer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	hc, err := NewHysteriaContainer(newLifecycleTestConfig(dir, bin), WithCertManager(issuer))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	defer hc.Close()

	if err := hc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	select {
	case <-issuer.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("certMgr.Issue was not called")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- hc.Stop() }()

	// Stop must not return while certMgr.Issue is still running.
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned prematurely while certMgr.Issue was still blocked: err=%v", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(issuer.release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return after certMgr.Issue unblocked")
	}
}

func TestState_TerminalStartFailureReportsStopped(t *testing.T) {
	dir := t.TempDir()
	// Neither certReader, certMgr, nor direct CertFile/KeyFile -> waitForCertAndStart fails immediately.
	cfg := newLifecycleTestConfig(dir, filepath.Join(dir, "missing-bin"))
	hc, err := NewHysteriaContainer(cfg)
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	defer func() { _ = hc.Stop(); hc.Close() }()

	if err := hc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for hc.State() != container.ContainerStateStopped && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := hc.State(); got != container.ContainerStateStopped {
		t.Fatalf("State() after terminal waitForCertAndStart failure = %v, want Stopped", got)
	}
	if hc.IsRunning() {
		t.Fatal("IsRunning() must be false after terminal failure")
	}
}

func TestHysteriaUpdate_VersionRollbackAndPersistence(t *testing.T) {
	t.Run("rolls back version on start failure", func(t *testing.T) {
		dir := t.TempDir()
		bin, pidFile := writeFakeHysteriaBinary(t, dir)
		cfg := newLifecycleTestConfig(dir, bin)
		cfg.CertFile = filepath.Join(dir, "cert.pem")
		cfg.KeyFile = filepath.Join(dir, "key.pem")
		cfg.Version = "app/v2.6.0"

		hc, err := NewHysteriaContainer(cfg)
		if err != nil {
			t.Fatalf("new container: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		if err := hc.Start(); err != nil {
			t.Fatalf("initial start: %v", err)
		}
		waitPidAlive(t, pidFile, 5*time.Second)

		origDownload := downloadHysteriaBinary
		origStart := startHysteriaAfterUpdate
		t.Cleanup(func() {
			downloadHysteriaBinary = origDownload
			startHysteriaAfterUpdate = origStart
		})

		downloadHysteriaBinary = func(_ context.Context, _ string, destPath string) error {
			data, err := os.ReadFile(bin)
			if err != nil {
				return err
			}
			return os.WriteFile(destPath, data, 0o755)
		}
		startHysteriaAfterUpdate = func(_ *HysteriaContainer) error {
			return errors.New("injected start failure")
		}

		_, err = hc.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.7.1"})
		if err == nil {
			t.Fatal("expected Update error when start fails")
		}
		hc.mu.Lock()
		gotCfgVer := hc.cfg.Version
		gotInbVer := hc.inbound.Version()
		hc.mu.Unlock()
		if gotCfgVer != "app/v2.6.0" {
			t.Fatalf("cfg.Version after rollback = %q, want app/v2.6.0", gotCfgVer)
		}
		if gotInbVer != "app/v2.6.0" {
			t.Fatalf("inbound.Version() after rollback = %q, want app/v2.6.0", gotInbVer)
		}
	})

	t.Run("persists updated version on success", func(t *testing.T) {
		dir := t.TempDir()
		bin, pidFile := writeFakeHysteriaBinary(t, dir)
		sm, err := store.NewStoreManager(filepath.Join(dir, "test.db"), migrations.All)
		if err != nil {
			t.Fatalf("NewStoreManager: %v", err)
		}
		t.Cleanup(func() { _ = sm.Close() })

		cfg := newLifecycleTestConfig(dir, bin)
		cfg.CertFile = filepath.Join(dir, "cert.pem")
		cfg.KeyFile = filepath.Join(dir, "key.pem")
		cfg.Version = "app/v2.6.0"

		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm))
		if err != nil {
			t.Fatalf("new container: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		if err := hc.Start(); err != nil {
			t.Fatalf("initial start: %v", err)
		}
		waitPidAlive(t, pidFile, 5*time.Second)

		origDownload := downloadHysteriaBinary
		t.Cleanup(func() {
			downloadHysteriaBinary = origDownload
		})
		downloadHysteriaBinary = func(_ context.Context, _ string, destPath string) error {
			data, err := os.ReadFile(bin)
			if err != nil {
				return err
			}
			return os.WriteFile(destPath, data, 0o755)
		}

		_ = os.Remove(pidFile)
		res, err := hc.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.7.1"})
		if err != nil {
			t.Fatalf("Update failed: %v", err)
		}
		if res.FromVersion != "app/v2.6.0" || res.ToVersion != "app/v2.7.1" || !res.Restarted {
			t.Fatalf("unexpected UpdateResult: %+v", res)
		}
		waitPidAlive(t, pidFile, 5*time.Second)

		rec, err := sm.InboundStore().Get(defaultInboundTag)
		if err != nil || rec == nil {
			t.Fatalf("InboundStore.Get: rec=%v err=%v", rec, err)
		}
		restored, err := FromNative(rec.NativeJSON)
		if err != nil {
			t.Fatalf("FromNative: %v", err)
		}
		if got := restored.Version(); got != "app/v2.7.1" {
			t.Fatalf("persisted version = %q, want app/v2.7.1", got)
		}
	})
}

func newHysteriaForwardTestDeps(t *testing.T, minPort, maxPort uint32) (*store.StoreManager, *forward.DefaultForwardManager, *usermanager.UserManager) {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "hy-lifecycle.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: minPort,
		MaxPort: maxPort,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	return sm, fm, um
}

func waitHysteriaStartFailed(t *testing.T, hc *HysteriaContainer, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if hc.startFailed.Load() && hc.State() == container.ContainerStateStopped {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for terminal start failure (startFailed=%v state=%v)", hc.startFailed.Load(), hc.State())
}

func TestHysteriaTerminalStartFailure_CleansAndBlocksForwardRulesUntilRecovery(t *testing.T) {
	hyRuleKey := func(user string) string {
		return string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":" + user
	}

	t.Run("immediate_hasCert_failure_releases_existing_rules_and_recovers_on_restart", func(t *testing.T) {
		dir := t.TempDir()
		sm, fm, um := newHysteriaForwardTestDeps(t, 26000, 26050)
		if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
			t.Fatalf("AddUser alice: %v", err)
		}

		// Non-executable directory makes os.Stat succeed (no download) and runner.Start fail deterministically.
		badBin := filepath.Join(dir, "bad-hysteria-dir")
		if err := os.MkdirAll(badBin, 0o755); err != nil {
			t.Fatalf("MkdirAll badBin: %v", err)
		}
		reader := newGateCertReader(dir)
		cfg := newLifecycleTestConfig(dir, badBin)
		cfg.Listen = "127.0.0.1"
		cfg.Port = 19443

		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um), WithCertReader(reader))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		if err := hc.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitEntered(t, reader, "immediate hasCert entry")

		// While waiting for cert (startFailed == false), normal Restore/reconcileUsers must create the rule.
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("Restore during cert wait: %v", err)
		}
		if fm.GetRule(hyRuleKey("alice")) == nil {
			t.Fatal("expected forward rule for alice during normal cert wait (startFailed=false)")
		}

		// Unblock cert -> startProcess fails -> terminal failure must release alice's forward rule.
		sendVerdict(t, reader, true)
		waitHysteriaStartFailed(t, hc, 5*time.Second)

		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("pre-existing forward rule for alice must be released after terminal start failure")
		}
		hc.mu.Lock()
		trackedCount := len(hc.addedUsers)
		hc.mu.Unlock()
		if trackedCount != 0 {
			t.Fatalf("expected addedUsers cleared after terminal start failure, got %d", trackedCount)
		}

		// While startFailed == true, reconcileUsers and handleUserEvent must NOT re-open forward rules.
		hc.reconcileUsers()
		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("reconcileUsers must not re-open forward rule while startFailed is true")
		}

		if err := um.AddUser(usermanager.AddUserRequest{Username: "bob", Password: "pw"}); err != nil {
			t.Fatalf("AddUser bob: %v", err)
		}
		bobUser, err := um.GetUser("bob")
		if err != nil {
			t.Fatalf("GetUser bob: %v", err)
		}
		hc.handleUserEvent(usermanager.UserEvent{
			Type:     usermanager.UserEventAdd,
			Username: "bob",
			User:     bobUser,
		})
		time.Sleep(50 * time.Millisecond)
		if fm.GetRule(hyRuleKey("alice")) != nil || fm.GetRule(hyRuleKey("bob")) != nil {
			t.Fatal("handleUserEvent / AddUser must not open forward rules while startFailed is true")
		}

		// Subsequent Start() with working binary resets startFailed and restores forward rules.
		if err := hc.Stop(); err != nil {
			t.Fatalf("Stop before recovery: %v", err)
		}
		goodBin, pidFile := writeFakeHysteriaBinary(t, dir)
		goodCfg := cfg
		goodCfg.BinaryPath = goodBin
		if err := hc.Init(&goodCfg); err != nil {
			t.Fatalf("Init goodCfg: %v", err)
		}
		if err := hc.Start(); err != nil {
			t.Fatalf("recovery Start: %v", err)
		}
		pid := waitPidAlive(t, pidFile, 5*time.Second)

		if hc.startFailed.Load() {
			t.Fatal("startFailed should be reset on subsequent Start")
		}
		hc.reconcileUsers()
		if fm.GetRule(hyRuleKey("alice")) == nil || fm.GetRule(hyRuleKey("bob")) == nil {
			t.Fatalf("expected forward rules restored after successful Start; alice=%v bob=%v",
				fm.GetRule(hyRuleKey("alice")) != nil, fm.GetRule(hyRuleKey("bob")) != nil)
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: "carol", Password: "pw"}); err != nil {
			t.Fatalf("AddUser carol: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for fm.GetRule(hyRuleKey("carol")) == nil && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if fm.GetRule(hyRuleKey("carol")) == nil {
			t.Fatal("expected UserEventAdd to open forward rule for carol after successful Start")
		}
		if err := hc.Stop(); err != nil {
			t.Fatalf("final Stop: %v", err)
		}
		waitProcessDead(t, pid, 5*time.Second)
	})

	t.Run("direct_cert_startProcess_failure_releases_and_blocks_rules", func(t *testing.T) {
		dir := t.TempDir()
		sm, fm, um := newHysteriaForwardTestDeps(t, 26051, 26100)
		if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}
		goodBin, pidFile := writeFakeHysteriaBinary(t, dir)
		cfg := newLifecycleTestConfig(dir, goodBin)
		cfg.Listen = "127.0.0.1"
		cfg.Port = 19444
		cfg.CertFile = filepath.Join(dir, "cert.pem")
		cfg.KeyFile = filepath.Join(dir, "key.pem")

		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		// First start succeeds and creates pre-existing forward rule.
		if err := hc.Start(); err != nil {
			t.Fatalf("initial Start: %v", err)
		}
		pid1 := waitPidAlive(t, pidFile, 5*time.Second)
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("initial Restore: %v", err)
		}
		if fm.GetRule(hyRuleKey("alice")) == nil {
			t.Fatal("expected pre-existing forward rule after initial Restore")
		}
		if err := hc.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		waitProcessDead(t, pid1, 5*time.Second)

		// Restart with failing binary (direct cert path): pre-existing forward rule must be released.
		badBin := filepath.Join(dir, "bad-hysteria-dir")
		if err := os.MkdirAll(badBin, 0o755); err != nil {
			t.Fatalf("MkdirAll badBin: %v", err)
		}
		badCfg := cfg
		badCfg.BinaryPath = badBin
		if err := hc.Init(&badCfg); err != nil {
			t.Fatalf("Init badCfg: %v", err)
		}
		if err := hc.Start(); err != nil {
			t.Fatalf("failing Start: %v", err)
		}
		waitHysteriaStartFailed(t, hc, 5*time.Second)

		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("direct cert terminal start failure must release pre-existing forward rule")
		}
		hc.reconcileUsers()
		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("reconcileUsers must stay blocked after direct cert start failure")
		}
	})

	t.Run("missing_cert_source_releases_and_blocks_rules", func(t *testing.T) {
		dir := t.TempDir()
		sm, fm, um := newHysteriaForwardTestDeps(t, 26101, 26150)
		if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}
		badBin := filepath.Join(dir, "bad-hysteria-dir")
		if err := os.MkdirAll(badBin, 0o755); err != nil {
			t.Fatalf("MkdirAll badBin: %v", err)
		}
		cfg := newLifecycleTestConfig(dir, badBin)
		cfg.Listen = "127.0.0.1"
		cfg.Port = 19445

		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		// Pre-allocate forward rule before Start() fails on missing certReader/certMgr.
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("pre-Start Restore: %v", err)
		}
		if fm.GetRule(hyRuleKey("alice")) == nil {
			t.Fatal("expected pre-existing forward rule before missing-cert Start")
		}

		if err := hc.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitHysteriaStartFailed(t, hc, 5*time.Second)

		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("missing cert source terminal failure must release pre-existing forward rule")
		}
		hc.reconcileUsers()
		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("reconcileUsers must remain blocked while startFailed is true")
		}
	})

	t.Run("ticker_loop_hasCert_failure_releases_existing_rules", func(t *testing.T) {
		origInterval := certPollInterval
		certPollInterval = 20 * time.Millisecond
		t.Cleanup(func() { certPollInterval = origInterval })

		dir := t.TempDir()
		sm, fm, um := newHysteriaForwardTestDeps(t, 26151, 26200)
		if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}
		badBin := filepath.Join(dir, "bad-hysteria-dir")
		if err := os.MkdirAll(badBin, 0o755); err != nil {
			t.Fatalf("MkdirAll badBin: %v", err)
		}
		reader := newGateCertReader(dir)
		cfg := newLifecycleTestConfig(dir, badBin)
		cfg.Listen = "127.0.0.1"
		cfg.Port = 19446

		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um), WithCertReader(reader))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()

		if err := hc.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		// Immediate check returns false -> container enters ticker loop (startFailed == false).
		waitEntered(t, reader, "immediate hasCert entry")
		sendVerdict(t, reader, false)

		// While waiting in ticker loop, forward rule creation works normally.
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("Restore during ticker wait: %v", err)
		}
		if fm.GetRule(hyRuleKey("alice")) == nil {
			t.Fatal("expected forward rule while waiting in cert ticker loop")
		}

		// Ticker fires -> hasCert returns true -> startProcess fails -> terminal cleanup releases rule.
		waitEntered(t, reader, "ticker hasCert entry")
		sendVerdict(t, reader, true)
		waitHysteriaStartFailed(t, hc, 5*time.Second)

		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("ticker-loop start failure must release forward rule for alice")
		}
		hc.reconcileUsers()
		if fm.GetRule(hyRuleKey("alice")) != nil {
			t.Fatal("reconcileUsers must remain blocked after ticker-loop start failure")
		}
	})
}

func TestHysteriaAssetNameForArch(t *testing.T) {
	if got, err := hysteriaAssetNameForArch("amd64"); err != nil || got != "hysteria-linux-amd64" {
		t.Fatalf("amd64: got (%q, %v)", got, err)
	}
	if got, err := hysteriaAssetNameForArch("arm64"); err != nil || got != "hysteria-linux-arm64" {
		t.Fatalf("arm64: got (%q, %v)", got, err)
	}
	if _, err := hysteriaAssetNameForArch("386"); err == nil {
		t.Fatal("expected error for unsupported arch 386")
	}
}

func TestHysteriaDecodeAndRestore_PreservesPersistedVersion(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeHysteriaBinary(t, dir)
	sm, err := store.NewStoreManager(filepath.Join(dir, "test.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	// Save a record reflecting an updated version app/v2.8.0.
	savedInb := NewHysteriaInbound(
		defaultInboundTag,
		19444,
		WithInboundConfiguredListen("127.0.0.1"),
		WithInboundDomain("hy.example.com"),
		WithInboundVersion("app/v2.8.0"),
		WithInboundEnabled(true),
	)
	native, err := savedInb.ToNative()
	if err != nil {
		t.Fatalf("ToNative: %v", err)
	}
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           defaultInboundTag,
		ContainerType: string(contracts.ContainerHysteria),
		CertSource:    "none",
		NativeJSON:    native,
		InboundType:   string(contracts.InboundTypeDirect),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Decode without explicit "version" -> Decode default must NOT clobber restored app/v2.8.0.
	var cfg1 HysteriaConfig
	if err := cfg1.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": filepath.Join(dir, "hy1.yaml"),
	}); err != nil {
		t.Fatalf("cfg1.Decode: %v", err)
	}
	hc1, err := NewHysteriaContainer(cfg1, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewHysteriaContainer 1: %v", err)
	}
	defer hc1.Close()
	if err := hc1.Restore(context.Background()); err != nil {
		t.Fatalf("Restore 1: %v", err)
	}
	if got := hc1.Version(); got != "app/v2.8.0" {
		t.Fatalf("Version() after Decode+Restore = %q, want persisted app/v2.8.0", got)
	}

	// Decode WITH explicit "version" -> explicit config must win.
	var cfg2 HysteriaConfig
	if err := cfg2.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": filepath.Join(dir, "hy2.yaml"),
		"version":          "app/v2.9.0",
	}); err != nil {
		t.Fatalf("cfg2.Decode: %v", err)
	}
	hc2, err := NewHysteriaContainer(cfg2, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewHysteriaContainer 2: %v", err)
	}
	defer hc2.Close()
	if err := hc2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore 2: %v", err)
	}
	if got := hc2.Version(); got != "app/v2.9.0" {
		t.Fatalf("Version() with explicit Decode = %q, want app/v2.9.0", got)
	}
}

func TestHysteriaUpdate_ReadinessHTTPProbeAndRollbackAndRestartPolicyNever(t *testing.T) {
	t.Run("readiness HTTP /traffic check fails on bad auth -> rolls back binary, version, and restarts old", func(t *testing.T) {
		origTimeout := hysteriaUpdateReadyTimeout
		hysteriaUpdateReadyTimeout = 250 * time.Millisecond
		t.Cleanup(func() { hysteriaUpdateReadyTimeout = origTimeout })

		dir := t.TempDir()
		bin, pidFile := writeFakeHysteriaBinary(t, dir)
		oldMarker := "#!/bin/sh\n# old-v1\necho $$ > " + pidFile + "\nexec sleep 60\n"
		if err := os.WriteFile(bin, []byte(oldMarker), 0o755); err != nil {
			t.Fatalf("write old binary: %v", err)
		}

		var gotAuth string
		var authMu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/traffic" {
				http.NotFound(w, r)
				return
			}
			authMu.Lock()
			gotAuth = r.Header.Get("Authorization")
			authMu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		u, _ := url.Parse(srv.URL)
		_, portStr, _ := net.SplitHostPort(u.Host)
		statsPort, _ := strconv.Atoi(portStr)

		cfg := newLifecycleTestConfig(dir, bin)
		cfg.CertFile = filepath.Join(dir, "cert.pem")
		cfg.KeyFile = filepath.Join(dir, "key.pem")
		cfg.Version = "app/v2.6.0"
		cfg.TrafficStatsPort = statsPort
		cfg.TrafficStatsSecret = "expected-secret"

		hc, err := NewHysteriaContainer(cfg)
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()
		if err := hc.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		origPid := waitPidAlive(t, pidFile, 5*time.Second)

		origDownload := downloadHysteriaBinary
		t.Cleanup(func() { downloadHysteriaBinary = origDownload })
		downloadHysteriaBinary = func(_ context.Context, _ string, destPath string) error {
			return os.WriteFile(destPath, []byte("#!/bin/sh\n# new-v2\necho $$ > "+pidFile+"\nexec sleep 60\n"), 0o755)
		}

		_ = os.Remove(pidFile)
		_, err = hc.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.7.1"})
		if err == nil {
			t.Fatal("expected Update error when /traffic probe returns 401")
		}

		authMu.Lock()
		seenAuth := gotAuth
		authMu.Unlock()
		if seenAuth != "expected-secret" {
			t.Fatalf("/traffic Authorization header = %q, want expected-secret", seenAuth)
		}

		// Binary must be rolled back to oldMarker and old process restarted cleanly.
		diskData, err := os.ReadFile(bin)
		if err != nil || !strings.Contains(string(diskData), "old-v1") {
			t.Fatalf("expected rolled back old binary on disk, err=%v content=%q", err, string(diskData))
		}
		if hc.Version() != "app/v2.6.0" {
			t.Fatalf("Version() after rollback = %q, want app/v2.6.0", hc.Version())
		}
		restartedPid := waitPidAlive(t, pidFile, 5*time.Second)
		if restartedPid == origPid {
			t.Fatalf("expected old binary restarted with new PID, got same %d", restartedPid)
		}
		if !hc.IsRunning() {
			t.Fatal("expected container running after old binary restart on rollback")
		}
	})

	t.Run("readiness HTTP /traffic check succeeds and RestartPolicyNever skips restart", func(t *testing.T) {
		dir := t.TempDir()
		bin, pidFile := writeFakeHysteriaBinary(t, dir)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/traffic" && r.Header.Get("Authorization") == "tok-ok" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		u, _ := url.Parse(srv.URL)
		_, portStr, _ := net.SplitHostPort(u.Host)
		statsPort, _ := strconv.Atoi(portStr)

		cfg := newLifecycleTestConfig(dir, bin)
		cfg.CertFile = filepath.Join(dir, "cert.pem")
		cfg.KeyFile = filepath.Join(dir, "key.pem")
		cfg.Version = "app/v2.6.0"
		cfg.TrafficStatsPort = statsPort
		cfg.TrafficStatsSecret = "tok-ok"

		hc, err := NewHysteriaContainer(cfg)
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		defer func() { _ = hc.Stop(); hc.Close() }()
		if err := hc.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitPidAlive(t, pidFile, 5*time.Second)

		origDownload := downloadHysteriaBinary
		t.Cleanup(func() { downloadHysteriaBinary = origDownload })
		downloadHysteriaBinary = func(_ context.Context, version string, destPath string) error {
			return os.WriteFile(destPath, []byte("#!/bin/sh\n# "+version+"\necho $$ > "+pidFile+"\nexec sleep 60\n"), 0o755)
		}

		_ = os.Remove(pidFile)
		res, err := hc.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.7.1"})
		if err != nil {
			t.Fatalf("Update failed: %v", err)
		}
		if !res.Restarted || res.ToVersion != "app/v2.7.1" {
			t.Fatalf("unexpected UpdateResult: %+v", res)
		}
		pidAfterFirst := waitPidAlive(t, pidFile, 5*time.Second)

		// Now test RestartPolicyNever: swaps on disk and updates version without restarting.
		res2, err := hc.Update(context.Background(), container.UpdateRequest{
			TargetTag:     "app/v2.7.2",
			RestartPolicy: container.RestartPolicyNever,
		})
		if err != nil {
			t.Fatalf("Update RestartPolicyNever failed: %v", err)
		}
		if res2.Restarted || hc.Version() != "app/v2.7.2" {
			t.Fatalf("unexpected RestartPolicyNever result=%+v version=%q", res2, hc.Version())
		}
		curPid, ok := readPidFile(pidFile)
		if !ok || curPid != pidAfterFirst || !processAlive(pidAfterFirst) {
			t.Fatalf("RestartPolicyNever should not restart process: cur=%d prev=%d alive=%v", curPid, pidAfterFirst, processAlive(pidAfterFirst))
		}
		diskData, _ := os.ReadFile(bin)
		if !strings.Contains(string(diskData), "app/v2.7.2") {
			t.Fatalf("expected updated binary on disk, got %q", string(diskData))
		}
	})
}

func TestHysteriaConfig_Decode_NumericZeroPortDoesNotSetExplicitPort(t *testing.T) {
	zeroValues := []struct {
		name string
		val  any
	}{
		{name: "int(0)", val: int(0)},
		{name: "int64(0)", val: int64(0)},
		{name: "uint64(0)", val: uint64(0)},
		{name: "float64(0)", val: float64(0)},
		{name: "json.Number(0)", val: json.Number("0")},
	}
	for _, tc := range zeroValues {
		t.Run(tc.name, func(t *testing.T) {
			// Also cover pre-populated non-zero Port before Decode.
			cfg := HysteriaConfig{Port: 19443}
			if err := cfg.Decode(map[string]any{"port": tc.val}); err != nil {
				t.Fatalf("Decode(%s): %v", tc.name, err)
			}
			if cfg.isExplicitPort() {
				t.Fatalf("port=%s must not mark explicitPort=true", tc.name)
			}
		})
	}

	var cfgPos HysteriaConfig
	if err := cfgPos.Decode(map[string]any{"port": float64(8443)}); err != nil {
		t.Fatalf("Decode positive float64 port: %v", err)
	}
	if !cfgPos.isExplicitPort() || cfgPos.Port != 8443 {
		t.Fatalf("expected explicitPort=true and Port=8443, got explicit=%v Port=%d", cfgPos.isExplicitPort(), cfgPos.Port)
	}
}

func TestHysteria_Update_PersistsVersionAcrossStartWhenDecodeOmittedVersion(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	sm, _, _ := newHysteriaForwardTestDeps(t, 26300, 26350)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/traffic" && r.Header.Get("Authorization") == "tok-ver" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	statsPort, _ := strconv.Atoi(portStr)

	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Decode intentionally omits "version" (as production config files commonly do).
	var cfg HysteriaConfig
	if err := cfg.Decode(map[string]any{
		"binary_path":          bin,
		"config_file_path":     filepath.Join(dir, "hysteria.yaml"),
		"listen":               "127.0.0.1",
		"port":                 float64(19450),
		"host":                 "127.0.0.1",
		"domain":               "test.local",
		"cert_file":            certPath,
		"key_file":             keyPath,
		"traffic_stats_port":   statsPort,
		"traffic_stats_secret": "tok-ver",
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.isExplicitVersion() {
		t.Fatal("expected isExplicitVersion() == false when Decode omits version")
	}
	cfg.Version = "app/v2.6.0"

	// Persist initial version app/v2.6.0 into store before creating runtime container from Decode.
	seed, err := NewHysteriaContainer(cfg, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("seed NewHysteriaContainer: %v", err)
	}
	if err := seed.saveInboundConfig(); err != nil {
		t.Fatalf("seed saveInboundConfig: %v", err)
	}
	seed.Close()

	// Re-decode without "version" (so explicitVersion=false) and attach StoreManager.
	var cfgNoVer HysteriaConfig
	if err := cfgNoVer.Decode(map[string]any{
		"binary_path":          bin,
		"config_file_path":     filepath.Join(dir, "hysteria.yaml"),
		"listen":               "127.0.0.1",
		"port":                 float64(19450),
		"host":                 "127.0.0.1",
		"domain":               "test.local",
		"cert_file":            certPath,
		"key_file":             keyPath,
		"traffic_stats_port":   statsPort,
		"traffic_stats_secret": "tok-ver",
	}); err != nil {
		t.Fatalf("Decode cfgNoVer: %v", err)
	}
	hc, err := NewHysteriaContainer(cfgNoVer, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	defer func() { _ = hc.Stop(); hc.Close() }()

	if err := hc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitPidAlive(t, pidFile, 5*time.Second)
	if hc.Version() != "app/v2.6.0" {
		t.Fatalf("expected restored initial version app/v2.6.0, got %q", hc.Version())
	}

	origDownload := downloadHysteriaBinary
	t.Cleanup(func() { downloadHysteriaBinary = origDownload })
	downloadHysteriaBinary = func(_ context.Context, version string, destPath string) error {
		return os.WriteFile(destPath, []byte("#!/bin/sh\n# "+version+"\necho $$ > "+pidFile+"\nexec sleep 60\n"), 0o755)
	}

	// Update to app/v2.7.5; Start() inside Update must NOT clobber targetVersion back to app/v2.6.0.
	_ = os.Remove(pidFile)
	res, err := hc.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.7.5"})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if !res.Restarted || res.ToVersion != "app/v2.7.5" {
		t.Fatalf("unexpected UpdateResult: %+v", res)
	}
	waitPidAlive(t, pidFile, 5*time.Second)
	if hc.Version() != "app/v2.7.5" {
		t.Fatalf("hc.Version() clobbered after Update+Start: got %q, want app/v2.7.5", hc.Version())
	}

	// A fresh container decoded without "version" starting against the same store must see app/v2.7.5.
	_ = hc.Stop()
	hc2, err := NewHysteriaContainer(cfgNoVer, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewHysteriaContainer hc2: %v", err)
	}
	defer func() { _ = hc2.Stop(); hc2.Close() }()
	if err := hc2.Start(); err != nil {
		t.Fatalf("hc2 Start: %v", err)
	}
	if hc2.Version() != "app/v2.7.5" {
		t.Fatalf("expected restored version app/v2.7.5 on fresh container, got %q", hc2.Version())
	}

	// Rollback failure must revert both in-memory version and persisted store version back to app/v2.7.5.
	origWait := waitHysteriaAfterUpdate
	waitHysteriaAfterUpdate = func(context.Context, *HysteriaContainer) error {
		return errors.New("readiness failed")
	}
	t.Cleanup(func() { waitHysteriaAfterUpdate = origWait })

	if _, err := hc2.Update(context.Background(), container.UpdateRequest{TargetTag: "app/v2.8.0"}); err == nil {
		t.Fatal("expected rollback error when readiness fails")
	}
	if hc2.Version() != "app/v2.7.5" {
		t.Fatalf("expected rolled-back version app/v2.7.5, got %q", hc2.Version())
	}
}

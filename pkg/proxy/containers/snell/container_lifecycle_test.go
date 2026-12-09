package snell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// ---- test infrastructure (mirrors hysteria/container_lifecycle_test.go) ----

func writeFakeSnellBinary(t *testing.T, dir string) (binPath, pidFile string) {
	t.Helper()
	pidFile = filepath.Join(dir, "started.pid")
	binPath = filepath.Join(dir, "fake-snell")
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

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitPidAlive(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pid, ok := readPidFile(pidFile); ok && processAlive(pid) {
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("snell process did not start in time")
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

func newLifecycleTestConfig(dir, bin string) SnellConfig {
	return SnellConfig{
		BinaryPath:     bin,
		ConfigFilePath: filepath.Join(dir, "snell.conf"),
		Port:           16160,
		PSK:            "testpsk",
		Version:        "v0.0.0-test",
	}
}

// ---- regression tests ----

// TestConcurrentStopWithEventForward_NoPanic hammers Start/Stop cycles while a
// producer goroutine offers events exactly the way forwardUserEvents does (nil
// check + non-blocking send). Before the fix, the producer's reads of
// sc.userEventCh race with the close/nil writes in the old closeUserEventCh
// (-race reports; a send-on-closed panic is possible). After the fix the field
// is immutable and never closed.
func TestConcurrentStopWithEventForward_NoPanic(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeSnellBinary(t, dir)
	sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	// Constructor only creates userEventCh when a UserManager is injected; wire
	// it directly (before any Start, as the constructor would). handleUserEvent
	// is a no-op with a nil userMgr, so consumption is observable via draining.
	sc.userEventCh = make(chan usermanager.UserEvent, 100)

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
			if sc.userEventCh != nil { // mirror forwardUserEvents' send pattern
				select {
				case sc.userEventCh <- usermanager.UserEvent{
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
		if err := sc.Start(); err != nil {
			t.Fatalf("start #%d: %v", i, err)
		}
		if err := sc.Stop(); err != nil {
			t.Fatalf("stop #%d: %v", i, err)
		}
	}

	close(stopProducer)
	producerWg.Wait()
}

// TestUpdatePath_UserEventsSurviveRestart covers the Stop→Start skeleton of the
// Update() path. Before the fix, Stop closed userEventCh and set it nil, so
// after a restart the container had no event handler and no channel — user
// event handling was permanently dead.
func TestUpdatePath_UserEventsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	sc.userEventCh = make(chan usermanager.UserEvent, 100)

	if err := sc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid1 := waitPidAlive(t, pidFile, 5*time.Second)
	if err := sc.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitProcessDead(t, pid1, 5*time.Second)

	// Restart — the skeleton of the Update() path.
	if err := sc.Start(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer func() { _ = sc.Stop() }()

	if sc.UserEventChannel() == nil {
		t.Fatal("user event channel is nil after restart: user event handling is permanently dead")
	}
	sc.userEventCh <- usermanager.UserEvent{Type: usermanager.UserEventAdd, Username: "u1"}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(sc.userEventCh) == 0 {
			return // handler consumed the event — it survived the restart
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("event not consumed after restart: handler goroutine not running")
}

// TestStopStartCycle_NoOrphanProcess verifies the process is cleanly stopped and
// a fresh one comes up across a Stop→Start cycle, with no orphan left behind.
func TestStopStartCycle_NoOrphanProcess(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}

	if err := sc.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid1 := waitPidAlive(t, pidFile, 5*time.Second)
	if err := sc.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitProcessDead(t, pid1, 5*time.Second)

	if err := sc.Start(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	pid2 := waitPidAlive(t, pidFile, 5*time.Second)
	if err := sc.Stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	waitProcessDead(t, pid2, 5*time.Second)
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

func TestSnellConfig_PortMethods(t *testing.T) {
	var nilCfg *SnellConfig
	if got := nilCfg.ManagementPorts(); got != nil {
		t.Fatalf("nil ManagementPorts = %v, want nil", got)
	}
	if got := nilCfg.FixedInboundPorts(); got != nil {
		t.Fatalf("nil FixedInboundPorts = %v, want nil", got)
	}

	cfg := &SnellConfig{Port: 16160}
	if got := cfg.ManagementPorts(); got != nil {
		t.Fatalf("ManagementPorts = %v, want nil", got)
	}
	if got := cfg.FixedInboundPorts(); len(got) != 1 || got[0] != 16160 {
		t.Fatalf("FixedInboundPorts = %v, want [16160]", got)
	}

	for _, invalid := range []int{0, -1, 65536} {
		bad := &SnellConfig{Port: invalid}
		if got := bad.FixedInboundPorts(); got != nil {
			t.Fatalf("FixedInboundPorts(%d) = %v, want nil", invalid, got)
		}
	}
}

func TestSnellLifecycle_CloseNilUserMgrAndRepeatedConcurrent(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeSnellBinary(t, dir)

	scNil, err := NewSnellContainer(newLifecycleTestConfig(dir, bin))
	if err != nil {
		t.Fatalf("new container: %v", err)
	}
	scNil.Close()
	scNil.Close()

	um := usermanager.NewUserManager(nil, "node-test")
	sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
	if err != nil {
		t.Fatalf("new container with userMgr: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc.Close()
		}()
	}
	wg.Wait()

	if sc.userMgrSubCh != nil {
		t.Fatal("userMgrSubCh should be nil after Close")
	}
}

func TestSnellLifecycle_RepeatedNewClose_NoLeakAndUnsubscribe(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeFakeSnellBinary(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	// Warm up once before measuring baseline.
	warm, err := NewSnellContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
	if err != nil {
		t.Fatalf("warm new container: %v", err)
	}
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
		if err != nil {
			t.Fatalf("iter %d new container: %v", i, err)
		}
		if sc.userMgrSubCh == nil {
			t.Fatalf("iter %d expected non-nil userMgrSubCh", i)
		}

		// Verify subscription works before Close.
		uname := fmt.Sprintf("pre-%d", i)
		if err := um.AddUser(usermanager.AddUserRequest{Username: uname, Password: "pw"}); err != nil {
			t.Fatalf("iter %d AddUser: %v", i, err)
		}
		select {
		case ev := <-sc.userEventCh:
			if ev.Username != uname {
				t.Fatalf("iter %d got unexpected username %q", i, ev.Username)
			}
		case <-time.After(time.Second):
			t.Fatalf("iter %d timed out waiting for forwarded event before Close", i)
		}

		sc.Close()
		if sc.userMgrSubCh != nil {
			t.Fatalf("iter %d userMgrSubCh still non-nil after Close", i)
		}

		// Drain any leftover buffered events, then verify subsequent UserManager events do not arrive.
		for len(sc.userEventCh) > 0 {
			<-sc.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("post-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(sc.userEventCh) != 0 {
			t.Fatalf("iter %d received %d events after Close", i, len(sc.userEventCh))
		}
	}

	waitGoroutinesSettled(t, baseline)
}

func TestSnellLifecycle_RepeatedStartStopClose_NoLeak(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	// Warm up once before measuring baseline.
	warm, err := NewSnellContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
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
		sc, err := NewSnellContainer(newLifecycleTestConfig(dir, bin), WithUserManager(um))
		if err != nil {
			t.Fatalf("iter %d new container: %v", i, err)
		}
		if err := sc.Start(); err != nil {
			t.Fatalf("iter %d start: %v", i, err)
		}
		p := waitPidAlive(t, pidFile, 5*time.Second)

		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("live-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d AddUser: %v", i, err)
		}

		if err := sc.Stop(); err != nil {
			t.Fatalf("iter %d stop: %v", i, err)
		}
		waitProcessDead(t, p, 5*time.Second)
		sc.Close()

		for len(sc.userEventCh) > 0 {
			<-sc.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("after-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(sc.userEventCh) != 0 {
			t.Fatalf("iter %d received event after Close", i)
		}
	}

	waitGoroutinesSettled(t, baseline)
}

func TestSnellDownload_RespectsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := downloadSnellServerFromURL(ctx, srv.URL+"/snell.zip", filepath.Join(t.TempDir(), "snell-server"))
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
}

func TestSnellConfig_Decode_Validation(t *testing.T) {
	t.Run("accepts valid numeric port types", func(t *testing.T) {
		var cfg SnellConfig
		if err := cfg.Decode(map[string]any{"port": json.Number("24437")}); err != nil {
			t.Fatalf("Decode json.Number: %v", err)
		}
		if cfg.Port != 24437 || !cfg.explicitPort {
			t.Fatalf("got Port=%d explicitPort=%v, want 24437 true", cfg.Port, cfg.explicitPort)
		}
	})

	t.Run("rejects invalid port and path overrides", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  map[string]any
		}{
			{name: "port over 65535", raw: map[string]any{"port": 70000}},
			{name: "uint64 over 65535", raw: map[string]any{"port": uint64(65536)}},
			{name: "fractional float64", raw: map[string]any{"port": 16160.5}},
			{name: "string port", raw: map[string]any{"port": "16160"}},
			{name: "whitespace binary_path", raw: map[string]any{"binary_path": "   "}},
			{name: "non-string binary_path", raw: map[string]any{"binary_path": 123}},
			{name: "whitespace config_file_path", raw: map[string]any{"config_file_path": "\n "}},
			{name: "non-string config_file_path", raw: map[string]any{"config_file_path": false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cfg SnellConfig
				if err := cfg.Decode(tc.raw); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("empty string paths keep defaults", func(t *testing.T) {
		var cfg SnellConfig
		if err := cfg.Decode(map[string]any{"binary_path": "", "config_file_path": ""}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.BinaryPath == "" || cfg.ConfigFilePath == "" {
			t.Fatalf("defaults clobbered by empty strings: %+v", cfg)
		}
	})
}

func TestSnellContainer_ReenableExplicitOverrideBeatsPersistedWhilePreservingState(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	sm, err := store.NewStoreManager(filepath.Join(dir, "snell.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	// 1. Seed initial persisted record (16160 / psk-old) plus Layer-2 metadata and disabled state.
	var cfg1 SnellConfig
	if err := cfg1.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": filepath.Join(dir, "snell1.conf"),
		"port":             16160,
		"psk":              "psk-old",
	}); err != nil {
		t.Fatalf("cfg1.Decode: %v", err)
	}
	sc1, err := NewSnellContainer(cfg1, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewSnellContainer 1: %v", err)
	}
	if err := sc1.Start(); err != nil {
		t.Fatalf("sc1.Start: %v", err)
	}
	waitPidAlive(t, pidFile, 5*time.Second)

	if err := sc1.FastAddInbound(defaultInboundTag, map[string]any{
		"groups": []string{"vip"},
		"remark": "my-snell",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}
	if err := sc1.RemoveInboundConfig(defaultInboundTag); err != nil {
		t.Fatalf("RemoveInboundConfig: %v", err)
	}
	if err := sc1.Stop(); err != nil {
		t.Fatalf("sc1.Stop: %v", err)
	}
	sc1.Close()

	// 2. Re-enable with explicit override (16161 / psk-new) via Decode.
	_ = os.Remove(pidFile)
	var cfg2 SnellConfig
	if err := cfg2.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": filepath.Join(dir, "snell2.conf"),
		"port":             16161,
		"psk":              "psk-new",
	}); err != nil {
		t.Fatalf("cfg2.Decode: %v", err)
	}
	sc2, err := NewSnellContainer(cfg2, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewSnellContainer 2: %v", err)
	}
	if err := sc2.Start(); err != nil {
		t.Fatalf("sc2.Start: %v", err)
	}
	waitPidAlive(t, pidFile, 5*time.Second)

	if sc2.inbound.Port() != 16161 {
		t.Fatalf("sc2 port = %d, want 16161", sc2.inbound.Port())
	}
	if sc2.inbound.PSK() != "psk-new" {
		t.Fatalf("sc2 psk = %q, want psk-new", sc2.inbound.PSK())
	}
	if sc2.inbound.Enabled() {
		t.Fatal("sc2 should preserve disabled runtime state (inboundEnabled=false)")
	}
	if !reflect.DeepEqual(sc2.inbound.Groups(), []string{"vip"}) {
		t.Fatalf("sc2 groups = %v, want [vip]", sc2.inbound.Groups())
	}
	if sc2.inbound.Remark() != "my-snell" {
		t.Fatalf("sc2 remark = %q, want my-snell", sc2.inbound.Remark())
	}

	// Verify updated record was persisted back to store.
	rec, err := sm.InboundStore().Get(defaultInboundTag)
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get after override: rec=%v err=%v", rec, err)
	}
	restored, err := FromNative(rec.NativeJSON)
	if err != nil {
		t.Fatalf("FromNative: %v", err)
	}
	if restored.Port() != 16161 || restored.PSK() != "psk-new" {
		t.Fatalf("persisted record = (%d, %q), want (16161, psk-new)", restored.Port(), restored.PSK())
	}
	if restored.Enabled() {
		t.Fatal("persisted enabled should remain false")
	}
	if !reflect.DeepEqual(rec.Groups, []string{"vip"}) || rec.Remark != "my-snell" {
		t.Fatalf("persisted meta = (%v, %q), want ([vip], my-snell)", rec.Groups, rec.Remark)
	}

	_ = sc2.Stop()
	sc2.Close()

	// 3. Normal restart with omitted port & psk (auto-generated) preserves persisted 16161 / psk-new.
	_ = os.Remove(pidFile)
	var cfg3 SnellConfig
	if err := cfg3.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": filepath.Join(dir, "snell3.conf"),
	}); err != nil {
		t.Fatalf("cfg3.Decode: %v", err)
	}
	sc3, err := NewSnellContainer(cfg3, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewSnellContainer 3: %v", err)
	}
	if err := sc3.Start(); err != nil {
		t.Fatalf("sc3.Start: %v", err)
	}
	waitPidAlive(t, pidFile, 5*time.Second)
	defer func() { _ = sc3.Stop(); sc3.Close() }()

	if sc3.inbound.Port() != 16161 {
		t.Fatalf("sc3 restarted port = %d, want 16161", sc3.inbound.Port())
	}
	if sc3.inbound.PSK() != "psk-new" {
		t.Fatalf("sc3 restarted psk = %q, want persisted psk-new", sc3.inbound.PSK())
	}
}

func TestSnellContainer_StateAndIsRunningReflectProcessCrash_AndRecovery(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	cfgPath := filepath.Join(dir, "snell.conf")

	var cfg SnellConfig
	if err := cfg.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": cfgPath,
		"port":             16162,
		"psk":              "secret-psk-value",
	}); err != nil {
		t.Fatalf("cfg.Decode: %v", err)
	}

	sc, err := NewSnellContainer(cfg)
	if err != nil {
		t.Fatalf("NewSnellContainer: %v", err)
	}
	if err := sc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sc.Stop(); sc.Close() }()

	pid := waitPidAlive(t, pidFile, 5*time.Second)

	// Verify config file permissions are 0600 (D3-13).
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", cfgPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("snell.conf perm = %#o, want 0600", perm)
	}

	if !sc.IsRunning() || sc.State() != container.ContainerStateRunning {
		t.Fatalf("before crash: IsRunning=%v State=%v, want true/Running", sc.IsRunning(), sc.State())
	}

	// Simulate child crash with SIGKILL.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(5 * time.Second)
	for sc.IsRunning() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if sc.IsRunning() {
		t.Fatal("IsRunning() must become false after subprocess crash")
	}
	if st := sc.State(); st == container.ContainerStateRunning {
		t.Fatalf("State() must not remain Running after subprocess crash, got %v", st)
	}

	// Calling Start() after crash must recover cleanly and launch a new process.
	_ = os.Remove(pidFile)
	if err := sc.Start(); err != nil {
		t.Fatalf("Start recovery after crash: %v", err)
	}
	newPid := waitPidAlive(t, pidFile, 5*time.Second)
	if newPid == pid {
		t.Fatalf("expected new child PID after crash recovery, still got %d", pid)
	}
	if !sc.IsRunning() || sc.State() != container.ContainerStateRunning {
		t.Fatalf("after recovery: IsRunning=%v State=%v, want true/Running", sc.IsRunning(), sc.State())
	}
}

func TestSnellContainer_UpdateHonorsRestartPolicyNever(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeSnellBinary(t, dir)
	cfgPath := filepath.Join(dir, "snell.conf")

	var cfg SnellConfig
	if err := cfg.Decode(map[string]any{
		"binary_path":      bin,
		"config_file_path": cfgPath,
		"port":             16163,
		"version":          "v5.0.0",
	}); err != nil {
		t.Fatalf("cfg.Decode: %v", err)
	}

	sc, err := NewSnellContainer(cfg)
	if err != nil {
		t.Fatalf("NewSnellContainer: %v", err)
	}
	if err := sc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sc.Stop(); sc.Close() }()

	origPid := waitPidAlive(t, pidFile, 5*time.Second)

	origDownload := downloadSnellForUpdate
	t.Cleanup(func() { downloadSnellForUpdate = origDownload })
	downloadSnellForUpdate = func(_ context.Context, version, dest string) error {
		return os.WriteFile(dest, []byte("#!/bin/sh\necho upgraded-"+version+"\nexec sleep 60\n"), 0755)
	}

	res, err := sc.Update(context.Background(), container.UpdateRequest{
		TargetTag:     "v5.0.1",
		RestartPolicy: container.RestartPolicyNever,
	})
	if err != nil {
		t.Fatalf("Update RestartPolicyNever: %v", err)
	}
	if res.Restarted {
		t.Fatalf("expected Restarted=false with RestartPolicyNever, got true")
	}
	if res.FromVersion != "v5.0.0" || res.ToVersion != "v5.0.1" {
		t.Fatalf("unexpected UpdateResult: %+v", res)
	}
	if sc.Version() != "v5.0.1" {
		t.Fatalf("Version() = %q, want v5.0.1", sc.Version())
	}
	// Original process must still be running (not restarted).
	curPid, ok := readPidFile(pidFile)
	if !ok || curPid != origPid || !processAlive(origPid) {
		t.Fatalf("process should not have restarted: curPid=%d origPid=%d alive=%v", curPid, origPid, processAlive(origPid))
	}
	data, err := os.ReadFile(bin)
	if err != nil || !strings.Contains(string(data), "upgraded-v5.0.1") {
		t.Fatalf("expected swapped binary on disk, err=%v content=%q", err, string(data))
	}
}

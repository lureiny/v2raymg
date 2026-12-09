package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/tools"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func reserveFreeTCPPort(t *testing.T) uint32 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen 127.0.0.1:0: %v", err)
	}
	port := uint32(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	return port
}

func reserveFreeUDPPort(t *testing.T) uint32 {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket 127.0.0.1:0: %v", err)
	}
	port := uint32(pc.LocalAddr().(*net.UDPAddr).Port)
	_ = pc.Close()
	return port
}

func newContainerTestDeps(t *testing.T, minPort, maxPort uint32) (*store.StoreManager, *forward.DefaultForwardManager, *usermanager.UserManager) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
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

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "node-sb")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	return sm, fm, um
}

// writeFakeSingboxScript writes a lightweight mock sing-box script for deterministic
// failure/rollback testing (rejects check when FAIL_CHECK_MARKER matches, exits
// immediately on run when FAIL_RUN_MARKER matches).
func writeFakeSingboxScript(t *testing.T, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "fake-sing-box.sh")
	script := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  version)
    echo "sing-box version 1.14.8-mock"
    exit 0
    ;;
  check)
    cfg=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-c" ]; then
        cfg="$2"
        shift 2
        continue
      fi
      shift
    done
    if [ -n "$cfg" ] && grep -q "FAIL_CHECK_MARKER" "$cfg"; then
      echo "mock check rejected config" >&2
      exit 1
    fi
    exit 0
    ;;
  run)
    cfg=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-c" ]; then
        cfg="$2"
        shift 2
        continue
      fi
      shift
    done
    if [ -n "$cfg" ] && grep -q "FAIL_RUN_MARKER" "$cfg"; then
      echo "mock crash during startup" >&2
      exit 1
    fi
    exec sleep 30
    ;;
esac
exit 1
`
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake sing-box script: %v", err)
	}
	return binPath
}

func TestSingboxContainerLiveBinaryLifecycle(t *testing.T) {
	binPath := findSingboxBinary(t)
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)
	sm, fm, um := newContainerTestDeps(t, 41000, 41100)

	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "p1", Group: "vip"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      binPath,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
		"log_level":        "warn",
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}

	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	if c.CertScratchDir() != dir {
		t.Fatalf("CertScratchDir = %q, want %q", c.CertScratchDir(), dir)
	}

	// Start with 0 inbounds -> succeeds and stays running.
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	if !c.IsRunning() {
		t.Fatal("expected IsRunning() == true after Start()")
	}
	if !strings.Contains(c.Version(), "1.14.8") {
		t.Fatalf("Version() = %q, want 1.14.8", c.Version())
	}
	if info, err := os.Stat(c.ConfigFile()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config file stat err=%v mode=%v, want 0600", err, info.Mode().Perm())
	}
	readyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := c.WaitReady(readyCtx); err != nil {
		cancel()
		t.Fatalf("WaitReady: %v", err)
	}
	cancel()

	// Add live TCP inbound (vmess) & verify listener is genuinely accepting TCP connections.
	tcpPort := reserveFreeTCPPort(t)
	if err := c.FastAddInbound("live-vmess", map[string]any{
		"protocol": "vmess",
		"port":     tcpPort,
		"uuid":     "22222222-2222-2222-2222-222222222222",
	}); err != nil {
		t.Fatalf("FastAddInbound(live-vmess): %v", err)
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcpPort), time.Second)
	if err != nil {
		t.Fatalf("expected live-vmess TCP port %d to be listening: %v", tcpPort, err)
	}
	_ = conn.Close()

	// Add second inbound sharing cert_file/key_file (hy2-a & hy2-b) to verify ref-counted cert cleanup.
	udpPortA := reserveFreeUDPPort(t)
	udpPortB := reserveFreeUDPPort(t)
	if err := c.FastAddInbound("hy2-a", map[string]any{
		"protocol":    "hysteria2",
		"port":        udpPortA,
		"password":    "p-a",
		"cert_file":   certFile,
		"key_file":    keyFile,
		"cert_source": "pem",
	}); err != nil {
		t.Fatalf("FastAddInbound(hy2-a): %v", err)
	}
	if err := c.FastAddInbound("hy2-b", map[string]any{
		"protocol":    "hysteria2",
		"port":        udpPortB,
		"password":    "p-b",
		"cert_file":   certFile,
		"key_file":    keyFile,
		"cert_source": "pem",
	}); err != nil {
		t.Fatalf("FastAddInbound(hy2-b): %v", err)
	}

	// Verify Reload works smoothly.
	if err := c.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// Verify Detail + MCP sanitization redacts all secrets cleanly.
	inbVmess, err := c.GetInboundConfig("live-vmess")
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	metaVmess, _ := c.GetInboundMeta("live-vmess")
	detail, err := inbound.BuildDetail(contracts.ContainerSingbox, inbVmess, &metaVmess, chain.SummarizeURI)
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}
	rawDetail, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("json.Marshal(detail): %v", err)
	}
	sanitized := inbound.SanitizeDetailJSONForMCP(string(rawDetail))
	if strings.Contains(sanitized, "22222222-2222-2222-2222-222222222222") {
		t.Fatalf("SanitizeDetailJSONForMCP leaked vmess uuid: %s", sanitized)
	}

	// Remove hy2-a -> certFile/keyFile MUST survive because hy2-b still uses them.
	if err := c.RemoveInboundConfig("hy2-a"); err != nil {
		t.Fatalf("RemoveInboundConfig(hy2-a): %v", err)
	}
	if _, err := os.Stat(certFile); err != nil {
		t.Fatalf("shared certFile deleted prematurely while hy2-b active: %v", err)
	}

	// Remove hy2-b -> certFile/keyFile MUST be cleaned up now.
	if err := c.RemoveInboundConfig("hy2-b"); err != nil {
		t.Fatalf("RemoveInboundConfig(hy2-b): %v", err)
	}
	if _, err := os.Stat(certFile); !os.IsNotExist(err) {
		t.Fatalf("certFile still exists after last holder removed: err=%v", err)
	}
	if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
		t.Fatalf("keyFile still exists after last holder removed: err=%v", err)
	}

	// Remove last inbound -> sing-box still stays running cleanly with empty inbounds.
	if err := c.RemoveInboundConfig("live-vmess"); err != nil {
		t.Fatalf("RemoveInboundConfig(live-vmess): %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected sing-box to remain running after removing all inbounds")
	}

	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if c.IsRunning() {
		t.Fatal("expected IsRunning() == false after Stop()")
	}
}

func TestSingboxContainerFailureRollbacks(t *testing.T) {
	dir := t.TempDir()
	fakeBin := writeFakeSingboxScript(t, dir)
	certFile, keyFile := generateTestCertFiles(t, dir)
	sm, fm, um := newContainerTestDeps(t, 42000, 42100)

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	if err := c.FastAddInbound("base-hy2", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(42001),
		"password":  "safe-password",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound(base-hy2): %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	origPID := c.runner.PID()
	origCfg, err := os.ReadFile(c.ConfigFile())
	if err != nil {
		t.Fatalf("read initial config: %v", err)
	}

	// Case 1: sing-box check fails -> live process PID & config on disk MUST NOT be touched.
	err = c.FastAddInbound("bad-check", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(42002),
		"password":  "FAIL_CHECK_MARKER",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected sing-box check error, got %v", err)
	}
	if c.runner.PID() != origPID {
		t.Fatalf("PID changed after check failure: got %d, want %d", c.runner.PID(), origPID)
	}
	afterCheckCfg, _ := os.ReadFile(c.ConfigFile())
	if !bytes.Equal(origCfg, afterCheckCfg) {
		t.Fatal("disk config altered despite sing-box check failure")
	}
	if _, err := c.GetInboundConfig("bad-check"); err == nil {
		t.Fatal("failed inbound should not remain in memory")
	}

	// Case 2: sing-box check passes, new process crashes during startup -> restores previous
	// config on disk AND restarts previous working process!
	err = c.FastAddInbound("bad-run", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(42003),
		"password":  "FAIL_RUN_MARKER",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err == nil || !strings.Contains(err.Error(), "readiness") {
		t.Fatalf("expected readiness rollback error, got %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected previous process to be restarted after readiness rollback")
	}
	afterRollbackCfg, _ := os.ReadFile(c.ConfigFile())
	if !bytes.Equal(origCfg, afterRollbackCfg) {
		t.Fatalf("config file not rolled back to previous contents:\ngot:\n%s\nwant:\n%s", afterRollbackCfg, origCfg)
	}
	if _, err := c.GetInboundConfig("bad-run"); err == nil {
		t.Fatal("rolled-back inbound must not remain in memory")
	}
}

type memNodeGroupsStore struct {
	mu     sync.Mutex
	groups []string
}

func (s *memNodeGroupsStore) List() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.groups))
	copy(out, s.groups)
	return out, nil
}

func (s *memNodeGroupsStore) Set(groups []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups = append([]string(nil), groups...)
	return nil
}

func TestSingboxPortClaimerRestoreSetGroupsClusterSyncAndDrift(t *testing.T) {
	dir := t.TempDir()
	fakeBin := writeFakeSingboxScript(t, dir)
	certFile, keyFile := generateTestCertFiles(t, dir)
	sm, fm, um := newContainerTestDeps(t, 43000, 43020)

	// Enable strict cluster node.groups synchronization: empty node.groups -> fail-closed!
	um.EnableClusterSync("default", &memNodeGroupsStore{})

	if err := um.AddUser(usermanager.AddUserRequest{Username: "vipuser", Password: "p1", Group: "vip"}); err != nil {
		t.Fatalf("AddUser vipuser: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "freeuser", Password: "p2", Group: "free"}); err != nil {
		t.Fatalf("AddUser freeuser: %v", err)
	}

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	// Auto port claim when "port" is 0 (missing "port" returns error).
	if err := c.FastAddInbound("missing-port", map[string]any{
		"protocol":  "hysteria2",
		"password":  "hy2-auto",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err == nil {
		t.Fatal("expected error when port key omitted")
	}
	if err := c.FastAddInbound("auto-hy2", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(0),
		"password":  "hy2-auto",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound auto port: %v", err)
	}
	autoInb, _ := c.GetInboundConfig("auto-hy2")
	claimedPort := autoInb.Port()
	if claimedPort < 43000 || claimedPort > 43020 {
		t.Fatalf("claimedPort = %d out of [43000, 43020]", claimedPort)
	}

	// Conflicting explicit port must fail cleanly.
	if err := c.FastAddInbound("conflict-hy2", map[string]any{
		"protocol":  "hysteria2",
		"port":      claimedPort,
		"password":  "hy2-conflict",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err == nil {
		t.Fatal("expected error claiming already-used port")
	}

	// Empty node.groups -> fail-closed, 0 user forward ports allocated!
	if _, ok := um.GetUserPortByDst("vipuser", claimedPort); ok {
		t.Fatal("expected 0 forward ports when node.groups is empty under cluster sync")
	}

	// Set node groups to include "vip" and "free" -> reconcile grants access.
	if err := um.SetNodeGroups([]string{"vip", "free"}); err != nil {
		t.Fatalf("SetNodeGroups: %v", err)
	}
	c.reconcileUsers()
	if _, ok := um.GetUserPortByDst("vipuser", claimedPort); !ok {
		t.Fatal("expected vipuser to receive forward port after node.groups includes vip")
	}
	if _, ok := um.GetUserPortByDst("freeuser", claimedPort); !ok {
		t.Fatal("expected freeuser to receive forward port when inbound has no group restriction")
	}

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	cfgBeforeGroups, _ := os.ReadFile(c.ConfigFile())
	statBefore, _ := os.Stat(c.ConfigFile())
	pidBefore := c.runner.PID()

	// SetInboundGroups must update groups + reconcile users WITHOUT rewriting config or restarting!
	if err := c.SetInboundGroups("auto-hy2", []string{"vip"}); err != nil {
		t.Fatalf("SetInboundGroups: %v", err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("SetInboundGroups restarted sing-box! pidBefore=%d now=%d", pidBefore, c.runner.PID())
	}
	cfgAfterGroups, _ := os.ReadFile(c.ConfigFile())
	statAfter, _ := os.Stat(c.ConfigFile())
	if !bytes.Equal(cfgBeforeGroups, cfgAfterGroups) || !statBefore.ModTime().Equal(statAfter.ModTime()) {
		t.Fatal("SetInboundGroups modified sing-box.json on disk")
	}
	if _, ok := um.GetUserPortByDst("freeuser", claimedPort); ok {
		t.Fatal("expected freeuser forward port revoked after SetInboundGroups([vip])")
	}
	if _, ok := um.GetUserPortByDst("vipuser", claimedPort); !ok {
		t.Fatal("expected vipuser forward port retained after SetInboundGroups([vip])")
	}
	if err := c.SetInboundGroups("auto-hy2", []string{"invalid/group"}); err == nil {
		t.Fatal("expected invalid group error")
	}

	// Restore when DB matches in-memory -> skips restart (PID unchanged).
	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore(no-op): %v", err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("Restore restarted sing-box even though rendered config was unchanged: pidBefore=%d now=%d", pidBefore, c.runner.PID())
	}

	// Mutate DB record directly to add a second inbound -> Restore picks it up and restarts.
	secondInb, err := fastAddBuildInbound("restored-hy2", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(43019),
		"password":  "p-restored",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound: %v", err)
	}
	nativeJSON, err := secondInb.ToNative()
	if err != nil {
		t.Fatalf("ToNative: %v", err)
	}
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "restored-hy2",
		ContainerType: string(contracts.ContainerSingbox),
		NativeJSON:    nativeJSON,
	}); err != nil {
		t.Fatalf("InboundStore.Save: %v", err)
	}
	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore(with change): %v", err)
	}
	if c.runner.PID() == pidBefore {
		t.Fatal("expected Restore to restart sing-box when persisted config changed")
	}
	if _, err := c.GetInboundConfig("restored-hy2"); err != nil {
		t.Fatalf("expected restored-hy2 in memory after Restore: %v", err)
	}

	// reconcileDrift: kill child process externally -> IsRunning() false, State() Stopped ->
	// reconcileDrift() revives sing-box with a new PID!
	deadPID := c.runner.PID()
	if err := syscall.Kill(deadPID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL fake sing-box pid=%d: %v", deadPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for c.isProcessRunning() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c.IsRunning() || c.State() != container.ContainerStateStopped {
		t.Fatalf("expected IsRunning=false State=Stopped after child kill, got running=%v state=%v", c.IsRunning(), c.State())
	}
	c.reconcileDrift()
	if !c.IsRunning() || c.runner.PID() == deadPID {
		t.Fatalf("expected reconcileDrift to restart dead process (old=%d, running=%v)", deadPID, c.IsRunning())
	}

	// RemoveInboundConfig releases claimedPort back to PortClaimer.
	if err := c.RemoveInboundConfig("auto-hy2"); err != nil {
		t.Fatalf("RemoveInboundConfig(auto-hy2): %v", err)
	}
	if err := fm.AllocateSpecificPort(claimedPort); err != nil {
		t.Fatalf("expected port %d released after RemoveInboundConfig: %v", claimedPort, err)
	}
	fm.ReleasePort(claimedPort)
}

func TestSingboxContainerMgrEnableDisableAndCloseGoroutineLeaks(t *testing.T) {
	dir := t.TempDir()
	fakeBin := writeFakeSingboxScript(t, dir)
	certFile, keyFile := generateTestCertFiles(t, dir)
	sm, fm, um := newContainerTestDeps(t, 44000, 44020)

	// Measure baseline goroutines after SQLite/Forward/UserMgr setup.
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	mgr := container.NewContainerMgr(sm, container.BuildOptions{
		UserManager: um,
		PortClaimer: fm,
	})
	cfgMap := map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
		"log_level":        "info",
	}
	if err := mgr.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{
				Type:    contracts.ContainerSingbox,
				Enabled: false,
				Config:  cfgMap,
			},
		},
	}); err != nil {
		t.Fatalf("LoadFromConfig: %v", err)
	}
	snap, err := mgr.EnableContainer(context.Background(), "sing-box", map[string]any{"log_level": "debug"})
	if err != nil {
		t.Fatalf("EnableContainer(sing-box): %v", err)
	}
	if !snap.Enabled || snap.State != container.ContainerStateRunning.String() || snap.Type != contracts.ContainerSingbox {
		t.Fatalf("unexpected EnableContainer snapshot: %+v", snap)
	}

	gotC, ok := mgr.Get(contracts.ContainerSingbox)
	if !ok {
		t.Fatal("expected singbox registered in ContainerMgr after EnableContainer")
	}
	if err := gotC.FastAddInbound("mgr-hy2", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(0),
		"password":  "mgr-pass",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound through ContainerMgr: %v", err)
	}

	// Concurrently invoke Close() multiple times on a standalone container to verify
	// idempotency & zero goroutine leak.
	var sc SingboxConfig
	_ = sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "standalone.json"),
		"data_dir":         filepath.Join(dir, "standalone"),
		"auto_download":    false,
	})
	standalone, err := NewSingboxContainer(sc, WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	_ = standalone.Start()
	_ = standalone.Stop()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			standalone.Close()
		}()
	}
	wg.Wait()

	disSnap, err := mgr.DisableContainer(context.Background(), "singbox")
	if err != nil {
		t.Fatalf("DisableContainer(singbox): %v", err)
	}
	if disSnap.Enabled || disSnap.State != "disabled" {
		t.Fatalf("expected disabled snapshot, got %+v", disSnap)
	}
	if c, ok := mgr.Get(contracts.ContainerSingbox); ok {
		if cl, ok := c.(container.Closable); ok {
			cl.Close()
		}
	}

	// Ensure no lingering goroutines from containers or UserManager subscriptions.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseGoroutines+2 {
		t.Fatalf("potential goroutine leak: baseline=%d current=%d", baseGoroutines, cur)
	}
}

func TestSingboxHelperProcess(t *testing.T) {
	if os.Getenv("SINGBOX_TEST_HELPER") != "1" {
		return
	}
	idx := -1
	for i, a := range os.Args {
		if a == "--" {
			idx = i + 1
			break
		}
	}
	if idx < 0 || idx >= len(os.Args) {
		os.Exit(2)
	}
	cmdArgs := os.Args[idx:]
	findCfg := func(args []string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" {
				return args[i+1]
			}
		}
		return ""
	}
	switch cmdArgs[0] {
	case "version":
		fmt.Println("sing-box version 1.14.8-helper")
		os.Exit(0)
	case "check":
		cfgBytes, err := os.ReadFile(findCfg(cmdArgs[1:]))
		if err != nil {
			os.Exit(1)
		}
		s := string(cfgBytes)
		if strings.Contains(s, "FAIL_CHECK_MARKER") {
			fmt.Fprintln(os.Stderr, "helper check rejected FAIL_CHECK_MARKER")
			os.Exit(1)
		}
		if strings.Contains(s, "FAIL_REMOVE_CHECK_MARKER") && !strings.Contains(s, "\"removable-inb\"") {
			fmt.Fprintln(os.Stderr, "helper check rejected removal of removable-inb")
			os.Exit(1)
		}
		os.Exit(0)
	case "run":
		cfgBytes, err := os.ReadFile(findCfg(cmdArgs[1:]))
		if err != nil {
			os.Exit(1)
		}
		s := string(cfgBytes)
		if strings.Contains(s, "FAIL_RUN_MARKER") {
			fmt.Fprintln(os.Stderr, "helper run crashed on FAIL_RUN_MARKER")
			os.Exit(1)
		}
		if strings.Contains(s, "FAIL_REMOVE_RUN_MARKER") && !strings.Contains(s, "\"removable-inb\"") {
			fmt.Fprintln(os.Stderr, "helper run crashed after removing removable-inb")
			os.Exit(1)
		}

		var parsed struct {
			Inbounds []struct {
				Type       string `json:"type"`
				Listen     string `json:"listen"`
				ListenPort int    `json:"listen_port"`
			} `json:"inbounds"`
		}
		_ = json.Unmarshal(cfgBytes, &parsed)

		var listeners []net.Listener
		for _, inb := range parsed.Inbounds {
			if inb.ListenPort <= 0 || inb.Type == "hysteria2" || inb.Type == "tuic" {
				continue
			}
			host := inb.Listen
			if host == "" {
				host = "127.0.0.1"
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(inb.ListenPort)))
			if err != nil {
				for _, l := range listeners {
					_ = l.Close()
				}
				os.Exit(1)
			}
			listeners = append(listeners, ln)
			go func(l net.Listener) {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					_ = c.Close()
				}
			}(ln)
		}

		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		<-sigCh
		for _, l := range listeners {
			_ = l.Close()
		}
		os.Exit(0)
	}
	os.Exit(2)
}

func writeTCPFakeSingboxScript(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(dir, "tcp-helper-sing-box.sh")
	script := fmt.Sprintf("#!/bin/sh\nexec env SINGBOX_TEST_HELPER=1 %q -test.run=^TestSingboxHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatalf("write tcp helper script: %v", err)
	}
	return scriptPath
}

func TestSingboxTCPPostStopRollback(t *testing.T) {
	dir := t.TempDir()
	fakeBin := writeTCPFakeSingboxScript(t, dir)
	sm, fm, um := newContainerTestDeps(t, 45000, 45050)

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	basePort := reserveFreeTCPPort(t)
	if err := c.FastAddInbound("base-tcp", map[string]any{
		"protocol": "shadowsocks",
		"port":     basePort,
		"cipher":   "2022-blake3-aes-128-gcm",
		"password": "MTIzNDU2Nzg5MDEyMzQ1Ng==",
	}); err != nil {
		t.Fatalf("FastAddInbound(base-tcp): %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	// Verify base-tcp is genuinely accepting TCP connections.
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", basePort), time.Second)
	if err != nil {
		t.Fatalf("dial base-tcp before rollback test: %v", err)
	}
	_ = conn.Close()

	origCfg, _ := os.ReadFile(c.ConfigFile())

	// Adding a second TCP inbound passes sing-box check, stops oldRunner, and crashes new runner.
	// Rollback MUST use prevSnapshot (without bad-tcp!) so base-tcp recovers and c.IsRunning() == true!
	failPort := reserveFreeTCPPort(t)
	err = c.FastAddInbound("bad-tcp", map[string]any{
		"protocol":        "shadowsocks",
		"port":            failPort,
		"cipher":          "2022-blake3-aes-128-gcm",
		"password":        "MDEyMzQ1Njc4OTAxMjM0NQ==",
		"plugin":          "shadow-tls",
		"plugin_host":     "example.com",
		"plugin_version":  "3",
		"plugin_password": "FAIL_RUN_MARKER",
	})
	if err == nil || !strings.Contains(err.Error(), "readiness") {
		t.Fatalf("expected readiness rollback error, got: %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected sing-box container to stay running after TCP post-stop rollback")
	}
	if _, getErr := c.GetInboundConfig("bad-tcp"); getErr == nil {
		t.Fatal("failed bad-tcp inbound must not remain in memory")
	}
	conn2, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", basePort), time.Second)
	if err != nil {
		t.Fatalf("expected base-tcp TCP listener restored after rollback: %v", err)
	}
	_ = conn2.Close()

	afterCfg, _ := os.ReadFile(c.ConfigFile())
	if !bytes.Equal(origCfg, afterCfg) {
		t.Fatalf("config file not restored after TCP rollback:\ngot:\n%s\nwant:\n%s", afterCfg, origCfg)
	}
}

type blockingAssetDownloader struct {
	startedOnce sync.Once
	startedCh   chan struct{}
	releaseCh   chan struct{}
	files       map[string][]byte
}

func (d *blockingAssetDownloader) DownloadToFile(ctx context.Context, url, output string) error {
	d.startedOnce.Do(func() {
		if d.startedCh != nil {
			close(d.startedCh)
		}
	})
	if d.releaseCh != nil {
		select {
		case <-d.releaseCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	data, ok := d.files[url]
	if !ok {
		return fmt.Errorf("unexpected url %s", url)
	}
	return os.WriteFile(output, data, 0600)
}

func TestSingboxAutoDownloadFalseExplicitUpdateAndCloseRace(t *testing.T) {
	withUpdaterRuntime(t, "linux", "amd64")

	t.Run("auto_download_false_still_allows_explicit_Update", func(t *testing.T) {
		dir := t.TempDir()
		helperScriptPath := writeTCPFakeSingboxScript(t, dir)
		helperBytes, err := os.ReadFile(helperScriptPath)
		if err != nil {
			t.Fatalf("read helper script: %v", err)
		}

		archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
		archiveData := buildTestTarGz(t, tarEntrySpec{name: "sing-box-1.14.8-linux-amd64/sing-box", content: helperBytes})
		binPath := filepath.Join(dir, "missing-sing-box")

		var sc SingboxConfig
		if err := sc.Decode(map[string]any{
			"binary_path":      binPath,
			"config_file_path": filepath.Join(dir, "sing-box.json"),
			"data_dir":         dir,
			"auto_download":    false,
		}); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		c, err := NewSingboxContainer(sc)
		if err != nil {
			t.Fatalf("NewSingboxContainer: %v", err)
		}
		defer c.Close()

		if c.updater == nil {
			t.Fatal("expected updater initialized even when auto_download=false")
		}
		if err := c.Start(); err == nil || !strings.Contains(err.Error(), "auto_download is disabled") {
			t.Fatalf("expected Start() fail fast when binary missing & auto_download=false, got: %v", err)
		}

		c.updater.releaseClient = &fakeReleaseClient{
			release: &tools.GitHubRelease{
				TagName: "v1.14.8",
				Assets: []tools.GitHubAsset{
					{Name: archiveName, URL: "https://example.com/" + archiveName, Digest: "sha256:" + sha256Hex(archiveData)},
				},
			},
		}
		c.updater.downloader = &fakeAssetDownloader{files: map[string][]byte{"https://example.com/" + archiveName: archiveData}}

		res, err := c.Update(context.Background(), container.UpdateRequest{TargetTag: "v1.14.8"})
		if err != nil {
			t.Fatalf("explicit Update failed with auto_download=false: %v", err)
		}
		if res == nil || !res.ChecksumVerified || res.Tag != "v1.14.8" {
			t.Fatalf("unexpected UpdateResult: %+v", res)
		}
		if err := c.Start(); err != nil {
			t.Fatalf("Start after explicit Update failed: %v", err)
		}
		_ = c.Stop()
	})

	t.Run("no_abba_deadlock_between_Start_auto_download_and_Update", func(t *testing.T) {
		dir := t.TempDir()
		helperScriptPath := writeTCPFakeSingboxScript(t, dir)
		helperBytes, _ := os.ReadFile(helperScriptPath)
		archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
		archiveData := buildTestTarGz(t, tarEntrySpec{name: "sing-box", content: helperBytes})
		binPath := filepath.Join(dir, "auto-sing-box")

		startedCh := make(chan struct{})
		releaseCh := make(chan struct{})
		u, err := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
		if err != nil {
			t.Fatalf("NewUpdater: %v", err)
		}
		u.releaseClient = &fakeReleaseClient{
			release: &tools.GitHubRelease{
				TagName: "v1.14.8",
				Assets: []tools.GitHubAsset{
					{Name: archiveName, URL: "https://example.com/" + archiveName, Digest: "sha256:" + sha256Hex(archiveData)},
				},
			},
		}
		u.downloader = &blockingAssetDownloader{
			startedCh: startedCh,
			releaseCh: releaseCh,
			files:     map[string][]byte{"https://example.com/" + archiveName: archiveData},
		}

		var sc SingboxConfig
		_ = sc.Decode(map[string]any{
			"binary_path":      binPath,
			"config_file_path": filepath.Join(dir, "sing-box.json"),
			"data_dir":         dir,
			"auto_download":    true,
		})
		c, err := NewSingboxContainer(sc, WithUpdater(u))
		if err != nil {
			t.Fatalf("NewSingboxContainer: %v", err)
		}
		u.SetProcessController(&singboxProcessController{c: c})
		defer c.Close()

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- c.Start()
		}()

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Start() to enter auto-download")
		}

		updateErrCh := make(chan error, 1)
		go func() {
			_, err := c.Update(context.Background(), container.UpdateRequest{TargetTag: "v1.14.8"})
			updateErrCh <- err
		}()

		// Give Update() a moment to acquire Updater.mu and contend on downloadMu/opMu.
		time.Sleep(50 * time.Millisecond)
		close(releaseCh)

		select {
		case err := <-startErrCh:
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start deadlocked under concurrent Update")
		}
		select {
		case err := <-updateErrCh:
			if err != nil {
				t.Fatalf("Update failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Update deadlocked under concurrent Start")
		}
		_ = c.Stop()
	})

	t.Run("close_during_auto_download_prevents_process_spawn", func(t *testing.T) {
		dir := t.TempDir()
		helperScriptPath := writeTCPFakeSingboxScript(t, dir)
		helperBytes, _ := os.ReadFile(helperScriptPath)
		archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
		archiveData := buildTestTarGz(t, tarEntrySpec{name: "sing-box", content: helperBytes})
		binPath := filepath.Join(dir, "close-race-sing-box")

		startedCh := make(chan struct{})
		releaseCh := make(chan struct{})
		u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
		u.releaseClient = &fakeReleaseClient{
			release: &tools.GitHubRelease{
				TagName: "v1.14.8",
				Assets:  []tools.GitHubAsset{{Name: archiveName, URL: "https://example.com/" + archiveName}},
			},
		}
		u.downloader = &blockingAssetDownloader{
			startedCh: startedCh,
			releaseCh: releaseCh,
			files:     map[string][]byte{"https://example.com/" + archiveName: archiveData},
		}

		var sc SingboxConfig
		_ = sc.Decode(map[string]any{
			"binary_path":      binPath,
			"config_file_path": filepath.Join(dir, "sing-box.json"),
			"data_dir":         dir,
			"auto_download":    true,
		})
		c, err := NewSingboxContainer(sc, WithUpdater(u))
		if err != nil {
			t.Fatalf("NewSingboxContainer: %v", err)
		}
		u.SetProcessController(&singboxProcessController{c: c})

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- c.Start()
		}()

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Start() to enter auto-download")
		}

		// Close container synchronously while Start's download is blocked in flight;
		// Close must not deadlock on opMu, and Start must abort without spawning sing-box.
		closeDone := make(chan struct{})
		go func() {
			c.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Close deadlocked while Start held opMu during auto-download")
		}
		close(releaseCh)

		select {
		case err := <-startErrCh:
			if err == nil {
				t.Fatal("expected Start to fail after Close() during auto-download")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Start blocked after Close()")
		}
		if c.isProcessRunning() {
			t.Fatal("child sing-box process must not start after Close()")
		}
	})
}

func TestSingboxRemoveInboundRollbackRestoresUserPorts(t *testing.T) {
	runCase := func(t *testing.T, marker string, wantSub string) {
		t.Helper()
		dir := t.TempDir()
		fakeBin := writeTCPFakeSingboxScript(t, dir)
		sm, fm, um := newContainerTestDeps(t, 46000, 46050)
		if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "p1", Group: "vip"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}

		var sc SingboxConfig
		_ = sc.Decode(map[string]any{
			"binary_path":      fakeBin,
			"config_file_path": filepath.Join(dir, "sing-box.json"),
			"data_dir":         dir,
			"auto_download":    false,
		})
		c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
		if err != nil {
			t.Fatalf("NewSingboxContainer: %v", err)
		}
		defer c.Close()

		keepPort := reserveFreeTCPPort(t)
		rmPort := reserveFreeTCPPort(t)
		if err := c.FastAddInbound("keep-inb", map[string]any{
			"protocol":        "shadowsocks",
			"port":            keepPort,
			"cipher":          "2022-blake3-aes-128-gcm",
			"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
			"plugin":          "shadow-tls",
			"plugin_host":     "example.com",
			"plugin_version":  "3",
			"plugin_password": marker,
		}); err != nil {
			t.Fatalf("FastAddInbound(keep-inb): %v", err)
		}
		if err := c.FastAddInbound("removable-inb", map[string]any{
			"protocol": "shadowsocks",
			"port":     rmPort,
			"cipher":   "2022-blake3-aes-128-gcm",
			"password": "MDEyMzQ1Njc4OTAxMjM0NQ==",
		}); err != nil {
			t.Fatalf("FastAddInbound(removable-inb): %v", err)
		}
		if err := c.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = c.Stop() }()

		origBindPort, ok := um.GetUserPortByDst("alice", rmPort)
		if !ok || origBindPort == 0 {
			t.Fatal("expected alice forward port on removable-inb before remove")
		}

		err = c.RemoveInboundConfig("removable-inb")
		if err == nil || !strings.Contains(err.Error(), wantSub) {
			t.Fatalf("RemoveInboundConfig error = %v, want %q", err, wantSub)
		}
		if !c.IsRunning() {
			t.Fatal("expected container running after remove rollback")
		}
		if _, err := c.GetInboundConfig("removable-inb"); err != nil {
			t.Fatalf("expected removable-inb preserved after rollback: %v", err)
		}
		if _, ok := um.GetUserPortByDst("alice", rmPort); !ok {
			t.Fatal("expected alice forward port on removable-inb to stay/re-reconcile wired after failed RemoveInboundConfig")
		}
	}

	t.Run("preflight_check_fail_preserves_user_ports", func(t *testing.T) {
		runCase(t, "FAIL_REMOVE_CHECK_MARKER", "check failed")
	})
	t.Run("post_check_run_rollback_reconciles_user_ports", func(t *testing.T) {
		runCase(t, "FAIL_REMOVE_RUN_MARKER", "readiness")
	})
}

func TestSingboxFastAddRollbackCleansScratchCertsAndPreservesPreSupplied(t *testing.T) {
	dir := t.TempDir()
	fakeBin := writeTCPFakeSingboxScript(t, dir)
	sm, fm, um := newContainerTestDeps(t, 47000, 47050)

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	defer c.Close()

	// Seed an inbound using a generated scratch PEM so rollback of a duplicate tag or
	// failing add checks sibling preservation too.
	sharedCert := filepath.Join(c.CertScratchDir(), "shared-pem.crt")
	sharedKey := filepath.Join(c.CertScratchDir(), "shared-pem.key")
	if err := os.WriteFile(sharedCert, []byte("cert"), 0600); err != nil {
		t.Fatalf("write shared cert: %v", err)
	}
	if err := os.WriteFile(sharedKey, []byte("key"), 0600); err != nil {
		t.Fatalf("write shared key: %v", err)
	}
	p0 := reserveFreeTCPPort(t)
	if err := c.FastAddInbound("existing-tls", map[string]any{
		"protocol":    "trojan",
		"port":        p0,
		"password":    "pw0",
		"security":    "tls",
		"cert_source": "pem",
		"cert_file":   sharedCert,
		"key_file":    sharedKey,
	}); err != nil {
		t.Fatalf("FastAddInbound(existing-tls): %v", err)
	}

	// 1. Newly generated self_signed cert inside CertScratchDir must be deleted when FastAddInbound fails.
	newCert := filepath.Join(c.CertScratchDir(), "rollback-self.crt")
	newKey := filepath.Join(c.CertScratchDir(), "rollback-self.key")
	if err := os.WriteFile(newCert, []byte("new-cert"), 0600); err != nil {
		t.Fatalf("write newCert: %v", err)
	}
	if err := os.WriteFile(newKey, []byte("new-key"), 0600); err != nil {
		t.Fatalf("write newKey: %v", err)
	}
	err = c.FastAddInbound("existing-tls", map[string]any{
		"protocol":    "trojan",
		"port":        reserveFreeTCPPort(t),
		"password":    "pw-dup",
		"security":    "tls",
		"cert_source": "self_signed",
		"cert_file":   newCert,
		"key_file":    newKey,
	})
	if err == nil {
		t.Fatal("expected duplicate tag FastAddInbound error")
	}
	if _, statErr := os.Stat(newCert); !os.IsNotExist(statErr) {
		t.Fatalf("expected rolled-back scratch cert deleted, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(newKey); !os.IsNotExist(statErr) {
		t.Fatalf("expected rolled-back scratch key deleted, stat err = %v", statErr)
	}

	// 2. Shared PEM still used by existing-tls must NOT be deleted on rollback.
	if err := c.FastAddInbound("existing-tls", map[string]any{
		"protocol":    "trojan",
		"port":        reserveFreeTCPPort(t),
		"password":    "pw-dup2",
		"security":    "tls",
		"cert_source": "pem",
		"cert_file":   sharedCert,
		"key_file":    sharedKey,
	}); err == nil {
		t.Fatal("expected duplicate tag FastAddInbound error")
	}
	if _, statErr := os.Stat(sharedCert); statErr != nil {
		t.Fatalf("shared scratch cert must survive rollback: %v", statErr)
	}
	if _, statErr := os.Stat(sharedKey); statErr != nil {
		t.Fatalf("shared scratch key must survive rollback: %v", statErr)
	}

	// 3. Caller-pre-supplied cert files ("file") must NEVER be deleted on rollback,
	// even if located under DataDir or outside CertScratchDir.
	callerDir := t.TempDir()
	callerCert := filepath.Join(callerDir, "caller.crt")
	callerKey := filepath.Join(c.CertScratchDir(), "caller-in-datadir.key")
	if err := os.WriteFile(callerCert, []byte("caller-cert"), 0600); err != nil {
		t.Fatalf("write callerCert: %v", err)
	}
	if err := os.WriteFile(callerKey, []byte("caller-key"), 0600); err != nil {
		t.Fatalf("write callerKey: %v", err)
	}
	if err := c.FastAddInbound("existing-tls", map[string]any{
		"protocol":    "trojan",
		"port":        reserveFreeTCPPort(t),
		"password":    "pw-caller",
		"security":    "tls",
		"cert_source": "file",
		"cert_file":   callerCert,
		"key_file":    callerKey,
	}); err == nil {
		t.Fatal("expected duplicate tag FastAddInbound error")
	}
	if _, statErr := os.Stat(callerCert); statErr != nil {
		t.Fatalf("caller cert must survive rollback: %v", statErr)
	}
	if _, statErr := os.Stat(callerKey); statErr != nil {
		t.Fatalf("caller key must survive rollback: %v", statErr)
	}
}

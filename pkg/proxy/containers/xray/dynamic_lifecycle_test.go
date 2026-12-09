package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	errs "github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func waitXrayGoroutinesSettled(t *testing.T, baseline int) {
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

func writeFakeXrayBinaryAndConfig(t *testing.T, dir string) (binPath, cfgPath string) {
	t.Helper()
	binPath = filepath.Join(dir, "fake-xray")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo \"Xray 1.8.0-test\"\n  exit 0\nfi\nexec sleep 60\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake xray binary: %v", err)
	}
	cfgPath = filepath.Join(dir, "xray.json")
	cfgJSON := `{
  "api": {"tag": "api", "services": ["HandlerService", "LoggerService", "StatsService", "RoutingService"]},
  "outbounds": [{"protocol": "freedom", "tag": "direct"}]
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write fake xray config: %v", err)
	}
	return binPath, cfgPath
}

func TestXrayConfig_PortMethods(t *testing.T) {
	var nilCfg *ExecutorConfig
	if got := nilCfg.ManagementPorts(); got != nil {
		t.Fatalf("nil ManagementPorts = %v, want nil", got)
	}
	if got := nilCfg.FixedInboundPorts(); got != nil {
		t.Fatalf("nil FixedInboundPorts = %v, want nil", got)
	}

	cases := []struct {
		name string
		addr string
		want []uint32
	}{
		{name: "ipv4", addr: "127.0.0.1:62789", want: []uint32{62789}},
		{name: "ipv6", addr: "[::1]:35309", want: []uint32{35309}},
		{name: "hostless", addr: ":12345", want: []uint32{12345}},
		{name: "whitespace", addr: " 127.0.0.1:62789 ", want: []uint32{62789}},
		{name: "empty", addr: "", want: nil},
		{name: "missing port", addr: "127.0.0.1", want: nil},
		{name: "port zero", addr: "127.0.0.1:0", want: nil},
		{name: "port too high", addr: "127.0.0.1:65536", want: nil},
		{name: "negative port", addr: "127.0.0.1:-1", want: nil},
		{name: "non numeric", addr: "127.0.0.1:abc", want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ExecutorConfig{GRPCAPIAddress: tc.addr}
			got := cfg.ManagementPorts()
			if len(got) != len(tc.want) {
				t.Fatalf("ManagementPorts(%q) = %v, want %v", tc.addr, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("ManagementPorts(%q)[%d] = %d, want %d", tc.addr, i, got[i], tc.want[i])
				}
			}
			if fixed := cfg.FixedInboundPorts(); fixed != nil {
				t.Fatalf("FixedInboundPorts() = %v, want nil", fixed)
			}
		})
	}
}

func TestXrayLifecycle_CloseExitsForwardAndUnsubscribes(t *testing.T) {
	dir := t.TempDir()
	binPath, cfgPath := writeFakeXrayBinaryAndConfig(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	// Test nil UserManager and concurrent Close safety.
	execNil, err := NewExecutor(ExecutorConfig{
		BinaryPath:     binPath,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: "127.0.0.1:62789",
	})
	if err != nil {
		t.Fatalf("NewExecutor(nil um): %v", err)
	}
	execNil.Close()
	execNil.Close()

	// Warm up once before measuring baseline.
	warm, err := NewExecutor(ExecutorConfig{
		BinaryPath:     binPath,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: "127.0.0.1:62789",
		UserManager:    um,
	})
	if err != nil {
		t.Fatalf("warm NewExecutor: %v", err)
	}
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		exec, err := NewExecutor(ExecutorConfig{
			BinaryPath:     binPath,
			ConfigFilePath: cfgPath,
			GRPCAPIAddress: "127.0.0.1:62789",
			UserManager:    um,
		})
		if err != nil {
			t.Fatalf("iter %d NewExecutor: %v", i, err)
		}
		if exec.userMgrSubCh == nil {
			t.Fatalf("iter %d expected non-nil userMgrSubCh", i)
		}

		// Confirm events flow through forwardUserEvents before Close.
		uname := fmt.Sprintf("xray-pre-%d", i)
		if err := um.AddUser(usermanager.AddUserRequest{Username: uname, Password: "pw"}); err != nil {
			t.Fatalf("iter %d AddUser: %v", i, err)
		}
		select {
		case ev := <-exec.userEventCh:
			if ev.Username != uname {
				t.Fatalf("iter %d got unexpected username %q", i, ev.Username)
			}
		case <-time.After(time.Second):
			t.Fatalf("iter %d timed out waiting for forwarded event before Close", i)
		}

		// Close concurrently from multiple goroutines.
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				exec.Close()
			}()
		}
		wg.Wait()

		if exec.userMgrSubCh != nil {
			t.Fatalf("iter %d userMgrSubCh still non-nil after Close", i)
		}

		// Drain buffered events, then confirm UserManager no longer delivers after Unsubscribe.
		for len(exec.userEventCh) > 0 {
			<-exec.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{Username: fmt.Sprintf("xray-post-%d", i), Password: "pw"}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(exec.userEventCh) != 0 {
			t.Fatalf("iter %d received %d events after Close", i, len(exec.userEventCh))
		}
	}

	waitXrayGoroutinesSettled(t, baseline)
}

func TestXrayLifecycle_StateReflectsIsRunning(t *testing.T) {
	dir := t.TempDir()
	binPath, cfgPath := writeFakeXrayBinaryAndConfig(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	// Allocate an unused loopback port so Start's killProcessOnPort has nothing to touch.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	unusedAddr := ln.Addr().String()
	_ = ln.Close()

	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     binPath,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: unusedAddr,
		AutoDownload:   false,
		UserManager:    um,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	defer exec.Close()

	if exec.IsRunning() {
		t.Fatal("IsRunning() must be false before Start")
	}
	if got := exec.State(); got != container.ContainerStateStopped {
		t.Fatalf("State() before Start = %v, want Stopped", got)
	}

	if err := exec.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = exec.Stop() }()

	if !exec.IsRunning() {
		t.Fatal("IsRunning() must be true after Start")
	}
	if got := exec.State(); got != container.ContainerStateRunning {
		t.Fatalf("State() after Start = %v, want Running", got)
	}

	if err := exec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if exec.IsRunning() {
		t.Fatal("IsRunning() must be false after Stop")
	}
	if got := exec.State(); got != container.ContainerStateStopped {
		t.Fatalf("State() after Stop = %v, want Stopped", got)
	}
}

func TestXray_KillProcessOnPort_SkipsSelf(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		t.Fatalf("unexpected listener addr %v", ln.Addr())
	}

	// Accept one connection in background so we can prove the listener stays healthy.
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
			accepted <- struct{}{}
		}
	}()

	if err := killProcessOnPort(tcpAddr.Port); err != nil {
		t.Fatalf("killProcessOnPort returned error: %v", err)
	}

	conn, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("self listener broken after killProcessOnPort: %v", err)
	}
	_ = conn.Close()

	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("self listener did not accept connection after killProcessOnPort")
	}
}

func freeLocalGRPCAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestExecutor_BaseContainerCoherenceAndReload(t *testing.T) {
	dir := t.TempDir()
	bin, cfgPath := writeFakeXrayBinaryAndConfig(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	noUmExec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     bin,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: freeLocalGRPCAddr(t),
		AutoDownload:   false,
	})
	if err != nil {
		t.Fatalf("NewExecutor(no um): %v", err)
	}
	defer noUmExec.Close()
	if err := noUmExec.Start(); err == nil || !errs.HasCode(err, errs.ErrUserManagerRequired) {
		t.Fatalf("Start without userMgr err = %v, want ErrUserManagerRequired", err)
	}

	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     bin,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: freeLocalGRPCAddr(t),
		AutoDownload:   false,
		UserManager:    um,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	defer func() {
		_ = exec.Stop()
		exec.Close()
	}()

	if err := exec.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !exec.IsRunning() || !exec.BaseContainer.IsRunning() {
		t.Fatalf("expected IsRunning=%v BaseContainer.IsRunning=%v after Start", exec.IsRunning(), exec.BaseContainer.IsRunning())
	}
	if got := exec.State(); got != container.ContainerStateRunning {
		t.Fatalf("State() after Start = %v, want Running", got)
	}
	if got := exec.Version(); got != "Xray 1.8.0-test" {
		t.Fatalf("Version() = %q, want %q (trimmed)", got, "Xray 1.8.0-test")
	}

	// Simulate unexpected subprocess exit while BaseContainer still thinks Running.
	if err := exec.Runner.Stop(); err != nil {
		t.Fatalf("Runner.Stop: %v", err)
	}
	if exec.IsRunning() {
		t.Fatal("IsRunning() must be false after runner process exited")
	}
	if got := exec.State(); got != container.ContainerStateStopped {
		t.Fatalf("State() after runner process exit = %v, want Stopped", got)
	}

	// Reload delegates to Restart() and recovers running state & Version().
	if err := exec.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !exec.IsRunning() || exec.State() != container.ContainerStateRunning {
		t.Fatalf("expected running after Reload (isRunning=%v, state=%v)", exec.IsRunning(), exec.State())
	}
	if got := exec.Version(); got != "Xray 1.8.0-test" {
		t.Fatalf("Version() after Reload = %q, want %q", got, "Xray 1.8.0-test")
	}

	if err := exec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if exec.IsRunning() || exec.BaseContainer.IsRunning() {
		t.Fatalf("expected not running after Stop (isRunning=%v, base=%v)", exec.IsRunning(), exec.BaseContainer.IsRunning())
	}
	if got := exec.State(); got != container.ContainerStateStopped {
		t.Fatalf("State() after Stop = %v, want Stopped", got)
	}
	if got := exec.Version(); got != "" {
		t.Fatalf("Version() after Stop = %q, want empty", got)
	}
}

func TestExecutorConfig_Decode_Validation(t *testing.T) {
	t.Run("accepts numeric grpc_port and empty defaults", func(t *testing.T) {
		var cfg ExecutorConfig
		if err := cfg.Decode(map[string]any{"grpc_port": json.Number("26278")}); err != nil {
			t.Fatalf("Decode json.Number: %v", err)
		}
		if cfg.GRPCAPIAddress != "127.0.0.1:26278" {
			t.Fatalf("GRPCAPIAddress = %q, want 127.0.0.1:26278", cfg.GRPCAPIAddress)
		}

		var defCfg ExecutorConfig
		if err := defCfg.Decode(map[string]any{"binary_path": "", "config_file": "", "grpc_port": 0}); err != nil {
			t.Fatalf("Decode empty paths / zero grpc_port: %v", err)
		}
		if defCfg.BinaryPath == "" || defCfg.ConfigFilePath == "" || defCfg.GRPCAPIAddress != "127.0.0.1:62789" {
			t.Fatalf("defaults clobbered: %+v", defCfg)
		}
	})

	t.Run("rejects invalid grpc_port and paths", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  map[string]any
		}{
			{name: "grpc_port 70000", raw: map[string]any{"grpc_port": 70000}},
			{name: "grpc_port uint64 > 65535", raw: map[string]any{"grpc_port": uint64(65536)}},
			{name: "grpc_port fractional", raw: map[string]any{"grpc_port": 62789.5}},
			{name: "grpc_port string", raw: map[string]any{"grpc_port": "62789"}},
			{name: "whitespace binary_path", raw: map[string]any{"binary_path": "   "}},
			{name: "non-string binary_path", raw: map[string]any{"binary_path": 123}},
			{name: "whitespace config_file", raw: map[string]any{"config_file": "\t"}},
			{name: "non-string config_file", raw: map[string]any{"config_file": true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cfg ExecutorConfig
				if err := cfg.Decode(tc.raw); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

func TestExecutor_Restore_CleansUpTempCertFilesOnFailure(t *testing.T) {
	dir := t.TempDir()
	certTmpDir := t.TempDir()
	t.Setenv("TMPDIR", certTmpDir)

	bin, cfgPath := writeFakeXrayBinaryAndConfig(t, dir)
	sm, err := store.NewStoreManager(filepath.Join(dir, "xray.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	// Persist a self_signed TLS inbound; Restore will generate temp cert files,
	// fail on unreachable gRPC API during AddInbound, and must remove them.
	native := []byte(`{"tag":"ss-fail","protocol":"vless","port":35443,"listen":"127.0.0.1","settings":{"clients":[{"id":"11111111-1111-1111-1111-111111111111"}],"decryption":"none"},"streamSettings":{"network":"tcp","security":"tls","tlsSettings":{"serverName":"example.com","certificates":[{"certificateFile":"/old/cert.pem","keyFile":"/old/key.pem"}]}}}`)
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "ss-fail",
		ContainerType: string(contracts.ContainerXray),
		CertSource:    "self_signed",
		NativeJSON:    native,
		InboundType:   string(contracts.InboundTypeDirect),
	}); err != nil {
		t.Fatalf("InboundStore.Save: %v", err)
	}

	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     bin,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: freeLocalGRPCAddr(t),
		AutoDownload:   false,
		StoreMgr:       sm,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	defer exec.Close()

	if err := exec.Restore(context.Background()); err == nil {
		t.Fatal("expected Restore to fail when gRPC API is unreachable")
	}
	entries, err := os.ReadDir(certTmpDir)
	if err != nil {
		t.Fatalf("ReadDir(certTmpDir): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp cert files cleaned up after Restore failure, found %d leftover entries", len(entries))
	}
}

func TestExecutor_Start_RecoversCrashedSubprocess(t *testing.T) {
	dir := t.TempDir()
	bin, cfgPath := writeFakeXrayBinaryAndConfig(t, dir)
	um := usermanager.NewUserManager(nil, "test-node")

	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     bin,
		ConfigFilePath: cfgPath,
		GRPCAPIAddress: freeLocalGRPCAddr(t),
		AutoDownload:   false,
		UserManager:    um,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	defer func() {
		_ = exec.Stop()
		exec.Close()
	}()

	if err := exec.Start(); err != nil {
		t.Fatalf("initial Start: %v", err)
	}
	origPID := exec.Runner.PID()
	if origPID <= 0 {
		t.Fatalf("expected positive child PID, got %d", origPID)
	}

	// Simulate abrupt crash via SIGKILL while BaseContainer state stays Running.
	if err := syscall.Kill(origPID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL child: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for exec.IsRunning() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if exec.IsRunning() || exec.State() == container.ContainerStateRunning {
		t.Fatalf("after crash: IsRunning=%v State=%v, expected not running", exec.IsRunning(), exec.State())
	}

	// Start() must reconcile crashed BaseContainer state and launch a new process.
	if err := exec.Start(); err != nil {
		t.Fatalf("Start recovery after crash: %v", err)
	}
	if !exec.IsRunning() || exec.State() != container.ContainerStateRunning {
		t.Fatalf("after crash recovery Start: IsRunning=%v State=%v, want true/Running", exec.IsRunning(), exec.State())
	}
	if newPID := exec.Runner.PID(); newPID <= 0 || newPID == origPID {
		t.Fatalf("expected fresh child PID after recovery, got %d (old %d)", newPID, origPID)
	}
}

type unavailableOnceHandlerServer struct {
	command.UnimplementedHandlerServiceServer
	addCalls atomic.Int32
}

func (s *unavailableOnceHandlerServer) ListInbounds(ctx context.Context, req *command.ListInboundsRequest) (*command.ListInboundsResponse, error) {
	return &command.ListInboundsResponse{}, nil
}

func (s *unavailableOnceHandlerServer) AddInbound(ctx context.Context, req *command.AddInboundRequest) (*command.AddInboundResponse, error) {
	if s.addCalls.Add(1) == 1 {
		return nil, status.Error(codes.Unavailable, "temporary unavailable")
	}
	return &command.AddInboundResponse{}, nil
}

func TestXrayAPI_WaitForReady_RealProbeAndAddInboundRetry(t *testing.T) {
	// 1. Plain TCP listener (no gRPC) must fail WaitForReady.
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen raw: %v", err)
	}
	defer rawLn.Close()
	go func() {
		for {
			c, err := rawLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	if err := NewXrayAPI(rawLn.Addr().String()).WaitForReady(250 * time.Millisecond); err == nil {
		t.Fatal("WaitForReady should fail against a non-gRPC TCP listener")
	}

	// 2. Real gRPC HandlerService succeeds WaitForReady and AddInbound retries on codes.Unavailable.
	grpcLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen grpc: %v", err)
	}
	srv := grpc.NewServer()
	handler := &unavailableOnceHandlerServer{}
	command.RegisterHandlerServiceServer(srv, handler)
	go func() { _ = srv.Serve(grpcLn) }()
	defer srv.Stop()

	api := NewXrayAPI(grpcLn.Addr().String())
	if err := api.WaitForReady(2 * time.Second); err != nil {
		t.Fatalf("WaitForReady against real gRPC server failed: %v", err)
	}
	if err := api.AddInbound([]byte(`{"tag":"retry-socks","protocol":"socks","listen":"127.0.0.1","port":25100,"settings":{"auth":"noauth"}}`)); err != nil {
		t.Fatalf("AddInbound expected retry success after codes.Unavailable, got: %v", err)
	}
	if got := handler.addCalls.Load(); got != 2 {
		t.Fatalf("AddInbound attempts = %d, want 2", got)
	}
}

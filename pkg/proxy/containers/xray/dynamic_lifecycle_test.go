package xray

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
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

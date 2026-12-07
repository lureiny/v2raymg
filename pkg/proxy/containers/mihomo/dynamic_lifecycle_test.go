package mihomo

import (
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

func waitMihomoGoroutinesSettled(t *testing.T, baseline int) {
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

func testMihomoConfig(dir string) MihomoConfig {
	return MihomoConfig{
		BinaryPath:         filepath.Join(dir, "mihomo-missing"),
		ConfigFilePath:     filepath.Join(dir, "mihomo.yaml"),
		DataDir:            dir,
		ExternalController: "127.0.0.1:9090",
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}
}

func TestMihomoConfig_PortMethods(t *testing.T) {
	var nilCfg *MihomoConfig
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
		{name: "ipv4", addr: "127.0.0.1:9090", want: []uint32{9090}},
		{name: "ipv6", addr: "[::1]:19090", want: []uint32{19090}},
		{name: "hostless", addr: ":9091", want: []uint32{9091}},
		{name: "whitespace", addr: " 127.0.0.1:9090 ", want: []uint32{9090}},
		{name: "empty", addr: "", want: nil},
		{name: "missing port", addr: "127.0.0.1", want: nil},
		{name: "port zero", addr: "127.0.0.1:0", want: nil},
		{name: "port too high", addr: "127.0.0.1:65536", want: nil},
		{name: "negative port", addr: "127.0.0.1:-1", want: nil},
		{name: "non numeric", addr: "127.0.0.1:abc", want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &MihomoConfig{ExternalController: tc.addr}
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

func TestMihomoLifecycle_StartUserEventHandlerStopClose_NoLeak(t *testing.T) {
	dir := t.TempDir()
	um := usermanager.NewUserManager(nil, "node-test")

	// Nil UserManager + repeated Close must be safe.
	cNil, err := NewMihomoContainer(testMihomoConfig(dir))
	if err != nil {
		t.Fatalf("NewMihomoContainer(nil um): %v", err)
	}
	cNil.Close()
	cNil.Close()

	// Warm up once before measuring baseline.
	warm, err := NewMihomoContainer(testMihomoConfig(dir), WithUserManager(um))
	if err != nil {
		t.Fatalf("warm NewMihomoContainer: %v", err)
	}
	warm.startUserEventHandler()
	warm.startReconcileLoop()
	_ = warm.Stop()
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		c, err := NewMihomoContainer(testMihomoConfig(dir), WithUserManager(um))
		if err != nil {
			t.Fatalf("iter %d NewMihomoContainer: %v", i, err)
		}

		c.startUserEventHandler()
		c.startUserEventHandler() // idempotent
		c.startReconcileLoop()

		c.mu.RLock()
		started := c.userEventHandlerStarted
		c.mu.RUnlock()
		if !started {
			t.Fatalf("iter %d userEventHandlerStarted should be true", i)
		}

		if err := um.AddUser(usermanager.AddUserRequest{
			Username: fmt.Sprintf("mihomo-pre-%d", i),
			Password: "pw",
		}); err != nil {
			t.Fatalf("iter %d AddUser: %v", i, err)
		}

		if err := c.Stop(); err != nil {
			t.Fatalf("iter %d Stop: %v", i, err)
		}

		// Close concurrently from multiple goroutines.
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.Close()
			}()
		}
		wg.Wait()

		c.mu.RLock()
		stillStarted := c.userEventHandlerStarted
		sub := c.userMgrSubCh
		reconcileCh := c.reconcileStopCh
		c.mu.RUnlock()
		if stillStarted {
			t.Fatalf("iter %d userEventHandlerStarted should be false after Close", i)
		}
		if sub != nil {
			t.Fatalf("iter %d userMgrSubCh should be nil after Close", i)
		}
		if reconcileCh != nil {
			t.Fatalf("iter %d reconcileStopCh should be nil after Close", i)
		}

		// Drain buffered events, then confirm post-Close events are not forwarded.
		for len(c.userEventCh) > 0 {
			<-c.userEventCh
		}
		if err := um.AddUser(usermanager.AddUserRequest{
			Username: fmt.Sprintf("mihomo-post-%d", i),
			Password: "pw",
		}); err != nil {
			t.Fatalf("iter %d post-close AddUser: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if len(c.userEventCh) != 0 {
			t.Fatalf("iter %d received %d events after Close", i, len(c.userEventCh))
		}
	}

	waitMihomoGoroutinesSettled(t, baseline)
}

func TestMihomoLifecycle_FailedStartThenClose_NoLeak(t *testing.T) {
	dir := t.TempDir()
	um := usermanager.NewUserManager(nil, "node-test")

	warm, err := NewMihomoContainer(testMihomoConfig(dir), WithUserManager(um))
	if err != nil {
		t.Fatalf("warm NewMihomoContainer: %v", err)
	}
	_ = warm.Start()
	_ = warm.Stop()
	warm.Close()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 10; i++ {
		c, err := NewMihomoContainer(testMihomoConfig(dir), WithUserManager(um))
		if err != nil {
			t.Fatalf("iter %d NewMihomoContainer: %v", i, err)
		}
		if err := c.Start(); err == nil {
			t.Fatalf("iter %d expected Start to fail for missing binary", i)
		}
		if err := c.Stop(); err != nil {
			t.Fatalf("iter %d Stop: %v", i, err)
		}
		c.Close()
	}

	waitMihomoGoroutinesSettled(t, baseline)
}

package mihomo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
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

func writeFakeMihomoBinary(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "fake-mihomo")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatalf("write fake mihomo binary: %v", err)
	}
	return bin
}

func TestMihomoConfig_Decode_ControllerPortAndAuth(t *testing.T) {
	t.Run("rejects invalid controller ports and unauthenticated non-loopback", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  map[string]any
		}{
			{name: "controller port 0", cfg: map[string]any{"external_controller": "127.0.0.1:0"}},
			{name: "controller port > 65535", cfg: map[string]any{"external_controller": "127.0.0.1:70000"}},
			{name: "controller negative port", cfg: map[string]any{"external_controller": "127.0.0.1:-1"}},
			{name: "controller non-numeric port", cfg: map[string]any{"external_controller": "127.0.0.1:abc"}},
			{name: "non-loopback 0.0.0.0 without secret", cfg: map[string]any{"external_controller": "0.0.0.0:9090"}},
			{name: "non-loopback lan IP with whitespace secret", cfg: map[string]any{"external_controller": "192.168.1.10:9090", "secret": "   "}},
			{name: "non-loopback IPv6 :: without secret", cfg: map[string]any{"external_controller": "[::]:9090"}},
			{name: "empty config_file", cfg: map[string]any{"config_file": ""}},
			{name: "whitespace binary_path", cfg: map[string]any{"binary_path": "   "}},
			{name: "non-string binary_path", cfg: map[string]any{"binary_path": 123}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c MihomoConfig
				if err := c.Decode(tc.cfg); err == nil {
					t.Fatalf("expected Decode error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("accepts loopback without secret and non-loopback with secret", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  map[string]any
		}{
			{name: "127.0.0.1 without secret", cfg: map[string]any{"external_controller": "127.0.0.1:9090"}},
			{name: "localhost without secret", cfg: map[string]any{"external_controller": "localhost:9090"}},
			{name: "::1 without secret", cfg: map[string]any{"external_controller": "[::1]:9090"}},
			{name: "0.0.0.0 with secret", cfg: map[string]any{"external_controller": "0.0.0.0:9090", "secret": "strong-secret"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c MihomoConfig
				if err := c.Decode(tc.cfg); err != nil {
					t.Fatalf("unexpected error for %s: %v", tc.name, err)
				}
			})
		}
	})
}

func TestMihomoLifecycle_StopTerminatesUserHandlerAndReconcileLoop(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeMihomoBinary(t, dir)
	um := usermanager.NewUserManager(nil, "node-test")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v1.18.0"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/configs":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := testMihomoConfig(dir)
	cfg.BinaryPath = bin
	cfg.ExternalController = strings.TrimPrefix(srv.URL, "http://")

	c, err := NewMihomoContainer(cfg, WithUserManager(um))
	if err != nil {
		t.Fatalf("NewMihomoContainer: %v", err)
	}
	defer c.Close()

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	c.mu.RLock()
	handlerStarted := c.userEventHandlerStarted
	reconcileCh := c.reconcileStopCh
	c.mu.RUnlock()
	if !handlerStarted || reconcileCh == nil {
		t.Fatalf("expected handler (%v) and reconcile loop (%v) running after Start", handlerStarted, reconcileCh != nil)
	}

	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Stop() alone must terminate BOTH loops without needing Close().
	c.mu.RLock()
	stillHandler := c.userEventHandlerStarted
	stillReconcile := c.reconcileStopCh
	c.mu.RUnlock()
	c.lifecycleMu.Lock()
	sess := c.session
	c.lifecycleMu.Unlock()
	if stillHandler {
		t.Fatal("userEventHandlerStarted must be false immediately after Stop()")
	}
	if stillReconcile != nil {
		t.Fatal("reconcileStopCh must be nil immediately after Stop()")
	}
	if sess != nil {
		t.Fatal("session must be nil immediately after Stop()")
	}

	// Verify restart brings both back cleanly.
	if err := c.Start(); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	c.mu.RLock()
	restartedHandler := c.userEventHandlerStarted
	restartedReconcile := c.reconcileStopCh
	c.mu.RUnlock()
	if !restartedHandler || restartedReconcile == nil {
		t.Fatalf("expected handler (%v) and reconcile loop (%v) running on second Start", restartedHandler, restartedReconcile != nil)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestMihomoLifecycle_FailedStartCleansUpLoopsAndPreservesInbounds(t *testing.T) {
	t.Run("startProcess failure tears down handler and reconcile loop immediately", func(t *testing.T) {
		dir := t.TempDir()
		um := usermanager.NewUserManager(nil, "node-test")
		c, err := NewMihomoContainer(testMihomoConfig(dir), WithUserManager(um))
		if err != nil {
			t.Fatalf("NewMihomoContainer: %v", err)
		}
		defer c.Close()

		if err := c.Start(); err == nil {
			t.Fatal("expected Start failure for missing binary")
		}
		c.mu.RLock()
		handlerStarted := c.userEventHandlerStarted
		reconcileCh := c.reconcileStopCh
		c.mu.RUnlock()
		c.lifecycleMu.Lock()
		sess := c.session
		c.lifecycleMu.Unlock()
		if handlerStarted || reconcileCh != nil || sess != nil {
			t.Fatalf("expected loops cleaned up after Start failure: handler=%v reconcile=%v sess=%v",
				handlerStarted, reconcileCh != nil, sess != nil)
		}
	})

	t.Run("pushConfig failure in restore tears down loops and preserves existing inbounds", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeFakeMihomoBinary(t, dir)
		um := usermanager.NewUserManager(nil, "node-test")
		sm, err := store.NewStoreManager(filepath.Join(dir, "mihomo.db"), migrations.All)
		if err != nil {
			t.Fatalf("NewStoreManager: %v", err)
		}
		t.Cleanup(func() { _ = sm.Close() })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/version":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":"v1.18.0"}`))
			case r.Method == http.MethodPut && r.URL.Path == "/configs":
				http.Error(w, "rejected", http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cfg := testMihomoConfig(dir)
		cfg.BinaryPath = bin
		cfg.ExternalController = strings.TrimPrefix(srv.URL, "http://")

		c, err := NewMihomoContainer(cfg, WithUserManager(um), WithStoreMgr(sm))
		if err != nil {
			t.Fatalf("NewMihomoContainer: %v", err)
		}
		defer c.Close()

		// Pre-populate an in-memory inbound and persist a different one in DB.
		keepInb := NewMihomoInbound("keep-me", contracts.ProtocolVMess, 10011, MihomoSharedCred{UUID: "u-keep"})
		c.inboundsMu.Lock()
		c.inbounds["keep-me"] = keepInb
		c.inboundsMu.Unlock()

		dbInb := NewMihomoInbound("db-new", contracts.ProtocolTrojan, 10012, MihomoSharedCred{Password: "pw"})
		if err := c.persistInbound(dbInb); err != nil {
			t.Fatalf("persistInbound: %v", err)
		}

		if err := c.Start(); err == nil {
			t.Fatal("expected Start failure when PutConfigs fails")
		}

		c.mu.RLock()
		handlerStarted := c.userEventHandlerStarted
		reconcileCh := c.reconcileStopCh
		c.mu.RUnlock()
		if handlerStarted || reconcileCh != nil {
			t.Fatalf("expected loops cleaned up after restore pushConfig failure: handler=%v reconcile=%v",
				handlerStarted, reconcileCh != nil)
		}

		c.inboundsMu.Lock()
		_, hasKeep := c.inbounds["keep-me"]
		_, hasDB := c.inbounds["db-new"]
		c.inboundsMu.Unlock()
		if !hasKeep || hasDB {
			t.Fatalf("expected inbounds preserved on failed pushConfig (hasKeep=%v, hasDB=%v)", hasKeep, hasDB)
		}
	})
}

func TestMihomoContainer_PostCloseMutationsRejected(t *testing.T) {
	dir := t.TempDir()
	c, err := NewMihomoContainer(testMihomoConfig(dir))
	if err != nil {
		t.Fatalf("NewMihomoContainer: %v", err)
	}
	c.Close()

	if err := c.FastAddInbound("tag-1", map[string]any{"protocol": "vmess", "port": 10001}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("FastAddInbound after Close err = %v, want closed error", err)
	}
	if err := c.RemoveInboundConfig("tag-1"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("RemoveInboundConfig after Close err = %v, want closed error", err)
	}
	if err := c.SetInboundAccessTags("tag-1", []string{"vip"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("SetInboundAccessTags after Close err = %v, want closed error", err)
	}
	if err := c.pushConfig(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("pushConfig after Close err = %v, want closed error", err)
	}
}

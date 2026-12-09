package usermanager

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func TestSuspendContainerForwards_NilForwardMgrIsNoOp(t *testing.T) {
	um := NewUserManager(nil, "test-node")
	if err := um.SuspendContainerForwards(contracts.ContainerXray); err != nil {
		t.Fatalf("SuspendContainerForwards with nil forwardMgr: %v", err)
	}
	um.ResumeContainerForwards(contracts.ContainerXray)
	var nilUM *UserManager
	if err := nilUM.SuspendContainerForwards(contracts.ContainerXray); err != nil {
		t.Fatalf("SuspendContainerForwards on nil UserManager: %v", err)
	}
	nilUM.ResumeContainerForwards(contracts.ContainerXray)
}

func TestSuspendContainerForwards_PreservesPortMappingsAndReallocatesSamePort(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "suspend.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 23000,
		MaxPort: 23999,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fwdMgr.Close() })

	um, err := NewUserManagerWithStore(fwdMgr, sm, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	// Persist an inbound record to confirm SuspendContainerForwards never clears it.
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "xray-vless",
		ContainerType: string(contracts.ContainerXray),
		CertSource:    "none",
		NativeJSON:    []byte(`{"tag":"xray-vless","port":"15001"}`),
	}); err != nil {
		t.Fatalf("InboundStore.Save: %v", err)
	}

	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	// Allocate ports across two containers: xray (suspended) and mihomo (kept running).
	xrayPort, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    15001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "xray-vless",
		Protocol:      contracts.ProtocolVLess,
	})
	if err != nil {
		t.Fatalf("GetBindPort xray: %v", err)
	}
	mihomoPort, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    15002,
		ContainerType: contracts.ContainerMihomo,
		InboundTag:    "mihomo-ss",
		Protocol:      contracts.ProtocolShadowsocks,
	})
	if err != nil {
		t.Fatalf("GetBindPort mihomo: %v", err)
	}
	if xrayPort == 0 || mihomoPort == 0 || xrayPort == mihomoPort {
		t.Fatalf("unexpected ports: xray=%d mihomo=%d", xrayPort, mihomoPort)
	}

	// Suspend xray forwards only.
	if err := um.SuspendContainerForwards(contracts.ContainerXray); err != nil {
		t.Fatalf("SuspendContainerForwards: %v", err)
	}

	// Verify xray relay was stopped and removed, while mihomo relay stays active.
	if r := fwdMgr.GetRule("xray:xray-vless:alice"); r != nil {
		t.Fatalf("expected xray forward rule to be removed, got %+v", r)
	}
	if r := fwdMgr.GetRule("mihomo:mihomo-ss:alice"); r == nil {
		t.Fatal("expected mihomo forward rule to remain active")
	}

	// Verify released xray port can now be reclaimed in allocator (was released by RemoveRule).
	if err := fwdMgr.AllocateSpecificPort(xrayPort); err != nil {
		t.Fatalf("expected released xray port %d to be free in allocator: %v", xrayPort, err)
	}
	fwdMgr.ReleasePort(xrayPort)

	// Verify user.BindPorts contains only mihomoPort (xrayPort removed).
	u, err := um.GetUser("alice")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if len(u.BindPorts) != 1 || u.BindPorts[0] != mihomoPort {
		t.Fatalf("BindPorts = %v, want [%d]", u.BindPorts, mihomoPort)
	}

	// CRITICAL: PortMappings in memory AND SQLite MUST survive unchanged.
	if got, ok := um.GetUserPortByDst("alice", 15001); !ok || got != xrayPort {
		t.Fatalf("in-memory PortMappings[15001] = (%d, %v), want (%d, true)", got, ok, xrayPort)
	}
	persistedUser, err := sm.UserStore().Get("alice")
	if err != nil || persistedUser == nil {
		t.Fatalf("UserStore.Get: user=%v err=%v", persistedUser, err)
	}
	if got := persistedUser.PortMappings[15001]; got != xrayPort {
		t.Fatalf("persisted PortMappings[15001] = %d, want %d", got, xrayPort)
	}
	// Persisted inbound must also survive.
	inbRec, err := sm.InboundStore().Get("xray-vless")
	if err != nil || inbRec == nil {
		t.Fatalf("expected persisted inbound xray-vless to survive, got rec=%v err=%v", inbRec, err)
	}

	// While suspended, GetBindPort for xray MUST fail without leaking rules,
	// while other containers (mihomo) remain unaffected.
	if _, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    15001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "xray-vless",
		Protocol:      contracts.ProtocolVLess,
	}); err == nil {
		t.Fatal("expected GetBindPort on suspended xray to be rejected")
	}
	if r := fwdMgr.GetRule("xray:xray-vless:alice"); r != nil {
		t.Fatalf("expected no leaked xray rule after rejected GetBindPort, got %+v", r)
	}

	// Re-enabling xray calls ResumeContainerForwards, then GetBindPort must re-allocate the exact same preferred port.
	um.ResumeContainerForwards(contracts.ContainerXray)
	reallocatedPort, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    15001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "xray-vless",
		Protocol:      contracts.ProtocolVLess,
	})
	if err != nil {
		t.Fatalf("GetBindPort after resume: %v", err)
	}
	if reallocatedPort != xrayPort {
		t.Fatalf("reallocated port = %d, want exact preferred port %d", reallocatedPort, xrayPort)
	}
	if r := fwdMgr.GetRule("xray:xray-vless:alice"); r == nil || r.ListenPort != xrayPort {
		t.Fatalf("expected recreated rule on %d, got %+v", xrayPort, r)
	}
	u, err = um.GetUser("alice")
	if err != nil {
		t.Fatalf("GetUser after resume: %v", err)
	}
	if len(u.BindPorts) != 2 {
		t.Fatalf("expected 2 BindPorts after re-allocation, got %v", u.BindPorts)
	}
}

type hookForwardMgr struct {
	*forward.DefaultForwardManager
	onAddRule func(rule forward.ForwardRule, created *forward.ForwardRule)
}

func (h *hookForwardMgr) AddRule(rule forward.ForwardRule) (*forward.ForwardRule, error) {
	created, err := h.DefaultForwardManager.AddRule(rule)
	if err == nil && h.onAddRule != nil {
		h.onAddRule(rule, created)
	}
	return created, err
}

func TestSuspendContainerForwards_RejectsAndCleansUpGetBindPortAndRotate(t *testing.T) {
	t.Run("GetBindPort and RotateUserPortForInbound reject suspended container including alias and resume restores", func(t *testing.T) {
		fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
			MinPort: 23100,
			MaxPort: 23199,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		t.Cleanup(func() { _ = fwdMgr.Close() })

		um := NewUserManager(fwdMgr, "test-node")
		if err := um.AddUser(AddUserRequest{Username: "bob", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}

		hyPort, err := um.GetBindPort(GetBindPortRequest{
			Username:      "bob",
			TargetPort:    15101,
			ContainerType: contracts.ContainerHysteria,
			InboundTag:    "hysteria-default",
			Protocol:      contracts.ProtocolHysteria2,
		})
		if err != nil {
			t.Fatalf("GetBindPort hysteria: %v", err)
		}
		if hyPort == 0 {
			t.Fatal("expected non-zero port")
		}

		if err := um.SuspendContainerForwards("hysteria2"); err != nil {
			t.Fatalf("SuspendContainerForwards: %v", err)
		}

		// GetBindPort rejected for both "hysteria" and "hysteria2".
		for _, ct := range []contracts.ContainerType{contracts.ContainerHysteria, "hysteria2", " HYSTERIA "} {
			if _, err := um.GetBindPort(GetBindPortRequest{
				Username:      "bob",
				TargetPort:    15101,
				ContainerType: ct,
				InboundTag:    "hysteria-default",
				Protocol:      contracts.ProtocolHysteria2,
			}); err == nil {
				t.Fatalf("expected GetBindPort(%q) to reject suspended container", ct)
			}
		}

		// RotateUserPortForInbound rejected while suspended.
		if _, err := um.RotateUserPortForInbound("bob", contracts.ContainerHysteria, "hysteria-default", 0); err == nil {
			t.Fatal("expected RotateUserPortForInbound to reject suspended container")
		}
		if rules := fwdMgr.GetAllRules(); len(rules) != 0 {
			t.Fatalf("expected 0 leaked forward rules while suspended, got %+v", rules)
		}

		// Resume via alias restores GetBindPort and RotateUserPortForInbound.
		um.ResumeContainerForwards("HYSTERIA2")
		restoredPort, err := um.GetBindPort(GetBindPortRequest{
			Username:      "bob",
			TargetPort:    15101,
			ContainerType: contracts.ContainerHysteria,
			InboundTag:    "hysteria-default",
			Protocol:      contracts.ProtocolHysteria2,
		})
		if err != nil {
			t.Fatalf("GetBindPort after resume: %v", err)
		}
		if restoredPort != hyPort {
			t.Fatalf("restoredPort = %d, want %d", restoredPort, hyPort)
		}

		rotatedPort, err := um.RotateUserPortForInbound("bob", contracts.ContainerHysteria, "hysteria-default", 0)
		if err != nil {
			t.Fatalf("RotateUserPortForInbound after resume: %v", err)
		}
		if rotatedPort == 0 || rotatedPort == restoredPort {
			t.Fatalf("expected new rotated port != %d, got %d", restoredPort, rotatedPort)
		}
		if rules := fwdMgr.GetAllRules(); len(rules) != 1 || rules[0].ListenPort != rotatedPort {
			t.Fatalf("unexpected rules after resume+rotate: %+v", rules)
		}
	})

	t.Run("mid-flight suspension during RotateUserPortForInbound Step 4 cleans up final rule without leak", func(t *testing.T) {
		baseFM, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
			MinPort: 23200,
			MaxPort: 23299,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		t.Cleanup(func() { _ = baseFM.Close() })

		var um *UserManager
		hookFM := &hookForwardMgr{DefaultForwardManager: baseFM}

		um = NewUserManager(hookFM, "test-node")
		if err := um.AddUser(AddUserRequest{Username: "carol", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}
		if _, err := um.GetBindPort(GetBindPortRequest{
			Username:      "carol",
			TargetPort:    15201,
			ContainerType: contracts.ContainerXray,
			InboundTag:    "xray-in",
			Protocol:      contracts.ProtocolVLess,
		}); err != nil {
			t.Fatalf("GetBindPort: %v", err)
		}

		var once sync.Once
		hookFM.onAddRule = func(rule forward.ForwardRule, _ *forward.ForwardRule) {
			if rule.InboundTag == "xray-in" {
				once.Do(func() {
					// Mark suspended without re-entering m.mu (because Rotate Step 4 does not hold m.mu,
					// calling SuspendContainerForwards directly in a goroutine or setContainerSuspended works;
					// calling SuspendContainerForwards synchronously here mirrors concurrent DisableContainer!).
					_ = um.SuspendContainerForwards(contracts.ContainerXray)
				})
			}
		}

		if _, err := um.RotateUserPortForInbound("carol", contracts.ContainerXray, "xray-in", 0); err == nil {
			t.Fatal("expected RotateUserPortForInbound to fail when container suspended mid-rotation")
		}
		if rules := baseFM.GetAllRules(); len(rules) != 0 {
			t.Fatalf("expected 0 orphan rules after mid-flight suspension, got %+v", rules)
		}
		u, err := um.GetUser("carol")
		if err != nil {
			t.Fatalf("GetUser: %v", err)
		}
		if len(u.BindPorts) != 0 {
			t.Fatalf("expected BindPorts cleared after aborted rotation, got %v", u.BindPorts)
		}
	})

	t.Run("mid-flight suspension during GetBindPort AddRule cleans up created rule without leak", func(t *testing.T) {
		baseFM, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
			MinPort: 23300,
			MaxPort: 23399,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		t.Cleanup(func() { _ = baseFM.Close() })

		var um *UserManager
		hookFM := &hookForwardMgr{DefaultForwardManager: baseFM}
		um = NewUserManager(hookFM, "test-node")
		if err := um.AddUser(AddUserRequest{Username: "dave", Password: "pw"}); err != nil {
			t.Fatalf("AddUser: %v", err)
		}

		// Simulate SuspendContainerForwards setting the suspended flag while GetBindPort is inside AddRule
		// (GetBindPort holds m.mu across AddRule, and SuspendContainerForwards marks suspended BEFORE m.mu.Lock()).
		hookFM.onAddRule = func(rule forward.ForwardRule, _ *forward.ForwardRule) {
			um.setContainerSuspended(rule.ContainerType, true)
		}

		if _, err := um.GetBindPort(GetBindPortRequest{
			Username:      "dave",
			TargetPort:    15301,
			ContainerType: contracts.ContainerXray,
			InboundTag:    "xray-in",
			Protocol:      contracts.ProtocolVLess,
		}); err == nil {
			t.Fatal("expected GetBindPort to fail when container becomes suspended during AddRule")
		}
		if rules := baseFM.GetAllRules(); len(rules) != 0 {
			t.Fatalf("expected 0 leaked rules after mid-AddRule suspension, got %+v", rules)
		}
		u, err := um.GetUser("dave")
		if err != nil {
			t.Fatalf("GetUser: %v", err)
		}
		if len(u.BindPorts) != 0 {
			t.Fatalf("expected BindPorts empty, got %v", u.BindPorts)
		}
	})
}

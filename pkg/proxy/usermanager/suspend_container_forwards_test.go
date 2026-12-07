package usermanager

import (
	"path/filepath"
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
	var nilUM *UserManager
	if err := nilUM.SuspendContainerForwards(contracts.ContainerXray); err != nil {
		t.Fatalf("SuspendContainerForwards on nil UserManager: %v", err)
	}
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

	// Re-enabling xray and calling GetBindPort must re-allocate the exact same preferred port.
	reallocatedPort, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    15001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "xray-vless",
		Protocol:      contracts.ProtocolVLess,
	})
	if err != nil {
		t.Fatalf("GetBindPort after suspend: %v", err)
	}
	if reallocatedPort != xrayPort {
		t.Fatalf("reallocated port = %d, want exact preferred port %d", reallocatedPort, xrayPort)
	}
	if r := fwdMgr.GetRule("xray:xray-vless:alice"); r == nil || r.ListenPort != xrayPort {
		t.Fatalf("expected recreated rule on %d, got %+v", xrayPort, r)
	}
	if len(u.BindPorts) != 2 {
		t.Fatalf("expected 2 BindPorts after re-allocation, got %v", u.BindPorts)
	}
}

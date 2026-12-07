package cmd

import (
	"context"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/store"
)

type bootRelayMockContainer struct {
	*mockBootEnableContainer
	targetPort uint32
}

func (c *bootRelayMockContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	return &container.RelayTargetSpec{
		ContainerType: c.kind,
		InboundTag:    inboundTag,
		Protocol:      contracts.ProtocolVLess,
		TargetPort:    c.targetPort,
		Network:       "tcp",
	}, nil
}

func (c *bootRelayMockContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, authToken, remark string) (string, error) {
	return "vless://uuid@" + host + ":1234", nil
}

type bootRelayMockFactory struct {
	kind       contracts.ContainerType
	targetPort uint32
}

func (f *bootRelayMockFactory) NewConfigObj() container.ContainerConfig {
	return &mockDeclaratorConfig{}
}

func (f *bootRelayMockFactory) New(_ container.BuildOptions) (container.Container, error) {
	return &bootRelayMockContainer{
		mockBootEnableContainer: &mockBootEnableContainer{kind: f.kind},
		targetPort:              f.targetPort,
	}, nil
}

func TestBootSequence_PreClaimAndRestoreChainRelayPorts(t *testing.T) {
	const ctMock contracts.ContainerType = "boot-relay-mock"
	container.RegisterFactory(ctMock, &bootRelayMockFactory{kind: ctMock, targetPort: 29443})

	sm := newTestStore(t)
	// Seed one persisted chain relay inside the tight forward pool [25100, 25101].
	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "boot-relay-1",
		ContainerType: string(ctMock),
		InboundTag:    "direct-in",
		BindPort:      25100,
		Network:       "tcp",
	}); err != nil {
		t.Fatalf("Create chain relay: %v", err)
	}

	fm := newTestForwardManager(t, 25100, 25101)
	cfg := &appconfig.AppConfig{}
	cfg.Containers.Containers = []container.ContainerEntry{
		{Type: ctMock, Enabled: true, Config: map[string]any{"fixed_port": 25110}},
	}

	// Follow cmd/server.go boot order:
	// 1. preClaimPersistedInboundPorts
	preClaimPersistedInboundPorts(sm, fm, cfg)
	// 2. ContainerMgr + chainRelayMgr + SetRelayLifecycleHook + PreClaimPersistedPorts BEFORE LoadFromConfig
	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
	crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
	cm.SetRelayLifecycleHook(crm)
	if err := crm.PreClaimPersistedPorts(); err != nil {
		t.Fatalf("PreClaimPersistedPorts: %v", err)
	}
	if err := cm.LoadFromConfig(cfg.Containers); err != nil {
		t.Fatalf("LoadFromConfig: %v", err)
	}

	// Simulate user forward port allocation during startup: 25100 must NOT be stolen.
	allocated, err := fm.AllocatePort()
	if err != nil {
		t.Fatalf("AllocatePort: %v", err)
	}
	if allocated == 25100 {
		t.Fatal("user forward allocation stole pre-claimed relay port 25100")
	}

	// StartAll + RestoreAll rebinds the relay onto its exact persisted BindPort 25100.
	if err := cm.StartAll(context.Background()); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	t.Cleanup(func() { _ = cm.StopAll() })
	if err := crm.RestoreAll(); err != nil {
		t.Fatalf("RestoreAll: %v", err)
	}

	rules := fm.GetRulesByUser(chainrelay.RelayUsername("boot-relay-1"))
	if len(rules) != 1 || rules[0].ListenPort != 25100 {
		t.Fatalf("expected restored relay rule on exact port 25100, got %+v", rules)
	}
	_ = forward.NetworkTCP
}

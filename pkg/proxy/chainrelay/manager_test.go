package chainrelay_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

type relayTestConfig struct{}

func (c *relayTestConfig) Decode(map[string]any) error { return nil }

type relayTestContainer struct {
	*container.BaseContainer
	targets    map[string]*container.RelayTargetSpec
	resolveErr map[string]error
	buildErr   error
}

func newRelayTestContainer(ct contracts.ContainerType) *relayTestContainer {
	rc := &relayTestContainer{
		targets:    make(map[string]*container.RelayTargetSpec),
		resolveErr: make(map[string]error),
	}
	rc.BaseContainer = container.NewBaseContainer(ct, rc)
	return rc
}

func (c *relayTestContainer) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (c *relayTestContainer) Init(any) error     { return nil }
func (c *relayTestContainer) Reload() error      { return nil }
func (c *relayTestContainer) Version() string    { return "1.0.0" }
func (c *relayTestContainer) ConfigFile() string { return "" }
func (c *relayTestContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *relayTestContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *relayTestContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *relayTestContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *relayTestContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *relayTestContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *relayTestContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

func (c *relayTestContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if err, ok := c.resolveErr[inboundTag]; ok {
		return nil, err
	}
	spec, ok := c.targets[inboundTag]
	if !ok {
		return nil, fmt.Errorf("inbound %q not found", inboundTag)
	}
	cp := *spec
	return &cp, nil
}

func (c *relayTestContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, authToken, remark string) (string, error) {
	if c.buildErr != nil {
		return "", c.buildErr
	}
	spec, ok := c.targets[inboundTag]
	if !ok {
		return "", fmt.Errorf("inbound %q not found", inboundTag)
	}
	switch spec.Protocol {
	case contracts.ProtocolHysteria2:
		return fmt.Sprintf("hy2://%s@%s:%d?sni=edge.example.com#%s", authToken, host, bindPort, remark), nil
	case contracts.ProtocolSnell:
		return fmt.Sprintf("snell://%s@%s:%d?version=5#%s", authToken, host, bindPort, remark), nil
	default:
		return fmt.Sprintf("vless://%s@%s:%d?security=none#%s", authToken, host, bindPort, remark), nil
	}
}

type nonProviderContainer struct {
	*container.BaseContainer
}

func newNonProviderContainer(ct contracts.ContainerType) *nonProviderContainer {
	c := &nonProviderContainer{}
	c.BaseContainer = container.NewBaseContainer(ct, c)
	return c
}

func (c *nonProviderContainer) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (c *nonProviderContainer) Init(any) error     { return nil }
func (c *nonProviderContainer) Reload() error      { return nil }
func (c *nonProviderContainer) Version() string    { return "1.0.0" }
func (c *nonProviderContainer) ConfigFile() string { return "" }
func (c *nonProviderContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *nonProviderContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *nonProviderContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *nonProviderContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *nonProviderContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *nonProviderContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *nonProviderContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

type relayTestFactory struct {
	newFn func() container.Container
}

func (f *relayTestFactory) NewConfigObj() container.ContainerConfig { return &relayTestConfig{} }
func (f *relayTestFactory) New(container.BuildOptions) (container.Container, error) {
	return f.newFn(), nil
}

func newTestEnv(t *testing.T, minPort, maxPort uint32) (*store.StoreManager, *forward.DefaultForwardManager, *container.ContainerMgr, *chainrelay.Manager) {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "chainrelay.db"), migrations.All)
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

	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
	mgr := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, nil)
	cm.SetRelayLifecycleHook(mgr)
	return sm, fm, cm, mgr
}

func TestManager_ProvisionRevokeAndList(t *testing.T) {
	const ct contracts.ContainerType = "hysteria"
	sm, fm, cm, mgr := newTestEnv(t, 28100, 28150)

	hy := newRelayTestContainer(ct)
	hy.targets["hysteria-default"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "hysteria-default",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     29443,
		Network:        "udp",
		NeedsAuthToken: true,
	}
	cm.SetForTest(ct, hy)

	res, err := mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType:    "HYSTERIA2", // tests normalization
		InboundTag:       "hysteria-default",
		Host:             "203.0.113.10",
		Remark:           "HK-Exit",
		SourceNodeID:     "src-uuid",
		SourceNodeName:   "tokyo-entry",
		SourceInboundTag: "chain-hk",
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if res.RelayID == "" || res.BindPort < 28100 || res.BindPort > 28150 {
		t.Fatalf("unexpected ProvisionResult: %+v", res)
	}
	if res.ContainerType != ct || res.Protocol != contracts.ProtocolHysteria2 || res.Network != "udp" {
		t.Fatalf("unexpected metadata in ProvisionResult: %+v", res)
	}
	if !strings.HasPrefix(res.OutboundURI, "hy2://") || !strings.Contains(res.OutboundURI, fmt.Sprintf("203.0.113.10:%d", res.BindPort)) {
		t.Fatalf("unexpected OutboundURI: %q", res.OutboundURI)
	}
	if res.Record == nil || res.Record.AuthToken == "" {
		t.Fatalf("expected non-empty minted AuthToken in Record: %+v", res.Record)
	}

	// Active ForwardRule exists with __relay:<relayID> username and normalized container.
	rules := fm.GetRulesByUser(chainrelay.RelayUsername(res.RelayID))
	if len(rules) != 1 {
		t.Fatalf("expected 1 forward rule, got %d", len(rules))
	}
	if rules[0].ListenPort != res.BindPort || rules[0].TargetAddr != "127.0.0.1:29443" || rules[0].Network != "udp" {
		t.Fatalf("unexpected forward rule: %+v", rules[0])
	}

	// Port is held by ForwardManager.
	if err := fm.AllocateSpecificPort(res.BindPort); err == nil {
		t.Fatalf("expected bind port %d to be allocated", res.BindPort)
	}

	// ListByInbound returns persisted record.
	list, err := mgr.ListByInbound("hysteria2", "hysteria-default")
	if err != nil {
		t.Fatalf("ListByInbound: %v", err)
	}
	if len(list) != 1 || list[0].RelayID != res.RelayID {
		t.Fatalf("ListByInbound = %+v", list)
	}

	// ValidateAuthToken accepts valid token and rejects wrong token/container/tag.
	gotID, ok := mgr.ValidateAuthToken("HYSTERIA2", "hysteria-default", res.Record.AuthToken)
	if !ok || gotID != res.RelayID {
		t.Fatalf("ValidateAuthToken = (%q, %v), want (%q, true)", gotID, ok, res.RelayID)
	}
	if _, ok := mgr.ValidateAuthToken(ct, "hysteria-default", "wrong-token"); ok {
		t.Fatal("ValidateAuthToken should reject wrong token")
	}
	if _, ok := mgr.ValidateAuthToken(ct, "other-tag", res.Record.AuthToken); ok {
		t.Fatal("ValidateAuthToken should reject wrong inbound tag")
	}
	if _, ok := mgr.ValidateAuthToken(contracts.ContainerSnell, "hysteria-default", res.Record.AuthToken); ok {
		t.Fatal("ValidateAuthToken should reject wrong container")
	}

	// Revoke cleans up ForwardRule, store, authTokens, and releases port.
	if err := mgr.Revoke(res.RelayID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := fm.GetRulesByUser(chainrelay.RelayUsername(res.RelayID)); len(got) != 0 {
		t.Fatalf("expected 0 rules after Revoke, got %d", len(got))
	}
	if rec, err := sm.ChainRelayStore().Get(res.RelayID); err != nil || rec != nil {
		t.Fatalf("expected nil store record after Revoke, got (%+v, %v)", rec, err)
	}
	if _, ok := mgr.ValidateAuthToken(ct, "hysteria-default", res.Record.AuthToken); ok {
		t.Fatal("ValidateAuthToken must fail after Revoke")
	}
	if err := fm.AllocateSpecificPort(res.BindPort); err != nil {
		t.Fatalf("expected port %d to be released after Revoke: %v", res.BindPort, err)
	}
	fm.ReleasePort(res.BindPort)

	// Revoke is idempotent.
	if err := mgr.Revoke(res.RelayID); err != nil {
		t.Fatalf("second Revoke should be idempotent: %v", err)
	}
	if err := mgr.Revoke("non-existent-relay-id"); err != nil {
		t.Fatalf("Revoke non-existent should be idempotent: %v", err)
	}
}

func TestManager_ProvisionRejectionsAndRollback(t *testing.T) {
	const ct contracts.ContainerType = "cr-test-reject"
	sm, fm, cm, mgr := newTestEnv(t, 28160, 28170)

	// Validation errors.
	if _, err := mgr.Provision(chainrelay.ProvisionRequest{InboundTag: "in1", Host: "1.2.3.4"}); err == nil {
		t.Fatal("expected error for empty ContainerType")
	}
	if _, err := mgr.Provision(chainrelay.ProvisionRequest{ContainerType: string(ct), Host: "1.2.3.4"}); err == nil {
		t.Fatal("expected error for empty InboundTag")
	}
	if _, err := mgr.Provision(chainrelay.ProvisionRequest{ContainerType: string(ct), InboundTag: "in1"}); err == nil {
		t.Fatal("expected error for empty Host")
	}

	// Nesting / chain inbound rejection from ResolveRelayTarget.
	rc := newRelayTestContainer(ct)
	rc.resolveErr["chain-nested"] = errors.New("cannot relay a chain inbound (nesting disallowed)")
	rc.targets["bad-build"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "bad-build",
		Protocol:       contracts.ProtocolVLess,
		TargetPort:     29500,
		Network:        "tcp",
		NeedsAuthToken: false,
	}
	cm.SetForTest(ct, rc)

	if _, err := mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "chain-nested",
		Host:          "203.0.113.10",
	}); err == nil || !strings.Contains(err.Error(), "nesting") {
		t.Fatalf("expected nesting rejection error, got %v", err)
	}

	// BuildRelayURI error must roll back ForwardRule and persist nothing.
	rc.buildErr = errors.New("build URI failed")
	if _, err := mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "bad-build",
		Host:          "203.0.113.10",
	}); err == nil {
		t.Fatal("expected BuildRelayURI failure")
	}
	if len(fm.GetAllRules()) != 0 {
		t.Fatalf("expected 0 forward rules after BuildRelayURI rollback, got %d", len(fm.GetAllRules()))
	}
	if list, err := sm.ChainRelayStore().List(); err != nil || len(list) != 0 {
		t.Fatalf("expected 0 persisted relays after rollback, got (%+v, %v)", list, err)
	}

	// Container without ChainRelayEndpointProvider is rejected cleanly.
	const nonProvCT contracts.ContainerType = "cr-non-provider"
	cm.SetForTest(nonProvCT, newNonProviderContainer(nonProvCT))
	if _, err := mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(nonProvCT),
		InboundTag:    "in1",
		Host:          "203.0.113.10",
	}); err == nil {
		t.Fatal("expected error for container without ChainRelayEndpointProvider")
	}
}

func TestManager_RevokeByInbound(t *testing.T) {
	const ct contracts.ContainerType = "cr-test-inbound"
	_, fm, cm, mgr := newTestEnv(t, 28180, 28199)

	rc := newRelayTestContainer(ct)
	rc.targets["in-a"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "in-a",
		Protocol:       contracts.ProtocolSnell,
		TargetPort:     29601,
		Network:        "tcp",
		NeedsAuthToken: true,
	}
	rc.targets["in-b"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "in-b",
		Protocol:       contracts.ProtocolSnell,
		TargetPort:     29602,
		Network:        "tcp",
		NeedsAuthToken: true,
	}
	cm.SetForTest(ct, rc)

	r1, err := mgr.Provision(chainrelay.ProvisionRequest{ContainerType: string(ct), InboundTag: "in-a", Host: "198.51.100.1"})
	if err != nil {
		t.Fatalf("Provision r1: %v", err)
	}
	r2, err := mgr.Provision(chainrelay.ProvisionRequest{ContainerType: string(ct), InboundTag: "in-a", Host: "198.51.100.1"})
	if err != nil {
		t.Fatalf("Provision r2: %v", err)
	}
	r3, err := mgr.Provision(chainrelay.ProvisionRequest{ContainerType: string(ct), InboundTag: "in-b", Host: "198.51.100.1"})
	if err != nil {
		t.Fatalf("Provision r3: %v", err)
	}

	if err := mgr.RevokeByInbound(ct, "in-a"); err != nil {
		t.Fatalf("RevokeByInbound: %v", err)
	}

	if listA, err := mgr.ListByInbound(ct, "in-a"); err != nil || len(listA) != 0 {
		t.Fatalf("expected 0 relays for in-a after RevokeByInbound, got (%+v, %v)", listA, err)
	}
	if listB, err := mgr.ListByInbound(ct, "in-b"); err != nil || len(listB) != 1 || listB[0].RelayID != r3.RelayID {
		t.Fatalf("expected r3 for in-b to remain, got (%+v, %v)", listB, err)
	}
	if len(fm.GetRulesByUser(chainrelay.RelayUsername(r1.RelayID))) != 0 || len(fm.GetRulesByUser(chainrelay.RelayUsername(r2.RelayID))) != 0 {
		t.Fatal("expected r1/r2 forward rules to be removed")
	}
	if len(fm.GetRulesByUser(chainrelay.RelayUsername(r3.RelayID))) != 1 {
		t.Fatal("expected r3 forward rule to remain active")
	}
}

func TestManager_PreClaimRestoreAllSuspendAndReEnableExactPort(t *testing.T) {
	const ct contracts.ContainerType = "cr-test-lifecycle"
	const ctOther contracts.ContainerType = "cr-test-other"

	// Narrow port range [28200, 28204] to verify PreClaim and Suspend protect BindPort from theft!
	sm1, fm1, cm1, mgr1 := newTestEnv(t, 28200, 28204)
	dsn := filepath.Join(t.TempDir(), "restart.db")
	_ = sm1.Close()

	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	defer sm.Close()

	rc1 := newRelayTestContainer(ct)
	rc1.targets["edge-in"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "edge-in",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     29701,
		Network:        "udp",
		NeedsAuthToken: true,
	}
	cm1 = container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm1})
	mgr1 = chainrelay.NewManager(sm.ChainRelayStore(), fm1, cm1, nil)
	cm1.SetForTest(ct, rc1)

	prov, err := mgr1.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "edge-in",
		Host:          "203.0.113.55",
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	pinnedPort := prov.BindPort
	authToken := prov.Record.AuthToken

	// Close the old process's ForwardManager so its UDP listener on pinnedPort
	// is released before simulating a restart with fm2.
	if err := fm1.Close(); err != nil {
		t.Fatalf("fm1.Close: %v", err)
	}

	// Simulate process restart with a fresh ForwardManager, ContainerMgr, and chainrelay.Manager.
	fm2, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 28200,
		MaxPort: 28204,
	})
	if err != nil {
		t.Fatalf("fm2: %v", err)
	}
	defer fm2.Close()

	rc2 := newRelayTestContainer(ct)
	rc2.targets["edge-in"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "edge-in",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     29701,
		Network:        "udp",
		NeedsAuthToken: true,
	}
	container.RegisterFactory(ct, &relayTestFactory{newFn: func() container.Container { return rc2 }})

	cm2 := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm2})
	mgr2 := chainrelay.NewManager(sm.ChainRelayStore(), fm2, cm2, nil)
	cm2.SetRelayLifecycleHook(mgr2)

	// 1. PreClaimPersistedPorts claims pinnedPort and populates authTokens cache.
	if err := mgr2.PreClaimPersistedPorts(); err != nil {
		t.Fatalf("PreClaimPersistedPorts: %v", err)
	}
	if err := fm2.AllocateSpecificPort(pinnedPort); err == nil {
		t.Fatalf("expected pinnedPort %d to be pre-claimed", pinnedPort)
	}
	if gotID, ok := mgr2.ValidateAuthToken(ct, "edge-in", authToken); !ok || gotID != prov.RelayID {
		t.Fatalf("ValidateAuthToken after PreClaim = (%q, %v), want (%q, true)", gotID, ok, prov.RelayID)
	}

	// Fill remaining ports in [28200, 28204] via other allocations; pinnedPort must never be handed out.
	for i := 0; i < 4; i++ {
		r, err := fm2.AddRule(forward.ForwardRule{
			Username:      fmt.Sprintf("user-%d", i),
			ContainerType: ctOther,
			InboundTag:    "other-in",
			TargetAddr:    "127.0.0.1:29799",
		})
		if err != nil {
			t.Fatalf("AddRule user-%d: %v", i, err)
		}
		if r.ListenPort == pinnedPort {
			t.Fatalf("user-%d stole pre-claimed pinnedPort %d", i, pinnedPort)
		}
	}

	// RestoreAll skips disabled/unloaded containers without error, keeping pinnedPort protected.
	if err := mgr2.RestoreAll(); err != nil {
		t.Fatalf("RestoreAll with unloaded container: %v", err)
	}
	if err := fm2.AllocateSpecificPort(pinnedPort); err == nil {
		t.Fatalf("pinnedPort %d should still be pre-claimed while container is not loaded", pinnedPort)
	}

	// 2. EnableContainer triggers RestoreContainerRelaysWithContainer -> releases preClaimed and binds exact pinnedPort!
	if _, err := cm2.EnableContainer(context.Background(), string(ct), nil); err != nil {
		t.Fatalf("EnableContainer: %v", err)
	}
	activeRules := fm2.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID))
	if len(activeRules) != 1 || activeRules[0].ListenPort != pinnedPort {
		t.Fatalf("expected relay rebound on exact pinnedPort %d after EnableContainer, got %+v", pinnedPort, activeRules)
	}

	// Calling RestoreAll again is idempotent (rule already exists -> skips).
	if err := mgr2.RestoreAll(); err != nil {
		t.Fatalf("RestoreAll idempotent: %v", err)
	}

	// 3. DisableContainer triggers SuspendContainerRelays -> removes active rule AND keeps pinnedPort claimed!
	if _, err := cm2.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("DisableContainer: %v", err)
	}
	if got := fm2.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)); len(got) != 0 {
		t.Fatalf("expected 0 active rules after DisableContainer, got %d", len(got))
	}
	if err := fm2.AllocateSpecificPort(pinnedPort); err == nil {
		t.Fatalf("expected pinnedPort %d to stay claimed while container is disabled", pinnedPort)
	}

	// 4. Re-enable binds the exact same pinnedPort again!
	if _, err := cm2.EnableContainer(context.Background(), string(ct), nil); err != nil {
		t.Fatalf("re-EnableContainer: %v", err)
	}
	activeRules = fm2.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID))
	if len(activeRules) != 1 || activeRules[0].ListenPort != pinnedPort {
		t.Fatalf("expected relay rebound on exact pinnedPort %d after re-enable, got %+v", pinnedPort, activeRules)
	}

	// 5. Disable then Revoke releases the preClaimed port back to the pool.
	if _, err := cm2.DisableContainer(context.Background(), string(ct)); err != nil {
		t.Fatalf("DisableContainer before Revoke: %v", err)
	}
	if err := mgr2.Revoke(prov.RelayID); err != nil {
		t.Fatalf("Revoke while suspended: %v", err)
	}
	if err := fm2.AllocateSpecificPort(pinnedPort); err != nil {
		t.Fatalf("expected pinnedPort %d to be released after Revoke while suspended: %v", pinnedPort, err)
	}
}

func TestManager_RestoreLogsAndContinuesOnAddRuleOrResolveFailure(t *testing.T) {
	const ct contracts.ContainerType = "cr-test-resilient"
	sm, fm, cm, mgr := newTestEnv(t, 28220, 28230)

	// Persist two relays directly: one with missing target inbound, one valid.
	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "relay-missing-target",
		ContainerType: string(ct),
		InboundTag:    "gone-inbound",
		BindPort:      28221,
		Network:       "tcp",
	}); err != nil {
		t.Fatalf("Create missing-target relay: %v", err)
	}
	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "relay-port-conflict",
		ContainerType: string(ct),
		InboundTag:    "good-inbound",
		BindPort:      28222,
		Network:       "tcp",
	}); err != nil {
		t.Fatalf("Create conflict relay: %v", err)
	}
	if err := sm.ChainRelayStore().Create(&store.ChainRelayRecord{
		RelayID:       "relay-ok",
		ContainerType: string(ct),
		InboundTag:    "good-inbound",
		BindPort:      28223,
		Network:       "tcp",
		AuthToken:     "tok-ok",
	}); err != nil {
		t.Fatalf("Create ok relay: %v", err)
	}

	// Pre-claim first, then also occupy 28222 externally? Even simpler: AllocateSpecificPort(28222)
	// before PreClaim makes PreClaim skip 28222 so AddRule(28222) fails with port already allocated,
	// while relay-ok (28223) must still restore cleanly!
	if err := fm.AllocateSpecificPort(28222); err != nil {
		t.Fatalf("occupy 28222: %v", err)
	}
	if err := mgr.PreClaimPersistedPorts(); err != nil {
		t.Fatalf("PreClaimPersistedPorts: %v", err)
	}

	rc := newRelayTestContainer(ct)
	rc.targets["good-inbound"] = &container.RelayTargetSpec{
		ContainerType: ct,
		InboundTag:    "good-inbound",
		Protocol:      contracts.ProtocolVLess,
		TargetPort:    29800,
		Network:       "tcp",
	}
	cm.SetForTest(ct, rc)

	// RestoreContainerRelays must not fail on broken relays; relay-ok must come up!
	if err := mgr.RestoreContainerRelays(ct); err != nil {
		t.Fatalf("RestoreContainerRelays should not fail on per-relay errors: %v", err)
	}
	if rules := fm.GetRulesByUser(chainrelay.RelayUsername("relay-ok")); len(rules) != 1 || rules[0].ListenPort != 28223 {
		t.Fatalf("expected relay-ok on 28223, got %+v", rules)
	}
	// ValidateAuthToken lazy sync / cache check for tok-ok.
	if id, ok := mgr.ValidateAuthToken(ct, "good-inbound", "tok-ok"); !ok || id != "relay-ok" {
		t.Fatalf("ValidateAuthToken = (%q, %v), want (relay-ok, true)", id, ok)
	}
}

type dropUserSpyFM struct {
	*forward.DefaultForwardManager
	mu           sync.Mutex
	droppedUsers []string
}

func (s *dropUserSpyFM) DropUser(username string) bool {
	s.mu.Lock()
	s.droppedUsers = append(s.droppedUsers, username)
	s.mu.Unlock()
	return s.DefaultForwardManager.DropUser(username)
}

func (s *dropUserSpyFM) wasDropped(username string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.droppedUsers {
		if u == username {
			return true
		}
	}
	return false
}

type failingCreateChainRelayStore struct {
	store.ChainRelayStore
	createErr error
}

func (s *failingCreateChainRelayStore) Create(rec *store.ChainRelayRecord) error {
	if s.createErr != nil {
		return s.createErr
	}
	return s.ChainRelayStore.Create(rec)
}

func TestManager_RevokeAndRollback_DropUserCalledAndNoLeak(t *testing.T) {
	const ct contracts.ContainerType = "cr-test-dropuser"

	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "dropuser.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	baseFM, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 28240,
		MaxPort: 28260,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = baseFM.Close() })

	spyFM := &dropUserSpyFM{DefaultForwardManager: baseFM}
	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: spyFM})

	rc := newRelayTestContainer(ct)
	rc.targets["in-1"] = &container.RelayTargetSpec{
		ContainerType:  ct,
		InboundTag:     "in-1",
		Protocol:       contracts.ProtocolVLess,
		TargetPort:     29850,
		Network:        "tcp",
		NeedsAuthToken: false,
	}
	cm.SetForTest(ct, rc)

	// 1. Revoke calls DropUser and leaves no per-user state in ForwardManager.
	mgr := chainrelay.NewManager(sm.ChainRelayStore(), spyFM, cm, spyFM)
	res, err := mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "in-1",
		Host:          "203.0.113.10",
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	relayUser := chainrelay.RelayUsername(res.RelayID)

	if err := mgr.Revoke(res.RelayID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if !spyFM.wasDropped(relayUser) {
		t.Fatalf("expected DropUser(%q) to be called during Revoke", relayUser)
	}
	if baseFM.DropUser(relayUser) {
		t.Fatalf("ForwardManager still retained per-user state for %q after Revoke", relayUser)
	}

	// 2. BuildRelayURI failure rollback calls DropUser and leaves no state.
	rc.buildErr = errors.New("uri boom")
	_, err = mgr.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "in-1",
		Host:          "203.0.113.10",
	})
	if err == nil {
		t.Fatal("expected BuildRelayURI failure")
	}
	spyFM.mu.Lock()
	droppedCountAfterBuildFail := len(spyFM.droppedUsers)
	lastDropped := ""
	if droppedCountAfterBuildFail > 0 {
		lastDropped = spyFM.droppedUsers[droppedCountAfterBuildFail-1]
	}
	spyFM.mu.Unlock()
	if droppedCountAfterBuildFail < 2 || !strings.HasPrefix(lastDropped, chainrelay.RelayUsernamePrefix) {
		t.Fatalf("expected DropUser on BuildRelayURI rollback, dropped=%v", spyFM.droppedUsers)
	}
	if baseFM.DropUser(lastDropped) {
		t.Fatalf("ForwardManager retained per-user state for %q after BuildRelayURI rollback", lastDropped)
	}

	// 3. store.Create failure rollback calls DropUser and leaves no state.
	rc.buildErr = nil
	failStore := &failingCreateChainRelayStore{
		ChainRelayStore: sm.ChainRelayStore(),
		createErr:       errors.New("db create boom"),
	}
	mgrFailDB := chainrelay.NewManager(failStore, spyFM, cm, spyFM)
	_, err = mgrFailDB.Provision(chainrelay.ProvisionRequest{
		ContainerType: string(ct),
		InboundTag:    "in-1",
		Host:          "203.0.113.10",
	})
	if err == nil {
		t.Fatal("expected store.Create failure")
	}
	spyFM.mu.Lock()
	droppedCountAfterDBFail := len(spyFM.droppedUsers)
	lastDroppedDB := ""
	if droppedCountAfterDBFail > 0 {
		lastDroppedDB = spyFM.droppedUsers[droppedCountAfterDBFail-1]
	}
	spyFM.mu.Unlock()
	if droppedCountAfterDBFail < 3 || !strings.HasPrefix(lastDroppedDB, chainrelay.RelayUsernamePrefix) {
		t.Fatalf("expected DropUser on store.Create rollback, dropped=%v", spyFM.droppedUsers)
	}
	if baseFM.DropUser(lastDroppedDB) {
		t.Fatalf("ForwardManager retained per-user state for %q after store.Create rollback", lastDroppedDB)
	}
}

package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// --- Test doubles for dynamic lifecycle ---

type dynTestConfig struct {
	mu         sync.Mutex
	raw        map[string]any
	mgmtPorts  []uint32
	fixedPorts []uint32
	decodeErr  error
}

func (c *dynTestConfig) Decode(cfg map[string]any) error {
	if c.decodeErr != nil {
		return c.decodeErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw = cloneConfigMap(cfg)
	c.mgmtPorts = nil
	c.fixedPorts = nil
	if p := anyToUint32(cfg["mgmt_port"]); p > 0 {
		c.mgmtPorts = []uint32{p}
	}
	if p := anyToUint32(cfg["fixed_port"]); p > 0 {
		c.fixedPorts = []uint32{p}
	}
	if p := anyToUint32(cfg["fixed_port_2"]); p > 0 {
		c.fixedPorts = append(c.fixedPorts, p)
	}
	return nil
}

func (c *dynTestConfig) ManagementPorts() []uint32   { return slices.Clone(c.mgmtPorts) }
func (c *dynTestConfig) FixedInboundPorts() []uint32 { return slices.Clone(c.fixedPorts) }

func anyToUint32(v any) uint32 {
	switch n := v.(type) {
	case int:
		if n > 0 {
			return uint32(n)
		}
	case int64:
		if n > 0 {
			return uint32(n)
		}
	case float64:
		if n > 0 {
			return uint32(n)
		}
	}
	return 0
}

type dynTestContainer struct {
	*BaseContainer
	cfg           *dynTestConfig
	version       string
	supportsChain bool
	startErr      error
	stopErr       error
	waitReadyErr  error
	restoreErr    error

	mu           sync.Mutex
	calls        []string
	closed       atomic.Int32
	startCount   atomic.Int32
	stopCount    atomic.Int32
	restoreCount atomic.Int32
	onRestore    func(ctx context.Context) error
}

func newDynTestContainer(ct contracts.ContainerType, cfg *dynTestConfig) *dynTestContainer {
	dc := &dynTestContainer{
		cfg:     cfg,
		version: "singbox-1.0.0",
	}
	dc.BaseContainer = NewBaseContainer(ct, dc)
	return dc
}

func (c *dynTestContainer) GetRunFunc() (func() error, func() error) {
	return func() error {
			c.recordCall("start")
			c.startCount.Add(1)
			return c.startErr
		}, func() error {
			c.recordCall("stop")
			c.stopCount.Add(1)
			return c.stopErr
		}
}

func (c *dynTestContainer) recordCall(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, name)
}

func (c *dynTestContainer) Calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *dynTestContainer) WaitForAPIReady(ctx context.Context) error {
	c.recordCall("wait_ready")
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.waitReadyErr
}

func (c *dynTestContainer) Restore(ctx context.Context) error {
	c.recordCall("restore")
	c.restoreCount.Add(1)
	if c.onRestore != nil {
		if err := c.onRestore(ctx); err != nil {
			return err
		}
	}
	return c.restoreErr
}

func (c *dynTestContainer) Close() {
	c.recordCall("close")
	c.closed.Add(1)
}

func (c *dynTestContainer) SupportsChainOutbound() bool { return c.supportsChain }
func (c *dynTestContainer) ValidateChainURI(string) error {
	return nil
}

func (c *dynTestContainer) Init(any) error     { return nil }
func (c *dynTestContainer) Reload() error      { return nil }
func (c *dynTestContainer) Version() string    { return c.version }
func (c *dynTestContainer) ConfigFile() string { return "" }
func (c *dynTestContainer) Update(context.Context, UpdateRequest) (*UpdateResult, error) {
	return nil, ErrNotSupported
}
func (c *dynTestContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *dynTestContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *dynTestContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *dynTestContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *dynTestContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *dynTestContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

// nonStateContainer implements Container WITHOUT StateProvider to exercise
// the IsRunning() fallback in snapshotForInstance.
type nonStateContainer struct {
	running bool
	kind    contracts.ContainerType
}

func (n *nonStateContainer) Init(any) error                           { return nil }
func (n *nonStateContainer) Start() error                             { n.running = true; return nil }
func (n *nonStateContainer) Stop() error                              { n.running = false; return nil }
func (n *nonStateContainer) Restart() error                           { return nil }
func (n *nonStateContainer) Reload() error                            { return nil }
func (n *nonStateContainer) IsRunning() bool                          { return n.running }
func (n *nonStateContainer) Version() string                          { return "plain-0.1" }
func (n *nonStateContainer) Type() ContainerType                      { return n.kind }
func (n *nonStateContainer) ConfigFile() string                       { return "" }
func (n *nonStateContainer) GetRunFunc() (func() error, func() error) { return nil, nil }
func (n *nonStateContainer) Update(context.Context, UpdateRequest) (*UpdateResult, error) {
	return nil, ErrNotSupported
}
func (n *nonStateContainer) RemoveInboundConfig(string) error                 { return nil }
func (n *nonStateContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (n *nonStateContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (n *nonStateContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (n *nonStateContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (n *nonStateContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

type dynTestFactory struct {
	mu       sync.Mutex
	newCalls int
	lastCfg  *dynTestConfig
	lastInst *dynTestContainer
	newFn    func(opts BuildOptions, cfg *dynTestConfig) (Container, error)
}

func (f *dynTestFactory) NewConfigObj() ContainerConfig {
	return &dynTestConfig{}
}

func (f *dynTestFactory) New(opts BuildOptions) (Container, error) {
	cfg, _ := opts.Config.(*dynTestConfig)
	f.mu.Lock()
	f.newCalls++
	f.lastCfg = cfg
	fn := f.newFn
	f.mu.Unlock()

	if fn != nil {
		inst, err := fn(opts, cfg)
		if dc, ok := inst.(*dynTestContainer); ok {
			f.mu.Lock()
			f.lastInst = dc
			f.mu.Unlock()
		}
		return inst, err
	}

	inst := newDynTestContainer("singbox", cfg)
	f.mu.Lock()
	f.lastInst = inst
	f.mu.Unlock()
	return inst, nil
}

type failingStateStore struct {
	inner     store.ContainerStateStore
	getErr    error
	listErr   error
	upsertErr error
}

func (s *failingStateStore) Get(ct string) (*store.ContainerStateRecord, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.inner != nil {
		return s.inner.Get(ct)
	}
	return nil, nil
}

func (s *failingStateStore) List() ([]*store.ContainerStateRecord, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.inner != nil {
		return s.inner.List()
	}
	return nil, nil
}

func (s *failingStateStore) Upsert(rec *store.ContainerStateRecord) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	if s.inner != nil {
		return s.inner.Upsert(rec)
	}
	return nil
}

func (s *failingStateStore) Close() error {
	if s.inner != nil {
		return s.inner.Close()
	}
	return nil
}

func openDynTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "dyn.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func newDynForwardManager(t *testing.T, min, max uint32) *forward.DefaultForwardManager {
	t.Helper()
	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: min,
		MaxPort: max,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })
	return fm
}

// --- Tests ---

func TestDefaultForwardManager_ReservePort(t *testing.T) {
	fm := newDynForwardManager(t, 25000, 25005)

	// port == 0 is a no-op
	if err := fm.ReservePort(0); err != nil {
		t.Fatalf("ReservePort(0): %v", err)
	}

	// ReservePort reserves port and is idempotent
	if err := fm.ReservePort(25001); err != nil {
		t.Fatalf("ReservePort(25001): %v", err)
	}
	if err := fm.ReservePort(25001); err != nil {
		t.Fatalf("ReservePort(25001) second call should be idempotent: %v", err)
	}

	// Claiming or allocating a reserved port must fail / skip it
	if err := fm.AllocateSpecificPort(25001); err == nil {
		t.Fatal("expected AllocateSpecificPort(25001) to fail on reserved port")
	}

	// AllocateSpecificPort on 25002, then ReservePort(25002) must fail
	if err := fm.AllocateSpecificPort(25002); err != nil {
		t.Fatalf("AllocateSpecificPort(25002): %v", err)
	}
	if err := fm.ReservePort(25002); err == nil {
		t.Fatal("expected ReservePort(25002) to fail when already allocated")
	}

	// Active rule port cannot be reserved either
	rule, err := fm.AddRule(forward.ForwardRule{
		Username:      "alice",
		ContainerType: "singbox",
		InboundTag:    "sb-in",
		TargetAddr:    "127.0.0.1:25999",
	})
	if err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if rule.ListenPort == 25001 {
		t.Fatalf("AddRule allocated reserved port 25001")
	}
	if err := fm.ReservePort(rule.ListenPort); err == nil {
		t.Fatalf("expected ReservePort(%d) to fail while active rule holds it", rule.ListenPort)
	}

	// Closed manager rejects non-zero ReservePort
	if err := fm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := fm.ReservePort(25003); err == nil {
		t.Fatal("expected ReservePort on closed manager to fail")
	}
}

func TestContainerMgr_UpgradeBootstrapAndNoFalseDiff(t *testing.T) {
	const ctA contracts.ContainerType = "dyn-boot-a"
	const ctB contracts.ContainerType = "dyn-boot-b"

	fA := &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			return newDynTestContainer(ctA, cfg), nil
		},
	}
	fB := &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			return newDynTestContainer(ctB, cfg), nil
		},
	}
	defer registerMgrFactory(ctA, fA)()
	defer registerMgrFactory(ctB, fB)()

	sm := openDynTestStore(t)

	// Capture logs to assert zero false-diff warnings on second boot.
	var logBuf bytes.Buffer
	prevLogger := log.Default()
	log.SetDefault(log.New(log.WithOutput(&logBuf), log.WithLevel(log.LevelWarn)))
	t.Cleanup(func() { log.SetDefault(prevLogger) })

	cfg := ContainerMgrConfig{
		Containers: []ContainerEntry{
			{
				Type:    "  DYN-BOOT-A ",
				Enabled: true,
				Config: map[string]any{
					"port": 18080, // YAML int
					"psk":  "secret-a",
				},
			},
			{
				Type:    ctB,
				Enabled: false,
				Config: map[string]any{
					"port": 18081,
					"psk":  "secret-b",
				},
			},
		},
	}

	mgr1 := NewContainerMgr(sm, BuildOptions{})
	if err := mgr1.LoadFromConfig(cfg); err != nil {
		t.Fatalf("LoadFromConfig 1: %v", err)
	}

	if _, ok := mgr1.Get(ctA); !ok {
		t.Fatal("expected enabled container ctA to be instantiated")
	}
	if _, ok := mgr1.Get(ctB); ok {
		t.Fatal("expected disabled container ctB NOT to be instantiated")
	}

	// Both entries must be bootstrapped into SQLite container_states.
	recA, err := sm.ContainerStateStore().Get(string(ctA))
	if err != nil || recA == nil || !recA.Enabled {
		t.Fatalf("SQLite row for ctA = (%+v, %v), want enabled=true", recA, err)
	}
	recB, err := sm.ContainerStateStore().Get(string(ctB))
	if err != nil || recB == nil || recB.Enabled {
		t.Fatalf("SQLite row for ctB = (%+v, %v), want enabled=false", recB, err)
	}
	// Disabled entry's template config must be retained both in SQLite and fileTemplates.
	var cfgB map[string]any
	if err := json.Unmarshal([]byte(recB.ConfigJSON), &cfgB); err != nil {
		t.Fatalf("unmarshal recB.ConfigJSON: %v", err)
	}
	if anyToUint32(cfgB["port"]) != 18081 || cfgB["psk"] != "secret-b" {
		t.Fatalf("unexpected bootstrapped recB config: %+v", cfgB)
	}

	// Second boot with same YAML int config vs JSON float64 stored in SQLite,
	// and nil vs {} config, must emit ZERO diff warnings and keep Source=="config".
	const ctC contracts.ContainerType = "dyn-boot-nil"
	defer registerMgrFactory(ctC, &dynTestFactory{})()
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: string(ctC),
		Enabled:       false,
		ConfigJSON:    "", // empty config_json == "{}"
	}); err != nil {
		t.Fatalf("Upsert ctC: %v", err)
	}
	cfg2 := ContainerMgrConfig{
		Containers: append(cfg.Containers, ContainerEntry{
			Type:    ctC,
			Enabled: false,
			Config:  nil,
		}),
	}
	logBuf.Reset()
	mgr2 := NewContainerMgr(sm, BuildOptions{})
	if err := mgr2.LoadFromConfig(cfg2); err != nil {
		t.Fatalf("LoadFromConfig 2: %v", err)
	}
	if logBuf.Len() > 0 {
		t.Fatalf("expected zero false-diff warnings, got logs: %s", logBuf.String())
	}

	states := mgr2.ListContainerStates(true)
	byType := make(map[contracts.ContainerType]ContainerStateSnapshot, len(states))
	for _, s := range states {
		byType[s.Type] = s
	}
	if byType[ctA].Source != "config" || !byType[ctA].Enabled {
		t.Fatalf("ctA state = %+v, want source=config enabled=true", byType[ctA])
	}
	if byType[ctB].Source != "config" || byType[ctB].Enabled || byType[ctB].State != "disabled" {
		t.Fatalf("ctB state = %+v, want source=config enabled=false state=disabled", byType[ctB])
	}
	if byType[ctC].Source != "config" {
		t.Fatalf("ctC state = %+v, want source=config (empty == nil)", byType[ctC])
	}
}

func TestContainerMgr_SQLitePrecedenceAndNoSecretLeakInDiffLog(t *testing.T) {
	const ctA contracts.ContainerType = "dyn-prec-a"
	const ctB contracts.ContainerType = "dyn-prec-b"
	const ctSQLiteOnly contracts.ContainerType = "dyn-sqlite-only"

	fA := &dynTestFactory{newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
		return newDynTestContainer(ctA, cfg), nil
	}}
	fB := &dynTestFactory{newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
		return newDynTestContainer(ctB, cfg), nil
	}}
	fOnly := &dynTestFactory{newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
		return newDynTestContainer(ctSQLiteOnly, cfg), nil
	}}
	defer registerMgrFactory(ctA, fA)()
	defer registerMgrFactory(ctB, fB)()
	defer registerMgrFactory(ctSQLiteOnly, fOnly)()

	sm := openDynTestStore(t)
	// ctA: config has enabled=true, SQLite has enabled=false (SQLite wins!)
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: string(ctA),
		Enabled:       false,
		ConfigJSON:    `{"port":9444,"psk":"sqlite-super-secret"}`,
	}); err != nil {
		t.Fatalf("Upsert ctA: %v", err)
	}
	// ctB: config has enabled=false, SQLite has enabled=true & different config (SQLite wins!)
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: string(ctB),
		Enabled:       true,
		ConfigJSON:    `{"port":18888,"psk":"sqlite-only-secret"}`,
	}); err != nil {
		t.Fatalf("Upsert ctB: %v", err)
	}
	// ctSQLiteOnly: absent from config.yaml, enabled in SQLite
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: string(ctSQLiteOnly),
		Enabled:       true,
		ConfigJSON:    `{"port":19999}`,
	}); err != nil {
		t.Fatalf("Upsert ctSQLiteOnly: %v", err)
	}

	var logBuf bytes.Buffer
	prevLogger := log.Default()
	log.SetDefault(log.New(log.WithOutput(&logBuf), log.WithLevel(log.LevelWarn)))
	t.Cleanup(func() { log.SetDefault(prevLogger) })

	mgr := NewContainerMgr(sm, BuildOptions{})
	err := mgr.LoadFromConfig(ContainerMgrConfig{
		Containers: []ContainerEntry{
			{
				Type:    ctA,
				Enabled: true,
				Config: map[string]any{
					"port":      9443,
					"psk":       "yaml-super-secret",
					"extra_key": "yaml-extra-val",
				},
			},
			{
				Type:    ctB,
				Enabled: false,
				Config: map[string]any{
					"port": 17777,
					"psk":  "yaml-b-secret",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("LoadFromConfig: %v", err)
	}

	if _, ok := mgr.Get(ctA); ok {
		t.Fatal("ctA must be disabled because SQLite wins over config.yaml")
	}
	if _, ok := mgr.Get(ctB); !ok {
		t.Fatal("ctB must be enabled because SQLite wins over config.yaml")
	}
	if _, ok := mgr.Get(ctSQLiteOnly); !ok {
		t.Fatal("ctSQLiteOnly must be instantiated from SQLite container_states")
	}

	// Verify ctB received SQLite's config, not config.yaml's config.
	if fB.lastCfg == nil || anyToUint32(fB.lastCfg.raw["port"]) != 18888 || fB.lastCfg.raw["psk"] != "sqlite-only-secret" {
		t.Fatalf("ctB decoded wrong config: %+v", fB.lastCfg)
	}

	// Verify warning logs contain container, config_enabled, sqlite_enabled, sorted diff_keys,
	// and NEVER contain secret values.
	logs := logBuf.String()
	for _, want := range []string{
		string(ctA),
		string(ctB),
		"config_enabled=true",
		"sqlite_enabled=false",
		"diff_keys=extra_key,port,psk",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected log to contain %q, got:\n%s", want, logs)
		}
	}
	for _, secret := range []string{
		"sqlite-super-secret",
		"yaml-super-secret",
		"yaml-extra-val",
		"sqlite-only-secret",
		"yaml-b-secret",
		"9443",
		"9444",
	} {
		if strings.Contains(logs, secret) {
			t.Errorf("log MUST NOT leak value/secret %q, got:\n%s", secret, logs)
		}
	}

	states := mgr.ListContainerStates(true)
	stateMap := make(map[contracts.ContainerType]ContainerStateSnapshot)
	for _, s := range states {
		stateMap[s.Type] = s
	}
	if stateMap[ctA].Source != "runtime" || stateMap[ctB].Source != "runtime" || stateMap[ctSQLiteOnly].Source != "runtime" {
		t.Fatalf("expected source=runtime for diverged/sqlite-only containers, got %+v", stateMap)
	}
}

func TestContainerMgr_EnableDisableReenable_SingboxLifecycleAndPorts(t *testing.T) {
	const singbox contracts.ContainerType = "singbox"
	const other contracts.ContainerType = "dyn-other-running"

	fm := newDynForwardManager(t, 25100, 25200)
	sm := openDynTestStore(t)
	um, err := usermanager.NewUserManagerWithStore(fm, sm, "node-1")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	// Persist a singbox Mode A inbound before enabling to verify EnableContainer skips
	// double-claiming persisted inbound ports that boot already claimed.
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "singbox-default",
		ContainerType: string(singbox),
		CertSource:    "none",
		NativeJSON:    []byte(`{"tag":"singbox-default","port":25105}`),
	}); err != nil {
		t.Fatalf("InboundStore.Save: %v", err)
	}
	if err := fm.AllocateSpecificPort(25105); err != nil {
		t.Fatalf("simulate boot pre-claim 25105: %v", err)
	}

	// Keep another container's forward rule active for alice to verify DisableContainer only suspends singbox.
	otherPort, err := um.GetBindPort(usermanager.GetBindPortRequest{
		Username:      "alice",
		TargetPort:    19001,
		ContainerType: other,
		InboundTag:    "other-in",
		Protocol:      contracts.ProtocolVMess,
	})
	if err != nil {
		t.Fatalf("GetBindPort other: %v", err)
	}

	var allocatedSingboxPort uint32
	sbFactory := &dynTestFactory{
		newFn: func(opts BuildOptions, cfg *dynTestConfig) (Container, error) {
			c := newDynTestContainer(singbox, cfg)
			c.supportsChain = true
			c.onRestore = func(_ context.Context) error {
				p, err := opts.UserManager.GetBindPort(usermanager.GetBindPortRequest{
					Username:      "alice",
					TargetPort:    25105,
					ContainerType: singbox,
					InboundTag:    "singbox-default",
					Protocol:      contracts.ProtocolShadowsocks,
				})
				if err != nil {
					return err
				}
				allocatedSingboxPort = p
				return nil
			}
			return c, nil
		},
	}
	defer registerMgrFactory(singbox, sbFactory)()
	defer registerMgrFactory(other, &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			return &nonStateContainer{kind: other, running: true}, nil
		},
	})()

	mgr := NewContainerMgr(sm, BuildOptions{
		UserManager: um,
		PortClaimer: fm,
	})

	// Load disabled singbox with a config template (including fixed_port=25105, fixed_port_2=25106, mgmt_port=25107)
	// and enabled "other" container.
	if err := mgr.LoadFromConfig(ContainerMgrConfig{
		Containers: []ContainerEntry{
			{
				Type:    singbox,
				Enabled: false,
				Config: map[string]any{
					"mgmt_port":    25107,
					"fixed_port":   25105, // already persisted in InboundStore
					"fixed_port_2": 25106, // not yet in InboundStore
					"tag":          "from-template",
				},
			},
			{
				Type:    other,
				Enabled: true,
				Config:  map[string]any{},
			},
		},
	}); err != nil {
		t.Fatalf("LoadFromConfig: %v", err)
	}

	// Enable singbox dynamically (nil override -> inherits template config)
	ctx := context.Background()
	snap, err := mgr.EnableContainer(ctx, " SINGBOX ", nil)
	if err != nil {
		t.Fatalf("EnableContainer: %v", err)
	}
	if snap.Type != singbox || !snap.Enabled || snap.State != "running" || !snap.SupportsChain || snap.Version != "singbox-1.0.0" || snap.Source != "runtime" {
		t.Fatalf("unexpected enable snapshot: %+v", snap)
	}

	inst := sbFactory.lastInst
	wantCalls := []string{"start", "wait_ready", "restore"}
	if !reflect.DeepEqual(inst.Calls(), wantCalls) {
		t.Fatalf("lifecycle call order = %v, want %v", inst.Calls(), wantCalls)
	}
	// Management port 25107 reserved, fixed_port_2 25106 claimed, persisted 25105 still claimed.
	if err := fm.AllocateSpecificPort(25107); err == nil {
		t.Fatal("expected mgmt_port 25107 to be reserved")
	}
	if err := fm.AllocateSpecificPort(25106); err == nil {
		t.Fatal("expected fixed_port_2 25106 to be claimed")
	}
	if allocatedSingboxPort == 0 {
		t.Fatal("expected singbox Restore to allocate forward port for alice")
	}

	// Idempotent enable without override returns snapshot without restarting or recreating.
	prevNewCalls := sbFactory.newCalls
	snapAgain, err := mgr.EnableContainer(ctx, "singbox", nil)
	if err != nil {
		t.Fatalf("EnableContainer idempotent: %v", err)
	}
	if sbFactory.newCalls != prevNewCalls || inst.startCount.Load() != 1 {
		t.Fatal("idempotent EnableContainer must not recreate or restart container")
	}
	if !snapAgain.Enabled || snapAgain.State != "running" {
		t.Fatalf("unexpected idempotent snapshot: %+v", snapAgain)
	}

	// Enable with non-empty cfgOverride while already enabled must return explicit error.
	if _, err := mgr.EnableContainer(ctx, "singbox", map[string]any{"tag": "new"}); err == nil {
		t.Fatal("expected error when enabling already-enabled container with cfgOverride")
	}

	// ListContainerStates(false) vs ListContainerStates(true) deterministic sort check.
	activeOnly := mgr.ListContainerStates(false)
	if len(activeOnly) != 2 || activeOnly[0].Type != other || activeOnly[1].Type != singbox {
		t.Fatalf("ListContainerStates(false) = %+v", activeOnly)
	}
	if activeOnly[0].State != "running" { // nonStateContainer IsRunning fallback
		t.Fatalf("nonStateContainer state = %q, want running", activeOnly[0].State)
	}

	// Disable singbox.
	firstPort := allocatedSingboxPort
	disSnap, err := mgr.DisableContainer(ctx, "singbox")
	if err != nil {
		t.Fatalf("DisableContainer: %v", err)
	}
	if disSnap.Type != singbox || disSnap.Enabled || disSnap.State != "disabled" || disSnap.Source != "runtime" {
		t.Fatalf("unexpected disable snapshot: %+v", disSnap)
	}
	if _, ok := mgr.Get(singbox); ok {
		t.Fatal("disabled container must be removed from ContainerMgr.Get")
	}
	if inst.stopCount.Load() != 1 || inst.closed.Load() != 1 {
		t.Fatalf("expected Stop and Close on disable; stop=%d close=%d", inst.stopCount.Load(), inst.closed.Load())
	}
	if r := fm.GetRule("singbox:singbox-default:alice"); r != nil {
		t.Fatal("singbox forward rule must be suspended on disable")
	}
	if r := fm.GetRule(string(other) + ":other-in:alice"); r == nil || r.ListenPort != otherPort {
		t.Fatal("other container forward rule must stay intact")
	}
	// Persisted inbound ports MUST NOT be released on DisableContainer.
	if err := fm.AllocateSpecificPort(25105); err == nil {
		t.Fatal("persisted inbound port 25105 must remain claimed after disable")
	}
	// SQLite row persisted with enabled=false and preserved ConfigJSON.
	rec, err := sm.ContainerStateStore().Get(string(singbox))
	if err != nil || rec == nil || rec.Enabled {
		t.Fatalf("expected SQLite disabled record, got (%+v, %v)", rec, err)
	}
	if !strings.Contains(rec.ConfigJSON, `"from-template"`) {
		t.Fatalf("expected preserved ConfigJSON, got %s", rec.ConfigJSON)
	}

	// Re-enable with top-level cfgOverride; must merge over preserved config AND
	// UserManager must re-allocate the exact same preferred port from preserved PortMappings!
	allocatedSingboxPort = 0
	reSnap, err := mgr.EnableContainer(ctx, "singbox", map[string]any{"tag": "overridden"})
	if err != nil {
		t.Fatalf("re-EnableContainer: %v", err)
	}
	if !reSnap.Enabled || reSnap.State != "running" {
		t.Fatalf("unexpected re-enable snapshot: %+v", reSnap)
	}
	if sbFactory.lastCfg.raw["tag"] != "overridden" || anyToUint32(sbFactory.lastCfg.raw["mgmt_port"]) != 25107 {
		t.Fatalf("expected merged config on re-enable, got %+v", sbFactory.lastCfg.raw)
	}
	if allocatedSingboxPort != firstPort {
		t.Fatalf("expected exact same forward port %d after re-enable, got %d", firstPort, allocatedSingboxPort)
	}

	// StopAll must stop AND close Closable containers.
	if err := mgr.StopAll(); err != nil {
		t.Fatalf("StopAll: %v", err)
	}
	if sbFactory.lastInst.closed.Load() != 1 || sbFactory.lastInst.stopCount.Load() != 1 {
		t.Fatalf("StopAll must call Stop and Close on Closable container")
	}
}

func TestContainerMgr_RollbackAndPortConflictFailFast(t *testing.T) {
	const ct contracts.ContainerType = "singbox-rollback"

	t.Run("start_wait_restore_and_db_failures_rollback", func(t *testing.T) {
		cases := []struct {
			name      string
			startErr  error
			waitErr   error
			restErr   error
			upsertErr error
		}{
			{name: "start_error", startErr: errors.New("boom start")},
			{name: "wait_ready_error", waitErr: errors.New("boom wait")},
			{name: "restore_error", restErr: errors.New("boom restore")},
			{name: "db_upsert_error", upsertErr: errors.New("boom upsert")},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fm := newDynForwardManager(t, 25300, 25350)
				sm := openDynTestStore(t)
				um, err := usermanager.NewUserManagerWithStore(fm, sm, "node-1")
				if err != nil {
					t.Fatalf("NewUserManagerWithStore: %v", err)
				}
				if err := um.AddUser(usermanager.AddUserRequest{Username: "bob", Password: "pw"}); err != nil {
					t.Fatalf("AddUser: %v", err)
				}

				var created *dynTestContainer
				f := &dynTestFactory{
					newFn: func(opts BuildOptions, cfg *dynTestConfig) (Container, error) {
						c := newDynTestContainer(ct, cfg)
						c.startErr = tc.startErr
						c.waitReadyErr = tc.waitErr
						c.restoreErr = tc.restErr
						c.onRestore = func(_ context.Context) error {
							if tc.upsertErr != nil || tc.restErr != nil {
								_, _ = opts.UserManager.GetBindPort(usermanager.GetBindPortRequest{
									Username:      "bob",
									TargetPort:    25301,
									ContainerType: ct,
									InboundTag:    "sb-in",
									Protocol:      contracts.ProtocolVMess,
								})
							}
							return nil
						}
						created = c
						return c, nil
					},
				}
				defer registerMgrFactory(ct, f)()

				mgr := NewContainerMgr(sm, BuildOptions{
					UserManager: um,
					PortClaimer: fm,
				})
				if tc.upsertErr != nil {
					mgr.SetStateStoreForTest(&failingStateStore{
						inner:     sm.ContainerStateStore(),
						upsertErr: tc.upsertErr,
					})
				}

				_, err = mgr.EnableContainer(context.Background(), string(ct), map[string]any{
					"fixed_port": 25310,
				})
				if err == nil {
					t.Fatal("expected EnableContainer error")
				}

				if _, exists := mgr.Get(ct); exists {
					t.Fatal("failed EnableContainer must not leave instance in mgr")
				}
				if created == nil || created.closed.Load() != 1 {
					t.Fatalf("expected Closable.Close() rollback, created=%v", created)
				}
				// Newly claimed fixed_port 25310 must be released back to allocator.
				if err := fm.AllocateSpecificPort(25310); err != nil {
					t.Fatalf("expected rolled back fixed_port 25310 to be free: %v", err)
				}
				// Any forward rule created before DB Upsert failure must be suspended.
				if r := fm.GetRule(string(ct) + ":sb-in:bob"); r != nil {
					t.Fatalf("expected forward rule to be rolled back, got %+v", r)
				}
				// DB must not record enabled=true.
				rec, err := sm.ContainerStateStore().Get(string(ct))
				if err != nil {
					t.Fatalf("Get state: %v", err)
				}
				if rec != nil && rec.Enabled {
					t.Fatalf("SQLite must not be marked enabled after rollback: %+v", rec)
				}
			})
		}
	})

	t.Run("disable_db_failure_is_fail_closed", func(t *testing.T) {
		fm := newDynForwardManager(t, 25400, 25420)
		sm := openDynTestStore(t)

		var liveInst *dynTestContainer
		f := &dynTestFactory{
			newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
				c := newDynTestContainer(ct, cfg)
				liveInst = c
				return c, nil
			},
		}
		defer registerMgrFactory(ct, f)()

		mgr := NewContainerMgr(sm, BuildOptions{PortClaimer: fm})
		if _, err := mgr.EnableContainer(context.Background(), string(ct), nil); err != nil {
			t.Fatalf("EnableContainer: %v", err)
		}

		mgr.SetStateStoreForTest(&failingStateStore{
			inner:     sm.ContainerStateStore(),
			upsertErr: errors.New("disk full"),
		})

		if _, err := mgr.DisableContainer(context.Background(), string(ct)); err == nil {
			t.Fatal("expected DisableContainer error on DB failure")
		}
		if _, ok := mgr.Get(ct); !ok {
			t.Fatal("fail-closed DisableContainer must leave live container registered")
		}
		if liveInst.stopCount.Load() != 0 || liveInst.closed.Load() != 0 {
			t.Fatal("fail-closed DisableContainer must NOT stop or close live container")
		}
	})

	t.Run("port_conflict_fail_fast_before_start", func(t *testing.T) {
		fm := newDynForwardManager(t, 25500, 25520)
		sm := openDynTestStore(t)

		f := &dynTestFactory{}
		defer registerMgrFactory(ct, f)()
		mgr := NewContainerMgr(sm, BuildOptions{PortClaimer: fm})

		// Occupy management port 25501 first.
		if err := fm.AllocateSpecificPort(25501); err != nil {
			t.Fatalf("AllocateSpecificPort(25501): %v", err)
		}
		if _, err := mgr.EnableContainer(context.Background(), string(ct), map[string]any{
			"mgmt_port":  25501,
			"fixed_port": 25502,
		}); err == nil {
			t.Fatal("expected management port conflict error")
		}
		if f.newCalls != 0 {
			t.Fatalf("factory.New should not be called on management port conflict, got %d", f.newCalls)
		}

		// Occupy second fixed port 25504 so claiming [25503, 25504] fails and rolls back 25503.
		if err := fm.AllocateSpecificPort(25504); err != nil {
			t.Fatalf("AllocateSpecificPort(25504): %v", err)
		}
		if _, err := mgr.EnableContainer(context.Background(), string(ct), map[string]any{
			"fixed_port":   25503,
			"fixed_port_2": 25504,
		}); err == nil {
			t.Fatal("expected fixed inbound port conflict error")
		}
		if f.newCalls != 0 {
			t.Fatalf("factory.New should not be called on fixed port conflict, got %d", f.newCalls)
		}
		if err := fm.AllocateSpecificPort(25503); err != nil {
			t.Fatalf("expected 25503 to be rolled back after 25504 conflict: %v", err)
		}
	})

	t.Run("unknown_and_empty_types", func(t *testing.T) {
		mgr := NewContainerMgr(nil, BuildOptions{})
		if _, err := mgr.EnableContainer(context.Background(), "", nil); err == nil {
			t.Fatal("expected error for empty enable type")
		}
		if _, err := mgr.EnableContainer(context.Background(), "nonexistent-box", nil); err == nil {
			t.Fatal("expected error for unknown enable type")
		}
		if _, err := mgr.DisableContainer(context.Background(), ""); err == nil {
			t.Fatal("expected error for empty disable type")
		}
		if _, err := mgr.DisableContainer(context.Background(), "nonexistent-box"); err == nil {
			t.Fatal("expected error for unknown disable type")
		}
	})
}

func TestContainerMgr_ConcurrentEnableDisableAndListUnion(t *testing.T) {
	const ct contracts.ContainerType = "singbox-concurrent"
	const ctDefaultOnly contracts.ContainerType = "singbox-default-only"

	f := &dynTestFactory{
		newFn: func(_ BuildOptions, cfg *dynTestConfig) (Container, error) {
			return newDynTestContainer(ct, cfg), nil
		},
	}
	defer registerMgrFactory(ct, f)()
	defer registerMgrFactory(ctDefaultOnly, &dynTestFactory{})()

	sm := openDynTestStore(t)
	mgr := NewContainerMgr(sm, BuildOptions{})

	var wg sync.WaitGroup
	ctx := context.Background()
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_, _ = mgr.EnableContainer(ctx, string(ct), nil)
			} else {
				_, _ = mgr.DisableContainer(ctx, string(ct))
			}
		}(i)
	}
	wg.Wait()

	// Runtime map and SQLite persisted state must agree after concurrent toggling.
	rec, err := sm.ContainerStateStore().Get(string(ct))
	if err != nil {
		t.Fatalf("Get state: %v", err)
	}
	_, inMgr := mgr.Get(ct)
	if rec == nil || rec.Enabled != inMgr {
		t.Fatalf("state mismatch after concurrent ops: db=%+v inMgr=%v", rec, inMgr)
	}

	// ListContainerStates(true) must include registered default-only container with Source=="default"
	// and be sorted lexicographically.
	all := mgr.ListContainerStates(true)
	var names []string
	var foundDefault bool
	for _, s := range all {
		names = append(names, string(s.Type))
		if s.Type == ctDefaultOnly {
			foundDefault = true
			if s.Enabled || s.State != "disabled" || s.Source != "default" {
				t.Fatalf("unexpected default-only snapshot: %+v", s)
			}
		}
	}
	if !foundDefault {
		t.Fatalf("expected %q in ListContainerStates(true), got %v", ctDefaultOnly, names)
	}
	if !slices.IsSorted(names) {
		t.Fatalf("ListContainerStates(true) must be sorted by Type, got %v", names)
	}
	_ = fmt.Sprintf("verified %d states", len(all))
}

package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func newTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func newTestForwardManager(t *testing.T, min, max uint32, reserved ...uint32) *forward.DefaultForwardManager {
	t.Helper()
	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:  min,
		MaxPort:  max,
		Reserved: reserved,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })
	return fm
}

func saveInbound(t *testing.T, sm *store.StoreManager, tag, containerType, nativeJSON string) {
	t.Helper()
	err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           tag,
		ContainerType: containerType,
		CertSource:    "none",
		NativeJSON:    []byte(nativeJSON),
	})
	if err != nil {
		t.Fatalf("save inbound %q: %v", tag, err)
	}
}

// This is the regression the whole pre-claim pass exists for. Containers start
// one at a time, and each one's Start allocates its users' forward ports. A
// container that starts later restores inbound ports pinned by a previous run,
// and a pinned port cannot move out of the way — so without a pass that claims
// every persisted inbound port up front, an earlier container's user can be
// handed a port a later container is about to try to bind.
func TestPreClaim_ForwardCannotTakeAPersistedInboundPort(t *testing.T) {
	sm := newTestStore(t)
	// mihomo's persisted listener sits at the bottom of the forward pool.
	saveInbound(t, sm, "ss-1", "mihomo",
		`{"tag":"ss-1","protocol":"shadowsocks","port":21000,"listen_addr":"127.0.0.1"}`)

	// A two-port pool, so an unclaimed 21000 would be drawn almost immediately.
	fm := newTestForwardManager(t, 21000, 21001)
	cfg := &appconfig.AppConfig{}

	report := preClaimPersistedInboundPorts(sm, fm, cfg)
	if report.claimed != 1 {
		t.Fatalf("claimed = %d, want 1 (report: %+v)", report.claimed, report)
	}
	if len(report.conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", report.conflicts)
	}

	// Drain the pool the way container startup would; 21000 must never appear.
	got, err := fm.AllocatePort()
	if err != nil {
		t.Fatalf("AllocatePort: %v", err)
	}
	if got == 21000 {
		t.Fatal("forward allocation took the persisted inbound port 21000")
	}
	if _, err := fm.AllocatePort(); err == nil {
		t.Fatal("expected exhaustion: 21000 is spoken for by the inbound")
	}
}

// Every container writes its port at the top level of native_json, so one pass
// covers all of them without going through each container's decoder.
func TestPreClaim_CoversEveryContainerShape(t *testing.T) {
	sm := newTestStore(t)
	saveInbound(t, sm, "xray-1", "xray",
		`{"tag":"xray-1","protocol":"vmess","port":"21100","listen":"127.0.0.1"}`)
	saveInbound(t, sm, "mihomo-1", "mihomo",
		`{"tag":"mihomo-1","protocol":"shadowsocks","port":21101,"listen_addr":"127.0.0.1"}`)
	saveInbound(t, sm, "hysteria", "hysteria",
		`{"tag":"hysteria","protocol":"hysteria2","port":21102,"listen":"127.0.0.1","enabled":true}`)
	saveInbound(t, sm, "snell", "snell",
		`{"tag":"snell","protocol":"snell","port":21103,"listen":"127.0.0.1","psk":"x"}`)

	fm := newTestForwardManager(t, 21100, 21110)
	report := preClaimPersistedInboundPorts(sm, fm, &appconfig.AppConfig{})

	if report.claimed != 4 {
		t.Fatalf("claimed = %d, want 4 (unreadable: %v)", report.claimed, report.unreadable)
	}
	for _, p := range []uint32{21100, 21101, 21102, 21103} {
		if err := fm.AllocateSpecificPort(p); err == nil {
			t.Fatalf("port %d should already be claimed", p)
		}
	}
}

// An existing database very likely already contains this: two inbounds created
// without an explicit port, both silently rewritten to the old hardcoded 10000.
// Refusing to boot would strand the node on data it cannot repair without the
// node running, so the first record wins and the second is reported.
func TestPreClaim_DuplicatePortsReportedButBootContinues(t *testing.T) {
	sm := newTestStore(t)
	saveInbound(t, sm, "ss-a", "mihomo", `{"tag":"ss-a","protocol":"shadowsocks","port":10000}`)
	saveInbound(t, sm, "ss-b", "mihomo", `{"tag":"ss-b","protocol":"shadowsocks","port":10000}`)

	fm := newTestForwardManager(t, 21200, 21210)
	report := preClaimPersistedInboundPorts(sm, fm, &appconfig.AppConfig{})

	if report.claimed != 1 {
		t.Fatalf("claimed = %d, want 1 (first record wins)", report.claimed)
	}
	if len(report.conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want exactly 1", report.conflicts)
	}
	c := report.conflicts[0]
	if c.port != 10000 || c.holderTag == "" || c.tag == c.holderTag {
		t.Fatalf("conflict should name both tags and the port, got %+v", c)
	}
}

// A record whose port we cannot read is reported and skipped. Guessing would be
// worse than admitting the gap: a wrong guess claims a port some other inbound
// legitimately owns.
func TestPreClaim_UnreadablePortIsSkippedNotGuessed(t *testing.T) {
	sm := newTestStore(t)
	saveInbound(t, sm, "broken", "xray", `{"tag":"broken","protocol":"vmess","port":"auto"}`)
	saveInbound(t, sm, "fine", "mihomo", `{"tag":"fine","protocol":"shadowsocks","port":21300}`)

	fm := newTestForwardManager(t, 21300, 21310)
	report := preClaimPersistedInboundPorts(sm, fm, &appconfig.AppConfig{})

	if report.claimed != 1 {
		t.Fatalf("claimed = %d, want 1", report.claimed)
	}
	if len(report.unreadable) != 1 || report.unreadable[0] != "broken" {
		t.Fatalf("unreadable = %v, want [broken]", report.unreadable)
	}
	if len(report.conflicts) != 0 {
		t.Fatalf("an unreadable port is not a conflict, got %+v", report.conflicts)
	}
}

// hysteria and snell get their port from container config, not the API, so a
// fresh install has no record to claim from. The configured value must still be
// protected, and must not be double-counted when a record does exist.
func TestPreClaim_SingleInboundContainerConfigPorts(t *testing.T) {
	sm := newTestStore(t)
	// snell already has a record; hysteria does not (fresh install).
	//
	// The tag here must be the REAL one these containers use
	// ("<name>-default", see their defaultInboundTag constants), not the
	// container type. Deduping by tag would silently work with a made-up tag
	// and then log a spurious conflict on every real boot.
	saveInbound(t, sm, "snell-default", "snell",
		`{"tag":"snell-default","protocol":"snell","port":16160}`)

	fm := newTestForwardManager(t, 16000, 16200)
	cfg := &appconfig.AppConfig{}
	cfg.Containers.Containers = []container.ContainerEntry{
		{Type: contracts.ContainerHysteria, Enabled: true, Config: map[string]any{"port": 9443}},
		{Type: contracts.ContainerSnell, Enabled: true, Config: map[string]any{"port": 16160}},
	}

	report := preClaimPersistedInboundPorts(sm, fm, cfg)

	// snell's record and snell's config are the same listener: claimed once,
	// and NOT reported as a conflict with itself.
	if len(report.conflicts) != 0 {
		t.Fatalf("a container's config port matching its own record is not a conflict: %+v", report.conflicts)
	}
	if err := fm.AllocateSpecificPort(16160); err == nil {
		t.Fatal("snell's port should be claimed")
	}
	// hysteria's 9443 is outside the draw range but must still be recorded —
	// this is exactly why AllocateSpecific accepts the wider bookkeeping range.
	if err := fm.AllocateSpecificPort(9443); err == nil {
		t.Fatal("hysteria's configured port should be claimed even though it is outside the draw range")
	}
}

// The single-inbound exemption must not swallow a real cross-container clash.
func TestPreClaim_SingleInboundConfigStillConflictsWithAnotherContainer(t *testing.T) {
	sm := newTestStore(t)
	// A mihomo listener already sits on the port snell is configured for.
	saveInbound(t, sm, "ss-1", "mihomo", `{"tag":"ss-1","protocol":"shadowsocks","port":16160}`)

	fm := newTestForwardManager(t, 16000, 16200)
	cfg := &appconfig.AppConfig{}
	cfg.Containers.Containers = []container.ContainerEntry{
		{Type: contracts.ContainerSnell, Enabled: true, Config: map[string]any{"port": 16160}},
	}

	report := preClaimPersistedInboundPorts(sm, fm, cfg)
	if len(report.conflicts) != 1 {
		t.Fatalf("a snell config port clashing with a mihomo inbound is a real conflict, got %+v",
			report.conflicts)
	}
	if report.conflicts[0].holderTag != "ss-1" {
		t.Fatalf("conflict should name the mihomo holder, got %+v", report.conflicts[0])
	}
}

// xray renders its gRPC API as an inbound tagged "api" on the reserved API
// port, and that record can end up persisted. It is already protected by the
// reserved set, so it must not be reported as a conflict on every boot.
func TestPreClaim_RecordOnAReservedPortIsNotAConflict(t *testing.T) {
	sm := newTestStore(t)
	saveInbound(t, sm, "api", "xray",
		`{"tag":"api","protocol":"dokodemo-door","port":"62789","listen":"127.0.0.1"}`)

	fm := newTestForwardManager(t, 62700, 62800, 62789)
	cfg := &appconfig.AppConfig{}
	cfg.Containers.Containers = []container.ContainerEntry{
		{Type: contracts.ContainerXray, Config: map[string]any{}},
	}

	report := preClaimPersistedInboundPorts(sm, fm, cfg)
	if len(report.conflicts) != 0 {
		t.Fatalf("a record on an already-reserved port is not a conflict: %+v", report.conflicts)
	}
	// Still protected — via the reserved set rather than a claim.
	if err := fm.AllocateSpecificPort(62789); err == nil {
		t.Fatal("the reserved API port must not be allocatable")
	}
}

func TestReservedManagementPorts(t *testing.T) {
	cfg := &appconfig.AppConfig{}
	cfg.EndNode.RpcPort = 9090
	cfg.EndNode.HttpPort = 8080
	cfg.Containers.Containers = []container.ContainerEntry{
		{Type: contracts.ContainerXray, Config: map[string]any{}},
		{Type: contracts.ContainerHysteria, Config: map[string]any{"traffic_stats_port": 9998}},
		{Type: contracts.ContainerMihomo, Config: map[string]any{"external_controller": "127.0.0.1:9099"}},
	}

	got := reservedManagementPorts(cfg, nil)
	want := map[uint32]string{
		9090: "rpc",
		8080: "http",
		// xray's grpc_port is unset, so the package default applies. Missing it
		// is the dangerous case: killProcessOnPort SIGKILLs whatever holds it.
		62789: "xray grpc default",
		9998:  "hysteria stats override",
		9099:  "mihomo external controller",
	}
	seen := map[uint32]bool{}
	for _, p := range got {
		seen[p] = true
	}
	for p, why := range want {
		if !seen[p] {
			t.Errorf("port %d (%s) not reserved; got %v", p, why, got)
		}
	}
}

func TestPortFromHostPortValue(t *testing.T) {
	cases := []struct {
		in   any
		want int
	}{
		{"127.0.0.1:9090", 9090},
		{"0.0.0.0:1234", 1234},
		{"[::1]:9091", 9091},
		{"", 7777},           // empty -> fallback
		{"garbage", 7777},    // no port -> fallback
		{"host:abc", 7777},   // non-numeric -> fallback
		{"host:99999", 7777}, // out of range -> fallback
		{42, 7777},           // wrong type -> fallback
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.in), func(t *testing.T) {
			if got := portFromHostPortValue(tc.in, 7777); got != tc.want {
				t.Fatalf("portFromHostPortValue(%v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

type mockDeclaratorConfig struct {
	mgmtPorts  []uint32
	fixedPorts []uint32
}

func (m *mockDeclaratorConfig) Decode(cfg map[string]any) error {
	if p := intFromConfigValue(cfg["mgmt_port"], 0); p > 0 {
		m.mgmtPorts = []uint32{uint32(p)}
	}
	if p := intFromConfigValue(cfg["fixed_port"], 0); p > 0 {
		m.fixedPorts = []uint32{uint32(p)}
	}
	return nil
}

func (m *mockDeclaratorConfig) ManagementPorts() []uint32   { return m.mgmtPorts }
func (m *mockDeclaratorConfig) FixedInboundPorts() []uint32 { return m.fixedPorts }

type mockDeclaratorFactory struct {
	defaultMgmt []uint32
}

func (f *mockDeclaratorFactory) NewConfigObj() container.ContainerConfig {
	return &mockDeclaratorConfig{mgmtPorts: append([]uint32(nil), f.defaultMgmt...)}
}

func (f *mockDeclaratorFactory) New(_ container.BuildOptions) (container.Container, error) {
	return nil, nil
}

func TestReservedManagementPorts_SQLiteAndPortDeclarator(t *testing.T) {
	container.RegisterFactory("portclaim-mock-box", &mockDeclaratorFactory{
		defaultMgmt: []uint32{19501},
	})

	sm := newTestStore(t)
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "xray",
		Enabled:       true,
		ConfigJSON:    `{"grpc_port": 19502}`,
	}); err != nil {
		t.Fatalf("Upsert xray: %v", err)
	}
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "hysteria",
		Enabled:       false,
		ConfigJSON:    `{"traffic_stats_port": 19503}`,
	}); err != nil {
		t.Fatalf("Upsert hysteria: %v", err)
	}
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "mihomo",
		Enabled:       true,
		ConfigJSON:    `{"external_controller": "127.0.0.1:19504"}`,
	}); err != nil {
		t.Fatalf("Upsert mihomo: %v", err)
	}
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "portclaim-mock-box",
		Enabled:       true,
		ConfigJSON:    `{"mgmt_port": 19505}`,
	}); err != nil {
		t.Fatalf("Upsert mock box: %v", err)
	}

	// Empty config.yaml — all management ports must still be reserved from defaults,
	// registered PortDeclarator factories, and SQLite container_states.
	cfg := &appconfig.AppConfig{}
	cfg.EndNode.RpcPort = 19506
	cfg.EndNode.HttpPort = 19507

	got := reservedManagementPorts(cfg, sm)
	seen := make(map[uint32]bool, len(got))
	for _, p := range got {
		seen[p] = true
	}

	want := []uint32{
		defaultXrayGRPCPort,
		defaultHysteriaStatsPort,
		defaultMihomoExternalCtrlPort,
		19501, // registered factory default PortDeclarator
		19502, // SQLite xray grpc_port
		19503, // SQLite hysteria traffic_stats_port
		19504, // SQLite mihomo external_controller
		19505, // SQLite mock PortDeclarator mgmt_port
		19506, // rpc_port
		19507, // http_port
	}
	for _, p := range want {
		if !seen[p] {
			t.Errorf("expected management port %d to be reserved, got %v", p, got)
		}
	}
}

func TestPreClaim_SQLiteContainerStatesModeAPortsAndDedupe(t *testing.T) {
	container.RegisterFactory("portclaim-mock-box", &mockDeclaratorFactory{
		defaultMgmt: []uint32{19501},
	})

	sm := newTestStore(t)
	// snell has both a persisted inbound record AND an enabled container_states row on 24100 (deduped).
	saveInbound(t, sm, "snell-default", "snell", `{"tag":"snell-default","protocol":"snell","port":24100}`)
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "snell",
		Enabled:       true,
		ConfigJSON:    `{"port": 24100}`,
	}); err != nil {
		t.Fatalf("Upsert snell: %v", err)
	}

	// hysteria is enabled ONLY in container_states (config.yaml is empty, no inbound record yet).
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "hysteria",
		Enabled:       true,
		ConfigJSON:    `{"port": 24101}`,
	}); err != nil {
		t.Fatalf("Upsert hysteria: %v", err)
	}

	// A disabled container_states row with no inbound record should NOT claim its fixed port.
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "portclaim-mock-box",
		Enabled:       false,
		ConfigJSON:    `{"fixed_port": 24102}`,
	}); err != nil {
		t.Fatalf("Upsert disabled mock: %v", err)
	}

	// Enabled PortDeclarator container_states row claims its fixed port.
	if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "portclaim-mock-box-enabled",
		Enabled:       true,
		ConfigJSON:    `{"fixed_port": 24103}`,
	}); err != nil {
		t.Fatalf("Upsert enabled mock: %v", err)
	}
	container.RegisterFactory("portclaim-mock-box-enabled", &mockDeclaratorFactory{})

	fm := newTestForwardManager(t, 24100, 24110)
	report := preClaimPersistedInboundPorts(sm, fm, &appconfig.AppConfig{})

	if len(report.conflicts) != 0 {
		t.Fatalf("expected 0 conflicts (snell record + container_states should dedupe), got %+v", report.conflicts)
	}
	if report.claimed != 3 {
		t.Fatalf("claimed = %d, want 3 (snell 24100, hysteria 24101, mock 24103)", report.claimed)
	}

	for _, p := range []uint32{24100, 24101, 24103} {
		if err := fm.AllocateSpecificPort(p); err == nil {
			t.Fatalf("port %d should be claimed", p)
		}
	}
	if err := fm.AllocateSpecificPort(24102); err != nil {
		t.Fatalf("disabled container_states port 24102 should remain free: %v", err)
	}
	fm.ReleasePort(24102)
}

type mockBootEnableContainer struct {
	kind    contracts.ContainerType
	running bool
}

func (c *mockBootEnableContainer) Init(any) error                                   { return nil }
func (c *mockBootEnableContainer) Start() error                                     { c.running = true; return nil }
func (c *mockBootEnableContainer) Stop() error                                      { c.running = false; return nil }
func (c *mockBootEnableContainer) Restart() error                                   { return nil }
func (c *mockBootEnableContainer) Reload() error                                    { return nil }
func (c *mockBootEnableContainer) IsRunning() bool                                  { return c.running }
func (c *mockBootEnableContainer) Version() string                                  { return "mock-1.0" }
func (c *mockBootEnableContainer) Type() contracts.ContainerType                    { return c.kind }
func (c *mockBootEnableContainer) ConfigFile() string                               { return "" }
func (c *mockBootEnableContainer) GetRunFunc() (func() error, func() error)         { return nil, nil }
func (c *mockBootEnableContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *mockBootEnableContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *mockBootEnableContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *mockBootEnableContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *mockBootEnableContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *mockBootEnableContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *mockBootEnableContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

type mockBootEnableFactory struct {
	kind contracts.ContainerType
}

func (f *mockBootEnableFactory) NewConfigObj() container.ContainerConfig {
	return &mockDeclaratorConfig{}
}

func (f *mockBootEnableFactory) New(_ container.BuildOptions) (container.Container, error) {
	return &mockBootEnableContainer{kind: f.kind}, nil
}

func TestPreClaim_DisabledAtBootAndEffectiveStateResolution(t *testing.T) {
	t.Run("disabled-at-boot snell and hysteria not pre-claimed so dynamic EnableContainer succeeds", func(t *testing.T) {
		sm := newTestStore(t)
		fm := newTestForwardManager(t, 24200, 24250)

		const ctMock contracts.ContainerType = "portclaim-disabled-dynamic"
		container.RegisterFactory(ctMock, &mockBootEnableFactory{kind: ctMock})

		cfg := &appconfig.AppConfig{}
		cfg.Containers.Containers = []container.ContainerEntry{
			{Type: contracts.ContainerSnell, Enabled: false, Config: map[string]any{"port": 24210}},
			{Type: contracts.ContainerHysteria, Enabled: false, Config: map[string]any{"port": 24211}},
			{Type: ctMock, Enabled: false, Config: map[string]any{"fixed_port": 24212}},
		}

		report := preClaimPersistedInboundPorts(sm, fm, cfg)
		if report.claimed != 0 {
			t.Fatalf("claimed = %d, want 0 when all containers disabled at boot", report.claimed)
		}
		for _, p := range []uint32{24210, 24211, 24212} {
			if err := fm.AllocateSpecificPort(p); err != nil {
				t.Fatalf("disabled container port %d should remain free: %v", p, err)
			}
			fm.ReleasePort(p)
		}

		// Subsequent LoadFromConfig + dynamic EnableContainer must succeed without colliding on 24212.
		mgr := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
		if err := mgr.LoadFromConfig(cfg.Containers); err != nil {
			t.Fatalf("LoadFromConfig: %v", err)
		}
		snap, err := mgr.EnableContainer(context.Background(), string(ctMock), nil)
		if err != nil {
			t.Fatalf("EnableContainer after disabled-at-boot pre-claim failed: %v", err)
		}
		if !snap.Enabled || snap.State != "running" {
			t.Fatalf("unexpected enable snapshot: %+v", snap)
		}
		if err := fm.AllocateSpecificPort(24212); err == nil {
			t.Fatal("port 24212 should now be claimed after dynamic EnableContainer")
		}
	})

	t.Run("container_states overrides port without leaking config.yaml port", func(t *testing.T) {
		sm := newTestStore(t)
		fm := newTestForwardManager(t, 24300, 24350)

		if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
			ContainerType: "snell",
			Enabled:       true,
			ConfigJSON:    `{"port": 24311}`,
		}); err != nil {
			t.Fatalf("Upsert snell: %v", err)
		}

		cfg := &appconfig.AppConfig{}
		cfg.Containers.Containers = []container.ContainerEntry{
			{Type: contracts.ContainerSnell, Enabled: true, Config: map[string]any{"port": 24310}},
		}

		report := preClaimPersistedInboundPorts(sm, fm, cfg)
		if report.claimed != 1 {
			t.Fatalf("claimed = %d, want 1 (only overridden port 24311)", report.claimed)
		}
		if err := fm.AllocateSpecificPort(24311); err == nil {
			t.Fatal("overridden port 24311 must be claimed")
		}
		if err := fm.AllocateSpecificPort(24310); err != nil {
			t.Fatalf("superseded config.yaml port 24310 must NOT be claimed/leaked: %v", err)
		}
		fm.ReleasePort(24310)
	})

	t.Run("container_states disabling config-enabled container skips pre-claim", func(t *testing.T) {
		sm := newTestStore(t)
		fm := newTestForwardManager(t, 24400, 24450)

		if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
			ContainerType: "hysteria2", // also verifies alias normalization
			Enabled:       false,
			ConfigJSON:    `{"port": 24410}`,
		}); err != nil {
			t.Fatalf("Upsert hysteria2: %v", err)
		}

		cfg := &appconfig.AppConfig{}
		cfg.Containers.Containers = []container.ContainerEntry{
			{Type: contracts.ContainerHysteria, Enabled: true, Config: map[string]any{"port": 24410}},
		}

		report := preClaimPersistedInboundPorts(sm, fm, cfg)
		if report.claimed != 0 {
			t.Fatalf("claimed = %d, want 0 when container_states disables config-enabled container", report.claimed)
		}
		if err := fm.AllocateSpecificPort(24410); err != nil {
			t.Fatalf("disabled container port 24410 must remain free: %v", err)
		}
		fm.ReleasePort(24410)
	})

	t.Run("empty {} ConfigJSON in enabled container_states falls back to config.yaml entry.Config", func(t *testing.T) {
		sm := newTestStore(t)
		fm := newTestForwardManager(t, 24500, 24550)

		if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
			ContainerType: "snell",
			Enabled:       true,
			ConfigJSON:    "{}",
		}); err != nil {
			t.Fatalf("Upsert snell: %v", err)
		}

		cfg := &appconfig.AppConfig{}
		cfg.Containers.Containers = []container.ContainerEntry{
			{Type: contracts.ContainerSnell, Enabled: false, Config: map[string]any{"port": 24510}},
		}

		report := preClaimPersistedInboundPorts(sm, fm, cfg)
		if report.claimed != 1 {
			t.Fatalf("claimed = %d, want 1", report.claimed)
		}
		if err := fm.AllocateSpecificPort(24510); err == nil {
			t.Fatal("port 24510 from config.yaml fallback should be claimed")
		}
	})

	t.Run("InboundStore Load error still claims enabled container fixed ports", func(t *testing.T) {
		sm := newTestStore(t)
		fm := newTestForwardManager(t, 24600, 24650)

		if err := sm.ContainerStateStore().Upsert(&store.ContainerStateRecord{
			ContainerType: "snell",
			Enabled:       true,
			ConfigJSON:    `{"port": 24610}`,
		}); err != nil {
			t.Fatalf("Upsert snell: %v", err)
		}
		if _, err := sm.DB().DB().Exec(`DROP TABLE inbounds`); err != nil {
			t.Fatalf("DROP TABLE inbounds: %v", err)
		}

		cfg := &appconfig.AppConfig{}
		cfg.Containers.Containers = []container.ContainerEntry{
			{Type: contracts.ContainerHysteria, Enabled: true, Config: map[string]any{"port": 24611}},
		}

		report := preClaimPersistedInboundPorts(sm, fm, cfg)
		if report.claimed != 2 {
			t.Fatalf("claimed = %d, want 2 even when InboundStore.Load() failed", report.claimed)
		}
		for _, p := range []uint32{24610, 24611} {
			if err := fm.AllocateSpecificPort(p); err == nil {
				t.Fatalf("port %d should still be claimed despite InboundStore.Load() failure", p)
			}
		}
	})
}

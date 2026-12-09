package server

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rpcTestContainerConfig struct {
	mu  sync.Mutex
	raw map[string]any
}

func (c *rpcTestContainerConfig) Decode(cfg map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw = make(map[string]any, len(cfg))
	for k, v := range cfg {
		c.raw[k] = v
	}
	return nil
}

func (c *rpcTestContainerConfig) Snapshot() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]any, len(c.raw))
	for k, v := range c.raw {
		out[k] = v
	}
	return out
}

type rpcTestContainer struct {
	*container.BaseContainer
	cfg           *rpcTestContainerConfig
	version       string
	supportsChain bool
	closed        atomic.Int32
}

func newRPCTestContainer(ct contracts.ContainerType, cfg *rpcTestContainerConfig, supportsChain bool, version string) *rpcTestContainer {
	c := &rpcTestContainer{
		cfg:           cfg,
		version:       version,
		supportsChain: supportsChain,
	}
	c.BaseContainer = container.NewBaseContainer(ct, c)
	return c
}

func (c *rpcTestContainer) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (c *rpcTestContainer) Init(any) error     { return nil }
func (c *rpcTestContainer) Reload() error      { return nil }
func (c *rpcTestContainer) Version() string    { return c.version }
func (c *rpcTestContainer) ConfigFile() string { return "" }
func (c *rpcTestContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *rpcTestContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *rpcTestContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *rpcTestContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *rpcTestContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *rpcTestContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *rpcTestContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *rpcTestContainer) Close()                        { c.closed.Add(1) }
func (c *rpcTestContainer) SupportsChainOutbound() bool   { return c.supportsChain }
func (c *rpcTestContainer) ValidateChainURI(string) error { return nil }

type rpcTestContainerFactory struct {
	ct            contracts.ContainerType
	supportsChain bool
	version       string

	mu       sync.Mutex
	newCalls int
	lastCfg  *rpcTestContainerConfig
}

func (f *rpcTestContainerFactory) NewConfigObj() container.ContainerConfig {
	return &rpcTestContainerConfig{}
}

func (f *rpcTestContainerFactory) New(opts container.BuildOptions) (container.Container, error) {
	cfg, _ := opts.Config.(*rpcTestContainerConfig)
	f.mu.Lock()
	f.newCalls++
	f.lastCfg = cfg
	f.mu.Unlock()
	return newRPCTestContainer(f.ct, cfg, f.supportsChain, f.version), nil
}

func (f *rpcTestContainerFactory) NewCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.newCalls
}

func (f *rpcTestContainerFactory) LastCfg() *rpcTestContainerConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastCfg
}

func registerMockRPCContainerFactory(t *testing.T, ct contracts.ContainerType, supportsChain bool, version string) *rpcTestContainerFactory {
	t.Helper()
	prev, hadPrev := container.GetFactory(ct)
	fac := &rpcTestContainerFactory{
		ct:            ct,
		supportsChain: supportsChain,
		version:       version,
	}
	container.RegisterFactory(ct, fac)
	if hadPrev {
		t.Cleanup(func() {
			container.RegisterFactory(ct, prev)
		})
	}
	return fac
}

func openRPCTestStoreMgr(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "rpc-containers.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestEndNodeContainers_NilMgrAndMethodRspMap(t *testing.T) {
	rsp1, err := newEmptyRsp("/proto.EndNodeAccess/SetContainerEnabled")
	require.NoError(t, err)
	rsp2, err := newEmptyRsp("/proto.EndNodeAccess/SetContainerEnabled")
	require.NoError(t, err)
	require.NotNil(t, rsp1)
	require.NotNil(t, rsp2)
	assert.IsType(t, &proto.SetContainerEnabledRsp{}, rsp1)
	assert.NotSame(t, rsp1, rsp2)

	srv := &EndNodeServer{}
	getRsp, err := srv.GetContainers(context.Background(), &proto.GetContainersReq{IncludeDisabled: true})
	require.NoError(t, err)
	assert.Equal(t, int32(0), getRsp.GetCode())
	assert.Empty(t, getRsp.GetContainers())
	assert.Empty(t, getRsp.GetContainerInfos())

	setRsp, err := srv.SetContainerEnabled(context.Background(), &proto.SetContainerEnabledReq{
		Container: "xray",
		Enabled:   true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), setRsp.GetCode())
	assert.Contains(t, setRsp.GetMsg(), "not initialized")
}

func TestEndNodeContainers_GetContainers_DefaultVsIncludeDisabled(t *testing.T) {
	registerMockRPCContainerFactory(t, contracts.ContainerXray, true, "xray-26.2")
	registerMockRPCContainerFactory(t, contracts.ContainerSnell, false, "snell-5.0")
	registerMockRPCContainerFactory(t, contracts.ContainerHysteria, false, "hy-2.7")
	registerMockRPCContainerFactory(t, contracts.ContainerMihomo, true, "mihomo-1.19")

	sm := openRPCTestStoreMgr(t)
	mgr := container.NewContainerMgr(sm, container.BuildOptions{})
	require.NoError(t, mgr.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{Type: contracts.ContainerXray, Enabled: true},
			{Type: contracts.ContainerSnell, Enabled: false},
			{Type: contracts.ContainerHysteria, Enabled: true},
		},
	}))
	require.NoError(t, mgr.StartAll(context.Background()))
	t.Cleanup(func() { _ = mgr.StopAll() })

	srv := &EndNodeServer{containerMgr: mgr}

	// Default (include_disabled=false): only enabled containers in both Containers and ContainerInfos.
	defaultRsp, err := srv.GetContainers(context.Background(), &proto.GetContainersReq{})
	require.NoError(t, err)
	assert.Equal(t, int32(0), defaultRsp.GetCode())
	assert.Equal(t, []string{"hysteria", "xray"}, defaultRsp.GetContainers())
	require.Len(t, defaultRsp.GetContainerInfos(), 2)
	assert.Equal(t, &proto.ContainerInfo{
		Type:          "hysteria",
		SupportsChain: false,
		Enabled:       true,
		State:         "running",
		Version:       "hy-2.7",
		Source:        "config",
	}, defaultRsp.GetContainerInfos()[0])
	assert.Equal(t, &proto.ContainerInfo{
		Type:          "xray",
		SupportsChain: true,
		Enabled:       true,
		State:         "running",
		Version:       "xray-26.2",
		Source:        "config",
	}, defaultRsp.GetContainerInfos()[1])

	// include_disabled=true: Containers remains strictly enabled-only; ContainerInfos includes disabled ones.
	allRsp, err := srv.GetContainers(context.Background(), &proto.GetContainersReq{IncludeDisabled: true})
	require.NoError(t, err)
	assert.Equal(t, int32(0), allRsp.GetCode())
	assert.Equal(t, []string{"hysteria", "xray"}, allRsp.GetContainers())

	byType := make(map[string]*proto.ContainerInfo, len(allRsp.GetContainerInfos()))
	for _, info := range allRsp.GetContainerInfos() {
		byType[info.GetType()] = info
	}
	require.Contains(t, byType, "xray")
	require.Contains(t, byType, "hysteria")
	require.Contains(t, byType, "snell")
	require.Contains(t, byType, "mihomo")

	assert.True(t, byType["xray"].GetEnabled())
	assert.Equal(t, "running", byType["xray"].GetState())
	assert.True(t, byType["hysteria"].GetEnabled())
	assert.False(t, byType["snell"].GetEnabled())
	assert.Equal(t, "disabled", byType["snell"].GetState())
	assert.Equal(t, "config", byType["snell"].GetSource())
	assert.False(t, byType["mihomo"].GetEnabled())
	assert.Equal(t, "disabled", byType["mihomo"].GetState())
	assert.Equal(t, "default", byType["mihomo"].GetSource())
}

func TestEndNodeContainers_SetContainerEnabled(t *testing.T) {
	xrayFac := registerMockRPCContainerFactory(t, contracts.ContainerXray, true, "xray-26.2")
	registerMockRPCContainerFactory(t, contracts.ContainerSnell, false, "snell-5.0")
	registerMockRPCContainerFactory(t, contracts.ContainerHysteria, false, "hy-2.7")

	sm := openRPCTestStoreMgr(t)
	mgr := container.NewContainerMgr(sm, container.BuildOptions{})
	require.NoError(t, mgr.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{Type: contracts.ContainerXray, Enabled: true},
			{Type: contracts.ContainerHysteria, Enabled: false},
		},
	}))
	require.NoError(t, mgr.StartAll(context.Background()))
	t.Cleanup(func() { _ = mgr.StopAll() })

	srv := &EndNodeServer{containerMgr: mgr}
	ctx := context.Background()

	t.Run("validation errors return code 601", func(t *testing.T) {
		cases := []struct {
			name    string
			req     *proto.SetContainerEnabledReq
			wantSub string
		}{
			{
				name:    "empty container",
				req:     &proto.SetContainerEnabledReq{Container: "   ", Enabled: true},
				wantSub: "container is required",
			},
			{
				name:    "config_json rejected when disabling",
				req:     &proto.SetContainerEnabledReq{Container: "xray", Enabled: false, ConfigJson: `{"port":123}`},
				wantSub: "config_json is only supported when enabled is true",
			},
			{
				name:    "invalid config_json rejected when disabling",
				req:     &proto.SetContainerEnabledReq{Container: "xray", Enabled: false, ConfigJson: `{bad`},
				wantSub: "invalid config_json",
			},
			{
				name:    "null config_json rejected when disabling",
				req:     &proto.SetContainerEnabledReq{Container: "xray", Enabled: false, ConfigJson: `null`},
				wantSub: "must be a JSON object",
			},
			{
				name:    "restricted binary_path rejected on enable",
				req:     &proto.SetContainerEnabledReq{Container: "snell", Enabled: true, ConfigJson: `{"binary_path":"/tmp/evil"}`},
				wantSub: "not allowed",
			},
			{
				name:    "restricted cert_file rejected on enable",
				req:     &proto.SetContainerEnabledReq{Container: "hysteria", Enabled: true, ConfigJson: `{"cert_file":"/etc/ssl/site.crt"}`},
				wantSub: "not allowed",
			},
			{
				name:    "restricted key_file rejected on enable",
				req:     &proto.SetContainerEnabledReq{Container: "hysteria", Enabled: true, ConfigJson: `{"key_file":"/etc/ssl/site.key"}`},
				wantSub: "not allowed",
			},
			{
				name:    "restricted nested data_dir rejected on enable",
				req:     &proto.SetContainerEnabledReq{Container: "snell", Enabled: true, ConfigJson: `{"nested":{"data_dir":"/tmp/evil"}}`},
				wantSub: "not allowed",
			},
			{
				name:    "invalid json",
				req:     &proto.SetContainerEnabledReq{Container: "snell", Enabled: true, ConfigJson: `{bad`},
				wantSub: "invalid config_json",
			},
			{
				name:    "non-object array json",
				req:     &proto.SetContainerEnabledReq{Container: "snell", Enabled: true, ConfigJson: `[1,2,3]`},
				wantSub: "invalid config_json",
			},
			{
				name:    "null json",
				req:     &proto.SetContainerEnabledReq{Container: "snell", Enabled: true, ConfigJson: `null`},
				wantSub: "must be a JSON object",
			},
			{
				name:    "unknown container",
				req:     &proto.SetContainerEnabledReq{Container: "nonexistent-core", Enabled: true},
				wantSub: "no factory registered",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rsp, err := srv.SetContainerEnabled(ctx, tc.req)
				require.NoError(t, err)
				assert.Equal(t, int32(601), rsp.GetCode())
				assert.Contains(t, rsp.GetMsg(), tc.wantSub)
				assert.Nil(t, rsp.GetContainerInfo())
			})
		}
	})

	t.Run("disable, idempotent disable, enable with override, idempotent enable", func(t *testing.T) {
		// Disable xray
		rsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "xray",
			Enabled:   false,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp.GetCode())
		require.NotNil(t, rsp.GetContainerInfo())
		assert.Equal(t, "xray", rsp.GetContainerInfo().GetType())
		assert.False(t, rsp.GetContainerInfo().GetEnabled())
		assert.Equal(t, "disabled", rsp.GetContainerInfo().GetState())
		assert.Equal(t, "runtime", rsp.GetContainerInfo().GetSource())

		// Idempotent disable
		rsp2, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "xray",
			Enabled:   false,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp2.GetCode())
		assert.False(t, rsp2.GetContainerInfo().GetEnabled())
		assert.Equal(t, "disabled", rsp2.GetContainerInfo().GetState())

		// Enable xray with config_json override
		callsBefore := xrayFac.NewCalls()
		rsp3, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container:  "xray",
			Enabled:    true,
			ConfigJson: `{"custom_key":"val","grpc_port":19991}`,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp3.GetCode())
		require.NotNil(t, rsp3.GetContainerInfo())
		assert.Equal(t, "xray", rsp3.GetContainerInfo().GetType())
		assert.True(t, rsp3.GetContainerInfo().GetEnabled())
		assert.Equal(t, "running", rsp3.GetContainerInfo().GetState())
		assert.True(t, rsp3.GetContainerInfo().GetSupportsChain())
		assert.Equal(t, "xray-26.2", rsp3.GetContainerInfo().GetVersion())
		assert.Equal(t, "runtime", rsp3.GetContainerInfo().GetSource())
		assert.Equal(t, callsBefore+1, xrayFac.NewCalls())
		assert.Equal(t, "val", xrayFac.LastCfg().Snapshot()["custom_key"])

		// Idempotent enable (without config_json) does not recreate container
		rsp4, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "xray",
			Enabled:   true,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp4.GetCode())
		assert.True(t, rsp4.GetContainerInfo().GetEnabled())
		assert.Equal(t, callsBefore+1, xrayFac.NewCalls())

		// Enable while already enabled WITH config_json is rejected with 601
		rsp5, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container:  "xray",
			Enabled:    true,
			ConfigJson: `{"custom_key":"other"}`,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(601), rsp5.GetCode())
		assert.Contains(t, rsp5.GetMsg(), "already enabled")
	})

	t.Run("disable with empty JSON object succeeds while non-empty rejects", func(t *testing.T) {
		for _, emptyCfg := range []string{"{}", "  { }  "} {
			enRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
				Container: "snell",
				Enabled:   true,
			})
			require.NoError(t, err)
			require.Equal(t, int32(0), enRsp.GetCode(), "enable snell msg=%s", enRsp.GetMsg())

			disRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
				Container:  "snell",
				Enabled:    false,
				ConfigJson: emptyCfg,
			})
			require.NoError(t, err)
			assert.Equal(t, int32(0), disRsp.GetCode(), "empty config_json %q should succeed on disable: %s", emptyCfg, disRsp.GetMsg())
			require.NotNil(t, disRsp.GetContainerInfo())
			assert.False(t, disRsp.GetContainerInfo().GetEnabled())
			assert.Equal(t, "disabled", disRsp.GetContainerInfo().GetState())
		}

		// Re-enable then verify non-empty config_json rejects with 601 and leaves snell enabled.
		enRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "snell",
			Enabled:   true,
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), enRsp.GetCode())

		badRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container:  "snell",
			Enabled:    false,
			ConfigJson: `{"port":12345}`,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(601), badRsp.GetCode())
		assert.Contains(t, badRsp.GetMsg(), "only supported when enabled is true")
		_, stillEnabled := mgr.Get(contracts.ContainerSnell)
		assert.True(t, stillEnabled)
	})

	t.Run("hysteria2 alias normalization", func(t *testing.T) {
		enRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "hysteria2",
			Enabled:   true,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), enRsp.GetCode())
		require.NotNil(t, enRsp.GetContainerInfo())
		assert.Equal(t, "hysteria", enRsp.GetContainerInfo().GetType())
		assert.True(t, enRsp.GetContainerInfo().GetEnabled())
		assert.Equal(t, "running", enRsp.GetContainerInfo().GetState())

		disRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
			Container: "hysteria2",
			Enabled:   false,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), disRsp.GetCode())
		require.NotNil(t, disRsp.GetContainerInfo())
		assert.Equal(t, "hysteria", disRsp.GetContainerInfo().GetType())
		assert.False(t, disRsp.GetContainerInfo().GetEnabled())
		assert.Equal(t, "disabled", disRsp.GetContainerInfo().GetState())
	})
}

type serializingSpyContainer struct {
	*container.BaseContainer
	inFlight        atomic.Int32
	overlapDetected atomic.Bool
	stopped         atomic.Bool
	calledAfterStop atomic.Bool
}

func newSerializingSpyContainer(ct contracts.ContainerType) *serializingSpyContainer {
	c := &serializingSpyContainer{}
	c.BaseContainer = container.NewBaseContainer(ct, c)
	return c
}

func (c *serializingSpyContainer) enterOp(isStop bool) {
	if c.inFlight.Add(1) > 1 {
		c.overlapDetected.Store(true)
	}
	if !isStop && c.stopped.Load() {
		c.calledAfterStop.Store(true)
	}
	time.Sleep(4 * time.Millisecond)
	if isStop {
		c.stopped.Store(true)
	}
	c.inFlight.Add(-1)
}

func (c *serializingSpyContainer) GetRunFunc() (func() error, func() error) {
	run := func() error {
		c.stopped.Store(false)
		return nil
	}
	stop := func() error {
		c.enterOp(true)
		return nil
	}
	return run, stop
}

func (c *serializingSpyContainer) Init(any) error     { return nil }
func (c *serializingSpyContainer) Reload() error      { return nil }
func (c *serializingSpyContainer) Version() string    { return "spy-1.0" }
func (c *serializingSpyContainer) ConfigFile() string { return "" }
func (c *serializingSpyContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *serializingSpyContainer) RemoveInboundConfig(string) error {
	c.enterOp(false)
	return nil
}
func (c *serializingSpyContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *serializingSpyContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *serializingSpyContainer) FastAddInbound(string, map[string]any) error {
	c.enterOp(false)
	return nil
}
func (c *serializingSpyContainer) AddInboundNative([]byte) error {
	c.enterOp(false)
	return nil
}
func (c *serializingSpyContainer) RemoveInboundNative(string) error { return nil }
func (c *serializingSpyContainer) AddUser(string, contracts.UserSpec) error {
	return nil
}
func (c *serializingSpyContainer) RemoveUser(string, string) error { return nil }
func (c *serializingSpyContainer) QueryStats(string, bool) (map[string]*contracts.Stats, error) {
	return nil, nil
}
func (c *serializingSpyContainer) SetInboundGroups(string, []string) error {
	c.enterOp(false)
	return nil
}
func (c *serializingSpyContainer) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (c *serializingSpyContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *serializingSpyContainer) Close() {
	c.stopped.Store(true)
}

type serializingSpyFactory struct {
	ct      contracts.ContainerType
	mu      sync.Mutex
	created []*serializingSpyContainer
}

func (f *serializingSpyFactory) NewConfigObj() container.ContainerConfig {
	return &rpcTestContainerConfig{}
}

func (f *serializingSpyFactory) New(container.BuildOptions) (container.Container, error) {
	inst := newSerializingSpyContainer(f.ct)
	f.mu.Lock()
	f.created = append(f.created, inst)
	f.mu.Unlock()
	return inst, nil
}

func TestEndNodeContainers_ConcurrentDisableAndInboundMutations_Serialized(t *testing.T) {
	prev, hadPrev := container.GetFactory(contracts.ContainerXray)
	fac := &serializingSpyFactory{ct: contracts.ContainerXray}
	container.RegisterFactory(contracts.ContainerXray, fac)
	if hadPrev {
		t.Cleanup(func() { container.RegisterFactory(contracts.ContainerXray, prev) })
	}

	sm := openRPCTestStoreMgr(t)
	mgr := container.NewContainerMgr(sm, container.BuildOptions{})
	require.NoError(t, mgr.LoadFromConfig(container.ContainerMgrConfig{
		Containers: []container.ContainerEntry{
			{Type: contracts.ContainerXray, Enabled: true},
		},
	}))
	require.NoError(t, mgr.StartAll(context.Background()))
	t.Cleanup(func() { _ = mgr.StopAll() })

	srv := &EndNodeServer{
		containerMgr: mgr,
		certManager:  &noopCertMgr{},
		inboundStore: sm.InboundStore(),
	}
	ctx := context.Background()

	const rounds = 10
	for i := 0; i < rounds; i++ {
		if _, ok := mgr.Get(contracts.ContainerXray); !ok {
			enRsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
				Container: "xray",
				Enabled:   true,
			})
			require.NoError(t, err)
			require.Equal(t, int32(0), enRsp.GetCode(), "re-enable failed: %s", enRsp.GetMsg())
		}

		startCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(5)

		go func() {
			defer wg.Done()
			<-startCh
			rsp, err := srv.SetContainerEnabled(ctx, &proto.SetContainerEnabledReq{
				Container: "xray",
				Enabled:   false,
			})
			require.NoError(t, err)
			assert.Equal(t, int32(0), rsp.GetCode(), "disable msg=%s", rsp.GetMsg())
		}()

		go func() {
			defer wg.Done()
			<-startCh
			rsp, err := srv.AddInbound(ctx, &proto.InboundOpReq{
				InboundInfo: `{"tag":"race-raw-tag"}`,
			})
			require.NoError(t, err)
			if rsp.GetCode() != 0 {
				assert.Equal(t, int32(600), rsp.GetCode(), "unexpected AddInbound code=%d msg=%s", rsp.GetCode(), rsp.GetMsg())
				assert.Contains(t, rsp.GetMsg(), "not found or not enabled")
			}
		}()

		go func() {
			defer wg.Done()
			<-startCh
			rsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				ContainerType:      "xray",
				Tag:                "race-tag",
				Port:               18001,
				Transport:          "tcp",
				Security:           "none",
			})
			require.NoError(t, err)
			if rsp.GetCode() != 0 {
				assert.Equal(t, int32(1020), rsp.GetCode(), "unexpected FastAddInbound code=%d msg=%s", rsp.GetCode(), rsp.GetMsg())
				assert.Contains(t, rsp.GetMsg(), "not found or not enabled")
			}
		}()

		go func() {
			defer wg.Done()
			<-startCh
			rsp, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
				Container: "xray",
				Name:      "race-tag",
			})
			require.NoError(t, err)
			if rsp.GetCode() != 0 {
				assert.Equal(t, int32(601), rsp.GetCode())
				assert.Contains(t, rsp.GetMsg(), "not found")
			}
		}()

		go func() {
			defer wg.Done()
			<-startCh
			rsp, err := srv.SetInboundGroups(ctx, &proto.SetInboundGroupsReq{
				Container: "xray",
				Name:      "race-tag",
				Groups:    []string{"vip"},
			})
			require.NoError(t, err)
			if rsp.GetCode() != 0 {
				assert.Equal(t, int32(600), rsp.GetCode())
				assert.Contains(t, rsp.GetMsg(), "not found or not enabled")
			}
		}()

		close(startCh)
		wg.Wait()
	}

	fac.mu.Lock()
	created := append([]*serializingSpyContainer(nil), fac.created...)
	fac.mu.Unlock()
	require.NotEmpty(t, created)
	for idx, inst := range created {
		assert.False(t, inst.overlapDetected.Load(), "instance %d observed concurrent Stop vs inbound mutation", idx)
		assert.False(t, inst.calledAfterStop.Load(), "instance %d observed inbound mutation after Stop/Close", idx)
	}
}

package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"testing"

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

type routingStubInbound struct {
	tag string
}

func (i *routingStubInbound) Tag() string                  { return i.tag }
func (i *routingStubInbound) Protocol() contracts.Protocol { return contracts.ProtocolVLess }
func (i *routingStubInbound) Port() uint32                 { return 10443 }
func (i *routingStubInbound) ListenAddr() string           { return "127.0.0.1" }
func (i *routingStubInbound) Config() *inbound.Config      { return &inbound.Config{Tag: i.tag} }
func (i *routingStubInbound) Extra() map[string]any        { return nil }
func (i *routingStubInbound) ToNative() ([]byte, error) {
	return []byte(`{"tag":"` + i.tag + `"}`), nil
}
func (i *routingStubInbound) Validate() error { return nil }

type routingStubContainer struct {
	ct         contracts.ContainerType
	mu         sync.Mutex
	rules      map[string]contracts.RoutingRuleSpec
	outbounds  map[string]contracts.OutboundSpec
	inbounds   map[string]contracts.InboundMeta
	seq        int64
	refreshErr error
	refreshChg bool
	refreshed  []string
	addErr     error
	removeErr  error
}

func newRoutingStubContainer(ct contracts.ContainerType) *routingStubContainer {
	return &routingStubContainer{
		ct:        ct,
		rules:     make(map[string]contracts.RoutingRuleSpec),
		outbounds: make(map[string]contracts.OutboundSpec),
		inbounds:  make(map[string]contracts.InboundMeta),
		seq:       1000,
	}
}

func (c *routingStubContainer) Init(any) error                           { return nil }
func (c *routingStubContainer) Start() error                             { return nil }
func (c *routingStubContainer) Stop() error                              { return nil }
func (c *routingStubContainer) Restart() error                           { return nil }
func (c *routingStubContainer) Reload() error                            { return nil }
func (c *routingStubContainer) IsRunning() bool                          { return true }
func (c *routingStubContainer) Version() string                          { return "test" }
func (c *routingStubContainer) Type() contracts.ContainerType            { return c.ct }
func (c *routingStubContainer) ConfigFile() string                       { return "" }
func (c *routingStubContainer) GetRunFunc() (func() error, func() error) { return nil, nil }
func (c *routingStubContainer) FastAddInbound(string, map[string]any) error {
	return nil
}
func (c *routingStubContainer) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (c *routingStubContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, nil
}
func (c *routingStubContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

func (c *routingStubContainer) RemoveInboundConfig(tag string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.inbounds[tag]; !ok {
		return fmt.Errorf("inbound %q not found", tag)
	}
	delete(c.inbounds, tag)
	return nil
}

func (c *routingStubContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.inbounds[tag]; !ok {
		return nil, nil
	}
	return &routingStubInbound{tag: tag}, nil
}

func (c *routingStubContainer) ListInboundConfigs() []inbound.Inbound {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for tag := range c.inbounds {
		out = append(out, &routingStubInbound{tag: tag})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tag() < out[j].Tag() })
	return out
}

func (c *routingStubContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta, ok := c.inbounds[tag]
	return meta, ok
}

func (c *routingStubContainer) AddOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := spec.Clone()
	cp.ContainerType = c.ct
	c.outbounds[cp.Tag] = cp
	return nil
}

func (c *routingStubContainer) UpdateOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	return c.AddOutbound(context.Background(), spec)
}

func (c *routingStubContainer) RemoveOutbound(_ context.Context, tag string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.outbounds[tag]; !ok {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, tag)
	}
	delete(c.outbounds, tag)
	return nil
}

func (c *routingStubContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec, ok := c.outbounds[tag]
	if !ok {
		return contracts.OutboundSpec{}, false
	}
	return spec.Clone(), true
}

func (c *routingStubContainer) ListOutbounds() []contracts.OutboundSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]contracts.OutboundSpec, 0, len(c.outbounds))
	for _, spec := range c.outbounds {
		out = append(out, spec.Clone())
	}
	return out
}

func (c *routingStubContainer) AddRoutingRule(_ context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	if c.addErr != nil {
		return contracts.RoutingRuleSpec{}, c.addErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.rules[spec.Tag]; exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleExists, spec.Tag)
	}
	c.seq++
	cp := spec.Clone()
	cp.ContainerType = c.ct
	cp.CreatedAt = c.seq
	cp.UpdatedAt = c.seq
	if cp.RemoteURL != "" {
		cp.RemoteHash = "sha256:abc123"
		cp.RemoteUpdatedAt = c.seq
		cp.RemoteEntryCount = 42
	}
	c.rules[cp.Tag] = cp
	return cp.Clone(), nil
}

func (c *routingStubContainer) UpdateRoutingRule(_ context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, exists := c.rules[spec.Tag]
	if !exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, spec.Tag)
	}
	c.seq++
	cp := spec.Clone()
	cp.ContainerType = c.ct
	cp.CreatedAt = prev.CreatedAt
	cp.UpdatedAt = c.seq
	c.rules[cp.Tag] = cp
	return cp.Clone(), nil
}

func (c *routingStubContainer) RemoveRoutingRule(_ context.Context, tag string) error {
	if c.removeErr != nil {
		return c.removeErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.rules[tag]; !exists {
		return fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, tag)
	}
	delete(c.rules, tag)
	return nil
}

func (c *routingStubContainer) GetRoutingRule(tag string) (contracts.RoutingRuleSpec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec, ok := c.rules[tag]
	if !ok {
		return contracts.RoutingRuleSpec{}, false
	}
	return spec.Clone(), true
}

func (c *routingStubContainer) ListRoutingRules() []contracts.RoutingRuleSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]contracts.RoutingRuleSpec, 0, len(c.rules))
	for _, spec := range c.rules {
		out = append(out, spec.Clone())
	}
	contracts.SortRoutingRules(out)
	return out
}

func (c *routingStubContainer) RefreshRemoteRoutingRules(_ context.Context, tag string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshed = append(c.refreshed, tag)
	if c.refreshErr != nil {
		return false, c.refreshErr
	}
	if tag != "" {
		if _, ok := c.rules[tag]; !ok {
			return false, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, tag)
		}
	}
	return c.refreshChg, nil
}

type failingRoutingRuleStore struct {
	store.RoutingRuleStore
	err error
}

func (f failingRoutingRuleStore) ListByOutbound(string, string) ([]*store.RoutingRuleRecord, error) {
	return nil, f.err
}

func newRoutingRPCTestServer(t *testing.T) (*EndNodeServer, *store.StoreManager, *routingStubContainer, *routingStubContainer) {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "rpc-routing.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	cm := container.NewContainerMgr(sm, container.BuildOptions{})
	xrayStub := newRoutingStubContainer(contracts.ContainerXray)
	mihomoStub := newRoutingStubContainer(contracts.ContainerMihomo)
	cm.SetForTest(contracts.ContainerXray, xrayStub)
	cm.SetForTest(contracts.ContainerMihomo, mihomoStub)
	cm.SetForTest(contracts.ContainerSnell, &nonOutboundStubContainer{ct: contracts.ContainerSnell})

	srv := &EndNodeServer{
		Name:             "node-a",
		containerMgr:     cm,
		routingRuleStore: sm.RoutingRuleStore(),
	}
	return srv, sm, xrayStub, mihomoStub
}

func TestMethodRspMap_ContainsRoutingMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		want   any
	}{
		{"/proto.EndNodeAccess/AddRoutingRule", &proto.RoutingRuleOpRsp{}},
		{"/proto.EndNodeAccess/UpdateRoutingRule", &proto.RoutingRuleOpRsp{}},
		{"/proto.EndNodeAccess/DeleteRoutingRule", &proto.RoutingRuleOpRsp{}},
		{"/proto.EndNodeAccess/ListRoutingRules", &proto.ListRoutingRulesRsp{}},
		{"/proto.EndNodeAccess/RefreshRoutingRules", &proto.RefreshRoutingRulesRsp{}},
	} {
		rsp1, err := newEmptyRsp(tc.method)
		require.NoError(t, err)
		require.IsType(t, tc.want, rsp1)
		rsp2, err := newEmptyRsp(tc.method)
		require.NoError(t, err)
		require.NotSame(t, rsp1, rsp2)
	}
}

func TestRoutingRPC_CRUD_Validation_ModeARejection_AndRefresh(t *testing.T) {
	srv, _, xrayStub, mihomoStub := newRoutingRPCTestServer(t)
	ctx := context.Background()

	require.NoError(t, xrayStub.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ob-hk", URI: "socks5://1.2.3.4:1080"}))
	xrayStub.inbounds["direct-in"] = contracts.InboundMeta{InboundType: contracts.InboundTypeDirect}
	xrayStub.inbounds["chain-in"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "ob-hk"}

	// Uninitialized containerMgr -> 600.
	uninit := &EndNodeServer{}
	rsp, err := uninit.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{Container: "xray", Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com"}})
	require.NoError(t, err)
	assert.Equal(t, int32(600), rsp.GetCode())

	// Validation and Mode A rejections -> 601.
	for _, tc := range []struct {
		name string
		req  *proto.RoutingRuleOpReq
	}{
		{"empty_container", &proto.RoutingRuleOpReq{Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com"}}},
		{"reserved_prefix_tag", &proto.RoutingRuleOpReq{Container: "xray", Tag: "__route__x", OutboundTag: "direct", Domain: []string{"a.com"}}},
		{"no_conditions", &proto.RoutingRuleOpReq{Container: "xray", Tag: "r1", OutboundTag: "direct"}},
		{"mode_a_snell", &proto.RoutingRuleOpReq{Container: "snell", Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com"}}},
		{"missing_container", &proto.RoutingRuleOpReq{Container: "singbox", Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com"}}},
		{"chain_inbound_rejected", &proto.RoutingRuleOpReq{Container: "xray", Tag: "r1", OutboundTag: "direct", Inbounds: []string{"chain-in"}, Domain: []string{"a.com"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := srv.AddRoutingRule(ctx, tc.req)
			require.NoError(t, err)
			assert.Equal(t, int32(601), got.GetCode(), "msg=%s", got.GetMsg())
		})
	}

	// Missing outbound -> 604.
	missOb, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "r-miss-ob", OutboundTag: "nonexistent", Domain: []string{"a.com"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(604), missOb.GetCode())

	// Missing inbound -> 604.
	missInb, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "r-miss-inb", OutboundTag: "direct", Inbounds: []string{"no-such-inbound"}, Domain: []string{"a.com"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(604), missInb.GetCode())

	// Wrapped container missing-inbound & remote_url validation/SSRF/limit/parse errors classify cleanly.
	for _, tc := range []struct {
		name string
		err  error
		want int32
	}{
		{"missing_inbound_xray", errors.New(`inbound "foo" not found`), 604},
		{"missing_inbound_singbox", errors.New(`singbox: routing rule "r1" references missing inbound "foo"`), 604},
		{"invalid_remote_url", errors.New(`fetch remote routing rule "r1": invalid remote rule URL: scheme "ftp" not allowed`), 601},
		{"ssrf_guard", errors.New(`fetch remote routing rule "r1": ssrf guard: blocked non-public address 127.0.0.1`), 601},
		{"redirect_rejected", errors.New(`fetch remote routing rule "r1": redirect URL rejected: scheme "file" not allowed`), 601},
		{"too_many_redirects", errors.New(`fetch remote routing rule "r1": too many redirects (max 5)`), 601},
		{"exceeds_max_bytes", errors.New(`fetch remote routing rule "r1": remote rule list exceeds maximum size of 4194304 bytes`), 601},
		{"no_supported_entries", errors.New(`fetch remote routing rule "r1": rule list contains no supported entries`), 601},
		{"chain_inbound_ref", errors.New(`singbox: routing rule "r1" must not reference chain inbound "c1"`), 601},
		{"generic_internal", errors.New(`disk io error`), 600},
	} {
		code, _ := classifyRoutingRuleErr(tc.err)
		assert.Equal(t, tc.want, code, tc.name)
	}
	xrayStub.addErr = errors.New(`fetch remote routing rule "r-ssrf": ssrf guard: blocked non-public address 169.254.169.254`)
	ssrfRsp, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "r-ssrf", OutboundTag: "direct", RemoteUrl: "http://example.com/list.txt",
	})
	xrayStub.addErr = nil
	require.NoError(t, err)
	assert.Equal(t, int32(601), ssrfRsp.GetCode())

	// Add rules across xray and mihomo (direct, block, named outbound, remote_url).
	add1, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "z-rule", Priority: 200, Enabled: true, OutboundTag: "ob-hk",
		Inbounds: []string{"direct-in"}, DomainSuffix: []string{".EXAMPLE.COM"}, RemoteUrl: "https://example.com/rules.txt", Remark: "hk rule",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), add1.GetCode(), add1.GetMsg())
	assert.Equal(t, []string{"example.com"}, add1.GetRule().GetDomainSuffix())
	assert.Equal(t, "sha256:abc123", add1.GetRule().GetRemoteHash())
	assert.Equal(t, int32(42), add1.GetRule().GetRemoteEntryCount())
	createdAt := add1.GetRule().GetCreatedAt()

	// Duplicate -> 602.
	dup, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "z-rule", Priority: 200, Enabled: true, OutboundTag: "direct", Domain: []string{"a.com"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(602), dup.GetCode())

	add2, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "a-block", Priority: 100, Enabled: false, OutboundTag: "block", IpCidr: []string{"1.2.3.4/24"},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), add2.GetCode())
	assert.Equal(t, []string{"1.2.3.0/24"}, add2.GetRule().GetIpCidr())
	assert.False(t, add2.GetRule().GetEnabled())

	add3, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "mihomo", Tag: "m-direct", Priority: 10, Enabled: true, OutboundTag: "direct", Network: "TCP", Ports: []string{"443"},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), add3.GetCode())

	// ListRoutingRules container="all" skips snell and sorts by (container, priority, tag).
	listRsp, err := srv.ListRoutingRules(ctx, &proto.ListRoutingRulesReq{Container: "all"})
	require.NoError(t, err)
	require.Equal(t, int32(0), listRsp.GetCode())
	require.Len(t, listRsp.GetRules(), 3)
	assert.Equal(t, "mihomo:10:m-direct", fmt.Sprintf("%s:%d:%s", listRsp.GetRules()[0].GetContainer(), listRsp.GetRules()[0].GetPriority(), listRsp.GetRules()[0].GetTag()))
	assert.Equal(t, "xray:100:a-block", fmt.Sprintf("%s:%d:%s", listRsp.GetRules()[1].GetContainer(), listRsp.GetRules()[1].GetPriority(), listRsp.GetRules()[1].GetTag()))
	assert.Equal(t, "xray:200:z-rule", fmt.Sprintf("%s:%d:%s", listRsp.GetRules()[2].GetContainer(), listRsp.GetRules()[2].GetPriority(), listRsp.GetRules()[2].GetTag()))

	// Specific Mode A or missing container on List/Delete/Refresh -> 601.
	for _, ct := range []string{"snell", "singbox"} {
		lr, _ := srv.ListRoutingRules(ctx, &proto.ListRoutingRulesReq{Container: ct})
		assert.Equal(t, int32(601), lr.GetCode())
		dr, _ := srv.DeleteRoutingRule(ctx, &proto.DeleteRoutingRuleReq{Container: ct, Tag: "a-block"})
		assert.Equal(t, int32(601), dr.GetCode())
		rr, _ := srv.RefreshRoutingRules(ctx, &proto.RefreshRoutingRulesReq{Container: ct})
		assert.Equal(t, int32(601), rr.GetCode())
	}

	// Update preserves created_at; missing rule -> 604.
	upd, err := srv.UpdateRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "z-rule", Priority: 50, Enabled: false, OutboundTag: "direct", Domain: []string{"updated.example"},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), upd.GetCode())
	assert.Equal(t, createdAt, upd.GetRule().GetCreatedAt())
	assert.Equal(t, int32(50), upd.GetRule().GetPriority())
	assert.False(t, upd.GetRule().GetEnabled())

	missUpd, err := srv.UpdateRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "missing", OutboundTag: "direct", Domain: []string{"a.com"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(604), missUpd.GetCode())

	// RefreshRoutingRules: container="all" returns changed=true when any container changes.
	mihomoStub.refreshChg = false
	xrayStub.refreshChg = true
	refAll, err := srv.RefreshRoutingRules(ctx, &proto.RefreshRoutingRulesReq{Container: ""})
	require.NoError(t, err)
	assert.Equal(t, int32(0), refAll.GetCode())
	assert.True(t, refAll.GetChanged())

	// Refresh single rule across container="all" only refreshes matching container.
	xrayStub.refreshed = nil
	mihomoStub.refreshed = nil
	refOne, err := srv.RefreshRoutingRules(ctx, &proto.RefreshRoutingRulesReq{Container: "all", Tag: "z-rule"})
	require.NoError(t, err)
	assert.Equal(t, int32(0), refOne.GetCode())
	assert.True(t, refOne.GetChanged())
	assert.Equal(t, []string{"z-rule"}, xrayStub.refreshed)
	assert.Empty(t, mihomoStub.refreshed)

	// Missing tag across container="all" -> 604.
	refMiss, err := srv.RefreshRoutingRules(ctx, &proto.RefreshRoutingRulesReq{Container: "all", Tag: "no-such"})
	require.NoError(t, err)
	assert.Equal(t, int32(604), refMiss.GetCode())

	// Refresh error propagates cleanly.
	xrayStub.refreshErr = errors.New("fetch failed")
	refErr, err := srv.RefreshRoutingRules(ctx, &proto.RefreshRoutingRulesReq{Container: "xray"})
	require.NoError(t, err)
	assert.Equal(t, int32(600), refErr.GetCode())
	xrayStub.refreshErr = nil

	// Delete success + second delete -> 604.
	delRsp, err := srv.DeleteRoutingRule(ctx, &proto.DeleteRoutingRuleReq{Container: "xray", Tag: "z-rule"})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delRsp.GetCode())
	delAgain, err := srv.DeleteRoutingRule(ctx, &proto.DeleteRoutingRuleReq{Container: "xray", Tag: "z-rule"})
	require.NoError(t, err)
	assert.Equal(t, int32(604), delAgain.GetCode())
}

func TestRoutingRPC_OutboundDeleteProtection(t *testing.T) {
	srv, sm, xrayStub, _ := newRoutingRPCTestServer(t)
	ctx := context.Background()

	require.NoError(t, xrayStub.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ob-shared", URI: "socks5://1.2.3.4:1080"}))
	xrayStub.inbounds["chain-1"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "ob-shared"}

	// 1. Live enabled routing rule blocks DeleteOutbound with 602.
	_, err := srv.AddRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "rule-en", Priority: 100, Enabled: true, OutboundTag: "ob-shared", Domain: []string{"a.com"},
	})
	require.NoError(t, err)

	delOb, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "ob-shared"})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delOb.GetCode())
	assert.Contains(t, delOb.GetMsg(), "still referenced by")
	assert.Contains(t, delOb.GetMsg(), "chain-1")
	assert.Contains(t, delOb.GetMsg(), "rule-en")

	// 2. DeleteInboundByName(delete_outbound=true) MUST reject atomically without deleting inbound or outbound.
	delInb, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-1", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delInb.GetCode())
	assert.Contains(t, delInb.GetMsg(), "still referenced by")
	assert.Contains(t, delInb.GetMsg(), "rule-en")
	_, inbExists := xrayStub.GetInboundMeta("chain-1")
	assert.True(t, inbExists, "inbound must not be deleted on conflict")
	_, obExists := xrayStub.GetOutbound("ob-shared")
	assert.True(t, obExists, "outbound must not be deleted on conflict")

	// 3. Disabling the routing rule MUST still block DeleteOutbound AND DeleteInboundByName(delete_outbound=true).
	_, err = srv.UpdateRoutingRule(ctx, &proto.RoutingRuleOpReq{
		Container: "xray", Tag: "rule-en", Priority: 100, Enabled: false, OutboundTag: "ob-shared", Domain: []string{"a.com"},
	})
	require.NoError(t, err)
	delOb, err = srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "ob-shared"})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delOb.GetCode())
	assert.Contains(t, delOb.GetMsg(), "rule-en")

	delInb, err = srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-1", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delInb.GetCode())

	// 4. Deleting the inbound WITHOUT delete_outbound succeeds and leaves outbound intact.
	delInbKeep, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-1", DeleteOutbound: false,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delInbKeep.GetCode())
	_, obExists = xrayStub.GetOutbound("ob-shared")
	assert.True(t, obExists)

	// 5. Store-only disabled routing rule also blocks DeleteOutbound.
	_, err = srv.DeleteRoutingRule(ctx, &proto.DeleteRoutingRuleReq{Container: "xray", Tag: "rule-en"})
	require.NoError(t, err)
	require.NoError(t, sm.RoutingRuleStore().Save(&store.RoutingRuleRecord{
		ContainerType: "xray", Tag: "store-disabled", Priority: 100, Enabled: false, OutboundTag: "ob-shared", Domain: []string{"b.com"},
	}))
	delOb, err = srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "ob-shared"})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delOb.GetCode())
	assert.Contains(t, delOb.GetMsg(), "store-disabled")

	// 6. Store read error fails closed on both DeleteOutbound and DeleteInboundByName(delete_outbound=true).
	xrayStub.inbounds["chain-2"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "ob-shared"}
	srv.SetRoutingRuleStore(failingRoutingRuleStore{err: errors.New("sqlite busy")})

	delObFail, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "ob-shared"})
	require.NoError(t, err)
	assert.Equal(t, int32(600), delObFail.GetCode())

	delInbFail, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-2", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.NotEqual(t, int32(0), delInbFail.GetCode())
	_, inbExists = xrayStub.GetInboundMeta("chain-2")
	assert.True(t, inbExists, "inbound must not be deleted on store error")

	// 7. After clearing store reference, DeleteInboundByName(delete_outbound=true) succeeds.
	srv.SetRoutingRuleStore(sm.RoutingRuleStore())
	require.NoError(t, sm.RoutingRuleStore().Delete("xray", "store-disabled"))
	delOk, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-2", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delOk.GetCode(), delOk.GetMsg())
	_, obExists = xrayStub.GetOutbound("ob-shared")
	assert.False(t, obExists)
}

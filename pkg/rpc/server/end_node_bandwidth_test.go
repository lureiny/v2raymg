package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingBandwidthStore struct {
	store.BandwidthLimitStore
	upsertErr error
	getErr    error
	deleteErr error
}

func (f *failingBandwidthStore) Get(scope, targetKey string) (*store.BandwidthLimitRecord, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.BandwidthLimitStore.Get(scope, targetKey)
}

func (f *failingBandwidthStore) Upsert(rec *store.BandwidthLimitRecord) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	return f.BandwidthLimitStore.Upsert(rec)
}

func (f *failingBandwidthStore) Delete(scope, targetKey string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.BandwidthLimitStore.Delete(scope, targetKey)
}

type failingBandwidthController struct {
	forward.ScopeBandwidthController
	setNodeErr    func(kind forward.BandwidthLimitKind, bps int64) error
	setInboundErr func(ct contracts.ContainerType, tag string, kind forward.BandwidthLimitKind, bps int64) error
}

func (f *failingBandwidthController) SetNodeBandwidthLimit(kind forward.BandwidthLimitKind, bps int64) error {
	if f.setNodeErr != nil {
		if err := f.setNodeErr(kind, bps); err != nil {
			return err
		}
	}
	return f.ScopeBandwidthController.SetNodeBandwidthLimit(kind, bps)
}

func (f *failingBandwidthController) SetInboundBandwidthLimit(ct contracts.ContainerType, tag string, kind forward.BandwidthLimitKind, bps int64) error {
	if f.setInboundErr != nil {
		if err := f.setInboundErr(ct, tag, kind, bps); err != nil {
			return err
		}
	}
	return f.ScopeBandwidthController.SetInboundBandwidthLimit(ct, tag, kind, bps)
}

type bwTestInbound struct {
	tag        string
	protocol   contracts.Protocol
	port       uint32
	listenAddr string
}

func (b *bwTestInbound) Tag() string                  { return b.tag }
func (b *bwTestInbound) Protocol() contracts.Protocol { return b.protocol }
func (b *bwTestInbound) Port() uint32                 { return b.port }
func (b *bwTestInbound) ListenAddr() string           { return b.listenAddr }
func (b *bwTestInbound) Config() *inbound.Config {
	return &inbound.Config{Tag: b.tag, Protocol: b.protocol, Port: b.port, ListenAddr: b.listenAddr}
}
func (b *bwTestInbound) Extra() map[string]any     { return nil }
func (b *bwTestInbound) ToNative() ([]byte, error) { return []byte(`{"tag":"` + b.tag + `"}`), nil }
func (b *bwTestInbound) Validate() error           { return nil }

type bwTestContainer struct {
	kind             contracts.ContainerType
	inbounds         map[string]inbound.Inbound
	metas            map[string]contracts.InboundMeta
	outbounds        map[string]contracts.OutboundSpec
	removed          []string
	removedOutbounds []string
}

func newBWTestContainer(kind contracts.ContainerType, tags ...string) *bwTestContainer {
	c := &bwTestContainer{
		kind:      kind,
		inbounds:  make(map[string]inbound.Inbound),
		metas:     make(map[string]contracts.InboundMeta),
		outbounds: make(map[string]contracts.OutboundSpec),
	}
	for i, tag := range tags {
		c.inbounds[tag] = &bwTestInbound{
			tag:        tag,
			protocol:   contracts.ProtocolVLess,
			port:       uint32(20000 + i),
			listenAddr: "127.0.0.1",
		}
	}
	return c
}

func (c *bwTestContainer) Init(any) error                           { return nil }
func (c *bwTestContainer) Start() error                             { return nil }
func (c *bwTestContainer) Stop() error                              { return nil }
func (c *bwTestContainer) Restart() error                           { return nil }
func (c *bwTestContainer) Reload() error                            { return nil }
func (c *bwTestContainer) IsRunning() bool                          { return true }
func (c *bwTestContainer) Version() string                          { return "bw-test" }
func (c *bwTestContainer) Type() contracts.ContainerType            { return c.kind }
func (c *bwTestContainer) ConfigFile() string                       { return "" }
func (c *bwTestContainer) GetRunFunc() (func() error, func() error) { return nil, nil }
func (c *bwTestContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *bwTestContainer) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (c *bwTestContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *bwTestContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	inb, ok := c.inbounds[tag]
	if !ok {
		return nil, container.ErrInboundNotFound
	}
	return inb, nil
}
func (c *bwTestContainer) ListInboundConfigs() []inbound.Inbound {
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}
func (c *bwTestContainer) FastAddInbound(tag string, params map[string]any) error {
	port, _ := params["port"].(int32)
	if port <= 0 {
		port = 21000
	}
	c.inbounds[tag] = &bwTestInbound{
		tag:        tag,
		protocol:   contracts.ProtocolVLess,
		port:       uint32(port),
		listenAddr: "127.0.0.1",
	}
	if obTag, _ := params["outbound_tag"].(string); strings.TrimSpace(obTag) != "" {
		c.metas[tag] = contracts.InboundMeta{
			InboundType: contracts.InboundTypeChain,
			OutboundTag: strings.TrimSpace(obTag),
		}
	} else if chainURI, _ := params["chain_uri"].(string); strings.TrimSpace(chainURI) != "" {
		obTag := contracts.DeriveChainOutboundTag(tag, func(cand string) bool {
			_, exists := c.outbounds[cand]
			return exists
		})
		c.outbounds[obTag] = contracts.OutboundSpec{
			Tag:       obTag,
			URI:       chainURI,
			ManagedBy: contracts.OutboundManagedByChainInbound,
		}
		c.metas[tag] = contracts.InboundMeta{
			InboundType: contracts.InboundTypeChain,
			OutboundTag: obTag,
		}
	}
	return nil
}
func (c *bwTestContainer) SupportsChainOutbound() bool   { return true }
func (c *bwTestContainer) ValidateChainURI(string) error { return nil }
func (c *bwTestContainer) AddOutbound(context.Context, contracts.OutboundSpec) error {
	return nil
}
func (c *bwTestContainer) UpdateOutbound(context.Context, contracts.OutboundSpec) error {
	return nil
}
func (c *bwTestContainer) RemoveOutbound(_ context.Context, tag string) error {
	c.removedOutbounds = append(c.removedOutbounds, tag)
	if _, ok := c.outbounds[tag]; !ok {
		return contracts.ErrOutboundNotFound
	}
	delete(c.outbounds, tag)
	return nil
}
func (c *bwTestContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	ob, ok := c.outbounds[tag]
	return ob, ok
}
func (c *bwTestContainer) ListOutbounds() []contracts.OutboundSpec {
	out := make([]contracts.OutboundSpec, 0, len(c.outbounds))
	for _, ob := range c.outbounds {
		out = append(out, ob)
	}
	return out
}
func (c *bwTestContainer) RemoveInboundConfig(tag string) error {
	c.removed = append(c.removed, tag)
	if _, ok := c.inbounds[tag]; !ok {
		return container.ErrInboundNotFound
	}
	delete(c.inbounds, tag)
	delete(c.metas, tag)
	return nil
}
func (c *bwTestContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	meta, ok := c.metas[tag]
	return meta, ok
}

func newBandwidthTestEnv(t *testing.T) (*EndNodeServer, *store.StoreManager, *forward.DefaultForwardManager, *container.ContainerMgr) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "bw.db")
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   32000,
		MaxPort:   32999,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	cm := container.NewContainerMgr(sm, container.BuildOptions{})
	srv := &EndNodeServer{
		cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{Name: "bw-node"}},
		Name:         "bw-node",
		userMgr:      usermanager.NewUserManager(fm, "bw-node"),
		containerMgr: cm,
		certManager:  &noopCertMgr{},
		inboundStore: sm.InboundStore(),
	}
	srv.SetBandwidthController(fm)
	srv.SetBandwidthLimitStore(sm.BandwidthLimitStore())
	return srv, sm, fm, cm
}

func TestResolveMergedBandwidth(t *testing.T) {
	cases := []struct {
		name    string
		curUp   int64
		curDown int64
		reqUp   int64
		reqDown int64
		wantUp  int64
		wantDn  int64
		wantErr bool
	}{
		{name: "keep both", curUp: 100, curDown: 200, reqUp: 0, reqDown: 0, wantUp: 100, wantDn: 200},
		{name: "set both", curUp: 100, curDown: 200, reqUp: 300, reqDown: 400, wantUp: 300, wantDn: 400},
		{name: "remove upload keep download", curUp: 100, curDown: 200, reqUp: -1, reqDown: 0, wantUp: 0, wantDn: 200},
		{name: "keep upload remove download", curUp: 100, curDown: 200, reqUp: 0, reqDown: -1, wantUp: 100, wantDn: 0},
		{name: "remove both", curUp: 100, curDown: 200, reqUp: -1, reqDown: -1, wantUp: 0, wantDn: 0},
		{name: "upload below -1 rejected", curUp: 100, curDown: 200, reqUp: -2, reqDown: 0, wantErr: true},
		{name: "download below -1 rejected", curUp: 100, curDown: 200, reqUp: 0, reqDown: -5, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, down, err := resolveMergedBandwidth(tc.curUp, tc.curDown, tc.reqUp, tc.reqDown)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantUp, up)
			assert.Equal(t, tc.wantDn, down)
		})
	}
}

func TestNodeBandwidth_SentinelMergePersistAndFailClosed(t *testing.T) {
	srv, sm, fm, _ := newBandwidthTestEnv(t)
	ctx := context.Background()

	// Default unlimited.
	getRsp, err := srv.GetNodeBandwidth(ctx, &proto.GetNodeBandwidthReq{})
	require.NoError(t, err)
	assert.Equal(t, int32(0), getRsp.GetCode())
	assert.Equal(t, int64(0), getRsp.GetUploadBps())
	assert.Equal(t, int64(0), getRsp.GetDownloadBps())

	// Set both directions.
	setRsp, err := srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 1024, DownloadBps: 2048})
	require.NoError(t, err)
	assert.Equal(t, int32(0), setRsp.GetCode(), setRsp.GetMsg())
	assert.Equal(t, int64(1024), setRsp.GetUploadBps())
	assert.Equal(t, int64(2048), setRsp.GetDownloadBps())

	rec, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeNode, "")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(1024), rec.UploadBps)
	assert.Equal(t, int64(2048), rec.DownloadBps)

	// Partial update: keep upload (0), update download.
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 0, DownloadBps: 4096})
	require.NoError(t, err)
	assert.Equal(t, int32(0), setRsp.GetCode())
	assert.Equal(t, int64(1024), setRsp.GetUploadBps())
	assert.Equal(t, int64(4096), setRsp.GetDownloadBps())

	// Invalid sentinel rejected with Code=601 without mutating store or controller.
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: -2})
	require.NoError(t, err)
	assert.Equal(t, int32(601), setRsp.GetCode())
	up, ok := fm.GetNodeBandwidthLimit(forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(1024), up)

	// Fail-closed on store Upsert error: controller stays untouched.
	srv.SetBandwidthLimitStore(&failingBandwidthStore{
		BandwidthLimitStore: sm.BandwidthLimitStore(),
		upsertErr:           errors.New("sqlite busy"),
	})
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 9999, DownloadBps: -1})
	require.NoError(t, err)
	assert.Equal(t, int32(600), setRsp.GetCode())
	up, ok = fm.GetNodeBandwidthLimit(forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(1024), up)
	down, ok := fm.GetNodeBandwidthLimit(forward.BandwidthDownload)
	assert.True(t, ok)
	assert.Equal(t, int64(4096), down)

	// Restore real store; test partial controller failure rolls back BOTH upload AND SQLite record.
	srv.SetBandwidthLimitStore(sm.BandwidthLimitStore())
	srv.SetBandwidthController(&failingBandwidthController{
		ScopeBandwidthController: fm,
		setNodeErr: func(kind forward.BandwidthLimitKind, bps int64) error {
			if kind == forward.BandwidthDownload {
				return errors.New("boom download")
			}
			return nil
		},
	})
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 5555, DownloadBps: 6666})
	require.NoError(t, err)
	assert.Equal(t, int32(600), setRsp.GetCode())
	up, ok = fm.GetNodeBandwidthLimit(forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(1024), up)
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeNode, "")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(1024), rec.UploadBps)
	assert.Equal(t, int64(4096), rec.DownloadBps)

	// Restore real controller; verify removing both deletes SQLite row.
	srv.SetBandwidthController(fm)
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: -1, DownloadBps: -1})
	require.NoError(t, err)
	assert.Equal(t, int32(0), setRsp.GetCode())
	assert.Equal(t, int64(0), setRsp.GetUploadBps())
	assert.Equal(t, int64(0), setRsp.GetDownloadBps())
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeNode, "")
	require.NoError(t, err)
	assert.Nil(t, rec)

	// Controller failure when no prior store row existed deletes the newly written row.
	srv.SetBandwidthController(&failingBandwidthController{
		ScopeBandwidthController: fm,
		setNodeErr: func(kind forward.BandwidthLimitKind, bps int64) error {
			return errors.New("boom initial")
		},
	})
	setRsp, err = srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 777})
	require.NoError(t, err)
	assert.Equal(t, int32(600), setRsp.GetCode())
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeNode, "")
	require.NoError(t, err)
	assert.Nil(t, rec)
	srv.SetBandwidthController(fm)

	// Both ctrl and store nil -> Code=600.
	uninit := &EndNodeServer{}
	setRsp, err = uninit.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 100})
	require.NoError(t, err)
	assert.Equal(t, int32(600), setRsp.GetCode())
}

func TestInboundBandwidth_ValidationAliasesAndFailClosed(t *testing.T) {
	srv, sm, fm, cm := newBandwidthTestEnv(t)
	ctx := context.Background()

	sb := newBWTestContainer("singbox", "sb-in")
	hy := newBWTestContainer(contracts.ContainerHysteria, "hy-in")
	hy.metas["meta-only"] = contracts.InboundMeta{InboundType: contracts.InboundTypeDirect}
	cm.SetForTest("singbox", sb)
	cm.SetForTest(contracts.ContainerHysteria, hy)

	// Validation errors.
	for _, tc := range []struct {
		name string
		req  *proto.SetInboundBandwidthReq
	}{
		{"empty container", &proto.SetInboundBandwidthReq{Container: "", Name: "sb-in", UploadBps: 100}},
		{"empty name", &proto.SetInboundBandwidthReq{Container: "singbox", Name: "   ", UploadBps: 100}},
		{"sentinel below -1", &proto.SetInboundBandwidthReq{Container: "singbox", Name: "sb-in", DownloadBps: -2}},
		{"missing container", &proto.SetInboundBandwidthReq{Container: "xray", Name: "sb-in", UploadBps: 100}},
		{"missing inbound", &proto.SetInboundBandwidthReq{Container: "singbox", Name: "nope", UploadBps: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rsp, err := srv.SetInboundBandwidth(ctx, tc.req)
			require.NoError(t, err)
			assert.Equal(t, int32(601), rsp.GetCode(), "msg=%s", rsp.GetMsg())
		})
	}

	// Nil containerMgr -> Code=600.
	nilCM := &EndNodeServer{}
	nilCM.SetBandwidthController(fm)
	rsp, err := nilCM.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{Container: "xray", Name: "x", UploadBps: 100})
	require.NoError(t, err)
	assert.Equal(t, int32(600), rsp.GetCode())

	// Alias normalization: "sing-box" -> "singbox", "hysteria2" -> "hysteria".
	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "sing-box",
		Name:        " sb-in ",
		UploadBps:   1000,
		DownloadBps: 2000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp.GetCode(), rsp.GetMsg())
	assert.Equal(t, int64(1000), rsp.GetUploadBps())
	assert.Equal(t, int64(2000), rsp.GetDownloadBps())

	rec, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "singbox:sb-in")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(1000), rec.UploadBps)
	assert.Equal(t, int64(2000), rec.DownloadBps)

	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container: "HYSTERIA2",
		Name:      "hy-in",
		UploadBps: 3000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp.GetCode(), rsp.GetMsg())
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "hysteria:hy-in")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(3000), rec.UploadBps)
	assert.Equal(t, int64(0), rec.DownloadBps)

	// Inbound found via InboundMetaProvider fallback succeeds.
	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "hysteria2",
		Name:        "meta-only",
		DownloadBps: 512,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp.GetCode(), rsp.GetMsg())

	// Sentinel merge: remove upload (-1), keep download (0) on singbox:sb-in.
	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "singbox",
		Name:        "sb-in",
		UploadBps:   -1,
		DownloadBps: 0,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp.GetCode(), rsp.GetMsg())
	assert.Equal(t, int64(0), rsp.GetUploadBps())
	assert.Equal(t, int64(2000), rsp.GetDownloadBps())

	// Fail-closed on store Upsert error.
	srv.SetBandwidthLimitStore(&failingBandwidthStore{
		BandwidthLimitStore: sm.BandwidthLimitStore(),
		upsertErr:           errors.New("disk full"),
	})
	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "sing-box",
		Name:        "sb-in",
		UploadBps:   8888,
		DownloadBps: -1,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), rsp.GetCode())
	down, ok := fm.GetInboundBandwidthLimit("singbox", "sb-in", forward.BandwidthDownload)
	assert.True(t, ok)
	assert.Equal(t, int64(2000), down)
	_, ok = fm.GetInboundBandwidthLimit("singbox", "sb-in", forward.BandwidthUpload)
	assert.False(t, ok)

	// Controller apply failure restores previous SQLite record for inbound.
	srv.SetBandwidthLimitStore(sm.BandwidthLimitStore())
	srv.SetBandwidthController(&failingBandwidthController{
		ScopeBandwidthController: fm,
		setInboundErr: func(ct contracts.ContainerType, tag string, kind forward.BandwidthLimitKind, bps int64) error {
			return errors.New("ctrl down")
		},
	})
	rsp, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "sing-box",
		Name:        "sb-in",
		UploadBps:   7777,
		DownloadBps: 9999,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), rsp.GetCode())
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "singbox:sb-in")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(0), rec.UploadBps)
	assert.Equal(t, int64(2000), rec.DownloadBps)
}

func TestBandwidth_ReloadSimulationFromSQLite(t *testing.T) {
	srv, sm, _, cm := newBandwidthTestEnv(t)
	ctx := context.Background()

	cm.SetForTest(contracts.ContainerXray, newBWTestContainer(contracts.ContainerXray, "vless-1"))
	_, err := srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 1111, DownloadBps: 2222})
	require.NoError(t, err)
	_, err = srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "xray",
		Name:        "vless-1",
		UploadBps:   333,
		DownloadBps: 444,
	})
	require.NoError(t, err)

	// Fresh ForwardManager simulates process restart.
	freshFM, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   33000,
		MaxPort:   33999,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = freshFM.Close() })

	records, err := sm.BandwidthLimitStore().List("")
	require.NoError(t, err)
	require.Len(t, records, 2)
	for _, rec := range records {
		switch rec.Scope {
		case store.BandwidthScopeNode:
			require.NoError(t, freshFM.SetNodeBandwidthLimit(forward.BandwidthUpload, rec.UploadBps))
			require.NoError(t, freshFM.SetNodeBandwidthLimit(forward.BandwidthDownload, rec.DownloadBps))
		case store.BandwidthScopeInbound:
			rawCT, rawTag, ok := strings.Cut(rec.TargetKey, ":")
			require.True(t, ok)
			ct := contracts.NormalizeContainerType(rawCT)
			require.NoError(t, freshFM.SetInboundBandwidthLimit(ct, rawTag, forward.BandwidthUpload, rec.UploadBps))
			require.NoError(t, freshFM.SetInboundBandwidthLimit(ct, rawTag, forward.BandwidthDownload, rec.DownloadBps))
		}
	}

	up, ok := freshFM.GetNodeBandwidthLimit(forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(1111), up)
	down, ok := freshFM.GetNodeBandwidthLimit(forward.BandwidthDownload)
	assert.True(t, ok)
	assert.Equal(t, int64(2222), down)

	inUp, ok := freshFM.GetInboundBandwidthLimit(contracts.ContainerXray, "vless-1", forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(333), inUp)
	inDown, ok := freshFM.GetInboundBandwidthLimit(contracts.ContainerXray, "vless-1", forward.BandwidthDownload)
	assert.True(t, ok)
	assert.Equal(t, int64(444), inDown)
}

func TestBandwidth_EchoOnListGetInboundAndGetStatus(t *testing.T) {
	srv, sm, fm, cm := newBandwidthTestEnv(t)
	ctx := context.Background()

	cm.SetForTest(contracts.ContainerXray, newBWTestContainer(contracts.ContainerXray, "in-a", "in-b"))

	rsp, err := srv.SetNodeBandwidth(ctx, &proto.SetNodeBandwidthReq{UploadBps: 5000, DownloadBps: 9000})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp.GetCode())

	inRsp, err := srv.SetInboundBandwidth(ctx, &proto.SetInboundBandwidthReq{
		Container:   "xray",
		Name:        "in-a",
		UploadBps:   700,
		DownloadBps: 800,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), inRsp.GetCode())

	// ListInbound echoes limits.
	listRsp, err := srv.ListInbound(ctx, &proto.ListInboundReq{})
	require.NoError(t, err)
	require.Len(t, listRsp.GetInbounds(), 2)
	assert.Equal(t, "in-a", listRsp.Inbounds[0].GetName())
	assert.Equal(t, int64(700), listRsp.Inbounds[0].GetUploadBps())
	assert.Equal(t, int64(800), listRsp.Inbounds[0].GetDownloadBps())
	assert.Equal(t, "in-b", listRsp.Inbounds[1].GetName())
	assert.Equal(t, int64(0), listRsp.Inbounds[1].GetUploadBps())
	assert.Equal(t, int64(0), listRsp.Inbounds[1].GetDownloadBps())

	// GetInbound single-tag echoes limits.
	singleRsp, err := srv.GetInbound(ctx, &proto.GetInboundReq{Tag: "in-a"})
	require.NoError(t, err)
	require.Equal(t, int32(0), singleRsp.GetCode(), singleRsp.GetMsg())
	var detail inbound.Detail
	require.NoError(t, json.Unmarshal([]byte(singleRsp.GetData()), &detail))
	assert.Equal(t, int64(700), detail.UploadBps)
	assert.Equal(t, int64(800), detail.DownloadBps)

	// GetInbound list echoes limits.
	allRsp, err := srv.GetInbound(ctx, &proto.GetInboundReq{})
	require.NoError(t, err)
	require.Equal(t, int32(0), allRsp.GetCode(), allRsp.GetMsg())
	var details []inbound.Detail
	require.NoError(t, json.Unmarshal([]byte(allRsp.GetData()), &details))
	require.Len(t, details, 2)
	assert.Equal(t, "in-a", details[0].Tag)
	assert.Equal(t, int64(700), details[0].UploadBps)
	assert.Equal(t, int64(800), details[0].DownloadBps)
	assert.Equal(t, "in-b", details[1].Tag)
	assert.Equal(t, int64(0), details[1].UploadBps)
	assert.Equal(t, int64(0), details[1].DownloadBps)

	// GetStatus echoes node limits.
	statusRsp, err := srv.GetStatus(ctx, &proto.GetStatusReq{})
	require.NoError(t, err)
	require.Equal(t, int32(0), statusRsp.GetCode())
	require.NotNil(t, statusRsp.GetStatus())
	assert.Equal(t, int64(5000), statusRsp.GetStatus().GetBandwidthUploadBps())
	assert.Equal(t, int64(9000), statusRsp.GetStatus().GetBandwidthDownloadBps())

	// Store fallback when controller is nil.
	fallbackSrv := &EndNodeServer{
		cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{Name: "bw-fallback"}},
		userMgr:      usermanager.NewUserManager(fm, "bw-fallback"),
		containerMgr: cm,
	}
	fallbackSrv.SetBandwidthLimitStore(sm.BandwidthLimitStore())
	fbNode, err := fallbackSrv.GetNodeBandwidth(ctx, &proto.GetNodeBandwidthReq{})
	require.NoError(t, err)
	assert.Equal(t, int64(5000), fbNode.GetUploadBps())
	assert.Equal(t, int64(9000), fbNode.GetDownloadBps())
	fbUp, fbDown := fallbackSrv.currentInboundBandwidth(contracts.ContainerXray, "in-a")
	assert.Equal(t, int64(700), fbUp)
	assert.Equal(t, int64(800), fbDown)
}

func TestFastAddAndDeleteInbound_BandwidthLifecycle(t *testing.T) {
	srv, sm, fm, cm := newBandwidthTestEnv(t)
	ctx := context.Background()

	xrayC := newBWTestContainer(contracts.ContainerXray)
	cm.SetForTest(contracts.ContainerXray, xrayC)

	// Negative bps rejected with Code=601 before creating inbound.
	badRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "bad-bw",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22001,
		Transport:          "tcp",
		Security:           "none",
		UploadBps:          -1,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), badRsp.GetCode())
	assert.Empty(t, xrayC.inbounds)

	// Positive bps persisted and applied.
	okRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "good-bw",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22002,
		Transport:          "tcp",
		Security:           "none",
		UploadBps:          1234,
		DownloadBps:        5678,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), okRsp.GetCode(), okRsp.GetMsg())

	rec, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:good-bw")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, int64(1234), rec.UploadBps)
	assert.Equal(t, int64(5678), rec.DownloadBps)

	up, ok := fm.GetInboundBandwidthLimit(contracts.ContainerXray, "good-bw", forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(1234), up)
	down, ok := fm.GetInboundBandwidthLimit(contracts.ContainerXray, "good-bw", forward.BandwidthDownload)
	assert.True(t, ok)
	assert.Equal(t, int64(5678), down)

	// DB persist error rolls back newly created inbound cleanly.
	srv.SetBandwidthLimitStore(&failingBandwidthStore{
		BandwidthLimitStore: sm.BandwidthLimitStore(),
		upsertErr:           errors.New("write denied"),
	})
	failRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "rollback-bw",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22003,
		Transport:          "tcp",
		Security:           "none",
		UploadBps:          100,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), failRsp.GetCode())
	_, exists := xrayC.inbounds["rollback-bw"]
	assert.False(t, exists, "inbound must be rolled back when bandwidth persist fails")
	assert.Contains(t, xrayC.removed, "rollback-bw")
	_, ok = fm.GetInboundBandwidthLimit(contracts.ContainerXray, "rollback-bw", forward.BandwidthUpload)
	assert.False(t, ok)

	// Controller apply error rolls back both newly created inbound AND store row.
	srv.SetBandwidthLimitStore(sm.BandwidthLimitStore())
	srv.SetBandwidthController(&failingBandwidthController{
		ScopeBandwidthController: fm,
		setInboundErr: func(ct contracts.ContainerType, tag string, kind forward.BandwidthLimitKind, bps int64) error {
			return errors.New("controller rejected")
		},
	})
	ctrlFailRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "rollback-ctrl",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22004,
		Transport:          "tcp",
		Security:           "none",
		UploadBps:          100,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), ctrlFailRsp.GetCode())
	_, exists = xrayC.inbounds["rollback-ctrl"]
	assert.False(t, exists)
	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:rollback-ctrl")
	require.NoError(t, err)
	assert.Nil(t, rec)

	// FastAddInbound with chain_uri rolls back auto-created chain outbound on bandwidth failure.
	srv.SetBandwidthLimitStore(&failingBandwidthStore{
		BandwidthLimitStore: sm.BandwidthLimitStore(),
		upsertErr:           errors.New("write denied"),
	})
	srv.SetBandwidthController(fm)
	chainFailRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "rollback-chain",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22005,
		Transport:          "tcp",
		Security:           "none",
		InboundType:        "chain",
		ChainUri:           "socks5://u:p@198.51.100.11:1080#Exit",
		UploadBps:          100,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), chainFailRsp.GetCode())
	_, exists = xrayC.inbounds["rollback-chain"]
	assert.False(t, exists)
	_, obExists := xrayC.outbounds["chain-rollback-chain"]
	assert.False(t, obExists, "auto-created chain outbound must be rolled back on bandwidth failure")
	assert.Contains(t, xrayC.removedOutbounds, "chain-rollback-chain")

	// FastAddInbound reusing a pre-existing outbound_tag must NOT delete that outbound on bandwidth failure.
	xrayC.outbounds["shared-ob"] = contracts.OutboundSpec{
		Tag:       "shared-ob",
		URI:       "socks5://u:p@198.51.100.12:1080#Shared",
		ManagedBy: contracts.OutboundManagedByChainInbound,
	}
	reuseFailRsp, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		ContainerType:      "xray",
		Tag:                "rollback-reuse",
		InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
		Port:               22006,
		Transport:          "tcp",
		Security:           "none",
		InboundType:        "chain",
		OutboundTag:        "shared-ob",
		UploadBps:          100,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), reuseFailRsp.GetCode())
	_, exists = xrayC.inbounds["rollback-reuse"]
	assert.False(t, exists)
	_, obExists = xrayC.outbounds["shared-ob"]
	assert.True(t, obExists, "pre-existing outbound must not be deleted on rollback")
	srv.SetBandwidthLimitStore(sm.BandwidthLimitStore())

	// DeleteInboundByName removes bandwidth_limits row & drops controller entry.
	srv.SetBandwidthController(fm)
	delRsp, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray",
		Name:      "good-bw",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), delRsp.GetCode(), delRsp.GetMsg())

	rec, err = sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:good-bw")
	require.NoError(t, err)
	assert.Nil(t, rec)
	_, ok = fm.GetInboundBandwidthLimit(contracts.ContainerXray, "good-bw", forward.BandwidthUpload)
	assert.False(t, ok)
	_, ok = fm.GetInboundBandwidthLimit(contracts.ContainerXray, "good-bw", forward.BandwidthDownload)
	assert.False(t, ok)
}

func TestGRPCDispatch_BandwidthMethodsEndToEnd(t *testing.T) {
	// Verify methodRspMap covers all 3 new RPCs.
	for _, method := range []string{"GetNodeBandwidth", "SetNodeBandwidth", "SetInboundBandwidth"} {
		rsp, err := newEmptyRsp("/proto.EndNodeAccess/" + method)
		require.NoError(t, err)
		require.NotNil(t, rsp, "methodRspMap missing %s", method)
	}

	const clusterToken = "bw-e2e-cluster-token"
	clusterMgr, _, err := cluster.NewEndNodeClusterManagerFromConfig(
		cluster.ClusterInitConfig{ClusterToken: clusterToken},
		cluster.NodeInitConfig{Name: "bw-self", Host: "127.0.0.1", Port: 5000, ID: "bw-self-id"},
	)
	require.NoError(t, err)
	pinLocalNodeFields(t, "bw-self", "127.0.0.1", 5000, "bw-self-id", "bw-local-tok")

	callerClaim := &proto.Node{Name: "bw-caller", NodeId: "bw-caller-id", Host: "10.0.0.9", Port: 5001}
	res := clusterMgr.ResolveRegistration(callerClaim, "caller-in-tok", time.Now().Unix())
	require.NotNil(t, res.Node)
	res.Node.SetRecvHeartBeatTime(time.Now().Unix())
	callerLocal := &cluster.LocalNode{
		Node: proto.Node{
			Name:   "bw-caller",
			NodeId: "bw-caller-id",
			Host:   "10.0.0.9",
			Port:   5001,
		},
		Token: "caller-in-tok",
	}

	srv, sm, fm, cm := newBandwidthTestEnv(t)
	srv.Name = "bw-self"
	srv.clusterState = clusterMgr
	cm.SetForTest(contracts.ContainerXray, newBWTestContainer(contracts.ContainerXray, "grpc-in"))

	port, _ := startServerWithInterceptor(t, srv, clusterToken)

	// Unauthenticated request returns typed Code=400 instead of nil-prototype panic.
	badAuthOK, badAuthRsp, _ := srv.authRemoteNode(&proto.SetNodeBandwidthReq{
		NodeAuthInfo: &proto.NodeAuthInfo{
			Node:  &proto.Node{Name: "bad-peer"},
			Token: "wrong-token",
		},
	}, "/proto.EndNodeAccess/SetNodeBandwidth")
	assert.False(t, badAuthOK)
	typedBad, ok := badAuthRsp.(*proto.SetNodeBandwidthRsp)
	require.True(t, ok, "expected *proto.SetNodeBandwidthRsp, got %T", badAuthRsp)
	assert.Equal(t, int32(400), typedBad.GetCode())

	target := &cluster.Node{
		Node: &proto.Node{Name: "bw-self", NodeId: "bw-self-id", Host: "127.0.0.1", Port: port},
	}
	target.SetOutToken("caller-in-tok")
	target.SetReportHeartBeatTime(time.Now().Unix())
	cli := rpcClient.NewEndNodeClient([]*cluster.Node{target}, callerLocal)

	// SetNodeBandwidth over real gRPC + EncryptMessageCodec + unaryServerInterceptor.
	succMap, failedMap, err := cli.ReqToMultiEndNodeServer(context.Background(), rpcClient.SetNodeBandwidthReqType, &proto.SetNodeBandwidthReq{
		UploadBps:   2500,
		DownloadBps: 5000,
	}, clusterToken)
	require.NoError(t, err)
	require.Empty(t, failedMap)
	require.Len(t, succMap, 1)
	setNodeRsp, ok := succMap["bw-self"].(*proto.SetNodeBandwidthRsp)
	require.True(t, ok, "got %T", succMap["bw-self"])
	assert.Equal(t, int64(2500), setNodeRsp.GetUploadBps())
	assert.Equal(t, int64(5000), setNodeRsp.GetDownloadBps())

	// GetNodeBandwidth over real gRPC.
	succMap, failedMap, err = cli.ReqToMultiEndNodeServer(context.Background(), rpcClient.GetNodeBandwidthReqType, &proto.GetNodeBandwidthReq{}, clusterToken)
	require.NoError(t, err)
	require.Empty(t, failedMap)
	require.Len(t, succMap, 1)
	getNodeRsp, ok := succMap["bw-self"].(*proto.GetNodeBandwidthRsp)
	require.True(t, ok, "got %T", succMap["bw-self"])
	assert.Equal(t, int64(2500), getNodeRsp.GetUploadBps())
	assert.Equal(t, int64(5000), getNodeRsp.GetDownloadBps())

	// SetInboundBandwidth over real gRPC.
	succMap, failedMap, err = cli.ReqToMultiEndNodeServer(context.Background(), rpcClient.SetInboundBandwidthReqType, &proto.SetInboundBandwidthReq{
		Container:   "xray",
		Name:        "grpc-in",
		UploadBps:   600,
		DownloadBps: 900,
	}, clusterToken)
	require.NoError(t, err)
	require.Empty(t, failedMap)
	require.Len(t, succMap, 1)
	setInRsp, ok := succMap["bw-self"].(*proto.SetInboundBandwidthRsp)
	require.True(t, ok, "got %T", succMap["bw-self"])
	assert.Equal(t, int64(600), setInRsp.GetUploadBps())
	assert.Equal(t, int64(900), setInRsp.GetDownloadBps())

	// Confirm persisted in SQLite and applied on ForwardManager.
	inRec, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:grpc-in")
	require.NoError(t, err)
	require.NotNil(t, inRec)
	assert.Equal(t, int64(600), inRec.UploadBps)
	assert.Equal(t, int64(900), inRec.DownloadBps)
	up, ok := fm.GetInboundBandwidthLimit(contracts.ContainerXray, "grpc-in", forward.BandwidthUpload)
	assert.True(t, ok)
	assert.Equal(t, int64(600), up)
}

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

type outboundStubContainer struct {
	ct            contracts.ContainerType
	supportsChain bool
	validateErr   error
	addErr        error
	updateErr     error
	removeErr     error

	mu        sync.Mutex
	outbounds map[string]contracts.OutboundSpec
	seq       int64
}

func newOutboundStubContainer(ct contracts.ContainerType, supportsChain bool) *outboundStubContainer {
	return &outboundStubContainer{
		ct:            ct,
		supportsChain: supportsChain,
		outbounds:     make(map[string]contracts.OutboundSpec),
		seq:           1000,
	}
}

func (c *outboundStubContainer) Init(any) error                                   { return nil }
func (c *outboundStubContainer) Start() error                                     { return nil }
func (c *outboundStubContainer) Stop() error                                      { return nil }
func (c *outboundStubContainer) Restart() error                                   { return nil }
func (c *outboundStubContainer) Reload() error                                    { return nil }
func (c *outboundStubContainer) IsRunning() bool                                  { return true }
func (c *outboundStubContainer) Version() string                                  { return "test" }
func (c *outboundStubContainer) Type() contracts.ContainerType                    { return c.ct }
func (c *outboundStubContainer) ConfigFile() string                               { return "" }
func (c *outboundStubContainer) GetRunFunc() (func() error, func() error)         { return nil, nil }
func (c *outboundStubContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *outboundStubContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *outboundStubContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *outboundStubContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *outboundStubContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *outboundStubContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, nil
}
func (c *outboundStubContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

func (c *outboundStubContainer) SupportsChainOutbound() bool { return c.supportsChain }
func (c *outboundStubContainer) ValidateChainURI(rawURI string) error {
	if c.validateErr != nil {
		return c.validateErr
	}
	_, err := chain.ParseURI(rawURI)
	return err
}

func (c *outboundStubContainer) AddOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	if c.addErr != nil {
		return c.addErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.outbounds[spec.Tag]; exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundExists, spec.Tag)
	}
	c.seq++
	cp := spec.Clone()
	cp.ContainerType = c.ct
	cp.CreatedAt = c.seq
	cp.UpdatedAt = c.seq
	c.outbounds[spec.Tag] = cp
	return nil
}

func (c *outboundStubContainer) UpdateOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	if c.updateErr != nil {
		return c.updateErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, exists := c.outbounds[spec.Tag]
	if !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, spec.Tag)
	}
	c.seq++
	cp := spec.Clone()
	cp.ContainerType = c.ct
	cp.CreatedAt = prev.CreatedAt
	cp.ManagedBy = prev.ManagedBy
	cp.UpdatedAt = c.seq
	c.outbounds[spec.Tag] = cp
	return nil
}

func (c *outboundStubContainer) RemoveOutbound(_ context.Context, tag string) error {
	if c.removeErr != nil {
		return c.removeErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.outbounds[tag]; !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, tag)
	}
	delete(c.outbounds, tag)
	return nil
}

func (c *outboundStubContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spec, ok := c.outbounds[tag]
	if !ok {
		return contracts.OutboundSpec{}, false
	}
	return spec.Clone(), true
}

func (c *outboundStubContainer) ListOutbounds() []contracts.OutboundSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]contracts.OutboundSpec, 0, len(c.outbounds))
	for _, spec := range c.outbounds {
		out = append(out, spec.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out
}

type nonOutboundStubContainer struct {
	ct contracts.ContainerType
}

func (c *nonOutboundStubContainer) Init(any) error                                   { return nil }
func (c *nonOutboundStubContainer) Start() error                                     { return nil }
func (c *nonOutboundStubContainer) Stop() error                                      { return nil }
func (c *nonOutboundStubContainer) Restart() error                                   { return nil }
func (c *nonOutboundStubContainer) Reload() error                                    { return nil }
func (c *nonOutboundStubContainer) IsRunning() bool                                  { return true }
func (c *nonOutboundStubContainer) Version() string                                  { return "test" }
func (c *nonOutboundStubContainer) Type() contracts.ContainerType                    { return c.ct }
func (c *nonOutboundStubContainer) ConfigFile() string                               { return "" }
func (c *nonOutboundStubContainer) GetRunFunc() (func() error, func() error)         { return nil, nil }
func (c *nonOutboundStubContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *nonOutboundStubContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *nonOutboundStubContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *nonOutboundStubContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *nonOutboundStubContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *nonOutboundStubContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, nil
}
func (c *nonOutboundStubContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

type mockExitRevokeServer struct {
	proto.UnimplementedEndNodeAccessServer
	mu         sync.Mutex
	revokedIDs []string
	onRevoke   func(relayID string)
}

func (m *mockExitRevokeServer) RevokeChainRelay(_ context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	m.mu.Lock()
	m.revokedIDs = append(m.revokedIDs, req.GetRelayId())
	fn := m.onRevoke
	m.mu.Unlock()
	if fn != nil {
		fn(req.GetRelayId())
	}
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

func newOutboundRPCTestServer(t *testing.T) (*EndNodeServer, *container.ContainerMgr, *outboundStubContainer, *outboundStubContainer) {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "rpc-ob.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	cm := container.NewContainerMgr(sm, container.BuildOptions{})
	xrayStub := newOutboundStubContainer(contracts.ContainerXray, true)
	mihomoStub := newOutboundStubContainer(contracts.ContainerMihomo, true)
	cm.SetForTest(contracts.ContainerXray, xrayStub)
	cm.SetForTest(contracts.ContainerMihomo, mihomoStub)
	cm.SetForTest(contracts.ContainerSnell, &nonOutboundStubContainer{ct: contracts.ContainerSnell})

	srv := &EndNodeServer{
		Name:         "entry-a",
		Host:         "198.51.100.1",
		cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{ProxyHost: "entry-a.example.com"}},
		containerMgr: cm,
	}
	return srv, cm, xrayStub, mihomoStub
}

func TestMethodRspMap_ContainsOutboundMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		want   any
	}{
		{"/proto.EndNodeAccess/AddOutbound", &proto.OutboundOpRsp{}},
		{"/proto.EndNodeAccess/UpdateOutbound", &proto.OutboundOpRsp{}},
		{"/proto.EndNodeAccess/DeleteOutbound", &proto.OutboundOpRsp{}},
		{"/proto.EndNodeAccess/ListOutbounds", &proto.ListOutboundsRsp{}},
	} {
		rsp1, err := newEmptyRsp(tc.method)
		require.NoError(t, err)
		require.IsType(t, tc.want, rsp1)
		rsp2, err := newEmptyRsp(tc.method)
		require.NoError(t, err)
		require.NotSame(t, rsp1, rsp2)
	}
}

func TestOutboundRPC_CRUD_Validation_AndRedaction(t *testing.T) {
	srv, _, xrayStub, _ := newOutboundRPCTestServer(t)
	ctx := context.Background()

	const (
		secretPass = "super-secret-outbound-pw-777"
		loopSecret = "loop-secret-must-not-leak-888"
		rawURI     = "socks5://alice:" + secretPass + "@203.0.113.10:1080#HK-Exit"
		updatedURI = "socks5://bob:" + secretPass + "@203.0.113.20:2080#JP-Exit"
	)

	// Uninitialized containerMgr -> 600.
	uninitSrv := &EndNodeServer{}
	addRsp, err := uninitSrv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "t1", Uri: rawURI})
	require.NoError(t, err)
	assert.Equal(t, int32(600), addRsp.GetCode())

	// Validation errors -> 601.
	for _, tc := range []struct {
		name string
		req  *proto.OutboundOpReq
	}{
		{"empty_container", &proto.OutboundOpReq{Container: "", Tag: "t1", Uri: rawURI}},
		{"reserved_tag", &proto.OutboundOpReq{Container: "xray", Tag: "DIRECT", Uri: rawURI}},
		{"reserved_prefix_tag", &proto.OutboundOpReq{Container: "xray", Tag: "__out__x", Uri: rawURI}},
		{"empty_uri", &proto.OutboundOpReq{Container: "xray", Tag: "t1", Uri: ""}},
		{"unsupported_snell", &proto.OutboundOpReq{Container: "snell", Tag: "t1", Uri: rawURI}},
		{"missing_container", &proto.OutboundOpReq{Container: "singbox", Tag: "t1", Uri: rawURI}},
		{"loopback_rejected", &proto.OutboundOpReq{Container: "xray", Tag: "t1", Uri: "socks5://u:" + loopSecret + "@127.0.0.1:1080"}},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			rsp, err := srv.AddOutbound(ctx, tc.req)
			require.NoError(t, err)
			assert.Equal(t, int32(601), rsp.GetCode(), "msg=%s", rsp.GetMsg())
			assert.NotContains(t, rsp.GetMsg(), loopSecret)
			assert.NotContains(t, rsp.GetMsg(), secretPass)
		})
	}

	// Container ValidateChainURI rejection sanitizes secret.
	xrayStub.validateErr = fmt.Errorf("bad uri %s", rawURI)
	valRsp, err := srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "bad-uri", Uri: rawURI})
	require.NoError(t, err)
	assert.Equal(t, int32(601), valRsp.GetCode())
	assert.NotContains(t, valRsp.GetMsg(), secretPass)
	assert.NotContains(t, valRsp.GetMsg(), "alice")
	xrayStub.validateErr = nil

	// Add to xray and mihomo.
	addRsp, err = srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "z-hk", Uri: rawURI})
	require.NoError(t, err)
	require.Equal(t, int32(0), addRsp.GetCode(), addRsp.GetMsg())
	require.NotNil(t, addRsp.GetOutbound())
	assert.Equal(t, "z-hk", addRsp.GetOutbound().GetTag())
	assert.Equal(t, "xray", addRsp.GetOutbound().GetContainer())
	assert.Equal(t, "socks5", addRsp.GetOutbound().GetProtocol())
	assert.Equal(t, "203.0.113.10:1080", addRsp.GetOutbound().GetTarget())
	assert.Equal(t, "HK-Exit", addRsp.GetOutbound().GetRemark())
	assert.NotContains(t, addRsp.String(), secretPass)
	assert.NotContains(t, addRsp.String(), "alice")
	createdAt := addRsp.GetOutbound().GetCreatedAt()

	// Duplicate -> 602.
	dupRsp, err := srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "z-hk", Uri: rawURI})
	require.NoError(t, err)
	assert.Equal(t, int32(602), dupRsp.GetCode())
	assert.NotContains(t, dupRsp.GetMsg(), secretPass)

	_, err = srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "a-us", Uri: rawURI, Remark: "US"})
	require.NoError(t, err)
	_, err = srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "mihomo", Tag: "m-1", Uri: rawURI, Remark: "Mihomo"})
	require.NoError(t, err)

	// ListOutbounds with "" skips snell and sorts by (container, tag).
	listRsp, err := srv.ListOutbounds(ctx, &proto.ListOutboundsReq{Container: ""})
	require.NoError(t, err)
	require.Equal(t, int32(0), listRsp.GetCode())
	require.Len(t, listRsp.GetOutbounds(), 3)
	assert.Equal(t, "mihomo:m-1", listRsp.GetOutbounds()[0].GetContainer()+":"+listRsp.GetOutbounds()[0].GetTag())
	assert.Equal(t, "xray:a-us", listRsp.GetOutbounds()[1].GetContainer()+":"+listRsp.GetOutbounds()[1].GetTag())
	assert.Equal(t, "xray:z-hk", listRsp.GetOutbounds()[2].GetContainer()+":"+listRsp.GetOutbounds()[2].GetTag())
	assert.NotContains(t, listRsp.String(), secretPass)

	// ListOutbounds with unsupported or missing container -> 601.
	badList, err := srv.ListOutbounds(ctx, &proto.ListOutboundsReq{Container: "snell"})
	require.NoError(t, err)
	assert.Equal(t, int32(601), badList.GetCode())
	badList, err = srv.ListOutbounds(ctx, &proto.ListOutboundsReq{Container: "singbox"})
	require.NoError(t, err)
	assert.Equal(t, int32(601), badList.GetCode())

	// Update preserves created_at and updates target/remark.
	updRsp, err := srv.UpdateOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "z-hk", Uri: updatedURI, Remark: "JP Updated"})
	require.NoError(t, err)
	require.Equal(t, int32(0), updRsp.GetCode(), updRsp.GetMsg())
	assert.Equal(t, "203.0.113.20:2080", updRsp.GetOutbound().GetTarget())
	assert.Equal(t, "JP Updated", updRsp.GetOutbound().GetRemark())
	assert.Equal(t, createdAt, updRsp.GetOutbound().GetCreatedAt())
	assert.Greater(t, updRsp.GetOutbound().GetUpdatedAt(), createdAt)

	// Update missing -> 604.
	missUpd, err := srv.UpdateOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "missing", Uri: updatedURI})
	require.NoError(t, err)
	assert.Equal(t, int32(604), missUpd.GetCode())

	// Delete success + delete again -> 604.
	delRsp, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "z-hk"})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delRsp.GetCode())
	delAgain, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "z-hk"})
	require.NoError(t, err)
	assert.Equal(t, int32(604), delAgain.GetCode())

	// Unexpected runtime error -> 600 (sanitized).
	xrayStub.addErr = errors.New("db write failed for " + rawURI)
	intRsp, err := srv.AddOutbound(ctx, &proto.OutboundOpReq{Container: "xray", Tag: "err-tag", Uri: rawURI})
	require.NoError(t, err)
	assert.Equal(t, int32(600), intRsp.GetCode())
	assert.NotContains(t, intRsp.GetMsg(), secretPass)
}

func TestOutboundRPC_CascadeRevokeAfterLockRelease(t *testing.T) {
	const token = "outbound-cascade-token"
	pinLocalNodeFields(t, "entry-a", "127.0.0.1", 0, "id-entry", token)

	srv, _, _, _ := newOutboundRPCTestServer(t)

	exitMock := &mockExitRevokeServer{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(token)))
	proto.RegisterEndNodeAccessServer(gs, exitMock)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	exitNode := &cluster.Node{
		Node: &proto.Node{
			Name:   "exit-b",
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: "id-exit",
		},
		CreateTime: now,
	}
	exitNode.SetInToken(token)
	exitNode.SetOutToken(token)
	exitNode.SetRecvHeartBeatTime(now)
	exitNode.SetReportHeartBeatTime(now)
	t.Cleanup(exitNode.CloseConn)
	srv.clusterState = &outboundFakeClusterState{token: token, node: exitNode}

	// Callback executed while exitMock handles RevokeChainRelay:
	// proving s.inboundOpMu and container opMu are ALREADY released (no deadlock!).
	lockFree := make(chan bool, 1)
	exitMock.onRevoke = func(relayID string) {
		locked := srv.inboundOpMu.TryLock()
		if locked {
			srv.inboundOpMu.Unlock()
		}
		lockFree <- locked
	}

	ctx := context.Background()
	ref1 := &proto.ChainRef{ExitNodeId: "id-exit", ExitNodeName: "exit-b", ExitContainer: "mihomo", ExitInboundTag: "ex-in", RelayId: "relay-1"}
	ref2 := &proto.ChainRef{ExitNodeId: "id-exit", ExitNodeName: "exit-b", ExitContainer: "mihomo", ExitInboundTag: "ex-in", RelayId: "relay-2"}

	addRsp, err := srv.AddOutbound(ctx, &proto.OutboundOpReq{
		Container: "xray", Tag: "ob-chain", Uri: "socks5://u:pw1@203.0.113.10:1080", ChainRef: ref1,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), addRsp.GetCode(), addRsp.GetMsg())

	// Keeping the same relay_id must NOT revoke.
	updSame, err := srv.UpdateOutbound(ctx, &proto.OutboundOpReq{
		Container: "xray", Tag: "ob-chain", Uri: "socks5://u:pw2@203.0.113.10:1080", ChainRef: ref1,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), updSame.GetCode())
	exitMock.mu.Lock()
	assert.Empty(t, exitMock.revokedIDs)
	exitMock.mu.Unlock()

	// Replacing relay_id with relay-2 MUST revoke relay-1 after releasing locks.
	updSwap, err := srv.UpdateOutbound(ctx, &proto.OutboundOpReq{
		Container: "xray", Tag: "ob-chain", Uri: "socks5://u:pw3@203.0.113.20:1080", ChainRef: ref2,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), updSwap.GetCode())
	require.NotNil(t, updSwap.GetPreviousChainRef())
	assert.Equal(t, "relay-1", updSwap.GetPreviousChainRef().GetRelayId())
	assert.True(t, <-lockFree, "inboundOpMu must be released before cascadeRevokeChainRelay on UpdateOutbound")

	// Deleting ob-chain MUST revoke relay-2 after releasing locks.
	delRsp, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "ob-chain"})
	require.NoError(t, err)
	require.Equal(t, int32(0), delRsp.GetCode())
	require.NotNil(t, delRsp.GetPreviousChainRef())
	assert.Equal(t, "relay-2", delRsp.GetPreviousChainRef().GetRelayId())
	assert.True(t, <-lockFree, "inboundOpMu must be released before cascadeRevokeChainRelay on DeleteOutbound")

	exitMock.mu.Lock()
	assert.Equal(t, []string{"relay-1", "relay-2"}, exitMock.revokedIDs)
	exitMock.mu.Unlock()
}

type outboundFakeClusterState struct {
	stubClusterState
	token string
	node  *cluster.Node
}

func (f *outboundFakeClusterState) GetClusterToken() string { return f.token }
func (f *outboundFakeClusterState) Get(key string) *cluster.Node {
	if f.node != nil && (f.node.GetNodeId() == key || f.node.GetName() == key) {
		return f.node
	}
	return nil
}
func (f *outboundFakeClusterState) GetAllNode() map[string]*cluster.Node {
	if f.node == nil {
		return nil
	}
	return map[string]*cluster.Node{f.node.GetNodeId(): f.node}
}

type fakeOutboundRPCClient struct {
	proto.EndNodeAccessClient
	addRsp    *proto.OutboundOpRsp
	addErr    error
	updateRsp *proto.OutboundOpRsp
	updateErr error
	deleteRsp *proto.OutboundOpRsp
	deleteErr error
	listRsp   *proto.ListOutboundsRsp
	listErr   error
}

func (f *fakeOutboundRPCClient) AddOutbound(context.Context, *proto.OutboundOpReq, ...grpc.CallOption) (*proto.OutboundOpRsp, error) {
	return f.addRsp, f.addErr
}
func (f *fakeOutboundRPCClient) UpdateOutbound(context.Context, *proto.OutboundOpReq, ...grpc.CallOption) (*proto.OutboundOpRsp, error) {
	return f.updateRsp, f.updateErr
}
func (f *fakeOutboundRPCClient) DeleteOutbound(context.Context, *proto.DeleteOutboundReq, ...grpc.CallOption) (*proto.OutboundOpRsp, error) {
	return f.deleteRsp, f.deleteErr
}
func (f *fakeOutboundRPCClient) ListOutbounds(context.Context, *proto.ListOutboundsReq, ...grpc.CallOption) (*proto.ListOutboundsRsp, error) {
	return f.listRsp, f.listErr
}

func TestOutboundRPCClient_ErrorCodesAndSanitization(t *testing.T) {
	const (
		secret = "client-secret-pw-999"
		rawURI = "socks5://usr:" + secret + "@203.0.113.10:1080"
	)
	opBytes, err := pb.Marshal(&proto.OutboundOpReq{Container: "xray", Tag: "ob1", Uri: rawURI})
	require.NoError(t, err)
	delBytes, err := pb.Marshal(&proto.DeleteOutboundReq{Container: "xray", Tag: "ob1"})
	require.NoError(t, err)
	listBytes, err := pb.Marshal(&proto.ListOutboundsReq{Container: "xray"})
	require.NoError(t, err)

	fake := &fakeOutboundRPCClient{
		addRsp:    &proto.OutboundOpRsp{Code: 602, Msg: "outbound already exists: " + rawURI},
		updateRsp: &proto.OutboundOpRsp{Code: 604, Msg: "outbound not found"},
		deleteRsp: &proto.OutboundOpRsp{Code: 601, Msg: "invalid tag"},
		listRsp:   &proto.ListOutboundsRsp{Code: 0, Outbounds: []*proto.OutboundInfo{{Tag: "ob1", Container: "xray"}}},
	}

	_, err = rpcClient.ReqAddOutbound(context.Background(), opBytes, fake, &proto.NodeAuthInfo{}, "tok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "[code=602]")
	assert.NotContains(t, err.Error(), secret)

	_, err = rpcClient.ReqUpdateOutbound(context.Background(), opBytes, fake, &proto.NodeAuthInfo{}, "tok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "[code=604]")

	_, err = rpcClient.ReqDeleteOutbound(context.Background(), delBytes, fake, &proto.NodeAuthInfo{}, "tok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "[code=601]")

	res, err := rpcClient.ReqListOutbounds(context.Background(), listBytes, fake, &proto.NodeAuthInfo{}, "tok")
	require.NoError(t, err)
	assert.Len(t, res.(*proto.ListOutboundsRsp).GetOutbounds(), 1)

	// Transport error also sanitized.
	fake.addErr = fmt.Errorf("rpc error: bad %s", rawURI)
	_, err = rpcClient.ReqAddOutbound(context.Background(), opBytes, fake, &proto.NodeAuthInfo{}, "tok")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	assert.False(t, strings.Contains(err.Error(), "usr:"))
}

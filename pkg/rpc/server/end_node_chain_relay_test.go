package server

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type relayStubContainer struct {
	chainContainerStub
	targets     map[string]*container.RelayTargetSpec
	resolveErrs map[string]error
	removeErr   error
	removedTags []string
}

func (c *relayStubContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if err, ok := c.resolveErrs[inboundTag]; ok {
		return nil, err
	}
	spec, ok := c.targets[inboundTag]
	if !ok {
		return nil, fmt.Errorf("inbound %q not found", inboundTag)
	}
	cp := *spec
	return &cp, nil
}

func (c *relayStubContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, authToken, remark string) (string, error) {
	spec, ok := c.targets[inboundTag]
	if !ok {
		return "", fmt.Errorf("inbound %q not found", inboundTag)
	}
	switch spec.Protocol {
	case contracts.ProtocolHysteria2:
		return fmt.Sprintf("hy2://%s@%s:%d?sni=edge.example.com#%s", authToken, host, bindPort, remark), nil
	default:
		return fmt.Sprintf("vless://%s@%s:%d?security=none#%s", authToken, host, bindPort, remark), nil
	}
}

func (c *relayStubContainer) RemoveInboundConfig(tag string) error {
	c.removedTags = append(c.removedTags, tag)
	if c.removeErr != nil {
		return c.removeErr
	}
	for i, inb := range c.inbounds {
		if inb.Tag() == tag {
			c.inbounds = append(c.inbounds[:i], c.inbounds[i+1:]...)
			break
		}
	}
	delete(c.metas, tag)
	return nil
}

func newRelayServerTestEnv(t *testing.T, minPort, maxPort uint32) (*EndNodeServer, *chainrelay.Manager, *forward.DefaultForwardManager, *container.ContainerMgr, *store.StoreManager) {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "rpc-relay.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: minPort,
		MaxPort: maxPort,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
	crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)

	srv := &EndNodeServer{
		Name:         "exit-b",
		Host:         "198.51.100.2",
		cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{ProxyHost: "exit-b.example.com"}},
		containerMgr: cm,
	}
	srv.SetInboundStore(sm.InboundStore())
	srv.SetChainRelayManager(crm)
	return srv, crm, fm, cm, sm
}

func TestMethodRspMap_ContainsChainRelayMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		want   any
	}{
		{"/proto.EndNodeAccess/ProvisionChainRelay", &proto.ProvisionChainRelayRsp{}},
		{"/proto.EndNodeAccess/RevokeChainRelay", &proto.RevokeChainRelayRsp{}},
	} {
		rsp, err := newEmptyRsp(tc.method)
		require.NoError(t, err)
		require.IsType(t, tc.want, rsp)
	}
}

func TestProvisionAndRevokeChainRelay_RPC(t *testing.T) {
	pinLocalNodeFields(t, "exit-b", "", 0, "node-id-b", localNode.Token)

	srv, crm, fm, cm, _ := newRelayServerTestEnv(t, 29100, 29130)

	hy := &relayStubContainer{
		chainContainerStub: chainContainerStub{
			captureContainer: captureContainer{kind: contracts.ContainerHysteria},
		},
		targets: map[string]*container.RelayTargetSpec{
			"hysteria-default": {
				ContainerType:  contracts.ContainerHysteria,
				InboundTag:     "hysteria-default",
				Protocol:       contracts.ProtocolHysteria2,
				TargetPort:     29443,
				Network:        "udp",
				NeedsAuthToken: true,
			},
		},
		resolveErrs: map[string]error{
			"nested-chain": fmt.Errorf("nesting forbidden: inbound %q is a chain inbound", "nested-chain"),
		},
	}
	cm.SetForTest(contracts.ContainerHysteria, hy)

	// 1. Validation failures -> Code 1101
	rsp, err := (&EndNodeServer{}).ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:  "hysteria",
		InboundTag: "hysteria-default",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1101), rsp.GetCode())

	rsp, err = srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container: "hysteria",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1101), rsp.GetCode())

	noHostSrv := &EndNodeServer{
		Name:          "exit-b",
		Host:          "0.0.0.0",
		containerMgr:  cm,
		chainRelayMgr: crm,
	}
	rsp, err = noHostSrv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:  "hysteria",
		InboundTag: "hysteria-default",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1101), rsp.GetCode())

	// 2. Nesting rejection -> Code 1101
	rsp, err = srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:  "hysteria",
		InboundTag: "nested-chain",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1101), rsp.GetCode())
	assert.Contains(t, rsp.GetMsg(), "nesting forbidden")

	// 3. Provision success with default remark & ProxyHost
	rsp, err = srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:        "hysteria2",
		InboundTag:       "hysteria-default",
		SourceNodeId:     "node-id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-hy-1",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp.GetCode(), "msg=%s", rsp.GetMsg())
	assert.NotEmpty(t, rsp.GetRelayId())
	assert.Equal(t, "hysteria2", rsp.GetProtocol())
	assert.Equal(t, "node-id-b", rsp.GetExitNodeId())
	assert.Equal(t, "exit-b", rsp.GetExitNodeName())
	assert.Contains(t, rsp.GetOutboundUri(), fmt.Sprintf("@exit-b.example.com:%d", rsp.GetBindPort()))
	assert.True(t, strings.HasSuffix(rsp.GetOutboundUri(), "#exit-b-hysteria-default"))

	// HostOverride overrides ProxyHost and custom Remark overrides fallback
	rsp2, err := srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:    "hysteria",
		InboundTag:   "hysteria-default",
		HostOverride: "override.example.com",
		Remark:       "CustomRemark",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp2.GetCode(), "msg=%s", rsp2.GetMsg())
	assert.Contains(t, rsp2.GetOutboundUri(), fmt.Sprintf("@override.example.com:%d", rsp2.GetBindPort()))
	assert.True(t, strings.HasSuffix(rsp2.GetOutboundUri(), "#CustomRemark"))

	// 4. RevokeChainRelay validation & idempotency
	revBad, err := srv.RevokeChainRelay(context.Background(), &proto.RevokeChainRelayReq{})
	require.NoError(t, err)
	assert.Equal(t, int32(1101), revBad.GetCode())

	for i := 0; i < 2; i++ {
		revOK, err := srv.RevokeChainRelay(context.Background(), &proto.RevokeChainRelayReq{RelayId: rsp.GetRelayId()})
		require.NoError(t, err)
		assert.Equal(t, int32(0), revOK.GetCode())
	}
	assert.Empty(t, fm.GetRulesByUser(chainrelay.RelayUsername(rsp.GetRelayId())))
}

func TestFastAddInbound_And_ListInbound_ChainRef(t *testing.T) {
	xray := &chainContainerStub{
		captureContainer: captureContainer{
			kind: contracts.ContainerXray,
			inbounds: []inbound.Inbound{
				&stubInbound{tag: "chain-ref-in"},
				&stubInbound{tag: "direct-plain"},
			},
		},
		supportsChain: true,
		metas: map[string]contracts.InboundMeta{
			"chain-ref-in": {
				InboundType:      contracts.InboundTypeChain,
				ChainOutboundURI: "hy2://tok@203.0.113.10:28001#exit-b",
				Remark:           "Exit B",
				ChainRef: &contracts.ChainRef{
					ExitNodeID:     "node-b-id",
					ExitNodeName:   "node-b",
					ExitContainer:  "hysteria",
					ExitInboundTag: "hysteria-default",
					RelayID:        "relay-xyz",
				},
			},
			"direct-plain": {
				InboundType: contracts.InboundTypeDirect,
				ChainRef:    &contracts.ChainRef{RelayID: "ignored-on-direct"},
			},
		},
	}
	cm := container.NewContainerMgr(nil, container.BuildOptions{})
	cm.SetForTest(contracts.ContainerXray, xray)
	certs := &certSpyMgr{certDir: t.TempDir()}
	srv := &EndNodeServer{
		cfg: appconfig.EndNodeConfig{
			AllowLoopbackChainTarget: false,
		},
		containerMgr: cm,
		certManager:  certs,
	}

	// 1. Direct inbound rejects chain_ref BEFORE ObtainNewCert
	badRsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		Domain:             "bad.example.com",
		Security:           "tls",
		InboundType:        "direct",
		ChainRef: &proto.ChainRef{
			ExitNodeName:   "node-b",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayId:        "relay-1",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1020), badRsp.GetCode())
	assert.Contains(t, badRsp.GetMsg(), "chain_ref")
	assert.Empty(t, certs.obtainCalls)

	// 2. Chain inbound passes *contracts.ChainRef in reqParams["chain_ref"]
	okRsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		Tag:                "entry-chain-1",
		Security:           "none",
		InboundType:        "chain",
		ChainUri:           "socks5://203.0.113.10:28001#exit-b",
		ChainRef: &proto.ChainRef{
			ExitNodeId:     "node-b-id",
			ExitNodeName:   "node-b",
			ExitContainer:  "hysteria2",
			ExitInboundTag: "hysteria-default",
			RelayId:        "relay-1",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), okRsp.GetCode(), "msg=%s", okRsp.GetMsg())
	gotRef, ok := xray.lastParams["chain_ref"].(*contracts.ChainRef)
	require.True(t, ok, "expected *contracts.ChainRef in reqParams[\"chain_ref\"], got %T", xray.lastParams["chain_ref"])
	assert.Equal(t, "node-b-id", gotRef.ExitNodeID)
	assert.Equal(t, "node-b", gotRef.ExitNodeName)
	assert.Equal(t, "hysteria", gotRef.ExitContainer)
	assert.Equal(t, "hysteria-default", gotRef.ExitInboundTag)
	assert.Equal(t, "relay-1", gotRef.RelayID)

	// 3. ListInbound populates info.ChainRef ONLY for chain inbounds with non-empty ChainRef
	listRsp, err := srv.ListInbound(context.Background(), &proto.ListInboundReq{})
	require.NoError(t, err)
	require.Len(t, listRsp.GetInbounds(), 2)
	// Sorted: chain-ref-in, direct-plain
	assert.Equal(t, "chain-ref-in", listRsp.GetInbounds()[0].GetName())
	require.NotNil(t, listRsp.GetInbounds()[0].GetChainRef())
	assert.Equal(t, "relay-xyz", listRsp.GetInbounds()[0].GetChainRef().GetRelayId())
	assert.Equal(t, "hysteria-default", listRsp.GetInbounds()[0].GetChainRef().GetExitInboundTag())
	assert.Equal(t, "direct-plain", listRsp.GetInbounds()[1].GetName())
	assert.Nil(t, listRsp.GetInbounds()[1].GetChainRef())
}

func TestDeleteInboundByName_ConflictForceAndCascadeRevoke(t *testing.T) {
	pinLocalNodeFields(t, "entry-a", "", 0, "id-a", "local-token")

	// 1. Conflict (602) and force=true cleanup on exit node
	t.Run("referenced inbound returns 602 unless force=true", func(t *testing.T) {
		srv, crm, fm, cm, sm := newRelayServerTestEnv(t, 29140, 29160)
		hy := &relayStubContainer{
			chainContainerStub: chainContainerStub{
				captureContainer: captureContainer{
					kind:     contracts.ContainerHysteria,
					inbounds: []inbound.Inbound{&stubInbound{tag: "hysteria-default"}},
				},
			},
			targets: map[string]*container.RelayTargetSpec{
				"hysteria-default": {
					ContainerType: contracts.ContainerHysteria,
					InboundTag:    "hysteria-default",
					Protocol:      contracts.ProtocolHysteria2,
					TargetPort:    29443,
					Network:       "udp",
				},
			},
		}
		cm.SetForTest(contracts.ContainerHysteria, hy)

		prov, err := crm.Provision(chainrelay.ProvisionRequest{
			ContainerType:    "hysteria",
			InboundTag:       "hysteria-default",
			Host:             "203.0.113.2",
			SourceNodeID:     "id-a",
			SourceNodeName:   "entry-a",
			SourceInboundTag: "chain-hy",
		})
		require.NoError(t, err)

		// Without force -> Code 602, RemoveInboundConfig NOT called, relay intact.
		delRsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
			Container: "hysteria",
			Name:      "hysteria-default",
			Force:     false,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(602), delRsp.GetCode())
		assert.Contains(t, delRsp.GetMsg(), "inbound hysteria:hysteria-default is referenced by active chain inbound(s): entry-a:chain-hy")
		assert.Contains(t, delRsp.GetMsg(), "pass force=true")
		assert.Empty(t, hy.removedTags)
		assert.Len(t, fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)), 1)

		// With force=true -> inbound removed AND relay revoked.
		delForceRsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
			Container: "hysteria",
			Name:      "hysteria-default",
			Force:     true,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), delForceRsp.GetCode(), "msg=%s", delForceRsp.GetMsg())
		assert.Equal(t, []string{"hysteria-default"}, hy.removedTags)
		assert.Empty(t, fm.GetRulesByUser(chainrelay.RelayUsername(prov.RelayID)))
		rec, err := sm.ChainRelayStore().Get(prov.RelayID)
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	// 2. Upstream delete cascades RevokeChainRelay over real encrypted gRPC
	t.Run("upstream chain delete cascades RevokeChainRelay to remote exit node", func(t *testing.T) {
		const clusterToken = "cascade-cluster-token"
		var mu sync.Mutex
		var revokedIDs []string

		exitRPC := &cascadeRevokeMockRPCServer{
			onRevoke: func(id string) {
				mu.Lock()
				revokedIDs = append(revokedIDs, id)
				mu.Unlock()
			},
		}

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)))
		proto.RegisterEndNodeAccessServer(gs, exitRPC)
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
				NodeId: "id-b",
			},
			CreateTime: now,
		}
		exitNode.SetOutToken("exit-out-tok")
		exitNode.SetReportHeartBeatTime(now)
		t.Cleanup(exitNode.CloseConn)

		cmCluster := cluster.NewEndNodeClusterManager()
		cmCluster.Token = clusterToken
		cmCluster.Add(exitNode)

		xray := &relayStubContainer{
			chainContainerStub: chainContainerStub{
				captureContainer: captureContainer{
					kind:     contracts.ContainerXray,
					inbounds: []inbound.Inbound{&stubInbound{tag: "chain-upstream"}},
				},
				metas: map[string]contracts.InboundMeta{
					"chain-upstream": {
						InboundType: contracts.InboundTypeChain,
						ChainRef: &contracts.ChainRef{
							ExitNodeID:     "id-b",
							ExitNodeName:   "exit-b",
							ExitContainer:  "hysteria",
							ExitInboundTag: "hysteria-default",
							RelayID:        "relay-cascade-1",
						},
					},
				},
			},
		}
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerXray, xray)
		srv := &EndNodeServer{
			Name:         "entry-a",
			clusterState: cmCluster,
			containerMgr: cm,
		}

		rsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
			Container: "xray",
			Name:      "chain-upstream",
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp.GetCode())
		assert.Equal(t, []string{"chain-upstream"}, xray.removedTags)

		mu.Lock()
		got := append([]string(nil), revokedIDs...)
		mu.Unlock()
		assert.Equal(t, []string{"relay-cascade-1"}, got)
	})

	// 3. Offline/unreachable exit node never blocks or fails local deletion
	t.Run("offline or missing exit node does not fail DeleteInboundByName", func(t *testing.T) {
		cmCluster := cluster.NewEndNodeClusterManager()
		cmCluster.Token = "offline-token"
		// Unregistered offline exit node
		offlineExit := &cluster.Node{
			Node: &proto.Node{
				Name:   "exit-offline",
				Host:   "127.0.0.1",
				Port:   1,
				NodeId: "id-offline",
			},
			CreateTime: time.Now().Unix(),
		}
		cmCluster.Add(offlineExit)

		xray := &relayStubContainer{
			chainContainerStub: chainContainerStub{
				captureContainer: captureContainer{
					kind: contracts.ContainerXray,
					inbounds: []inbound.Inbound{
						&stubInbound{tag: "chain-offline"},
						&stubInbound{tag: "chain-missing"},
					},
				},
				metas: map[string]contracts.InboundMeta{
					"chain-offline": {
						InboundType: contracts.InboundTypeChain,
						ChainRef: &contracts.ChainRef{
							ExitNodeID: "id-offline",
							RelayID:    "relay-offline",
						},
					},
					"chain-missing": {
						InboundType: contracts.InboundTypeChain,
						ChainRef: &contracts.ChainRef{
							ExitNodeID: "id-unknown",
							RelayID:    "relay-unknown",
						},
					},
				},
			},
		}
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerXray, xray)
		srv := &EndNodeServer{
			Name:         "entry-a",
			clusterState: cmCluster,
			containerMgr: cm,
		}

		for _, tag := range []string{"chain-offline", "chain-missing"} {
			rsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
				Container: "xray",
				Name:      tag,
			})
			require.NoError(t, err)
			assert.Equal(t, int32(0), rsp.GetCode())
		}
		assert.Equal(t, []string{"chain-offline", "chain-missing"}, xray.removedTags)
	})
}

type cascadeRevokeMockRPCServer struct {
	proto.UnimplementedEndNodeAccessServer
	onRevoke func(string)
}

func (m *cascadeRevokeMockRPCServer) RevokeChainRelay(_ context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	if m.onRevoke != nil {
		m.onRevoke(req.GetRelayId())
	}
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

type unifiedChainStubContainer struct {
	chainContainerStub
	mu               sync.Mutex
	outbounds        map[string]contracts.OutboundSpec
	fastAddErr       error
	removeErr        error
	removeOBErr      error
	removedTags      []string
	removedOutbounds []string
	autoOutboundTag  string
}

func newUnifiedChainStub(ct contracts.ContainerType, supportsChain bool) *unifiedChainStubContainer {
	return &unifiedChainStubContainer{
		chainContainerStub: chainContainerStub{
			captureContainer: captureContainer{kind: ct},
			supportsChain:    supportsChain,
			metas:            make(map[string]contracts.InboundMeta),
		},
		outbounds: make(map[string]contracts.OutboundSpec),
	}
}

func (c *unifiedChainStubContainer) FastAddInbound(tag string, params map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fastAddErr != nil {
		return c.fastAddErr
	}
	c.lastTag = tag
	c.lastParams = params
	obTag, _ := params["outbound_tag"].(string)
	if obTag == "" && c.autoOutboundTag != "" {
		obTag = c.autoOutboundTag
	}
	inboundType, _ := params["inbound_type"].(string)
	remark, _ := params["remark"].(string)
	c.inbounds = append(c.inbounds, &stubInbound{tag: tag})
	if c.metas == nil {
		c.metas = make(map[string]contracts.InboundMeta)
	}
	c.metas[tag] = contracts.InboundMeta{
		InboundType: contracts.InboundType(inboundType),
		OutboundTag: obTag,
		Remark:      remark,
	}
	return nil
}

func (c *unifiedChainStubContainer) RemoveInboundConfig(tag string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removedTags = append(c.removedTags, tag)
	if c.removeErr != nil {
		return c.removeErr
	}
	for i, inb := range c.inbounds {
		if inb.Tag() == tag {
			c.inbounds = append(c.inbounds[:i], c.inbounds[i+1:]...)
			break
		}
	}
	delete(c.metas, tag)
	return nil
}

func (c *unifiedChainStubContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta, ok := c.metas[tag]
	if !ok {
		return contracts.InboundMeta{}, false
	}
	if meta.OutboundTag != "" {
		if ob, found := c.outbounds[meta.OutboundTag]; found {
			if meta.ChainOutboundURI == "" {
				meta.ChainOutboundURI = ob.URI
			}
			if meta.ChainRef == nil && ob.ChainRef != nil {
				meta.ChainRef = ob.ChainRef.Clone()
			}
		}
	}
	return meta, true
}

func (c *unifiedChainStubContainer) AddOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.outbounds[spec.Tag]; exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundExists, spec.Tag)
	}
	cp := spec.Clone()
	cp.ContainerType = c.kind
	c.outbounds[spec.Tag] = cp
	return nil
}

func (c *unifiedChainStubContainer) UpdateOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.outbounds[spec.Tag]; !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, spec.Tag)
	}
	cp := spec.Clone()
	cp.ContainerType = c.kind
	c.outbounds[spec.Tag] = cp
	return nil
}

func (c *unifiedChainStubContainer) RemoveOutbound(_ context.Context, tag string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removedOutbounds = append(c.removedOutbounds, tag)
	if c.removeOBErr != nil {
		return c.removeOBErr
	}
	if _, exists := c.outbounds[tag]; !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, tag)
	}
	delete(c.outbounds, tag)
	return nil
}

func (c *unifiedChainStubContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ob, ok := c.outbounds[tag]
	if !ok {
		return contracts.OutboundSpec{}, false
	}
	return ob.Clone(), true
}

func (c *unifiedChainStubContainer) ListOutbounds() []contracts.OutboundSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]contracts.OutboundSpec, 0, len(c.outbounds))
	for _, ob := range c.outbounds {
		out = append(out, ob.Clone())
	}
	return out
}

func TestFastAddInbound_And_ListInbound_UnifiedOutboundTag(t *testing.T) {
	xray := newUnifiedChainStub(contracts.ContainerXray, true)
	xray.outbounds["hk-shared"] = contracts.OutboundSpec{
		Tag:           "hk-shared",
		ContainerType: contracts.ContainerXray,
		URI:           "socks5://user:secret@203.0.113.10:1080#HK-Frag",
		Remark:        "HK Shared",
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "id-b",
			ExitNodeName:   "exit-b",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayID:        "relay-ob-shared",
		},
	}
	xray.outbounds["jp-frag"] = contracts.OutboundSpec{
		Tag:           "jp-frag",
		ContainerType: contracts.ContainerXray,
		URI:           "socks5://user:secret@203.0.113.20:2080#JP-Frag",
	}
	hysteria := &chainContainerStub{
		captureContainer: captureContainer{kind: contracts.ContainerHysteria},
		supportsChain:    false,
	}
	cm := container.NewContainerMgr(nil, container.BuildOptions{})
	cm.SetForTest(contracts.ContainerXray, xray)
	cm.SetForTest(contracts.ContainerHysteria, hysteria)
	certs := &certSpyMgr{certDir: t.TempDir()}
	srv := &EndNodeServer{
		containerMgr: cm,
		certManager:  certs,
	}
	ctx := context.Background()

	// Validation rejections (all before ACME cert acquisition)
	rejectCases := []struct {
		name    string
		req     *proto.FastAddInboundReq
		wantSub string
	}{
		{
			name: "mutual exclusion chain_uri and outbound_tag",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Domain:             "bad.example.com",
				Security:           "tls",
				ChainUri:           "socks5://203.0.113.1:1080",
				OutboundTag:        "hk-shared",
			},
			wantSub: "mutually exclusive",
		},
		{
			name: "mutual exclusion outbound_tag and chain_ref",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "hk-shared",
				ChainRef:           &proto.ChainRef{RelayId: "r-1"},
			},
			wantSub: "mutually exclusive",
		},
		{
			name: "direct rejects outbound_tag",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Domain:             "bad.example.com",
				Security:           "tls",
				InboundType:        "direct",
				OutboundTag:        "hk-shared",
			},
			wantSub: "direct inbound must not specify outbound_tag",
		},
		{
			name: "chain requires chain_uri or outbound_tag",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Domain:             "bad.example.com",
				Security:           "tls",
				InboundType:        "chain",
			},
			wantSub: "chain_uri or outbound_tag",
		},
		{
			name: "invalid outbound_tag",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "direct",
			},
			wantSub: "invalid outbound_tag",
		},
		{
			name: "Mode A rejects outbound_tag",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_Hysteria2SettingBuilderType,
				ContainerType:      "hysteria",
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "hk-shared",
			},
			wantSub: "does not support outbound_tag",
		},
		{
			name: "missing outbound rejected",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				ContainerType:      "xray",
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "missing-ob",
			},
			wantSub: `outbound "missing-ob" not found`,
		},
		{
			name: "non-loopback listen rejected",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				ContainerType:      "xray",
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "hk-shared",
				ExtraParams:        map[string]string{"listen": "0.0.0.0"},
			},
			wantSub: "127.0.0.1",
		},
		{
			name: "non-loopback listen_addr rejected",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				ContainerType:      "xray",
				Domain:             "bad.example.com",
				Security:           "tls",
				OutboundTag:        "hk-shared",
				ExtraParams:        map[string]string{"listen_addr": "0.0.0.0"},
			},
			wantSub: "127.0.0.1",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			rsp, err := srv.FastAddInbound(ctx, tc.req)
			require.NoError(t, err)
			assert.Equal(t, int32(1020), rsp.GetCode())
			assert.Contains(t, rsp.GetMsg(), tc.wantSub)
			assert.Empty(t, certs.obtainCalls, "must reject before ObtainNewCert")
		})
	}

	// Success with empty inbound_type -> normalized to chain, defaults remark from ob.Remark, omits chain_uri & chain_ref
	rsp1, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		ContainerType:      "xray",
		Tag:                "in-ob-1",
		Security:           "none",
		OutboundTag:        "hk-shared",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp1.GetCode(), rsp1.GetMsg())
	assert.Equal(t, "hk-shared", rsp1.GetOutboundTag())
	assert.Equal(t, "chain", xray.lastParams["inbound_type"])
	assert.Equal(t, "hk-shared", xray.lastParams["outbound_tag"])
	assert.Equal(t, "HK Shared", xray.lastParams["remark"])
	assert.Equal(t, "127.0.0.1", xray.lastParams["listen"])
	assert.Equal(t, "127.0.0.1", xray.lastParams["listen_addr"])
	_, hasURI := xray.lastParams["chain_uri"]
	_, hasRef := xray.lastParams["chain_ref"]
	assert.False(t, hasURI, "chain_uri must be omitted when outbound_tag is used")
	assert.False(t, hasRef, "chain_ref must be omitted when outbound_tag is used")

	// Success with empty ob.Remark defaults remark from URI fragment
	rsp2, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		ContainerType:      "xray",
		Tag:                "in-ob-2",
		Security:           "none",
		OutboundTag:        "jp-frag",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp2.GetCode(), rsp2.GetMsg())
	assert.Equal(t, "jp-frag", rsp2.GetOutboundTag())
	assert.Equal(t, "JP-Frag", xray.lastParams["remark"])

	// ListInbound exposes OutboundTag and enriched ChainProtocol/ChainTarget/ChainRef
	listRsp, err := srv.ListInbound(ctx, &proto.ListInboundReq{})
	require.NoError(t, err)
	require.Len(t, listRsp.GetInbounds(), 2)
	in1 := listRsp.GetInbounds()[0]
	assert.Equal(t, "in-ob-1", in1.GetName())
	assert.Equal(t, "hk-shared", in1.GetOutboundTag())
	assert.Equal(t, "socks5", in1.GetChainProtocol())
	assert.Equal(t, "203.0.113.10:1080", in1.GetChainTarget())
	require.NotNil(t, in1.GetChainRef())
	assert.Equal(t, "relay-ob-shared", in1.GetChainRef().GetRelayId())
	assert.NotContains(t, in1.String(), "secret")

	// chain_uri auto-created outbound_tag is surfaced on FastAddInboundRsp
	xray.autoOutboundTag = "chain-auto-uri"
	rsp3, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		ContainerType:      "xray",
		Tag:                "in-auto-uri",
		Security:           "none",
		ChainUri:           "socks5://203.0.113.30:3080",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), rsp3.GetCode(), rsp3.GetMsg())
	assert.Equal(t, "chain-auto-uri", rsp3.GetOutboundTag())

	// Path A error sanitization scrubs bare secret from bound outbound URI
	xray.autoOutboundTag = ""
	xray.fastAddErr = fmt.Errorf("sing-box check failed near bare password=secret")
	rspSan, err := srv.FastAddInbound(ctx, &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		ContainerType:      "xray",
		Tag:                "in-san-err",
		Security:           "none",
		OutboundTag:        "hk-shared",
	})
	xray.fastAddErr = nil
	require.NoError(t, err)
	assert.Equal(t, int32(1021), rspSan.GetCode())
	assert.NotContains(t, rspSan.GetMsg(), "secret")
}

func TestStage2_DeleteInboundAndDeleteOutbound_ReferenceProtection(t *testing.T) {
	const clusterToken = "stage2-ref-protect-token"
	pinLocalNodeFields(t, "entry-a", "127.0.0.1", 0, "id-entry", clusterToken)

	var (
		mu         sync.Mutex
		revokedIDs []string
		lockFree   = make(chan bool, 4)
	)
	var srv *EndNodeServer
	exitRPC := &cascadeRevokeMockRPCServer{
		onRevoke: func(id string) {
			mu.Lock()
			revokedIDs = append(revokedIDs, id)
			mu.Unlock()
			if srv != nil {
				ok := srv.inboundOpMu.TryLock()
				if ok {
					srv.inboundOpMu.Unlock()
				}
				lockFree <- ok
			}
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)))
	proto.RegisterEndNodeAccessServer(gs, exitRPC)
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
	exitNode.SetOutToken("exit-out-tok")
	exitNode.SetReportHeartBeatTime(now)
	t.Cleanup(exitNode.CloseConn)

	cmCluster := cluster.NewEndNodeClusterManager()
	cmCluster.Token = clusterToken
	cmCluster.Add(exitNode)

	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "s2.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	xray := newUnifiedChainStub(contracts.ContainerXray, true)
	xray.outbounds["shared-ob"] = contracts.OutboundSpec{
		Tag:           "shared-ob",
		ContainerType: contracts.ContainerXray,
		URI:           "socks5://u:pw@203.0.113.10:1080",
		ManagedBy:     contracts.OutboundManagedByChainInbound,
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "id-exit",
			ExitNodeName:   "exit-b",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayID:        "relay-shared-1",
		},
	}
	xray.inbounds = []inbound.Inbound{
		&stubInbound{tag: "chain-a"},
		&stubInbound{tag: "chain-b"},
	}
	xray.metas["chain-a"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "shared-ob"}
	xray.metas["chain-b"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "shared-ob"}

	require.NoError(t, sm.InboundStore().Save(&store.InboundRecord{
		Tag: "chain-a", ContainerType: "xray", InboundType: "chain", OutboundTag: "shared-ob", NativeJSON: []byte(`{}`),
	}))
	require.NoError(t, sm.InboundStore().Save(&store.InboundRecord{
		Tag: "chain-b", ContainerType: "xray", InboundType: "chain", OutboundTag: "shared-ob", NativeJSON: []byte(`{}`),
	}))

	cm := container.NewContainerMgr(sm, container.BuildOptions{})
	cm.SetForTest(contracts.ContainerXray, xray)
	srv = &EndNodeServer{
		Name:         "entry-a",
		clusterState: cmCluster,
		containerMgr: cm,
	}
	srv.SetInboundStore(sm.InboundStore())
	ctx := context.Background()

	// 1. DeleteOutbound while referenced by chain-a and chain-b -> Code 602
	delObConflict, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "shared-ob"})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delObConflict.GetCode())
	assert.Contains(t, delObConflict.GetMsg(), "chain-a, chain-b")
	_, exists := xray.GetOutbound("shared-ob")
	assert.True(t, exists)

	// 2. DeleteInboundByName(delete_outbound=true) on shared outbound -> Code 602, atomic: neither deleted
	delInConflict, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-a", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delInConflict.GetCode())
	assert.Contains(t, delInConflict.GetMsg(), "chain-b")
	assert.Empty(t, xray.removedTags)
	assert.Empty(t, xray.removedOutbounds)
	mu.Lock()
	assert.Empty(t, revokedIDs)
	mu.Unlock()

	// 3. DeleteInboundByName(delete_outbound=false) on chain-a -> removes chain-a, preserves outbound & relay
	delInPreserve, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-a", DeleteOutbound: false,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delInPreserve.GetCode(), delInPreserve.GetMsg())
	require.NoError(t, sm.InboundStore().Delete("chain-a"))
	_, exists = xray.GetOutbound("shared-ob")
	assert.True(t, exists, "outbound must stay alive when delete_outbound=false")
	mu.Lock()
	assert.Empty(t, revokedIDs, "relay must stay alive when delete_outbound=false")
	mu.Unlock()

	// 4. DeleteInboundByName(delete_outbound=true) on sole remaining chain-b -> deletes both & revokes relay after lock release
	delInBoth, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "chain-b", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delInBoth.GetCode(), delInBoth.GetMsg())
	require.NoError(t, sm.InboundStore().Delete("chain-b"))
	_, exists = xray.GetOutbound("shared-ob")
	assert.False(t, exists)
	assert.True(t, <-lockFree, "inboundOpMu must be released before cascadeRevokeChainRelay")
	mu.Lock()
	assert.Equal(t, []string{"relay-shared-1"}, revokedIDs)
	mu.Unlock()

	// 5. DeleteOutbound after last referencing inbound deleted with delete_outbound=false -> succeeds and revokes relay
	xray.outbounds["solo-ob"] = contracts.OutboundSpec{
		Tag:           "solo-ob",
		ContainerType: contracts.ContainerXray,
		URI:           "socks5://u:pw@203.0.113.11:1080",
		ChainRef:      &contracts.ChainRef{ExitNodeID: "id-exit", RelayID: "relay-solo-2"},
	}
	xray.inbounds = []inbound.Inbound{&stubInbound{tag: "solo-in"}}
	xray.metas["solo-in"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "solo-ob"}
	delSoloIn, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "solo-in", DeleteOutbound: false,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delSoloIn.GetCode())
	delSoloOb, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "solo-ob"})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delSoloOb.GetCode(), delSoloOb.GetMsg())
	assert.True(t, <-lockFree)
	mu.Lock()
	assert.Equal(t, []string{"relay-shared-1", "relay-solo-2"}, revokedIDs)
	mu.Unlock()

	// 6. Fail-closed on InboundStore.ListByOutbound error for both DeleteInboundByName and DeleteOutbound
	xray.outbounds["err-ob"] = contracts.OutboundSpec{Tag: "err-ob", ContainerType: contracts.ContainerXray}
	xray.inbounds = []inbound.Inbound{&stubInbound{tag: "err-in"}}
	xray.metas["err-in"] = contracts.InboundMeta{InboundType: contracts.InboundTypeChain, OutboundTag: "err-ob"}
	srv.inboundStore = &stubInboundStore{
		listByOutboundFn: func(string, string) ([]*store.InboundRecord, error) {
			return nil, fmt.Errorf("sqlite io error")
		},
	}
	delObFail, err := srv.DeleteOutbound(ctx, &proto.DeleteOutboundReq{Container: "xray", Tag: "err-ob"})
	require.NoError(t, err)
	assert.Equal(t, int32(600), delObFail.GetCode())
	delInFail, err := srv.DeleteInboundByName(ctx, &proto.DeleteInboundByNameReq{
		Container: "xray", Name: "err-in", DeleteOutbound: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), delInFail.GetCode())
	_, exists = xray.GetOutbound("err-ob")
	assert.True(t, exists)
}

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
	savedLocal := *localNode
	localNode.Node = proto.Node{Name: "exit-b", NodeId: "node-id-b"}
	t.Cleanup(func() { *localNode = savedLocal })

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
	savedLocal := *localNode
	localNode.Node = proto.Node{Name: "entry-a", NodeId: "id-a"}
	localNode.Token = "local-token"
	t.Cleanup(func() { *localNode = savedLocal })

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

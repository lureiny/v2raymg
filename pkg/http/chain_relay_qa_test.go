package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/hysteria"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	rpcserver "github.com/lureiny/v2raymg/pkg/rpc/server"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type qaEntryInboundStub struct {
	*container.BaseContainer
	mu       sync.Mutex
	inbounds map[string]inbound.Inbound
	metas    map[string]contracts.InboundMeta
}

func newQAEntryInboundStub(ct contracts.ContainerType) *qaEntryInboundStub {
	s := &qaEntryInboundStub{
		inbounds: make(map[string]inbound.Inbound),
		metas:    make(map[string]contracts.InboundMeta),
	}
	s.BaseContainer = container.NewBaseContainer(ct, s)
	return s
}

func (s *qaEntryInboundStub) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (s *qaEntryInboundStub) Init(any) error     { return nil }
func (s *qaEntryInboundStub) Reload() error      { return nil }
func (s *qaEntryInboundStub) Version() string    { return "1.0.0" }
func (s *qaEntryInboundStub) ConfigFile() string { return "" }
func (s *qaEntryInboundStub) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (s *qaEntryInboundStub) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (s *qaEntryInboundStub) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (s *qaEntryInboundStub) FastAddInbound(string, map[string]any) error { return nil }
func (s *qaEntryInboundStub) RemoveInboundConfig(tag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.inbounds[tag]; !ok {
		return fmt.Errorf("inbound %q not found", tag)
	}
	delete(s.inbounds, tag)
	delete(s.metas, tag)
	return nil
}
func (s *qaEntryInboundStub) GetInboundConfig(tag string) (inbound.Inbound, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inb, ok := s.inbounds[tag]
	if !ok {
		return nil, fmt.Errorf("inbound %q not found", tag)
	}
	return inb, nil
}
func (s *qaEntryInboundStub) ListInboundConfigs() []inbound.Inbound {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]inbound.Inbound, 0, len(s.inbounds))
	for _, inb := range s.inbounds {
		out = append(out, inb)
	}
	return out
}
func (s *qaEntryInboundStub) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.metas[tag]
	return m, ok
}
func (s *qaEntryInboundStub) addChainInbound(tag string, ref *contracts.ChainRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inbounds[tag] = &qaStubInbound{tag: tag}
	s.metas[tag] = contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		ChainRef:    ref.Clone(),
	}
}

type qaUnifiedEntryStub struct {
	*qaEntryInboundStub
	outbounds map[string]contracts.OutboundSpec
}

func newQAUnifiedEntryStub(ct contracts.ContainerType) *qaUnifiedEntryStub {
	s := &qaUnifiedEntryStub{
		qaEntryInboundStub: newQAEntryInboundStub(ct),
		outbounds:          make(map[string]contracts.OutboundSpec),
	}
	s.BaseContainer = container.NewBaseContainer(ct, s)
	return s
}

func (s *qaUnifiedEntryStub) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.metas[tag]
	if !ok {
		return contracts.InboundMeta{}, false
	}
	if m.OutboundTag != "" {
		if ob, found := s.outbounds[m.OutboundTag]; found && m.ChainRef == nil && ob.ChainRef != nil {
			m.ChainRef = ob.ChainRef.Clone()
		}
	}
	return m, true
}

func (s *qaUnifiedEntryStub) AddOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outbounds[spec.Tag] = spec.Clone()
	return nil
}

func (s *qaUnifiedEntryStub) UpdateOutbound(_ context.Context, spec contracts.OutboundSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outbounds[spec.Tag] = spec.Clone()
	return nil
}

func (s *qaUnifiedEntryStub) RemoveOutbound(_ context.Context, tag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.outbounds[tag]; !ok {
		return contracts.ErrOutboundNotFound
	}
	delete(s.outbounds, tag)
	return nil
}

func (s *qaUnifiedEntryStub) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ob, ok := s.outbounds[tag]
	if !ok {
		return contracts.OutboundSpec{}, false
	}
	return ob.Clone(), true
}

func (s *qaUnifiedEntryStub) ListOutbounds() []contracts.OutboundSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contracts.OutboundSpec, 0, len(s.outbounds))
	for _, ob := range s.outbounds {
		out = append(out, ob.Clone())
	}
	return out
}

type qaStubInbound struct{ tag string }

func (i *qaStubInbound) Tag() string                  { return i.tag }
func (i *qaStubInbound) Protocol() contracts.Protocol { return contracts.ProtocolVLess }
func (i *qaStubInbound) Port() uint32                 { return 20001 }
func (i *qaStubInbound) ListenAddr() string           { return "127.0.0.1" }
func (i *qaStubInbound) Config() *inbound.Config      { return &inbound.Config{Tag: i.tag} }
func (i *qaStubInbound) Extra() map[string]any        { return nil }
func (i *qaStubInbound) ToNative() ([]byte, error)    { return []byte(`{}`), nil }
func (i *qaStubInbound) Validate() error              { return nil }

func startQARealEndNodeRPC(t *testing.T, name, nodeID, token string, rpcSrv *rpcserver.EndNodeServer) (*cluster.Node, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(token)))
	proto.RegisterEndNodeAccessServer(gs, rpcSrv)
	go func() { _ = gs.Serve(lis) }()
	stopFn := func() {
		gs.Stop()
		_ = lis.Close()
	}
	t.Cleanup(stopFn)

	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	n := &cluster.Node{
		Node: &proto.Node{
			Name:   name,
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: nodeID,
		},
		CreateTime: now,
	}
	n.SetOutToken("peer-out-token")
	n.SetReportHeartBeatTime(now)
	t.Cleanup(n.CloseConn)
	return n, stopFn
}

func qaDoHTTP(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func TestQA_HysteriaModeA_ChainRelayAndAuthHTTPFlow(t *testing.T) {
	const clusterToken = "qa-hy2-cluster-token"

	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "hy2-qa.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 31100,
		MaxPort: 31160,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	um := usermanager.NewUserManager(fm, "exit-hy")
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "AlicePass123!",
		Role:     "normal",
		Group:    "vip",
	}))
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{
		Username: "bob",
		Password: "BobPass123!",
		Role:     "normal",
		Group:    "std",
	}))
	aliceUser, err := um.GetUser("alice")
	require.NoError(t, err)
	bobUser, err := um.GetUser("bob")
	require.NoError(t, err)

	hyContainer, err := hysteria.NewHysteriaContainer(hysteria.HysteriaConfig{
		Listen:   "127.0.0.1",
		Port:     31199,
		Domain:   "hy2-qa.example.com",
		CertFile: "/tmp/qa-hy2.crt",
		KeyFile:  "/tmp/qa-hy2.key",
	}, hysteria.WithStoreMgr(sm), hysteria.WithUserManager(um))
	require.NoError(t, err)

	cm := container.NewContainerMgr(sm, container.BuildOptions{
		PortClaimer: fm,
		UserManager: um,
	})
	cm.SetForTest(contracts.ContainerHysteria, hyContainer)

	crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
	cm.SetRelayLifecycleHook(crm)

	// Wire HTTP server with real ContainerMgr, ChainRelayAuth, UserManager, and AuthHysteria2.
	httpSrv := newTestHttpServer(um)
	httpSrv.SetContainerMgr(cm)
	httpSrv.SetChainRelayAuth(crm)
	httpSrv.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

	assertAuth200 := func(token, wantID string) {
		t.Helper()
		resp := postAuthHysteria2(httpSrv, token)
		require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out))
		assert.Equal(t, true, out["ok"])
		assert.Equal(t, wantID, out["id"])
	}
	assertAuth403 := func(token string) {
		t.Helper()
		resp := postAuthHysteria2(httpSrv, token)
		require.Equal(t, http.StatusForbidden, resp.Code, "expected 403 for token=%q, body=%s", token, resp.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out))
		assert.Equal(t, false, out["ok"])
	}

	// 1. Provision relay through real HysteriaContainer -> chainrelay.Manager.
	prov1, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerHysteria),
		InboundTag:       "hysteria-default",
		SourceNodeID:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-hy-1",
		Host:             "203.0.113.44",
		Remark:           "QA HY2 Exit",
	})
	require.NoError(t, err)
	require.NotNil(t, prov1.Record)
	authTok1 := prov1.Record.AuthToken
	require.NotEmpty(t, authTok1)
	require.NotEmpty(t, prov1.RelayID)
	assert.Equal(t, contracts.ProtocolHysteria2, prov1.Protocol)

	// Relay URI parses cleanly via chain.ParseURI and renders cleanly via chain.RenderMihomoProxy.
	spec, err := chain.ParseURI(prov1.OutboundURI)
	require.NoError(t, err)
	assert.Equal(t, contracts.ProtocolHysteria2, spec.Protocol)
	assert.Equal(t, "203.0.113.44", spec.Host)
	assert.Equal(t, prov1.BindPort, spec.Port)
	assert.Equal(t, authTok1, spec.Password)
	mihomoProxy, err := chain.RenderMihomoProxy("qa-hy2-relay", spec)
	require.NoError(t, err)
	assert.Equal(t, "hysteria2", mihomoProxy["type"])
	assert.Equal(t, authTok1, mihomoProxy["password"])
	assert.Equal(t, "hy2-qa.example.com", mihomoProxy["sni"])
	assert.Equal(t, true, mihomoProxy["skip-cert-verify"])

	// 2. /api/authHysteria2 accepts valid relay token + human users, rejects invalid/spoofed tokens.
	assertAuth200(authTok1, "__relay:"+prov1.RelayID)
	assertAuth200(aliceUser.AuthToken, "alice")
	assertAuth200(bobUser.AuthToken, "bob")

	assertAuth403("")
	assertAuth403("invalid-token")
	assertAuth403("__relay:" + prov1.RelayID)
	assertAuth403(prov1.RelayID)
	assertAuth403(authTok1[:len(authTok1)-1])

	// 3. Inbound Groups isolation: blocks unauthorized human users while allowing authorized users AND valid relay token.
	require.NoError(t, hyContainer.SetInboundGroups("hysteria-default", []string{"vip"}))
	assertAuth200(aliceUser.AuthToken, "alice")
	assertAuth403(bobUser.AuthToken)
	assertAuth200(authTok1, "__relay:"+prov1.RelayID)
	require.NoError(t, hyContainer.SetInboundGroups("hysteria-default", nil))

	// 4. Fail-Closed when hysteria-default inbound is disabled -> rejects even valid relay auth_token (403).
	require.NoError(t, hyContainer.RemoveInboundConfig("hysteria-default"))
	assertAuth403(authTok1)
	assertAuth403(aliceUser.AuthToken)

	// Re-enabling inbound + restoring relays brings relay auth back on the same BindPort.
	require.NoError(t, hyContainer.FastAddInbound("hysteria-default", nil))
	require.NoError(t, crm.RestoreContainerRelays(contracts.ContainerHysteria))
	assertAuth200(authTok1, "__relay:"+prov1.RelayID)
	assertAuth200(aliceUser.AuthToken, "alice")

	// 5. Fail-Closed when hysteria container is dynamically disabled -> rejects valid relay auth_token (403).
	_, err = cm.DisableContainer(context.Background(), "hysteria")
	require.NoError(t, err)
	assertAuth403(authTok1)
	assertAuth403(aliceUser.AuthToken)

	// Re-install hysteria container + restore preserves relay auth on the same BindPort.
	cm.SetForTest(contracts.ContainerHysteria, hyContainer)
	require.NoError(t, crm.RestoreContainerRelays(contracts.ContainerHysteria))
	assertAuth200(authTok1, "__relay:"+prov1.RelayID)
	assert.Len(t, fm.GetRulesByUser(chainrelay.RelayUsername(prov1.RelayID)), 1)
	assert.Equal(t, prov1.BindPort, fm.GetRulesByUser(chainrelay.RelayUsername(prov1.RelayID))[0].ListenPort)

	// 6. Revoke(relayID) immediately invalidates relay token while human users keep authenticating uninterrupted.
	require.NoError(t, crm.Revoke(prov1.RelayID))
	assertAuth403(authTok1)
	assertAuth200(aliceUser.AuthToken, "alice")
	assertAuth200(bobUser.AuthToken, "bob")

	// 7. Real EndNodeServer DeleteInboundByName(force=true) AND upstream cascade delete invalidate /api/authHysteria2 immediately.
	clusterState := cluster.NewEndNodeClusterManager()
	clusterState.Token = clusterToken

	rpcExitSrv := &rpcserver.EndNodeServer{}
	rpcExitSrv.Init(
		appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{Name: "exit-hy", ProxyHost: "203.0.113.44"}},
		nil, clusterState, um, cm, nil, nil, nil, nil, nil,
	)
	rpcExitSrv.SetInboundStore(sm.InboundStore())
	rpcExitSrv.SetChainRelayManager(crm)
	nodeExit, _ := startQARealEndNodeRPC(t, "exit-hy", "id-b", clusterToken, rpcExitSrv)
	clusterState.Add(nodeExit)

	// 7a. Forced delete on exit inbound revokes relay and rejects auth token even after re-enabling inbound.
	prov2, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerHysteria),
		InboundTag:       "hysteria-default",
		SourceNodeID:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-hy-2",
		Host:             "203.0.113.44",
	})
	require.NoError(t, err)
	authTok2 := prov2.Record.AuthToken
	assertAuth200(authTok2, "__relay:"+prov2.RelayID)

	delForceRsp, err := rpcExitSrv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: "hysteria",
		Name:      "hysteria-default",
		Force:     true,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), delForceRsp.GetCode(), delForceRsp.GetMsg())
	assertAuth403(authTok2)
	require.NoError(t, hyContainer.FastAddInbound("hysteria-default", nil))
	assertAuth403(authTok2) // permanently revoked
	assertAuth200(aliceUser.AuthToken, "alice")

	// 7b. Upstream cascade DELETE /api/inbounds on real entry EndNodeServer revokes exit relay -> 403 on exit /api/authHysteria2.
	prov3, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerHysteria),
		InboundTag:       "hysteria-default",
		SourceNodeID:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-hy-cascade",
		Host:             "203.0.113.44",
	})
	require.NoError(t, err)
	authTok3 := prov3.Record.AuthToken
	assertAuth200(authTok3, "__relay:"+prov3.RelayID)

	entryCM := container.NewContainerMgr(nil, container.BuildOptions{})
	entryXray := newQAEntryInboundStub(contracts.ContainerXray)
	entryXray.addChainInbound("chain-hy-cascade", &contracts.ChainRef{
		ExitNodeID:     "id-b",
		ExitNodeName:   "exit-hy",
		ExitContainer:  "hysteria",
		ExitInboundTag: "hysteria-default",
		RelayID:        prov3.RelayID,
	})
	entryCM.SetForTest(contracts.ContainerXray, entryXray)

	entryClusterState := cluster.NewEndNodeClusterManager()
	entryClusterState.Token = clusterToken
	entryClusterState.Add(nodeExit)

	rpcEntrySrv := &rpcserver.EndNodeServer{}
	rpcEntrySrv.Init(
		appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{Name: "entry-a"}},
		nil, entryClusterState, nil, entryCM, nil, nil, nil, nil, nil,
	)
	nodeEntry, _ := startQARealEndNodeRPC(t, "entry-a", "id-a", clusterToken, rpcEntrySrv)

	httpClusterSrv, ts := setupChainHTTPServer(t, clusterToken, nodeEntry, nodeExit)
	delStatus, delBody := qaDoHTTP(t, http.MethodDelete, ts.URL+"/api/inbounds", httpClusterSrv.token,
		`{"target":"entry-a","container":"xray","name":"chain-hy-cascade"}`)
	require.Equal(t, http.StatusOK, delStatus, "body=%s", delBody)
	assertAuth403(authTok3)
	assertAuth200(aliceUser.AuthToken, "alice")

	// 7c. Unified Stage 2 chain inbound bound to outbound: default DELETE preserves outbound & relay;
	// explicit DELETE /api/outbounds/:tag (or delete_outbound=true) revokes relay -> 403.
	prov4, err := crm.Provision(chainrelay.ProvisionRequest{
		ContainerType:    string(contracts.ContainerHysteria),
		InboundTag:       "hysteria-default",
		SourceNodeID:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "outbound:ob-unified-4",
		Host:             "203.0.113.44",
	})
	require.NoError(t, err)
	authTok4 := prov4.Record.AuthToken
	assertAuth200(authTok4, "__relay:"+prov4.RelayID)

	unifiedEntry := newQAUnifiedEntryStub(contracts.ContainerXray)
	unifiedEntry.outbounds["ob-unified-4"] = contracts.OutboundSpec{
		Tag:           "ob-unified-4",
		ContainerType: contracts.ContainerXray,
		ManagedBy:     contracts.OutboundManagedByChainInbound,
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "id-b",
			ExitNodeName:   "exit-hy",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayID:        prov4.RelayID,
		},
	}
	unifiedEntry.inbounds["chain-unified-4"] = &qaStubInbound{tag: "chain-unified-4"}
	unifiedEntry.metas["chain-unified-4"] = contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "ob-unified-4",
	}
	entryCM.SetForTest(contracts.ContainerXray, unifiedEntry)

	// Default delete_outbound=false preserves outbound and exit relay auth.
	delKeepStatus, delKeepBody := qaDoHTTP(t, http.MethodDelete, ts.URL+"/api/inbounds", httpClusterSrv.token,
		`{"target":"entry-a","container":"xray","name":"chain-unified-4"}`)
	require.Equal(t, http.StatusOK, delKeepStatus, "body=%s", delKeepBody)
	assertAuth200(authTok4, "__relay:"+prov4.RelayID)

	// Subsequent DELETE /api/outbounds/ob-unified-4 revokes the exit relay -> 403.
	delObStatus, delObBody := qaDoHTTP(t, http.MethodDelete, ts.URL+"/api/outbounds/ob-unified-4?target=entry-a&container=xray", httpClusterSrv.token, "")
	require.Equal(t, http.StatusOK, delObStatus, "body=%s", delObBody)
	assertAuth403(authTok4)
	assertAuth200(aliceUser.AuthToken, "alice")
}

func TestQA_HTTP_ChainTargetResilienceAndDisambiguation(t *testing.T) {
	const clusterToken = "qa-http-resilience-token"

	t.Run("offline exit node during upstream DELETE /api/inbounds succeeds promptly", func(t *testing.T) {
		// Create a real exit node RPC server, register it as reachable, then stop its listener to simulate sudden offline crash.
		rpcDeadExit := &rpcserver.EndNodeServer{}
		deadExitNode, stopDeadExit := startQARealEndNodeRPC(t, "exit-offline", "id-dead", clusterToken, rpcDeadExit)
		stopDeadExit()

		entryCM := container.NewContainerMgr(nil, container.BuildOptions{})
		entryStub := newQAEntryInboundStub(contracts.ContainerXray)
		entryStub.addChainInbound("chain-stale-exit", &contracts.ChainRef{
			ExitNodeID:     "id-dead",
			ExitNodeName:   "exit-offline",
			ExitContainer:  "hysteria",
			ExitInboundTag: "hysteria-default",
			RelayID:        "relay-unreachable-1",
		})
		entryCM.SetForTest(contracts.ContainerXray, entryStub)

		entryCS := cluster.NewEndNodeClusterManager()
		entryCS.Token = clusterToken
		entryCS.Add(deadExitNode)

		rpcEntrySrv := &rpcserver.EndNodeServer{}
		rpcEntrySrv.Init(
			appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{Name: "node-a"}},
			nil, entryCS, nil, entryCM, nil, nil, nil, nil, nil,
		)
		nodeA, _ := startQARealEndNodeRPC(t, "node-a", "id-a", clusterToken, rpcEntrySrv)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, deadExitNode)

		start := time.Now()
		status, body := qaDoHTTP(t, http.MethodDelete, ts.URL+"/api/inbounds", s.token,
			`{"target":"node-a","container":"xray","name":"chain-stale-exit"}`)
		elapsed := time.Since(start)

		require.Equal(t, http.StatusOK, status, "body=%s", body)
		assert.Less(t, elapsed, 3*time.Second, "offline exit cascade should not hang")
		assert.Empty(t, entryStub.ListInboundConfigs(), "entry chain inbound must still be removed locally")
	})

	t.Run("duplicate node names disambiguated by node_id succeeds on exact exit node", func(t *testing.T) {
		rpcA := &chainRelayHTTPMockRPC{}
		rpcB1 := &chainRelayHTTPMockRPC{}
		rpcB2 := &chainRelayHTTPMockRPC{}

		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB1 := startChainRelayHTTPNode(t, "dup-exit", "id-b1", clusterToken, rpcB1)
		nodeB2 := startChainRelayHTTPNode(t, "dup-exit", "id-b2", clusterToken, rpcB2)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB1, nodeB2)

		// Ambiguous name returns 400
		status400, body400 := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","container":"mihomo","protocol":"vless","chain_target":{"node":"dup-exit","container":"hysteria","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusBadRequest, status400, "body=%s", body400)
		assert.Contains(t, body400, "matched multiple nodes")

		// Specific node_id resolves deterministically to nodeB2
		status200, body200 := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","container":"mihomo","protocol":"vless","chain_target":{"node":"id-b2","container":"hysteria","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusOK, status200, "body=%s", body200)

		rpcB1.mu.Lock()
		b1Count := len(rpcB1.provReqs)
		rpcB1.mu.Unlock()
		rpcB2.mu.Lock()
		b2Count := len(rpcB2.provReqs)
		rpcB2.mu.Unlock()
		assert.Equal(t, 0, b1Count)
		assert.Equal(t, 1, b2Count)
	})

	t.Run("target=all with chain_target rejected as self-loop before Step 1", func(t *testing.T) {
		rpcA := &chainRelayHTTPMockRPC{}
		rpcB := &chainRelayHTTPMockRPC{}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		status, body := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"all","container":"xray","protocol":"vless","chain_target":{"node":"node-b","container":"hysteria","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusBadRequest, status, "body=%s", body)
		assert.Contains(t, body, "self-loop")

		rpcB.mu.Lock()
		assert.Empty(t, rpcB.provReqs)
		rpcB.mu.Unlock()
	})

	t.Run("invalid tag rejected 400 before Step 1", func(t *testing.T) {
		rpcA := &chainRelayHTTPMockRPC{}
		rpcB := &chainRelayHTTPMockRPC{}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		status, body := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","tag":"bad/tag","container":"xray","protocol":"vless","chain_target":{"node":"node-b","container":"hysteria","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusBadRequest, status, "body=%s", body)
		assert.Contains(t, body, "invalid tag")

		rpcB.mu.Lock()
		assert.Empty(t, rpcB.provReqs)
		rpcB.mu.Unlock()
	})

	t.Run("mixed-case padded container normalization and Step 1 / Step 2 secret redaction", func(t *testing.T) {
		var logBuf bytes.Buffer
		origLogger := log.Default()
		log.SetDefault(log.New(log.WithOutput(&logBuf)))
		t.Cleanup(func() { log.SetDefault(origLogger) })

		rpcA := &chainRelayHTTPMockRPC{
			fastFn: func(_ context.Context, req *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
				if contracts.NormalizeContainerType(req.GetContainerType()) == contracts.ContainerHysteria {
					return &proto.FastAddInboundRsp{
						Code: 601,
						Msg:  "container \"hysteria\" cannot use chain inbound with hy2://secret-step2-tok@203.0.113.20:28001?obfs-password=obfssecret#exit",
					}, nil
				}
				return &proto.FastAddInboundRsp{Code: 0}, nil
			},
		}
		rpcB := &chainRelayHTTPMockRPC{
			provFn: func(_ context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
				if req.GetInboundTag() == "leak-step1" {
					return &proto.ProvisionChainRelayRsp{
						Code: 1102,
						Msg:  "inbound disabled near hy2://step1-secret@203.0.113.20:28001?psk=snellsecret#exit",
					}, nil
				}
				return &proto.ProvisionChainRelayRsp{
					Code:         0,
					RelayId:      "relay-norm-1",
					OutboundUri:  "hy2://secret-step2-tok@203.0.113.20:28001?obfs-password=obfssecret#exit",
					BindPort:     28001,
					Protocol:     "hysteria2",
					ExitNodeId:   "id-b",
					ExitNodeName: "node-b",
				}, nil
			},
		}
		nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
		nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
		s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

		// Mixed-case & whitespace container in chain_target -> normalized "hysteria"
		statusNorm, bodyNorm := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","container":" MIHOMO ","protocol":"vless","chain_target":{"node":"node-b","container":" Hysteria2 ","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusOK, statusNorm, "body=%s", bodyNorm)

		// Entry container "hysteria" triggers Step 2 rejection, synchronous Step 3 rollback, and secret redaction
		statusStep2, bodyStep2 := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","container":"hysteria","protocol":"vless","chain_target":{"node":"node-b","container":"hysteria2","inbound":"hysteria-default"}}`)
		require.Equal(t, http.StatusInternalServerError, statusStep2, "body=%s", bodyStep2)
		assert.NotContains(t, bodyStep2, "secret-step2-tok")
		assert.NotContains(t, bodyStep2, "obfssecret")

		// Step 1 rejection redacts embedded URI credentials
		statusStep1, bodyStep1 := qaDoHTTP(t, http.MethodPost, ts.URL+"/api/inbound/fast", s.token,
			`{"target":"node-a","container":"mihomo","protocol":"vless","chain_target":{"node":"node-b","container":"snell","inbound":"leak-step1"}}`)
		require.Equal(t, http.StatusBadRequest, statusStep1, "body=%s", bodyStep1)
		assert.NotContains(t, bodyStep1, "step1-secret")
		assert.NotContains(t, bodyStep1, "snellsecret")

		// Logs also must never contain any raw secret tokens
		logs := logBuf.String()
		assert.NotContains(t, logs, "secret-step2-tok")
		assert.NotContains(t, logs, "obfssecret")
		assert.NotContains(t, logs, "step1-secret")
		assert.NotContains(t, logs, "snellsecret")

		// Rollback RevokeChainRelay called once for Step 2 failure
		rpcB.mu.Lock()
		require.Len(t, rpcB.revokeReqs, 1)
		assert.Equal(t, "relay-norm-1", rpcB.revokeReqs[0].GetRelayId())
		rpcB.mu.Unlock()
	})
}

func TestQA_MCP_GetInboundAndFastAddChainRelayErrorRedaction(t *testing.T) {
	const clusterToken = "qa-mcp-redact-token"

	rpcA := &chainRelayHTTPMockRPC{
		fastFn: func(_ context.Context, _ *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
			return &proto.FastAddInboundRsp{
				Code: 601,
				Msg:  "entry failed using hy2://mcp-raw-tok@203.0.113.20:28009?obfs-password=mcpobfs#exit",
			}, nil
		},
	}
	rpcB := &chainRelayHTTPMockRPC{
		provFn: func(_ context.Context, _ *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
			return &proto.ProvisionChainRelayRsp{
				Code:         0,
				RelayId:      "relay-mcp-1",
				OutboundUri:  "hy2://mcp-raw-tok@203.0.113.20:28009?obfs-password=mcpobfs#exit",
				BindPort:     28009,
				Protocol:     "hysteria2",
				ExitNodeId:   "id-b",
				ExitNodeName: "node-b",
			}, nil
		},
	}
	nodeA := startChainRelayHTTPNode(t, "node-a", "id-a", clusterToken, rpcA)
	nodeB := startChainRelayHTTPNode(t, "node-b", "id-b", clusterToken, rpcB)
	s, ts := setupChainHTTPServer(t, clusterToken, nodeA, nodeB)

	adminSess := connectMCPClient(t, ts.URL, map[string]string{"X-Token": s.token})
	res, err := adminSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "fast_add_inbound",
		Arguments: map[string]any{
			"target":    "node-a",
			"container": "xray",
			"chain_target": map[string]any{
				"node":      "node-b",
				"container": "hysteria",
				"inbound":   "hysteria-default",
			},
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	txt := extractText(t, res)
	assert.NotContains(t, txt, "mcp-raw-tok")
	assert.NotContains(t, txt, "mcpobfs")
}

package server

import (
	context "context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/common"
	"github.com/lureiny/v2raymg/pkg/common/rpc"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"

	grpc "google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
)

var endNodeServer = &EndNodeServer{}
var localNode = cluster.GetLocalNode()

type EndNodeServer struct {
	proto.UnimplementedEndNodeAccessServer
	cfg         appconfig.EndNodeConfig
	certManager CertManager

	// ServerConfig fields (inlined from server.ServerConfig)
	Host string
	Port int
	Type string
	Name string

	// injected cluster state
	clusterState ClusterState
	// nodeStore persists discovered peers; nil disables persistence entirely
	// (used by tests that build a server directly).
	nodeStore NodeStore

	// injected metric collectors
	nodeMetricCol  NodeMetricCollector
	pingCollector  PingCollector
	statsCollector BandwidthStatsCollector

	// injected dependencies
	userMgr          *usermanager.UserManager
	containerMgr     *container.ContainerMgr
	subMgr           *subscription.Manager
	inboundStore     store.InboundStore
	routingRuleStore store.RoutingRuleStore
	chainRelayMgr    *chainrelay.Manager
	bandwidthCtrl    forward.ScopeBandwidthController
	bandwidthStore   store.BandwidthLimitStore

	// inboundOpMu serializes cross-container tag uniqueness checks and
	// inbound mutations (FastAddInbound / AddInbound / DeleteInboundByName)
	// so two concurrent requests targeting different containers with the same
	// tag cannot race past the check and overwrite SQLite records.
	inboundOpMu sync.Mutex

	// bandwidthOpMu serializes node and inbound bandwidth limit read-modify-write
	// operations. When combined with inboundOpMu and WithContainer(ct), always
	// acquire locks in the order: inboundOpMu -> WithContainer(ct) -> bandwidthOpMu.
	bandwidthOpMu sync.Mutex

	srvMu      sync.Mutex
	grpcServer *grpc.Server
	stopCh     chan struct{}
	stopped    bool
	loopWg     sync.WaitGroup
}

const (
	// defaultHeartbeatInterval is used when end_node.cluster.heartbeat_interval_sec
	// is unset. See EndNodeServer.heartbeatInterval.
	defaultHeartbeatInterval = 10 * time.Second
	clearInvalidNodeInterval = 20 * time.Second
	heartbeatMaxDriftUs      = 30 * 1000 * 1000 // 30 seconds in microseconds

	// Node-directory reconcile damping. A healthy disagreement clears in one
	// round, so once a peer has disagreed for this many consecutive rounds the
	// gap is structural (something one side will never merge) and we stop paying
	// for it every tick, retrying only every nodesReconcileBackoffRounds rounds
	// — at the 10s heartbeat interval, roughly once a minute.
	nodesReconcileStreakLimit   = 3
	nodesReconcileBackoffRounds = 6

	// Cluster-user digest reconcile damping (independent of nodesReconcile*).
	usersReconcileStreakLimit   = 3
	usersReconcileBackoffRounds = 6
)

func GetEndNodeServer() *EndNodeServer {
	return endNodeServer
}

// ContainerMgr returns the server's container manager (may be nil before Init or in unit tests).
func (s *EndNodeServer) ContainerMgr() *container.ContainerMgr {
	if s == nil {
		return nil
	}
	return s.containerMgr
}

// SetInboundStore injects the persistent inbound store used for global
// cross-container tag uniqueness checks (including disabled containers).
func (s *EndNodeServer) SetInboundStore(st store.InboundStore) {
	if s == nil {
		return
	}
	s.inboundStore = st
}

// SetRoutingRuleStore injects the persistent routing rule store used to block
// deleting outbounds that are still referenced by enabled or disabled rules.
func (s *EndNodeServer) SetRoutingRuleStore(st store.RoutingRuleStore) {
	if s == nil {
		return
	}
	s.routingRuleStore = st
}

// SetChainRelayManager injects the chain relay manager used for provisioning,
// revoking, and protecting referenced inbounds during deletion.
func (s *EndNodeServer) SetChainRelayManager(mgr *chainrelay.Manager) {
	if s == nil {
		return
	}
	s.chainRelayMgr = mgr
}

// SetBandwidthController injects the node- and inbound-scoped bandwidth controller.
func (s *EndNodeServer) SetBandwidthController(ctrl forward.ScopeBandwidthController) {
	if s == nil {
		return
	}
	s.bandwidthCtrl = ctrl
}

// SetBandwidthLimitStore injects the persistent store for node and inbound bandwidth limits.
func (s *EndNodeServer) SetBandwidthLimitStore(st store.BandwidthLimitStore) {
	if s == nil {
		return
	}
	s.bandwidthStore = st
}

// heartbeatInterval returns the configured cluster heartbeat period, falling back
// to defaultHeartbeatInterval when unset. appconfig.Validate bounds the configured
// value to 1..30s; the fallback here also covers servers built directly in tests,
// which leave cfg zero-valued.
func (s *EndNodeServer) heartbeatInterval() time.Duration {
	if sec := s.cfg.Cluster.HeartbeatIntervalSec; sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return defaultHeartbeatInterval
}

var methodPrefixLen = len("/proto.EndNodeAccess/")

var methodRspMap = map[string]interface{}{
	"GetUsers":          &proto.GetUsersRsp{},
	"GetProfile":        &proto.GetProfileRsp{},
	"AddUsers":          &proto.UserOpRsp{},
	"DeleteUsers":       &proto.UserOpRsp{},
	"UpdateUsers":       &proto.UserOpRsp{},
	"ResetUser":         &proto.UserOpRsp{},
	"ResetUserTraffic":  &proto.UserOpRsp{},
	"ResetAuthToken":    &proto.ResetAuthTokenRsp{},
	"RotateInboundPort": &proto.RotateInboundPortRsp{},
	"RotateAllPorts":    &proto.RotateAllPortsRsp{},
	"GetSub":            &proto.GetSubRsp{},
	"GetBandWidthStats": &proto.GetBandwidthStatsRsp{},
	"HeartBeat":         &proto.HeartBeatRsp{},
	"RegisterNode":      &proto.RegisterNodeRsp{},
	// SetGatewayModel is kept only so legacy peers calling the retired RPC still
	// get a well-formed rejection (the method stays in the wire schema); the
	// handler itself is gone and answers codes.Unimplemented once authenticated.
	"SetGatewayModel":      &proto.SetGatewayModelRsp{},
	"SetPingCheck":         &proto.SetPingCheckRsp{},
	"AddInbound":           &proto.InboundOpRsp{},
	"TransferInbound":      &proto.InboundOpRsp{},
	"CopyInbound":          &proto.InboundOpRsp{},
	"CopyUser":             &proto.InboundOpRsp{},
	"GetInbound":           &proto.GetInboundRsp{},
	"ListInbound":          &proto.ListInboundRsp{},
	"DeleteInboundByName":  &proto.InboundOpRsp{},
	"UpdateProxy":          &proto.UpdateProxyRsp{},
	"AddAdaptiveConfig":    &proto.AdaptiveRsp{},
	"DeleteAdaptiveConfig": &proto.AdaptiveRsp{},
	"Adaptive":             &proto.AdaptiveRsp{},
	"FastAddInbound":       &proto.FastAddInboundRsp{},
	"ObtainNewCert":        &proto.ObtainNewCertRsp{},
	"TransferCert":         &proto.TransferCertRsp{},
	"GetCerts":             &proto.GetCertsRsp{},
	"DeleteCert":           &proto.DeleteCertRsp{},
	"GetPingMetric":        &proto.GetPingMetricRsp{},
	"GetNodeMetric":        &proto.GetNodeMetricRsp{},
	"GetNodeGroups":        &proto.GetNodeGroupsRsp{},
	"SetNodeGroups":        &proto.SetNodeGroupsRsp{},
	"UpsertClusterUsers":   &proto.UpsertClusterUsersRsp{},
	"GetStatus":            &proto.GetStatusRsp{},
	"GetContainers":        &proto.GetContainersRsp{},
	"SetContainerEnabled":  &proto.SetContainerEnabledRsp{},
	"SetInboundGroups":     &proto.InboundOpRsp{},
	"ProvisionChainRelay":  &proto.ProvisionChainRelayRsp{},
	"RevokeChainRelay":     &proto.RevokeChainRelayRsp{},
	"AddOutbound":          &proto.OutboundOpRsp{},
	"UpdateOutbound":       &proto.OutboundOpRsp{},
	"DeleteOutbound":       &proto.OutboundOpRsp{},
	"ListOutbounds":        &proto.ListOutboundsRsp{},
	"AddRoutingRule":       &proto.RoutingRuleOpRsp{},
	"UpdateRoutingRule":    &proto.RoutingRuleOpRsp{},
	"DeleteRoutingRule":    &proto.RoutingRuleOpRsp{},
	"ListRoutingRules":     &proto.ListRoutingRulesRsp{},
	"RefreshRoutingRules":  &proto.RefreshRoutingRulesRsp{},
	"GetNodeBandwidth":     &proto.GetNodeBandwidthRsp{},
	"SetNodeBandwidth":     &proto.SetNodeBandwidthRsp{},
	"SetInboundBandwidth":  &proto.SetInboundBandwidthRsp{},
}

// newEmptyRsp returns a fresh, per-call response instance for the given method.
// methodRspMap holds shared prototype pointers; returning them directly (as the
// old code did) let concurrent requests share one struct — a data race under the
// codec plus cross-request field bleed-through. reflect.New mints a private *T
// each call so callers never share state (finding #3).
func newEmptyRsp(fullMethod string) (interface{}, error) {
	proto := methodRspMap[fullMethod[methodPrefixLen:]]
	if proto == nil {
		return nil, nil
	}
	return reflect.New(reflect.TypeOf(proto).Elem()).Interface(), nil
}

func (s *EndNodeServer) authRemoteNode(req interface{}, fullMethod string) (bool, interface{}, *proto.Node) {
	reqValue := reflect.ValueOf(req)
	var nodeAuthInfo *proto.NodeAuthInfo
	if reqValue.Kind() == reflect.Ptr && !reqValue.IsNil() {
		if f := reqValue.Elem().FieldByName("NodeAuthInfo"); f.IsValid() && !f.IsNil() {
			nodeAuthInfo, _ = f.Interface().(*proto.NodeAuthInfo)
		}
	}
	if fullMethod[methodPrefixLen:] == "RegisterNode" {
		return true, nil, nodeAuthInfo.GetNode()
	}
	node := &cluster.Node{Node: nodeAuthInfo.GetNode()}
	node.SetInToken(nodeAuthInfo.GetToken())
	if err := s.clusterState.AuthRemoteNode(&node); err != nil && localNode.Token != node.GetInToken() {
		errMsg := fmt.Sprintf("auth err > %v", err)
		log.Error("auth remote node failed",
			"err", errMsg,
			"src_host", nodeAuthInfo.GetNode().GetHost(), "src_port", nodeAuthInfo.GetNode().GetPort(),
			"src_name", nodeAuthInfo.GetNode().GetName(), "api", fullMethod[methodPrefixLen:],
		)
		// Build a private response instance (not the shared prototype) before
		// reflect-writing Code/Msg, so concurrent auth failures don't clobber
		// each other's error message (finding #3).
		rsp, _ := newEmptyRsp(fullMethod)
		if rsp == nil {
			// Method has no registered response prototype; never panic on a
			// remote-triggerable path.
			return false, nil, nodeAuthInfo.GetNode()
		}
		rspValue := reflect.ValueOf(rsp)
		rspValue.Elem().FieldByName("Code").SetInt(400)
		setStringFieldIfPresent(rspValue.Elem(), "Msg", errMsg)
		// Stamp our identity on the rejection too, where the response type carries
		// it. A caller holding a stale entry for this address is exactly the caller
		// most likely to be rejected here, and the rejection is its only chance to
		// learn who actually answers — the handler that would normally fill these
		// in never runs.
		setStringFieldIfPresent(rspValue.Elem(), "ResponderNodeId", localNode.Node.GetNodeId())
		setStringFieldIfPresent(rspValue.Elem(), "ResponderName", s.Name)
		return false, rspValue.Interface(), nodeAuthInfo.GetNode()
	}
	return true, nil, nodeAuthInfo.GetNode()
}

// setStringFieldIfPresent sets a string field by name when the struct has one,
// so a single helper can stamp optional fields across the reflect-built
// responses of every method.
func setStringFieldIfPresent(v reflect.Value, name, value string) {
	f := v.FieldByName(name)
	if f.IsValid() && f.CanSet() && f.Kind() == reflect.String {
		f.SetString(value)
	}
}

// unaryServerInterceptor returns a gRPC unary interceptor bound to this server instance.
func (s *EndNodeServer) unaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, hander grpc.UnaryHandler) (interface{}, error) {
		// Anti-replay: reject stale/duplicate/cross-node frames before any
		// handler runs. Runs for every method (incl. RegisterNode).
		isRegister := info.FullMethod[methodPrefixLen:] == "RegisterNode"
		if err := checkReplay(req, s.Name, localNode.Node.GetNodeId(), isRegister); err != nil {
			log.Error("rpc replay check failed", "api", info.FullMethod[methodPrefixLen:], "err", err)
			return nil, fmt.Errorf("replay check failed: %w", err)
		}
		// Method binding: the payload must declare the method it was built for,
		// so a captured ciphertext can't be redirected to a sibling method that
		// shares its request type (finding #2). Runs for every method.
		if err := rpc.VerifyDestMethod(req, info.FullMethod); err != nil {
			log.Error("rpc method binding failed", "api", info.FullMethod[methodPrefixLen:], "err", err)
			return nil, fmt.Errorf("method binding failed: %w", err)
		}
		authOK, rsp, node := s.authRemoteNode(req, info.FullMethod)
		if !authOK {
			return rsp, nil
		}
		startPoint := time.Now().UnixMilli()
		rsp, err := hander(ctx, req)
		log.Debug("rpc call",
			"src_host", node.GetHost(), "src_port", node.GetPort(), "src_name", node.GetName(),
			"api", info.FullMethod[methodPrefixLen:],
			"delay_ms", time.Now().UnixMilli()-startPoint,
		)
		return rsp, err
	}
}

func (s *EndNodeServer) Init(
	cfg appconfig.EndNodeConfig,
	certManager CertManager,
	clusterState ClusterState,
	userMgr *usermanager.UserManager,
	containerMgr *container.ContainerMgr,
	subMgr *subscription.Manager,
	statsCol BandwidthStatsCollector,
	pingCol PingCollector,
	nodeMetricCol NodeMetricCollector,
	nodeStore NodeStore,
) {
	s.srvMu.Lock()
	s.grpcServer = nil
	s.stopCh = nil
	s.stopped = false
	s.srvMu.Unlock()

	s.cfg = cfg
	s.nodeStore = nodeStore
	s.certManager = certManager
	s.clusterState = clusterState
	s.userMgr = userMgr
	s.containerMgr = containerMgr
	s.subMgr = subMgr
	s.statsCollector = statsCol
	s.pingCollector = pingCol
	s.nodeMetricCol = nodeMetricCol

	s.Host = cfg.Listen
	s.Port = cfg.RpcPort
	s.Type = common.EndNodeType
	s.Name = cfg.Name

	InitNetSpeedMonitor(cfg.MonitorInterfaces)
}

func (s *EndNodeServer) filter(stopCh <-chan struct{}) {
	defer s.loopWg.Done()
	timeTicker := time.NewTicker(clearInvalidNodeInterval)
	defer timeTicker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-timeTicker.C:
			if s.clusterState == nil {
				continue
			}
			log.Debug("filter invalid nodes")
			s.clusterState.Filter(func(n *cluster.Node) bool {
				return n.IsValid() || n.IsLocal()
			})
			// Right after eviction, so a node dropped from memory is dropped from the
			// database in the same tick and the two never drift apart.
			s.reconcileNodeStore()
		}
	}
}

// reconcileNodeStore makes the persisted directory match the in-memory one.
//
// A reconcile rather than write hooks scattered through the register/heartbeat
// paths: it writes only on an actual difference (so it is naturally incremental —
// a steady cluster writes nothing at all), needs no per-node "已持久化" flag, does
// not require a callback inside the concurrency-sensitive NodeManager.Filter, and
// retries by itself if a write failed on the previous tick.
//
// Two asymmetric rules, and the asymmetry is deliberate:
//
//   - INSERT only what is IsCompleteRegister(). That means bidirectional token
//     auth has actually completed, so every stored row is a peer this node
//     verified itself. Persisting merely-advertised entries would turn directory
//     poisoning from something a restart clears into something that survives one.
//   - DELETE only what is absent from memory ENTIRELY, not what has merely lost
//     IsCompleteRegister(). A peer that can still reach us while we cannot reach
//     it is unregistered but very much alive and still being retried; forgetting
//     its address would be the exact failure this persistence exists to prevent.
//
// Static peers are skipped: they come from the config file on every start and are
// never evicted, so storing them would only add a staler second source.
//
// Rows are keyed by node_id, matching the in-memory directory. That is what lets
// the delete rule stay a plain set difference across a rename or a move: the key
// an entry is filed under does not change when its name or address does, so a
// reconfigured peer updates its own row instead of orphaning one under the old
// name. A peer whose identity we do not know yet cannot be stored at all — there
// is nothing to key it by — and does not need to be: it is either a static seed
// (config is its source of truth) or an entry we have not completed a handshake
// with, which the IsCompleteRegister rule already excludes.
func (s *EndNodeServer) reconcileNodeStore() {
	if s.nodeStore == nil {
		return
	}

	inMemory := s.clusterState.GetAllNode()
	inMemoryIDs := make(map[string]struct{}, len(inMemory))
	unidentified := 0

	for key, n := range inMemory {
		id := n.GetNodeId()
		if id != "" {
			inMemoryIDs[id] = struct{}{}
		}
		if n.IsSelf() || n.IsLocal() || !n.IsCompleteRegister() {
			continue
		}
		if id == "" {
			// A registered peer we cannot key. In practice this only happens
			// against a pre-2.8 peer, which never sends an identity — so during a
			// rolling upgrade those peers are absent from the persisted directory
			// and this node falls back to static_nodes for them until they upgrade.
			// Counted and reported rather than dropped silently.
			unidentified++
			continue
		}
		if err := s.nodeStore.Upsert(PersistedNode{
			NodeID: id,
			Name:   n.GetName(),
			Host:   n.GetHost(),
			Port:   n.GetPort(),
			TLS:    n.GetTls(),
		}); err != nil {
			log.Warn("persist cluster node failed", "node", key, "err", err)
		}
	}

	if unidentified > 0 {
		log.Info("registered peers not persisted because they report no identity "+
			"(pre-2.8 peers; static_nodes remains their only recovery path)",
			"count", unidentified)
	}

	persisted, err := s.nodeStore.List()
	if err != nil {
		log.Warn("read persisted cluster nodes failed", "err", err)
		return
	}
	for _, row := range persisted {
		if _, ok := inMemoryIDs[row.NodeID]; ok {
			continue
		}
		if err := s.nodeStore.Delete(row.NodeID); err != nil {
			log.Warn("drop persisted cluster node failed", "node", row.Name, "node_id", row.NodeID, "err", err)
		}
	}
}

func isAddrValid(host string, port int) bool {
	return host != "" && port >= 1000
}

// Listen binds the RPC listener synchronously so a genuine bind failure
// (port in use, permission) surfaces to the caller for fail-fast handling
// instead of being swallowed inside a goroutine. When the address is simply
// not configured (isAddrValid false) it returns (nil, nil) — a disabled RPC
// plane, which is a legitimate single-machine HTTP-only deployment — so the
// caller skips Serve rather than exiting.
func (s *EndNodeServer) Listen() (net.Listener, error) {
	if !isAddrValid(s.Host, s.Port) {
		log.Info("rpc server disabled: address not configured", "host", s.Host, "port", s.Port)
		return nil, nil
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("rpc listen %s: %w", addr, err)
	}
	return lis, nil
}

// Serve registers gRPC services on an already-bound listener and blocks.
func (s *EndNodeServer) Serve(lis net.Listener) {
	encoding.RegisterCodec(rpc.NewEncryptMessageCodec(s.cfg.Cluster.Token))
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(s.unaryServerInterceptor()))
	proto.RegisterEndNodeAccessServer(grpcServer, s)

	stopCh := make(chan struct{})
	s.srvMu.Lock()
	if s.stopped {
		s.srvMu.Unlock()
		_ = lis.Close()
		return
	}
	s.grpcServer = grpcServer
	s.stopCh = stopCh
	s.loopWg.Add(2)
	s.srvMu.Unlock()

	go s.heartBeatAndRegisterToEndNode(stopCh)
	go s.filter(stopCh)
	log.Info("server listening", "addr", lis.Addr())
	if err := grpcServer.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		log.Error("rpc server exited", "err", err.Error(), "host", s.Host, "port", s.Port)
	}
}

// Shutdown stops background cluster loops and gracefully drains the gRPC server
// up to ctx.Done(), falling back to Stop() on timeout.
func (s *EndNodeServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.srvMu.Lock()
	s.stopped = true
	grpcSrv := s.grpcServer
	stopCh := s.stopCh
	s.stopCh = nil
	s.srvMu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}

	var retErr error
	if grpcSrv != nil {
		done := make(chan struct{})
		go func() {
			grpcSrv.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			grpcSrv.Stop()
			<-done
			retErr = ctx.Err()
		}
	}

	loopsDone := make(chan struct{})
	go func() {
		s.loopWg.Wait()
		close(loopsDone)
	}()
	select {
	case <-loopsDone:
	case <-ctx.Done():
		if retErr == nil {
			retErr = ctx.Err()
		}
	}
	return retErr
}

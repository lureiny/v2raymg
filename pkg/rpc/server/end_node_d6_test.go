package server

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

func pinLocalNodeFields(t *testing.T, name, host string, port int32, id, token string) {
	t.Helper()
	prevName := localNode.GetName()
	prevHost := localNode.GetHost()
	prevPort := localNode.GetPort()
	prevID := localNode.GetNodeId()
	prevTLS := localNode.GetTls()
	prevTok := localNode.Token

	localNode.Node = proto.Node{Name: name, Host: host, Port: port, NodeId: id}
	localNode.Token = token

	t.Cleanup(func() {
		localNode.Node = proto.Node{
			Name:   prevName,
			Host:   prevHost,
			Port:   prevPort,
			NodeId: prevID,
			Tls:    prevTLS,
		}
		localNode.Token = prevTok
	})
}

func startServerWithInterceptor(t *testing.T, s *EndNodeServer, clusterToken string) (int32, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer(
		grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)),
		grpc.UnaryInterceptor(s.unaryServerInterceptor()),
	)
	proto.RegisterEndNodeAccessServer(gs, s)
	go func() { _ = gs.Serve(lis) }()
	cleanup := func() {
		gs.Stop()
		_ = lis.Close()
	}
	t.Cleanup(cleanup)
	addr := lis.Addr().(*net.TCPAddr)
	return int32(addr.Port), cleanup
}

type stubPeerServer struct {
	proto.UnimplementedEndNodeAccessServer
	onHeartBeat    func(context.Context, *proto.HeartBeatReq) (*proto.HeartBeatRsp, error)
	onRegisterNode func(context.Context, *proto.RegisterNodeReq) (*proto.RegisterNodeRsp, error)
}

func (s *stubPeerServer) HeartBeat(ctx context.Context, req *proto.HeartBeatReq) (*proto.HeartBeatRsp, error) {
	if s.onHeartBeat != nil {
		return s.onHeartBeat(ctx, req)
	}
	return &proto.HeartBeatRsp{}, nil
}

func (s *stubPeerServer) RegisterNode(ctx context.Context, req *proto.RegisterNodeReq) (*proto.RegisterNodeRsp, error) {
	if s.onRegisterNode != nil {
		return s.onRegisterNode(ctx, req)
	}
	return &proto.RegisterNodeRsp{}, nil
}

func startStubPeerServer(t *testing.T, srv *stubPeerServer, clusterToken string) int32 {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)))
	proto.RegisterEndNodeAccessServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return int32(lis.Addr().(*net.TCPAddr).Port)
}

// TestInterceptor_RenameDuringHeartbeatAndRegisterWithStaleDestNode verifies D6-3
// through the real unaryServerInterceptor + checkReplay + codec + method binding:
//  1. A peer whose cached dest_node name is stale passes HeartBeat when dest_node_id
//     matches selfID, returning ResponderName so the caller can run RefreshName.
//  2. A peer whose cached dest_node AND dest_node_id both differ (same-IP
//     replacement) passes RegisterNode (isRegister=true), returning ResponderNodeId
//     so the caller can tombstone the stale ID with MarkDirty.
func TestInterceptor_RenameDuringHeartbeatAndRegisterWithStaleDestNode(t *testing.T) {
	pinLocalNodeFields(t, "renamed-peer", "127.0.0.1", 5000, "peer-id", "local-tok")

	mgr, _, err := cluster.NewEndNodeClusterManagerFromConfig(
		cluster.ClusterInitConfig{ClusterToken: testClusterToken},
		cluster.NodeInitConfig{Name: "renamed-peer", Host: "127.0.0.1", Port: 5000, ID: "peer-id"},
	)
	if err != nil {
		t.Fatalf("init cluster manager: %v", err)
	}
	// Register caller "caller-a" on this server.
	callerClaim := &proto.Node{Name: "caller-a", NodeId: "caller-a-id", Host: "10.0.0.2", Port: 5000}
	res := mgr.ResolveRegistration(callerClaim, "caller-in-tok", time.Now().Unix())
	res.Node.SetOutToken("caller-out-tok")
	res.Node.SetReportHeartBeatTime(time.Now().Unix())

	srv := &EndNodeServer{
		Name:         "renamed-peer",
		clusterState: mgr,
		userMgr:      usermanager.NewUserManager(nil, "renamed-peer"),
	}
	srv.cfg.Cluster.NodeSumSync = true

	port, _ := startServerWithInterceptor(t, srv, testClusterToken)

	dialNode := &cluster.Node{Node: &proto.Node{Host: "127.0.0.1", Port: port}}
	conn, err := dialNode.GetGrpcClientConn()
	if err != nil {
		t.Fatalf("GetGrpcClientConn: %v", err)
	}
	t.Cleanup(dialNode.CloseConn)
	client := proto.NewEndNodeAccessClient(conn)

	t.Run("HeartBeat succeeds with stale dest_node when dest_node_id matches", func(t *testing.T) {
		hbReq := &proto.HeartBeatReq{TimestampUs: time.Now().UnixMicro()}
		reqData, _ := pb.Marshal(hbReq)
		// Caller still caches old name "old-peer-name" alongside matching "peer-id".
		ai := rpcClient.NewNodeAuthInfo("caller-in-tok", callerClaim, &proto.Node{
			Name:   "old-peer-name",
			NodeId: "peer-id",
		})
		rspAny, err := rpcClient.ReqHeartBeat(rpcClient.NewContext(), reqData, client, ai, testClusterToken)
		if err != nil {
			t.Fatalf("HeartBeat through interceptor failed: %v", err)
		}
		rsp := rspAny.(*proto.HeartBeatRsp)
		if rsp.GetCode() != 0 {
			t.Fatalf("HeartBeat code=%d msg=%q, want 0", rsp.GetCode(), rsp.GetMsg())
		}
		if rsp.GetResponderName() != "renamed-peer" || rsp.GetResponderNodeId() != "peer-id" {
			t.Errorf("responder=(%q,%q), want (renamed-peer, peer-id)", rsp.GetResponderName(), rsp.GetResponderNodeId())
		}
	})

	t.Run("RegisterNode succeeds when both cached dest_node and dest_node_id differ", func(t *testing.T) {
		reqData, _ := pb.Marshal(&proto.RegisterNodeReq{})
		ai := rpcClient.NewNodeAuthInfo(testClusterToken, callerClaim, &proto.Node{
			Name:   "previous-owner-name",
			NodeId: "previous-owner-id",
		})
		rspAny, err := rpcClient.ReqRegisterNode(rpcClient.NewContext(), reqData, client, ai, testClusterToken)
		if err != nil {
			t.Fatalf("RegisterNode through interceptor failed: %v", err)
		}
		rsp := rspAny.(*proto.RegisterNodeRsp)
		if rsp.GetCode() != 102 {
			t.Fatalf("RegisterNode code=%d msg=%q, want 102", rsp.GetCode(), rsp.GetMsg())
		}
		if rsp.GetResponderName() != "renamed-peer" || rsp.GetResponderNodeId() != "peer-id" {
			t.Errorf("responder=(%q,%q), want (renamed-peer, peer-id)", rsp.GetResponderName(), rsp.GetResponderNodeId())
		}
	})
}

// TestOutboundFlows_RefreshNameAndMarkDirty verifies the outbound caller side of
// D6-3: heartbeatToEndNode refreshes a drifted name via RefreshName, and
// registerToEndNode tombstones a superseded identity via MarkDirty.
func TestOutboundFlows_RefreshNameAndMarkDirty(t *testing.T) {
	t.Run("heartbeatToEndNode calls RefreshName on drifted ResponderName", func(t *testing.T) {
		pinLocalNodeFields(t, "self", "127.0.0.1", 4000, "self-id", "self-tok")
		s := newNodesSyncServer(t, "self")
		port := startStubPeerServer(t, &stubPeerServer{
			onHeartBeat: func(ctx context.Context, req *proto.HeartBeatReq) (*proto.HeartBeatRsp, error) {
				return &proto.HeartBeatRsp{
					ResponderNodeId: "peer-id",
					ResponderName:   "peer-renamed",
				}, nil
			},
		}, testClusterToken)

		peer := &cluster.Node{
			Node: &proto.Node{Name: "peer-old", NodeId: "peer-id", Host: "127.0.0.1", Port: port},
		}
		peer.SetInToken("in-tok")
		peer.SetOutToken("out-tok")
		peer.SetRecvHeartBeatTime(time.Now().Unix())
		peer.SetReportHeartBeatTime(time.Now().Unix())
		s.clusterState.Add(peer)
		t.Cleanup(func() {
			if cur := s.clusterState.Get("peer-id"); cur != nil {
				cur.CloseConn()
			}
		})

		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		s.heartbeatToEndNode(peer, &wg, ch, nil, nil)
		wg.Wait()

		got := s.clusterState.Get("peer-id")
		if got == nil {
			t.Fatal("peer disappeared from directory")
		}
		if got.GetName() != "peer-renamed" {
			t.Errorf("name = %q, want peer-renamed", got.GetName())
		}
		if got.GetOutToken() != "out-tok" {
			t.Errorf("outToken = %q, want preserved out-tok", got.GetOutToken())
		}
	})

	t.Run("registerToEndNode calls MarkDirty on same-IP replacement", func(t *testing.T) {
		pinLocalNodeFields(t, "self", "127.0.0.1", 4000, "self-id", "self-tok")
		s := newNodesSyncServer(t, "self")
		port := startStubPeerServer(t, &stubPeerServer{
			onRegisterNode: func(ctx context.Context, req *proto.RegisterNodeReq) (*proto.RegisterNodeRsp, error) {
				return &proto.RegisterNodeRsp{
					ResponderNodeId: "replacement-id",
					ResponderName:   "replacement-name",
					Data:            []byte("new-tok"),
				}, nil
			},
		}, testClusterToken)

		stale := &cluster.Node{
			Node:       &proto.Node{Name: "old-name", NodeId: "old-id", Host: "127.0.0.1", Port: port},
			CreateTime: time.Now().Unix(),
		}
		s.clusterState.Add(stale)
		t.Cleanup(stale.CloseConn)

		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		s.registerToEndNode(stale, &wg, ch)
		wg.Wait()

		if s.clusterState.Get("old-id") != nil {
			t.Error("superseded entry remained in directory")
		}
		if !s.clusterState.IsDirty("old-id", time.Now().Unix()) {
			t.Error("superseded node_id was not tombstoned by MarkDirty")
		}
		if stale.GetOutToken() != "" || stale.GetReportHeartBeatTime() != 0 {
			t.Errorf("stale entry unexpectedly stamped token=%q reportTime=%d",
				stale.GetOutToken(), stale.GetReportHeartBeatTime())
		}
	})
}

// TestHeartBeatAndRegister_FailureDoesNotStampReportHeartBeatTime verifies D6-5:
//   - heartbeatToEndNode with Code != 0 clears outToken and leaves reportHeartBeatTime untouched
//   - registerToEndNode with error code does not set outToken or reportHeartBeatTime
//   - registerOrHeartBeatToEndNode does not stamp reportHeartBeatTime on IsLocal seeds
//     and continues retrying expired IsLocal seeds.
func TestHeartBeatAndRegister_FailureDoesNotStampReportHeartBeatTime(t *testing.T) {
	t.Run("failed heartbeat Code != 0 clears outToken and does not stamp reportHeartBeatTime", func(t *testing.T) {
		pinLocalNodeFields(t, "self", "127.0.0.1", 4000, "self-id", "self-tok")
		s := newNodesSyncServer(t, "self")
		port := startStubPeerServer(t, &stubPeerServer{
			onHeartBeat: func(ctx context.Context, req *proto.HeartBeatReq) (*proto.HeartBeatRsp, error) {
				return &proto.HeartBeatRsp{
					Code:            400,
					Msg:             "auth err > wrong token",
					ResponderNodeId: "peer-id",
					ResponderName:   "peer",
				}, nil
			},
		}, testClusterToken)

		const oldReportTime int64 = 12345
		peer := &cluster.Node{
			Node: &proto.Node{Name: "peer", NodeId: "peer-id", Host: "127.0.0.1", Port: port},
		}
		peer.SetInToken("in-tok")
		peer.SetOutToken("out-tok")
		peer.SetRecvHeartBeatTime(time.Now().Unix())
		peer.SetReportHeartBeatTime(oldReportTime)
		s.clusterState.Add(peer)
		t.Cleanup(peer.CloseConn)

		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		s.heartbeatToEndNode(peer, &wg, ch, nil, nil)
		wg.Wait()

		if got := peer.GetOutToken(); got != "" {
			t.Errorf("outToken = %q, want empty after Code != 0", got)
		}
		if got := peer.GetReportHeartBeatTime(); got != oldReportTime {
			t.Errorf("reportHeartBeatTime = %d, want unchanged %d after failed heartbeat", got, oldReportTime)
		}
		if peer.RegisteredRemote() {
			t.Error("expected RegisteredRemote() == false after failed heartbeat")
		}
		if peer.IsCompleteRegister() {
			t.Error("expected IsCompleteRegister() == false after failed heartbeat")
		}
	})

	t.Run("failed RegisterNode Code != 0/102 does not stamp reportHeartBeatTime", func(t *testing.T) {
		pinLocalNodeFields(t, "self", "127.0.0.1", 4000, "self-id", "self-tok")
		s := newNodesSyncServer(t, "self")
		port := startStubPeerServer(t, &stubPeerServer{
			onRegisterNode: func(ctx context.Context, req *proto.RegisterNodeReq) (*proto.RegisterNodeRsp, error) {
				return &proto.RegisterNodeRsp{
					Code:            100,
					Msg:             "invalid address",
					ResponderNodeId: "peer-id",
					ResponderName:   "peer",
					Data:            []byte("bogus-data-must-be-ignored"),
				}, nil
			},
		}, testClusterToken)

		peer := &cluster.Node{
			Node:       &proto.Node{Name: "peer", NodeId: "peer-id", Host: "127.0.0.1", Port: port},
			CreateTime: time.Now().Unix(),
		}
		s.clusterState.Add(peer)
		t.Cleanup(peer.CloseConn)

		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		s.registerToEndNode(peer, &wg, ch)
		wg.Wait()

		if peer.GetOutToken() != "" {
			t.Errorf("outToken = %q, want empty on rejected RegisterNode", peer.GetOutToken())
		}
		if peer.GetReportHeartBeatTime() != 0 {
			t.Errorf("reportHeartBeatTime = %d, want 0 on rejected RegisterNode", peer.GetReportHeartBeatTime())
		}
	})

	t.Run("registerOrHeartBeatToEndNode does not stamp reportHeartBeatTime on IsLocal and retries expired seeds", func(t *testing.T) {
		pinLocalNodeFields(t, "self", "127.0.0.1", 4000, "self-id", "self-tok")
		s := newNodesSyncServer(t, "self")

		var registerCalls atomic.Int32
		port := startStubPeerServer(t, &stubPeerServer{
			onRegisterNode: func(ctx context.Context, req *proto.RegisterNodeReq) (*proto.RegisterNodeRsp, error) {
				registerCalls.Add(1)
				return &proto.RegisterNodeRsp{
					Code:            100,
					Msg:             "not ready yet",
					ResponderNodeId: "seed-id",
					ResponderName:   "seed",
				}, nil
			},
		}, testClusterToken)

		mgr := s.clusterState.(*cluster.EndNodeClusterManager)
		if err := mgr.LoadStaticNode([]cluster.StaticNode{{Host: "127.0.0.1", Port: port}}); err != nil {
			t.Fatalf("LoadStaticNode: %v", err)
		}
		seed := mgr.FindByAddr("127.0.0.1", port)
		if seed == nil {
			t.Fatal("seed not loaded")
		}
		// Force CreateTime past NodeTimeOut so IsValid() is false (simulating long downtime).
		seed.CreateTime = time.Now().Unix() - cluster.NodeTimeOut - 30
		if seed.IsValid() {
			t.Fatal("precondition: expected seed.IsValid() == false")
		}
		t.Cleanup(func() {
			if cur := mgr.FindByAddr("127.0.0.1", port); cur != nil {
				cur.CloseConn()
			}
		})

		stopCh := make(chan struct{})
		s.registerOrHeartBeatToEndNode(stopCh)

		if registerCalls.Load() != 1 {
			t.Errorf("registerCalls = %d, want 1 (expired static seed must still be retried)", registerCalls.Load())
		}
		resolved := mgr.FindByAddr("127.0.0.1", port)
		if resolved == nil {
			t.Fatal("seed disappeared")
		}
		if resolved.GetReportHeartBeatTime() != 0 {
			t.Errorf("reportHeartBeatTime = %d, want 0 (must not be pre-stamped on IsLocal)", resolved.GetReportHeartBeatTime())
		}
		if resolved.GetOutToken() != "" {
			t.Errorf("outToken = %q, want empty", resolved.GetOutToken())
		}
		if resolved.IsCompleteRegister() {
			t.Error("expected IsCompleteRegister() == false for failed static seed")
		}
	})
}

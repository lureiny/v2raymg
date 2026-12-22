package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

func emptyUsersSum() []byte {
	sum := sha256.Sum256(nil)
	return sum[:]
}

func withLocalNode(name, host string, port int32, id, token string, fn func()) {
	prevName := localNode.GetName()
	prevHost := localNode.GetHost()
	prevPort := localNode.GetPort()
	prevID := localNode.GetNodeId()
	prevTLS := localNode.GetTls()
	prevTok := localNode.Token
	localNode.Node = proto.Node{Name: name, Host: host, Port: port, NodeId: id}
	localNode.Token = token
	defer func() {
		localNode.Node = proto.Node{
			Name:   prevName,
			Host:   prevHost,
			Port:   prevPort,
			NodeId: prevID,
			Tls:    prevTLS,
		}
		localNode.Token = prevTok
	}()
	fn()
}

func newClusterUserSyncServer(t *testing.T, selfName string, peers ...string) *EndNodeServer {
	t.Helper()
	s := newNodesSyncServer(t, selfName, peers...)
	s.userMgr.EnableClusterSync("default", newTestNGStore("default"))
	return s
}

func heartbeatWithUsers(from string, nodesSum, usersSum []byte, nodes map[string]*proto.Node, digests []*proto.UserDigest) *proto.HeartBeatReq {
	return &proto.HeartBeatReq{
		NodeAuthInfo: &proto.NodeAuthInfo{Node: testProtoNode(from)},
		TimestampUs:  time.Now().UnixMicro(),
		NodesSum:     nodesSum,
		UsersSum:     usersSum,
		Nodes:        nodes,
		UserDigests:  digests,
	}
}

func mustAddUser(t *testing.T, mgr *usermanager.UserManager, username, password string) {
	t.Helper()
	if err := mgr.AddUser(usermanager.AddUserRequest{Username: username, Password: password}); err != nil {
		t.Fatalf("AddUser(%q): %v", username, err)
	}
}

func mustCloneUserInto(t *testing.T, dst, src *usermanager.UserManager, username string) {
	t.Helper()
	u := src.GetUserForSync(username)
	if u == nil {
		t.Fatalf("source missing user %q", username)
	}
	if _, err := dst.SyncUpsertUser(u.Clone()); err != nil {
		t.Fatalf("SyncUpsertUser(%q): %v", username, err)
	}
}

type recordedUsersSyncRPCs struct {
	mu      sync.Mutex
	hbs     []*proto.HeartBeatReq
	upserts []*proto.UpsertClusterUsersReq
	nonces  []string
}

func (r *recordedUsersSyncRPCs) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hbs = nil
	r.upserts = nil
	r.nonces = nil
}

func (r *recordedUsersSyncRPCs) snapshot() ([]*proto.HeartBeatReq, []*proto.UpsertClusterUsersReq, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hbs := make([]*proto.HeartBeatReq, len(r.hbs))
	copy(hbs, r.hbs)
	upserts := make([]*proto.UpsertClusterUsersReq, len(r.upserts))
	copy(upserts, r.upserts)
	nonces := make([]string, len(r.nonces))
	copy(nonces, r.nonces)
	return hbs, upserts, nonces
}

func (r *recordedUsersSyncRPCs) recordHB(req *proto.HeartBeatReq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hbs = append(r.hbs, pb.Clone(req).(*proto.HeartBeatReq))
	r.nonces = append(r.nonces, string(req.GetNodeAuthInfo().GetNonce()))
}

func (r *recordedUsersSyncRPCs) recordUpsert(req *proto.UpsertClusterUsersReq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upserts = append(r.upserts, pb.Clone(req).(*proto.UpsertClusterUsersReq))
	r.nonces = append(r.nonces, string(req.GetNodeAuthInfo().GetNonce()))
}

func assertUniqueNonces(t *testing.T, nonces []string) {
	t.Helper()
	seen := make(map[string]struct{}, len(nonces))
	for i, n := range nonces {
		if n == "" {
			t.Fatalf("rpc[%d] had empty nonce", i)
		}
		if _, dup := seen[n]; dup {
			t.Fatalf("rpc[%d] reused nonce %q", i, n)
		}
		seen[n] = struct{}{}
	}
}

// usersSyncPeerAdapter exposes a real EndNodeServer over gRPC while overriding
// ResponderNodeId so client and server can coexist in one test process despite
// the package-level localNode global.
type usersSyncPeerAdapter struct {
	proto.UnimplementedEndNodeAccessServer
	srv               *EndNodeServer
	responderID       string
	host              string
	port              int32
	rec               *recordedUsersSyncRPCs
	legacyEmptySum    atomic.Bool
	overrideUsersSum  atomic.Value // holds []byte; non-empty overrides rsp.UsersSum
	suppressNeedUsers atomic.Bool
}

func (a *usersSyncPeerAdapter) HeartBeat(ctx context.Context, req *proto.HeartBeatReq) (*proto.HeartBeatRsp, error) {
	a.rec.recordHB(req)
	var rsp *proto.HeartBeatRsp
	var err error
	withLocalNode(a.srv.Name, a.host, a.port, a.responderID, a.srv.Name+"-tok", func() {
		rsp, err = a.srv.HeartBeat(ctx, req)
	})
	if err != nil {
		return nil, err
	}
	rsp.ResponderNodeId = a.responderID
	rsp.ResponderName = a.srv.Name
	if a.legacyEmptySum.Load() {
		rsp.UsersSum = nil
	} else if v := a.overrideUsersSum.Load(); v != nil {
		if sum := v.([]byte); len(sum) > 0 {
			rsp.UsersSum = sum
		}
	}
	if a.suppressNeedUsers.Load() {
		rsp.NeedClusterUsers = nil
	}
	return rsp, nil
}

func (a *usersSyncPeerAdapter) UpsertClusterUsers(ctx context.Context, req *proto.UpsertClusterUsersReq) (*proto.UpsertClusterUsersRsp, error) {
	a.rec.recordUpsert(req)
	return a.srv.UpsertClusterUsers(ctx, req)
}

func startUsersSyncPeerServerOnListener(t *testing.T, lis net.Listener, adapter *usersSyncPeerAdapter, clusterToken string) {
	t.Helper()
	interceptor := func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		isRegister := info.FullMethod[methodPrefixLen:] == "RegisterNode"
		if err := checkReplay(req, adapter.srv.Name, adapter.responderID, isRegister); err != nil {
			return nil, fmt.Errorf("replay check failed: %w", err)
		}
		if err := commonrpc.VerifyDestMethod(req, info.FullMethod); err != nil {
			return nil, fmt.Errorf("method binding failed: %w", err)
		}
		authOK, rsp, _ := adapter.srv.authRemoteNode(req, info.FullMethod)
		if !authOK {
			return rsp, nil
		}
		return handler(ctx, req)
	}
	gs := grpc.NewServer(
		grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(clusterToken)),
		grpc.UnaryInterceptor(interceptor),
	)
	proto.RegisterEndNodeAccessServer(gs, adapter)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
}

func startUsersSyncPeerServer(t *testing.T, adapter *usersSyncPeerAdapter, clusterToken string) int32 {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	startUsersSyncPeerServerOnListener(t, lis, adapter, clusterToken)
	return int32(lis.Addr().(*net.TCPAddr).Port)
}

func newClusterUserSyncServerAt(t *testing.T, selfName, host string, port int32) *EndNodeServer {
	t.Helper()
	mgr, _, err := cluster.NewEndNodeClusterManagerFromConfig(
		cluster.ClusterInitConfig{ClusterToken: testClusterToken},
		cluster.NodeInitConfig{Name: selfName, Host: host, Port: port, ID: selfName + "-id"},
	)
	if err != nil {
		t.Fatalf("init cluster manager: %v", err)
	}
	userMgr := usermanager.NewUserManager(nil, selfName)
	userMgr.EnableClusterSync("default", newTestNGStore("default"))
	s := &EndNodeServer{
		Name:         selfName,
		clusterState: mgr,
		userMgr:      userMgr,
	}
	s.cfg.Cluster.NodeSumSync = true
	return s
}

func newConnectedPair(t *testing.T, clientName, serverName string) (*EndNodeServer, *EndNodeServer, *cluster.Node, *usersSyncPeerAdapter) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := int32(lis.Addr().(*net.TCPAddr).Port)

	clientSrv := newClusterUserSyncServerAt(t, clientName, "127.0.0.1", 41001)
	serverSrv := newClusterUserSyncServerAt(t, serverName, "127.0.0.1", port)
	// Pin localNode to the client after creating both cluster managers (which
	// touch the process-wide localNode singleton).
	pinLocalNodeFields(t, clientName, "127.0.0.1", 41001, clientName+"-id", "client-tok")

	rec := &recordedUsersSyncRPCs{}
	adapter := &usersSyncPeerAdapter{
		srv:         serverSrv,
		responderID: serverName + "-id",
		host:        "127.0.0.1",
		port:        port,
		rec:         rec,
	}
	startUsersSyncPeerServerOnListener(t, lis, adapter, testClusterToken)

	now := time.Now().Unix()
	peer := &cluster.Node{
		Node: &proto.Node{Name: serverName, Host: "127.0.0.1", Port: port, NodeId: serverName + "-id"},
	}
	peer.SetInToken("in-from-server")
	peer.SetOutToken("out-to-server")
	peer.SetRecvHeartBeatTime(now)
	peer.SetReportHeartBeatTime(now)
	clientSrv.clusterState.Add(peer)
	t.Cleanup(peer.CloseConn)

	clientOnServer := &cluster.Node{
		Node: &proto.Node{Name: clientName, Host: "127.0.0.1", Port: 41001, NodeId: clientName + "-id"},
	}
	clientOnServer.SetInToken("out-to-server")
	clientOnServer.SetOutToken("in-from-server")
	clientOnServer.SetRecvHeartBeatTime(now)
	clientOnServer.SetReportHeartBeatTime(now)
	serverSrv.clusterState.Add(clientOnServer)

	return clientSrv, serverSrv, peer, adapter
}

func runHeartbeatRound(s *EndNodeServer) {
	stopCh := make(chan struct{})
	s.registerOrHeartBeatToEndNode(stopCh)
}

// ---------------------------------------------------------------------------
// Server HeartBeat unit tests (scenarios 1-5) + real unaryServerInterceptor
// ---------------------------------------------------------------------------

func TestUsersSync_ServerHeartBeat(t *testing.T) {
	t.Run("steady state returns 32-byte users_sum and empty need_cluster_users", func(t *testing.T) {
		s := newClusterUserSyncServer(t, "self", "peer-1")
		mustAddUser(t, s.userMgr, "alice", "pw-1")
		wantSum := s.userMgr.UsersSum()
		if len(wantSum) != sha256.Size {
			t.Fatalf("len(wantSum) = %d, want %d", len(wantSum), sha256.Size)
		}
		_, nodesSum := s.clusterState.GetAdvertisedNodes()

		rsp, err := s.HeartBeat(context.Background(), heartbeatWithUsers("peer-1", nodesSum, wantSum, nil, nil))
		if err != nil {
			t.Fatalf("HeartBeat: %v", err)
		}
		if !bytes.Equal(rsp.GetUsersSum(), wantSum) {
			t.Errorf("users_sum = %x, want %x", rsp.GetUsersSum(), wantSum)
		}
		if len(rsp.GetNeedClusterUsers()) != 0 {
			t.Errorf("need_cluster_users = %v, want empty", rsp.GetNeedClusterUsers())
		}
		if len(rsp.GetNodesMap()) != 0 {
			t.Errorf("nodes_map len = %d, want 0", len(rsp.GetNodesMap()))
		}
	})

	t.Run("mismatch alone returns server users_sum without amplification", func(t *testing.T) {
		s := newClusterUserSyncServer(t, "self", "peer-1")
		mustAddUser(t, s.userMgr, "alice", "pw-1")
		wantSum := s.userMgr.UsersSum()
		_, nodesSum := s.clusterState.GetAdvertisedNodes()
		diffSum := bytes.Repeat([]byte{0xab}, sha256.Size)

		rsp, err := s.HeartBeat(context.Background(), heartbeatWithUsers("peer-1", nodesSum, diffSum, nil, nil))
		if err != nil {
			t.Fatalf("HeartBeat: %v", err)
		}
		if !bytes.Equal(rsp.GetUsersSum(), wantSum) {
			t.Errorf("users_sum = %x, want %x", rsp.GetUsersSum(), wantSum)
		}
		if len(rsp.GetNeedClusterUsers()) != 0 {
			t.Errorf("server volunteered need_cluster_users = %v on bare sum mismatch", rsp.GetNeedClusterUsers())
		}
	})

	t.Run("reconcile compares digests and omits nodes_map when nodes_sum is set", func(t *testing.T) {
		s := newClusterUserSyncServer(t, "self", "peer-1")
		_, nodesSum := s.clusterState.GetAdvertisedNodes()
		peerDigests := []*proto.UserDigest{
			{Username: "bob", UpdatedAtUs: 1000, OriginNode: "peer-1", Hash: "h1"},
		}
		wantSum := s.userMgr.UsersSum()

		rsp, err := s.HeartBeat(context.Background(), heartbeatWithUsers("peer-1", nodesSum, emptyUsersSum(), nil, peerDigests))
		if err != nil {
			t.Fatalf("HeartBeat: %v", err)
		}
		if !bytes.Equal(rsp.GetUsersSum(), wantSum) {
			t.Errorf("users_sum = %x, want %x", rsp.GetUsersSum(), wantSum)
		}
		if len(rsp.GetNeedClusterUsers()) != 1 || rsp.GetNeedClusterUsers()[0] != "bob" {
			t.Errorf("need_cluster_users = %v, want [bob]", rsp.GetNeedClusterUsers())
		}
		if len(rsp.GetNodesMap()) != 0 {
			t.Errorf("reconcile response included %d nodes; want 0 when nodes is empty and nodes_sum is set", len(rsp.GetNodesMap()))
		}
	})

	t.Run("legacy client with empty users_sum and digests still gets need_cluster_users and users_sum", func(t *testing.T) {
		s := newClusterUserSyncServer(t, "self", "peer-1")
		_, nodesSum := s.clusterState.GetAdvertisedNodes()
		peerDigests := []*proto.UserDigest{
			{Username: "carol", UpdatedAtUs: 2000, OriginNode: "peer-1", Hash: "h2"},
		}
		wantSum := s.userMgr.UsersSum()

		rsp, err := s.HeartBeat(context.Background(), heartbeatWithUsers("peer-1", nodesSum, nil, nil, peerDigests))
		if err != nil {
			t.Fatalf("HeartBeat: %v", err)
		}
		if !bytes.Equal(rsp.GetUsersSum(), wantSum) {
			t.Errorf("users_sum = %x, want %x", rsp.GetUsersSum(), wantSum)
		}
		if len(rsp.GetNeedClusterUsers()) != 1 || rsp.GetNeedClusterUsers()[0] != "carol" {
			t.Errorf("need_cluster_users = %v, want [carol]", rsp.GetNeedClusterUsers())
		}
	})

	t.Run("cluster_user disabled or nil userMgr omits users_sum and need_cluster_users", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			nilMgr bool
		}{
			{"cluster_user disabled", false},
			{"nil userMgr", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newNodesSyncServer(t, "self", "peer-1")
				if tc.nilMgr {
					s.userMgr = nil
				}
				_, nodesSum := s.clusterState.GetAdvertisedNodes()
				peerDigests := []*proto.UserDigest{
					{Username: "dave", UpdatedAtUs: 3000, OriginNode: "peer-1", Hash: "h3"},
				}
				rsp, err := s.HeartBeat(context.Background(), heartbeatWithUsers("peer-1", nodesSum, emptyUsersSum(), nil, peerDigests))
				if err != nil {
					t.Fatalf("HeartBeat: %v", err)
				}
				if len(rsp.GetUsersSum()) != 0 {
					t.Errorf("users_sum = %x, want empty", rsp.GetUsersSum())
				}
				if len(rsp.GetNeedClusterUsers()) != 0 {
					t.Errorf("need_cluster_users = %v, want empty", rsp.GetNeedClusterUsers())
				}
			})
		}
	})

	t.Run("real unaryServerInterceptor accepts HeartBeat with users_sum and codec/method binding", func(t *testing.T) {
		pinLocalNodeFields(t, "srv", "127.0.0.1", 5000, "srv-id", "srv-tok")
		s := newClusterUserSyncServer(t, "srv", "peer-1")
		mustAddUser(t, s.userMgr, "alice", "pw-1")
		wantSum := s.userMgr.UsersSum()
		_, nodesSum := s.clusterState.GetAdvertisedNodes()

		port, _ := startServerWithInterceptor(t, s, testClusterToken)
		dialNode := &cluster.Node{Node: &proto.Node{Host: "127.0.0.1", Port: port}}
		conn, err := dialNode.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("GetGrpcClientConn: %v", err)
		}
		t.Cleanup(dialNode.CloseConn)

		c := proto.NewEndNodeAccessClient(conn)
		reqData, err := pb.Marshal(&proto.HeartBeatReq{
			TimestampUs: time.Now().UnixMicro(),
			NodesSum:    nodesSum,
			UsersSum:    wantSum,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		auth := rpcClient.NewNodeAuthInfo("in-peer-1", testProtoNode("peer-1"), testProtoNode("srv"))
		raw, err := rpcClient.ReqHeartBeat(rpcClient.NewContext(), reqData, c, auth, testClusterToken)
		if err != nil {
			t.Fatalf("ReqHeartBeat: %v", err)
		}
		rsp := raw.(*proto.HeartBeatRsp)
		if rsp.GetCode() != 0 {
			t.Fatalf("code = %d, msg = %q", rsp.GetCode(), rsp.GetMsg())
		}
		if !bytes.Equal(rsp.GetUsersSum(), wantSum) {
			t.Errorf("users_sum = %x, want %x", rsp.GetUsersSum(), wantSum)
		}
		if len(rsp.GetNeedClusterUsers()) != 0 {
			t.Errorf("need_cluster_users = %v, want empty", rsp.GetNeedClusterUsers())
		}
	})
}

// ---------------------------------------------------------------------------
// Client <-> Server real-gRPC tests (scenarios 6-12)
// ---------------------------------------------------------------------------

func TestUsersSync_ConvergedSteadyState_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, serverSrv, _, adapter := newConnectedPair(t, "client", "server")
	mustAddUser(t, clientSrv.userMgr, "alice", "pw-1")
	mustCloneUserInto(t, serverSrv.userMgr, clientSrv.userMgr, "alice")

	runHeartbeatRound(clientSrv)
	runHeartbeatRound(clientSrv)

	hbs, upserts, nonces := adapter.rec.snapshot()
	if len(hbs) != 2 {
		t.Fatalf("got %d HeartBeat RPCs across 2 converged rounds, want 2", len(hbs))
	}
	if len(upserts) != 0 {
		t.Fatalf("got %d UpsertClusterUsers RPCs, want 0", len(upserts))
	}
	wantSum := clientSrv.userMgr.UsersSum()
	for i, hb := range hbs {
		if !bytes.Equal(hb.GetUsersSum(), wantSum) {
			t.Errorf("hb[%d].UsersSum = %x, want %x", i, hb.GetUsersSum(), wantSum)
		}
		if len(hb.GetUserDigests()) != 0 {
			t.Errorf("hb[%d].UserDigests len = %d, want 0 in steady state", i, len(hb.GetUserDigests()))
		}
	}
	assertUniqueNonces(t, nonces)
}

func TestUsersSync_DivergedAddUpdateDelete_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, serverSrv, _, adapter := newConnectedPair(t, "client", "server")

	assertConvergedRound := func(label string, check func(u *contracts.User)) {
		t.Helper()
		adapter.rec.reset()

		// Tick 1: initial probe (digest only) -> reconcile (nodes_sum set, nodes empty, user_digests set) -> UpsertClusterUsers.
		runHeartbeatRound(clientSrv)
		hbs, upserts, nonces := adapter.rec.snapshot()
		if len(hbs) != 2 {
			t.Fatalf("%s tick 1: got %d HeartBeat RPCs, want 2", label, len(hbs))
		}
		if len(hbs[0].GetUserDigests()) != 0 {
			t.Fatalf("%s tick 1 req 0: sent %d user_digests, want 0", label, len(hbs[0].GetUserDigests()))
		}
		if len(hbs[1].GetNodesSum()) == 0 || len(hbs[1].GetNodes()) != 0 || len(hbs[1].GetUserDigests()) == 0 {
			t.Fatalf("%s tick 1 req 1: nodesSum=%d nodes=%d userDigests=%d, want (>0, 0, >0)",
				label, len(hbs[1].GetNodesSum()), len(hbs[1].GetNodes()), len(hbs[1].GetUserDigests()))
		}
		if len(upserts) != 1 {
			t.Fatalf("%s tick 1: got %d UpsertClusterUsers RPCs, want 1", label, len(upserts))
		}
		assertUniqueNonces(t, nonces)

		got := serverSrv.userMgr.GetUserForSync("alice")
		if got == nil {
			t.Fatalf("%s: server missing alice after tick 1", label)
		}
		check(got)

		// Tick 2: steady state (digest only, no reconcile, no upsert).
		adapter.rec.reset()
		runHeartbeatRound(clientSrv)
		hbs2, upserts2, nonces2 := adapter.rec.snapshot()
		if len(hbs2) != 1 {
			t.Fatalf("%s tick 2: got %d HeartBeat RPCs, want 1", label, len(hbs2))
		}
		if len(hbs2[0].GetUserDigests()) != 0 {
			t.Fatalf("%s tick 2: sent %d user_digests, want 0", label, len(hbs2[0].GetUserDigests()))
		}
		if len(upserts2) != 0 {
			t.Fatalf("%s tick 2: got %d UpsertClusterUsers RPCs, want 0", label, len(upserts2))
		}
		assertUniqueNonces(t, nonces2)
	}

	// Add.
	mustAddUser(t, clientSrv.userMgr, "alice", "pw-1")
	addedToken := clientSrv.userMgr.GetUserForSync("alice").AuthToken
	assertConvergedRound("add", func(u *contracts.User) {
		if u.AuthToken != addedToken || u.IsDeleting() {
			t.Fatalf("add: got token=%q deleting=%v, want token=%q deleting=false", u.AuthToken, u.IsDeleting(), addedToken)
		}
	})

	// Update.
	time.Sleep(time.Millisecond)
	newToken, err := clientSrv.userMgr.ResetAuthToken("alice", "")
	if err != nil {
		t.Fatalf("ResetAuthToken: %v", err)
	}
	assertConvergedRound("update", func(u *contracts.User) {
		if u.AuthToken != newToken || u.IsDeleting() {
			t.Fatalf("update: got token=%q deleting=%v, want token=%q deleting=false", u.AuthToken, u.IsDeleting(), newToken)
		}
	})

	// Delete (tombstone).
	time.Sleep(time.Millisecond)
	if err := clientSrv.userMgr.RemoveUser(usermanager.RemoveUserRequest{Username: "alice"}); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	localTomb := clientSrv.userMgr.GetUserForSync("alice")
	assertConvergedRound("delete", func(u *contracts.User) {
		if !u.IsDeleting() {
			t.Fatalf("delete: expected tombstone (IsDeleting=true) on server")
		}
		if u.UpdatedAtUs != localTomb.UpdatedAtUs || u.Hash != localTomb.Hash {
			t.Fatalf("delete: server tombstone (%d,%q) != client (%d,%q)",
				u.UpdatedAtUs, u.Hash, localTomb.UpdatedAtUs, localTomb.Hash)
		}
	})
}

func TestUsersSync_EmptyClientSkipsReconcile_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, serverSrv, peer, adapter := newConnectedPair(t, "client", "server")
	mustAddUser(t, serverSrv.userMgr, "alice", "pw-1")

	for i := 0; i < 3; i++ {
		runHeartbeatRound(clientSrv)
	}

	hbs, upserts, nonces := adapter.rec.snapshot()
	if len(hbs) != 3 {
		t.Fatalf("got %d HeartBeat RPCs across 3 rounds, want 3 (no empty reconcile)", len(hbs))
	}
	if len(upserts) != 0 {
		t.Fatalf("got %d UpsertClusterUsers RPCs, want 0", len(upserts))
	}
	for i, hb := range hbs {
		if !bytes.Equal(hb.GetUsersSum(), emptyUsersSum()) {
			t.Errorf("hb[%d].UsersSum = %x, want SHA256(\"\")", i, hb.GetUsersSum())
		}
		if len(hb.GetUserDigests()) != 0 {
			t.Errorf("hb[%d].UserDigests len = %d, want 0", i, len(hb.GetUserDigests()))
		}
	}
	assertUniqueNonces(t, nonces)

	// Streak must not have been bumped while holding 0 users.
	if streak := peer.BumpUsersSumMismatch(); streak != 1 {
		t.Errorf("streak after empty-client rounds = %d, want 1 (never bumped)", streak)
	}
}

func TestUsersSync_RollingUpgradeAndDowngrade_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, serverSrv, peer, adapter := newConnectedPair(t, "client", "server")
	adapter.legacyEmptySum.Store(true)

	// Tick 1: New client -> Legacy server (empty rsp.UsersSum).
	// Optimistic probe -> detects empty rsp.UsersSum -> peerLegacyUserSync=true -> immediate fallback reconcile + push.
	mustAddUser(t, clientSrv.userMgr, "alice", "pw-1")
	runHeartbeatRound(clientSrv)
	hbs, upserts, nonces := adapter.rec.snapshot()
	if len(hbs) != 2 {
		t.Fatalf("tick 1: got %d HeartBeat RPCs, want 2 (probe + immediate fallback reconcile)", len(hbs))
	}
	if len(hbs[0].GetUserDigests()) != 0 {
		t.Fatalf("tick 1 req 0: expected optimistic probe with 0 digests, got %d", len(hbs[0].GetUserDigests()))
	}
	if len(hbs[1].GetNodesSum()) == 0 || len(hbs[1].GetNodes()) != 0 || len(hbs[1].GetUserDigests()) == 0 {
		t.Fatalf("tick 1 req 1: nodesSum=%d nodes=%d userDigests=%d, want (>0, 0, >0)",
			len(hbs[1].GetNodesSum()), len(hbs[1].GetNodes()), len(hbs[1].GetUserDigests()))
	}
	if len(upserts) != 1 || serverSrv.userMgr.GetUserForSync("alice") == nil {
		t.Fatalf("tick 1: expected alice pushed in tick 1 (upserts=%d)", len(upserts))
	}
	if !peer.IsPeerLegacyUserSync() {
		t.Fatal("tick 1: expected peerLegacyUserSync=true after empty rsp.UsersSum")
	}
	assertUniqueNonces(t, nonces)

	// Tick 2: Still legacy server -> sends UsersSum + UserDigests in 1 single RTT.
	adapter.rec.reset()
	mustAddUser(t, clientSrv.userMgr, "bob", "pw-2")
	runHeartbeatRound(clientSrv)
	hbs, upserts, nonces = adapter.rec.snapshot()
	if len(hbs) != 1 {
		t.Fatalf("tick 2: got %d HeartBeat RPCs, want 1 (no 2-RTT loop)", len(hbs))
	}
	if len(hbs[0].GetUsersSum()) != sha256.Size || len(hbs[0].GetUserDigests()) != 2 {
		t.Fatalf("tick 2: usersSum=%d userDigests=%d, want (32, 2)", len(hbs[0].GetUsersSum()), len(hbs[0].GetUserDigests()))
	}
	if len(upserts) != 1 || serverSrv.userMgr.GetUserForSync("bob") == nil {
		t.Fatalf("tick 2: expected bob pushed (upserts=%d)", len(upserts))
	}
	if !peer.IsPeerLegacyUserSync() {
		t.Fatal("tick 2: expected peerLegacyUserSync to remain true")
	}
	assertUniqueNonces(t, nonces)

	// Tick 3: Server upgrades and starts returning 32-byte rsp.UsersSum.
	// Client pushes NeedClusterUsers, clears peerLegacyUserSync, and skips double reconcile.
	adapter.rec.reset()
	adapter.legacyEmptySum.Store(false)
	mustAddUser(t, clientSrv.userMgr, "carol", "pw-3")
	runHeartbeatRound(clientSrv)
	hbs, upserts, nonces = adapter.rec.snapshot()
	if len(hbs) != 1 {
		t.Fatalf("tick 3: got %d HeartBeat RPCs, want 1 (no double reconcile)", len(hbs))
	}
	if len(hbs[0].GetUserDigests()) != 3 {
		t.Fatalf("tick 3: userDigests=%d, want 3 (sent because peerLegacyUserSync was true at start of tick)", len(hbs[0].GetUserDigests()))
	}
	if len(upserts) != 1 || serverSrv.userMgr.GetUserForSync("carol") == nil {
		t.Fatalf("tick 3: expected carol pushed (upserts=%d)", len(upserts))
	}
	if peer.IsPeerLegacyUserSync() {
		t.Fatal("tick 3: expected peerLegacyUserSync=false after 32-byte rsp.UsersSum")
	}
	assertUniqueNonces(t, nonces)

	// Tick 4: Back to pure 32-byte UsersSum only.
	adapter.rec.reset()
	runHeartbeatRound(clientSrv)
	hbs, upserts, nonces = adapter.rec.snapshot()
	if len(hbs) != 1 || len(hbs[0].GetUserDigests()) != 0 || len(upserts) != 0 {
		t.Fatalf("tick 4: hbs=%d userDigests=%d upserts=%d, want (1, 0, 0)",
			len(hbs), len(hbs[0].GetUserDigests()), len(upserts))
	}
	if len(hbs[0].GetUsersSum()) != sha256.Size {
		t.Fatalf("tick 4: usersSum len=%d, want 32", len(hbs[0].GetUsersSum()))
	}
	assertUniqueNonces(t, nonces)

	// Downgrade: server stops returning rsp.UsersSum again.
	adapter.rec.reset()
	adapter.legacyEmptySum.Store(true)
	mustAddUser(t, clientSrv.userMgr, "dave", "pw-4")
	runHeartbeatRound(clientSrv)
	hbs, upserts, nonces = adapter.rec.snapshot()
	if len(hbs) != 2 {
		t.Fatalf("downgrade tick: got %d HeartBeat RPCs, want 2 (probe + fallback reconcile)", len(hbs))
	}
	if len(upserts) != 1 || serverSrv.userMgr.GetUserForSync("dave") == nil {
		t.Fatalf("downgrade tick: expected dave pushed (upserts=%d)", len(upserts))
	}
	if !peer.IsPeerLegacyUserSync() {
		t.Fatal("downgrade tick: expected peerLegacyUserSync=true")
	}
	assertUniqueNonces(t, nonces)

	// Next tick after downgrade: single-RTT with digests again.
	adapter.rec.reset()
	runHeartbeatRound(clientSrv)
	hbs, _, _ = adapter.rec.snapshot()
	if len(hbs) != 1 || len(hbs[0].GetUserDigests()) != 4 {
		t.Fatalf("post-downgrade tick: hbs=%d userDigests=%d, want (1, 4)", len(hbs), len(hbs[0].GetUserDigests()))
	}
}

func TestUsersSync_PermanentDisagreementBackoff_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, _, peer, adapter := newConnectedPair(t, "client", "server")
	mustAddUser(t, clientSrv.userMgr, "alice", "pw-1")

	adapter.overrideUsersSum.Store(bytes.Repeat([]byte{0xee}, sha256.Size))
	adapter.suppressNeedUsers.Store(true)

	const rounds = 12
	for i := 0; i < rounds; i++ {
		runHeartbeatRound(clientSrv)
	}
	hbs, upserts, nonces := adapter.rec.snapshot()
	// Streaks 1, 2, 3 always reconcile, then only multiples of 6 (6, 12) => 5 reconciles.
	wantReconciles := usersReconcileStreakLimit + rounds/usersReconcileBackoffRounds
	if len(hbs) != rounds+wantReconciles {
		t.Fatalf("got %d HeartBeat RPCs over %d diverged rounds, want %d (%d probes + %d reconciles)",
			len(hbs), rounds, rounds+wantReconciles, rounds, wantReconciles)
	}
	if len(upserts) != 0 {
		t.Fatalf("got %d UpsertClusterUsers RPCs, want 0", len(upserts))
	}
	assertUniqueNonces(t, nonces)

	// Independent of nodesSumMismatchRounds.
	if nodesStreak := peer.BumpNodesSumMismatch(); nodesStreak != 1 {
		t.Errorf("nodesSumMismatchRounds was %d before bump, want 0 (independent of users_sum)", nodesStreak-1)
	}

	// A matching round resets usersSumMismatchRounds back to 0.
	adapter.overrideUsersSum.Store(clientSrv.userMgr.UsersSum())
	adapter.rec.reset()
	runHeartbeatRound(clientSrv)
	hbs, _, _ = adapter.rec.snapshot()
	if len(hbs) != 1 {
		t.Fatalf("matching round: got %d HeartBeat RPCs, want 1", len(hbs))
	}

	// Next disagreement reconciles immediately (streak 1, not backed off at streak 13).
	adapter.overrideUsersSum.Store(bytes.Repeat([]byte{0xdd}, sha256.Size))
	adapter.rec.reset()
	runHeartbeatRound(clientSrv)
	hbs, _, _ = adapter.rec.snapshot()
	if len(hbs) != 2 {
		t.Fatalf("first disagreement after reset: got %d HeartBeat RPCs, want 2", len(hbs))
	}
}

func TestUsersSync_SimultaneousNodesAndUsersMismatch_RealGRPC(t *testing.T) {
	pinLocalNodeFields(t, "client", "127.0.0.1", 41001, "client-id", "client-tok")
	clientSrv, serverSrv, peer, adapter := newConnectedPair(t, "client", "server")

	addPeer := func(s *EndNodeServer, name string) {
		now := time.Now().Unix()
		n := &cluster.Node{Node: testProtoNode(name)}
		n.SetInToken("in-" + name)
		n.SetOutToken("out-" + name)
		n.SetRecvHeartBeatTime(now)
		n.SetReportHeartBeatTime(now)
		s.clusterState.Add(n)
	}
	addPeer(clientSrv, "peer-x")
	addPeer(serverSrv, "peer-y")
	mustAddUser(t, clientSrv.userMgr, "alice", "pw-alice")
	mustAddUser(t, serverSrv.userMgr, "bob", "pw-bob")

	// Tick 1: client -> server reconciles both nodes and users independently with fresh nonces.
	// Target peer directly so synthetic peer-x is advertised without dialing 10.x.x.x.
	{
		adv, advSum := clientSrv.clusterState.GetAdvertisedNodes()
		uDigests, uSum := clientSrv.userMgr.ListDigestsAndSum()
		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		clientSrv.heartbeatToEndNodeWithUsers(peer, &wg, ch, adv, advSum, uDigests, uSum)
		wg.Wait()
	}
	hbs, upserts, nonces := adapter.rec.snapshot()
	if len(hbs) != 3 {
		t.Fatalf("tick 1: got %d HeartBeat RPCs, want 3 (probe + node reconcile + user reconcile)", len(hbs))
	}
	var nodeReconciles, userReconciles int
	for _, hb := range hbs {
		if len(hb.GetNodes()) > 0 {
			nodeReconciles++
			if len(hb.GetUserDigests()) != 0 {
				t.Errorf("node reconcile unexpectedly carried %d user_digests", len(hb.GetUserDigests()))
			}
		}
		if len(hb.GetUserDigests()) > 0 {
			userReconciles++
			if len(hb.GetNodes()) != 0 || len(hb.GetNodesSum()) == 0 {
				t.Errorf("user reconcile had nodes=%d nodesSum=%d, want (0, >0)", len(hb.GetNodes()), len(hb.GetNodesSum()))
			}
		}
	}
	if nodeReconciles != 1 || userReconciles != 1 {
		t.Fatalf("tick 1: nodeReconciles=%d userReconciles=%d, want (1, 1)", nodeReconciles, userReconciles)
	}
	if len(upserts) != 1 {
		t.Fatalf("tick 1: got %d UpsertClusterUsers RPCs, want 1", len(upserts))
	}
	assertUniqueNonces(t, nonces)

	// Both directions of the node directory converged in tick 1, and server received alice.
	if findByName(t, clientSrv, "peer-y") == nil {
		t.Error("client missing peer-y after simultaneous reconcile")
	}
	if findByName(t, serverSrv, "peer-x") == nil {
		t.Error("server missing peer-x after simultaneous reconcile")
	}
	if serverSrv.userMgr.GetUserForSync("alice") == nil {
		t.Error("server missing alice after simultaneous reconcile")
	}

	// Simulate server's own heartbeat push to client so bob converges to client
	// without dialing the synthetic peer-x/peer-y addresses.
	clientRec := &recordedUsersSyncRPCs{}
	clientAdapter := &usersSyncPeerAdapter{
		srv:         clientSrv,
		responderID: "client-id",
		host:        "127.0.0.1",
		port:        41001,
		rec:         clientRec,
	}
	clientPort := startUsersSyncPeerServer(t, clientAdapter, testClusterToken)
	dialClient := &cluster.Node{
		Node: &proto.Node{Name: "client", Host: "127.0.0.1", Port: clientPort, NodeId: "client-id"},
	}
	dialClient.SetInToken("in-from-server")
	dialClient.SetOutToken("in-from-server")
	dialClient.SetRecvHeartBeatTime(time.Now().Unix())
	dialClient.SetReportHeartBeatTime(time.Now().Unix())
	t.Cleanup(dialClient.CloseConn)
	withLocalNode("server", "127.0.0.1", adapter.port, "server-id", "server-tok", func() {
		adv, advSum := serverSrv.clusterState.GetAdvertisedNodes()
		uDigests, uSum := serverSrv.userMgr.ListDigestsAndSum()
		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		serverSrv.heartbeatToEndNodeWithUsers(dialClient, &wg, ch, adv, advSum, uDigests, uSum)
		wg.Wait()
	})
	if clientSrv.userMgr.GetUserForSync("bob") == nil {
		t.Fatal("client missing bob after server tick")
	}

	// Mark the gossiped peers fully registered (as occurs after their own
	// handshake completes) so both sides advertise the same node directory.
	markRegistered := func(n *cluster.Node, name string) {
		now := time.Now().Unix()
		n.SetInToken("in-" + name)
		n.SetOutToken("out-" + name)
		n.SetRecvHeartBeatTime(now)
		n.SetReportHeartBeatTime(now)
	}
	markRegistered(findByName(t, clientSrv, "peer-y"), "peer-y")
	markRegistered(findByName(t, serverSrv, "peer-x"), "peer-x")

	// Tick 2: client -> server is pure digests steady state (no reconciles, no upserts).
	adapter.rec.reset()
	{
		adv, advSum := clientSrv.clusterState.GetAdvertisedNodes()
		uDigests, uSum := clientSrv.userMgr.ListDigestsAndSum()
		var wg sync.WaitGroup
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		wg.Add(1)
		clientSrv.heartbeatToEndNodeWithUsers(peer, &wg, ch, adv, advSum, uDigests, uSum)
		wg.Wait()
	}
	hbs2, upserts2, nonces2 := adapter.rec.snapshot()
	if len(hbs2) != 1 || len(hbs2[0].GetNodes()) != 0 || len(hbs2[0].GetUserDigests()) != 0 || len(upserts2) != 0 {
		t.Fatalf("tick 2: hbs=%d nodes=%d userDigests=%d upserts=%d, want (1, 0, 0, 0)",
			len(hbs2), len(hbs2[0].GetNodes()), len(hbs2[0].GetUserDigests()), len(upserts2))
	}
	assertUniqueNonces(t, nonces2)
}

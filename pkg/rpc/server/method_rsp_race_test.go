package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	pb "google.golang.org/protobuf/proto"
)

// stubClusterState implements ClusterState for authRemoteNode tests.
// AuthRemoteNode always fails with a message carrying the requesting node's
// name, forcing authRemoteNode into the reflect-write failure branch.
type stubClusterState struct{}

func (stubClusterState) GetClusterToken() string    { return "" }
func (stubClusterState) IsSameCluster(string) error { return nil }
func (stubClusterState) AuthRemoteNode(node **cluster.Node) error {
	return fmt.Errorf("denied %s", (*node).GetName())
}
func (stubClusterState) Get(string) *cluster.Node             { return nil }
func (stubClusterState) LookupPeer(*proto.Node) *cluster.Node { return nil }
func (stubClusterState) MarkDirty(string, int64)              {}
func (stubClusterState) IsDirty(string, int64) bool           { return false }
func (stubClusterState) Add(*cluster.Node)                    {}
func (stubClusterState) AddIfAbsent(*cluster.Node) bool       { return true }
func (stubClusterState) Delete(string)                        {}
func (stubClusterState) DeleteNode(*cluster.Node)             {}
func (stubClusterState) GetAllNode() map[string]*cluster.Node { return nil }
func (stubClusterState) ResolveRegistration(*proto.Node, string, int64) cluster.ResolveResult {
	return cluster.ResolveResult{}
}
func (stubClusterState) AdoptIdentity(string, int32, string, string) (*cluster.Node, bool) {
	return nil, false
}
func (stubClusterState) RefreshName(string, string) (*cluster.Node, bool) {
	return nil, false
}
func (stubClusterState) GetProtoNodesWithFilter(cluster.NodeFilter) map[string]*proto.Node {
	return nil
}
func (stubClusterState) GetAdvertisedNodes() (map[string]*proto.Node, []byte) {
	return nil, nil
}
func (stubClusterState) Filter(cluster.NodeFilter)                     {}
func (stubClusterState) AddToWrongNodeList(*cluster.Node)              {}
func (stubClusterState) DeleteFromWrongTokenNodeList(string)           {}
func (stubClusterState) GetNodeFromWrongNodeList(string) *cluster.Node { return nil }

// TestNewEmptyRsp_DistinctInstances proves newEmptyRsp mints a fresh response
// per call instead of handing out the shared methodRspMap prototype (which
// concurrent requests would clobber).
func TestNewEmptyRsp_DistinctInstances(t *testing.T) {
	const method = "/proto.EndNodeAccess/GetUsers"
	a, _ := newEmptyRsp(method)
	b, _ := newEmptyRsp(method)
	if a == nil || b == nil {
		t.Fatal("newEmptyRsp returned nil")
	}
	if a == b {
		t.Fatal("newEmptyRsp returned the shared prototype; concurrent requests would share one struct")
	}
}

// TestAuthRemoteNode_NoCrossTalk runs many concurrent auth failures for the same
// method and asserts each response carries its own request's node name. With the
// old shared-prototype reflect write, concurrent SetString calls raced (-race
// fires) and bled one request's error message into another; the per-call
// reflect.New instance isolates them.
func TestAuthRemoteNode_NoCrossTalk(t *testing.T) {
	// authRemoteNode enters the failure branch only when
	// localNode.Token != req token. Pin the process-wide singleton deterministically.
	saved := localNode.Token
	localNode.Token = "local-secret"
	defer func() { localNode.Token = saved }()

	s := &EndNodeServer{clusterState: stubClusterState{}}

	const method = "/proto.EndNodeAccess/GetUsers"
	const n = 100
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("node-%d", i)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			req := &proto.GetUsersReq{
				NodeAuthInfo: &proto.NodeAuthInfo{
					Node:  &proto.Node{Name: name},
					Token: "remote-bad-token",
				},
			}
			ok, rsp, _ := s.authRemoteNode(req, method)
			if ok {
				errs <- "expected auth failure but got success"
				return
			}
			r, _ := rsp.(*proto.GetUsersRsp)
			if r == nil {
				errs <- "nil or wrong-typed response"
				return
			}
			if r.GetCode() != 400 {
				errs <- fmt.Sprintf("code=%d, want 400", r.GetCode())
			}
			if !strings.Contains(r.GetMsg(), name) {
				errs <- fmt.Sprintf("response msg %q missing own node name %q (cross-request bleed)", r.GetMsg(), name)
			}
		}(name)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestAuthRemoteNode_GetCertsFailure_AndNilNode_NoPanic(t *testing.T) {
	saved := localNode.Token
	localNode.Token = "local-secret"
	defer func() { localNode.Token = saved }()

	s := &EndNodeServer{Name: "self-node", clusterState: stubClusterState{}}

	t.Run("GetCerts auth failure populates Code=400 and Msg without panic", func(t *testing.T) {
		req := &proto.GetCertsReq{
			NodeAuthInfo: &proto.NodeAuthInfo{
				Node:  &proto.Node{Host: "10.0.0.2", Port: 9090, Name: "peer-a"},
				Token: "wrong-token",
			},
		}
		ok, rsp, _ := s.authRemoteNode(req, "/proto.EndNodeAccess/GetCerts")
		if ok {
			t.Fatal("expected auth failure")
		}
		r, isGetCerts := rsp.(*proto.GetCertsRsp)
		if !isGetCerts || r == nil {
			t.Fatalf("expected *proto.GetCertsRsp, got %T", rsp)
		}
		if r.GetCode() != 400 {
			t.Fatalf("expected Code=400, got %d", r.GetCode())
		}
		if !strings.Contains(r.GetMsg(), "auth err >") {
			t.Fatalf("expected Msg to contain 'auth err >', got %q", r.GetMsg())
		}
	})

	t.Run("nil NodeAuthInfo.Node does not panic on auth failure or success", func(t *testing.T) {
		reqFail := &proto.GetCertsReq{
			NodeAuthInfo: &proto.NodeAuthInfo{
				Node:  nil,
				Token: "wrong-token",
			},
		}
		ok, rsp, node := s.authRemoteNode(reqFail, "/proto.EndNodeAccess/GetCerts")
		if ok || node != nil {
			t.Fatalf("expected auth failure and nil node, got ok=%v node=%v", ok, node)
		}
		r := rsp.(*proto.GetCertsRsp)
		if r.GetCode() != 400 || r.GetMsg() == "" {
			t.Fatalf("expected Code=400 and non-empty Msg, got code=%d msg=%q", r.GetCode(), r.GetMsg())
		}

		// Auth success via localNode.Token fallback with nil Node in interceptor
		interceptor := s.unaryServerInterceptor()
		reqOK := &proto.GetCertsReq{
			NodeAuthInfo: &proto.NodeAuthInfo{
				Node:        nil,
				Token:       "local-secret",
				TimestampUs: time.Now().UnixMicro(),
				Nonce:       []byte("unique-nonce-nil-node-test"),
				DestMethod:  "/proto.EndNodeAccess/GetCerts",
			},
		}
		gotRsp, err := interceptor(
			context.Background(),
			reqOK,
			&grpc.UnaryServerInfo{FullMethod: "/proto.EndNodeAccess/GetCerts"},
			func(ctx context.Context, req interface{}) (interface{}, error) {
				return &proto.GetCertsRsp{Code: 0}, nil
			},
		)
		if err != nil {
			t.Fatalf("interceptor with nil Node unexpected error: %v", err)
		}
		if rOK, ok := gotRsp.(*proto.GetCertsRsp); !ok || rOK.GetCode() != 0 {
			t.Fatalf("unexpected interceptor response: %#v", gotRsp)
		}
	})
}

func TestGetCertsRsp_ProtoAndProtoJSONRoundtrip(t *testing.T) {
	desc := (&proto.GetCertsRsp{}).ProtoReflect().Descriptor()
	msgField := desc.Fields().ByName("msg")
	if msgField == nil || msgField.Number() != 3 {
		t.Fatalf("expected msg field #3 on GetCertsRsp descriptor, got %v", msgField)
	}

	in := &proto.GetCertsRsp{
		Code:  400,
		Msg:   "auth err > bad token",
		Certs: []*proto.Cert{{Domain: "example.com", ExpireTime: "2027-01-01"}},
	}
	wire, err := pb.Marshal(in)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	var out proto.GetCertsRsp
	if err := pb.Unmarshal(wire, &out); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}
	if out.GetCode() != 400 || out.GetMsg() != "auth err > bad token" || len(out.GetCerts()) != 1 || out.GetCerts()[0].GetDomain() != "example.com" {
		t.Fatalf("protobuf roundtrip mismatch: %+v", &out)
	}

	jsonBytes, err := protojson.Marshal(in)
	if err != nil {
		t.Fatalf("protojson.Marshal: %v", err)
	}
	var jsonOut proto.GetCertsRsp
	if err := protojson.Unmarshal(jsonBytes, &jsonOut); err != nil {
		t.Fatalf("protojson.Unmarshal: %v", err)
	}
	if jsonOut.GetCode() != 400 || jsonOut.GetMsg() != "auth err > bad token" || len(jsonOut.GetCerts()) != 1 {
		t.Fatalf("protojson roundtrip mismatch: %+v", &jsonOut)
	}
}

// TestAuthRemoteNode_RetiredSetGatewayModel_RejectsWithoutPanic guards the
// rolling-upgrade path: SetGatewayModel stays in the wire schema, so a legacy
// peer can still reach the interceptor. An unauthenticated call must be
// rejected with a well-formed Code=400 response, never a nil-prototype panic.
func TestAuthRemoteNode_RetiredSetGatewayModel_RejectsWithoutPanic(t *testing.T) {
	saved := localNode.Token
	localNode.Token = "local-secret"
	defer func() { localNode.Token = saved }()

	s := &EndNodeServer{Name: "self-node", clusterState: stubClusterState{}}
	req := &proto.SetGatewayModelReq{
		NodeAuthInfo: &proto.NodeAuthInfo{
			Node:  &proto.Node{Host: "10.0.0.2", Port: 9090, Name: "legacy-peer"},
			Token: "wrong-token",
		},
	}
	ok, rsp, _ := s.authRemoteNode(req, "/proto.EndNodeAccess/SetGatewayModel")
	if ok {
		t.Fatal("expected auth failure")
	}
	r, isRsp := rsp.(*proto.SetGatewayModelRsp)
	if !isRsp || r == nil {
		t.Fatalf("expected *proto.SetGatewayModelRsp, got %T", rsp)
	}
	if r.GetCode() != 400 || !strings.Contains(r.GetMsg(), "auth err >") {
		t.Fatalf("expected Code=400 with auth err message, got code=%d msg=%q", r.GetCode(), r.GetMsg())
	}
}

// TestAuthRemoteNode_UnmappedMethod_NoPanic proves a method without a
// methodRspMap prototype is rejected (nil response) instead of panicking.
func TestAuthRemoteNode_UnmappedMethod_NoPanic(t *testing.T) {
	saved := localNode.Token
	localNode.Token = "local-secret"
	defer func() { localNode.Token = saved }()

	s := &EndNodeServer{Name: "self-node", clusterState: stubClusterState{}}
	req := &proto.GetCertsReq{
		NodeAuthInfo: &proto.NodeAuthInfo{
			Node:  &proto.Node{Name: "peer"},
			Token: "wrong-token",
		},
	}
	ok, rsp, _ := s.authRemoteNode(req, "/proto.EndNodeAccess/NoSuchMethod")
	if ok || rsp != nil {
		t.Fatalf("expected rejection with nil rsp, got ok=%v rsp=%v", ok, rsp)
	}
}

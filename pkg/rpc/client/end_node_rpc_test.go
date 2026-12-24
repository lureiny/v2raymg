package client

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

// TestNewNodeAuthInfo_FieldsAndFreshNonce pins the B1 anti-replay invariant:
// every call must stamp a fresh 16-byte random nonce and a current timestamp,
// and carry the token/node/dest as given. Reusing a nonce across calls would be
// rejected downstream as a replay, so uniqueness is the load-bearing property.
func TestNewNodeAuthInfo_FieldsAndFreshNonce(t *testing.T) {
	node := &proto.Node{Name: "n1"}
	ai := NewNodeAuthInfo("tok", node, &proto.Node{Name: "dest-node", NodeId: "dest-id"})

	if ai.GetToken() != "tok" {
		t.Errorf("token = %q, want tok", ai.GetToken())
	}
	if ai.GetNode().GetName() != "n1" {
		t.Errorf("node name = %q, want n1", ai.GetNode().GetName())
	}
	if ai.GetDestNode() != "dest-node" {
		t.Errorf("dest = %q, want dest-node", ai.GetDestNode())
	}
	// The identity binding is the one that still holds when two nodes are
	// misconfigured with the same name, which the identity-keyed directory now
	// permits rather than refusing outright.
	if ai.GetDestNodeId() != "dest-id" {
		t.Errorf("dest node id = %q, want dest-id", ai.GetDestNodeId())
	}
	if len(ai.GetNonce()) != 16 {
		t.Fatalf("nonce length = %d, want 16", len(ai.GetNonce()))
	}
	if ai.GetTimestampUs() == 0 {
		t.Error("timestamp must be set")
	}
	if drift := time.Since(time.UnixMicro(ai.GetTimestampUs())); drift < 0 || drift > 5*time.Second {
		t.Errorf("timestamp drift %v is implausible", drift)
	}

	// Fresh, distinct nonce on every call.
	const n = 200
	seen := make(map[string]struct{}, n)
	for i := 0; i < n; i++ {
		nonce := NewNodeAuthInfo("tok", node, &proto.Node{Name: "dest"}).GetNonce()
		key := hex.EncodeToString(nonce)
		if _, dup := seen[key]; dup {
			t.Fatalf("duplicate nonce produced on iteration %d: %s", i, key)
		}
		seen[key] = struct{}{}
	}
}

func TestProcessUserOpRsp(t *testing.T) {
	// transport error passes through
	if _, err := processUserOpRsp(nil, context.DeadlineExceeded); err == nil {
		t.Error("transport error must pass through")
	}
	// non-zero code -> error carrying the message
	_, err := processUserOpRsp(&proto.UserOpRsp{Code: 300, Msg: "boom"}, nil)
	if err == nil || err.Error() != "boom" {
		t.Errorf("code!=0 should return error 'boom', got %v", err)
	}
	// success
	if _, err := processUserOpRsp(&proto.UserOpRsp{Code: 0}, nil); err != nil {
		t.Errorf("code==0 should succeed, got %v", err)
	}
}

func TestGetReqAndCallbackFunc(t *testing.T) {
	if getReqAndCallbakcFunc(AddUsersReqType) == nil {
		t.Error("AddUsersReqType must be registered by init()")
	}
	if getReqAndCallbakcFunc(ReqToEndNodeType(9999)) != nil {
		t.Error("unknown req type must return nil")
	}
}

// mockEndNodeAccessClient embeds the interface so only the methods a test
// actually invokes need implementing; any other call would nil-panic, which is
// the desired signal that a test touched an unexpected RPC.
type mockEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotReq   *proto.UserOpReq
	addUsers func(*proto.UserOpReq) (*proto.UserOpRsp, error)
}

func (m *mockEndNodeAccessClient) AddUsers(ctx context.Context, in *proto.UserOpReq, opts ...grpc.CallOption) (*proto.UserOpRsp, error) {
	m.gotReq = in
	return m.addUsers(in)
}

func TestReqAddUsers_StampsAuthAndMapsResponse(t *testing.T) {
	reqData, err := pb.Marshal(&proto.UserOpReq{})
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}
	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})

	// success: rsp code 0 -> nil error, and the req must carry the auth info.
	m := &mockEndNodeAccessClient{addUsers: func(*proto.UserOpReq) (*proto.UserOpRsp, error) {
		return &proto.UserOpRsp{Code: 0}, nil
	}}
	if _, err := ReqAddUsers(context.Background(), reqData, m, auth, "tok"); err != nil {
		t.Fatalf("success path returned error: %v", err)
	}
	if m.gotReq == nil || m.gotReq.GetNodeAuthInfo() == nil {
		t.Fatal("ReqAddUsers must set NodeAuthInfo on the outgoing request")
	}
	if len(m.gotReq.GetNodeAuthInfo().GetNonce()) != 16 {
		t.Error("forwarded auth info lost its nonce")
	}

	// server-side rejection: code!=0 -> error with message.
	m2 := &mockEndNodeAccessClient{addUsers: func(*proto.UserOpReq) (*proto.UserOpRsp, error) {
		return &proto.UserOpRsp{Code: 300, Msg: "denied"}, nil
	}}
	if _, err := ReqAddUsers(context.Background(), reqData, m2, auth, "tok"); err == nil || err.Error() != "denied" {
		t.Errorf("code!=0 should surface 'denied', got %v", err)
	}

	// transport error propagates.
	m3 := &mockEndNodeAccessClient{addUsers: func(*proto.UserOpReq) (*proto.UserOpRsp, error) {
		return nil, context.Canceled
	}}
	if _, err := ReqAddUsers(context.Background(), reqData, m3, auth, "tok"); err == nil {
		t.Error("transport error must propagate")
	}
}

type mockChainEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotSetGroups *proto.SetInboundGroupsReq
	setGroupsRsp *proto.InboundOpRsp
	setGroupsErr error
	listRsp      *proto.ListInboundRsp
	contRsp      *proto.GetContainersRsp
}

func (m *mockChainEndNodeAccessClient) SetInboundGroups(ctx context.Context, in *proto.SetInboundGroupsReq, opts ...grpc.CallOption) (*proto.InboundOpRsp, error) {
	m.gotSetGroups = in
	return m.setGroupsRsp, m.setGroupsErr
}

func (m *mockChainEndNodeAccessClient) ListInbound(ctx context.Context, in *proto.ListInboundReq, opts ...grpc.CallOption) (*proto.ListInboundRsp, error) {
	return m.listRsp, nil
}

func (m *mockChainEndNodeAccessClient) GetContainers(ctx context.Context, in *proto.GetContainersReq, opts ...grpc.CallOption) (*proto.GetContainersRsp, error) {
	return m.contRsp, nil
}

type mockChainRelayEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotProv   *proto.ProvisionChainRelayReq
	provRsp   *proto.ProvisionChainRelayRsp
	provErr   error
	gotRevoke *proto.RevokeChainRelayReq
	revokeRsp *proto.RevokeChainRelayRsp
	revokeErr error
	gotDel    *proto.DeleteInboundByNameReq
	delRsp    *proto.InboundOpRsp
	delErr    error
}

func (m *mockChainRelayEndNodeAccessClient) ProvisionChainRelay(ctx context.Context, in *proto.ProvisionChainRelayReq, opts ...grpc.CallOption) (*proto.ProvisionChainRelayRsp, error) {
	m.gotProv = in
	return m.provRsp, m.provErr
}

func (m *mockChainRelayEndNodeAccessClient) RevokeChainRelay(ctx context.Context, in *proto.RevokeChainRelayReq, opts ...grpc.CallOption) (*proto.RevokeChainRelayRsp, error) {
	m.gotRevoke = in
	return m.revokeRsp, m.revokeErr
}

func (m *mockChainRelayEndNodeAccessClient) DeleteInboundByName(ctx context.Context, in *proto.DeleteInboundByNameReq, opts ...grpc.CallOption) (*proto.InboundOpRsp, error) {
	m.gotDel = in
	return m.delRsp, m.delErr
}

type mockFastAddEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotReq *proto.FastAddInboundReq
	rsp    *proto.FastAddInboundRsp
	err    error
}

func (m *mockFastAddEndNodeAccessClient) FastAddInbound(ctx context.Context, in *proto.FastAddInboundReq, opts ...grpc.CallOption) (*proto.FastAddInboundRsp, error) {
	m.gotReq = in
	return m.rsp, m.err
}

func TestSetInboundGroupsAndChainClientRPC(t *testing.T) {
	if getReqAndCallbakcFunc(SetInboundGroupsReqType) == nil {
		t.Fatal("SetInboundGroupsReqType must be registered by init()")
	}
	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})

	reqBytes, err := pb.Marshal(&proto.SetInboundGroupsReq{
		Container: "mihomo",
		Name:      "hy2-chain",
		Groups:    []string{"hk", "vip"},
	})
	if err != nil {
		t.Fatalf("marshal SetInboundGroupsReq: %v", err)
	}
	m := &mockChainEndNodeAccessClient{
		setGroupsRsp: &proto.InboundOpRsp{Code: 0},
		listRsp: &proto.ListInboundRsp{
			Code: 0,
			Inbounds: []*proto.InboundInfo{
				{
					Container:     "mihomo",
					Name:          "hy2-chain",
					InboundType:   "chain",
					Groups:        []string{"hk", "vip"},
					Remark:        "HK Exit",
					ChainProtocol: "socks5",
					ChainTarget:   "1.2.3.4:1080",
					OutboundTag:   "chain-hy2-chain",
				},
			},
		},
		contRsp: &proto.GetContainersRsp{
			Code:       0,
			Containers: []string{"xray", "mihomo", "snell"},
			ContainerInfos: []*proto.ContainerInfo{
				{Type: "xray", SupportsChain: true},
				{Type: "mihomo", SupportsChain: true},
				{Type: "snell", SupportsChain: false},
			},
		},
	}

	if _, err := ReqSetInboundGroups(context.Background(), reqBytes, m, auth, "tok"); err != nil {
		t.Fatalf("ReqSetInboundGroups failed: %v", err)
	}
	if m.gotSetGroups == nil || m.gotSetGroups.GetNodeAuthInfo() == nil || m.gotSetGroups.GetName() != "hy2-chain" {
		t.Fatalf("unexpected outgoing SetInboundGroupsReq: %+v", m.gotSetGroups)
	}

	mErr := &mockChainEndNodeAccessClient{setGroupsRsp: &proto.InboundOpRsp{Code: 601, Msg: "not supported"}}
	if _, err := ReqSetInboundGroups(context.Background(), reqBytes, mErr, auth, "tok"); err == nil || err.Error() != "not supported" {
		t.Fatalf("expected 'not supported', got %v", err)
	}

	listReq, _ := pb.Marshal(&proto.ListInboundReq{})
	listRes, err := ReqListInbound(context.Background(), listReq, m, auth, "tok")
	if err != nil {
		t.Fatalf("ReqListInbound failed: %v", err)
	}
	inbs := listRes.([]*proto.InboundInfo)
	if len(inbs) != 1 || inbs[0].GetInboundType() != "chain" || inbs[0].GetChainProtocol() != "socks5" || inbs[0].GetChainTarget() != "1.2.3.4:1080" || inbs[0].GetRemark() != "HK Exit" || inbs[0].GetOutboundTag() != "chain-hy2-chain" {
		t.Fatalf("ReqListInbound dropped chain metadata: %+v", inbs)
	}

	contReq, _ := pb.Marshal(&proto.GetContainersReq{})
	contRes, err := ReqGetContainers(context.Background(), contReq, m, auth, "tok")
	if err != nil {
		t.Fatalf("ReqGetContainers failed: %v", err)
	}
	rsp, ok := contRes.(*proto.GetContainersRsp)
	if !ok || len(rsp.GetContainers()) != 3 || len(rsp.GetContainerInfos()) != 3 || !rsp.GetContainerInfos()[1].GetSupportsChain() {
		t.Fatalf("unexpected ReqGetContainers response: %#v", contRes)
	}
}

func TestChainRelayClientRPC_AndDeleteConflict602(t *testing.T) {
	if getReqAndCallbakcFunc(ProvisionChainRelayReqType) == nil {
		t.Fatal("ProvisionChainRelayReqType must be registered by init()")
	}
	if getReqAndCallbakcFunc(RevokeChainRelayReqType) == nil {
		t.Fatal("RevokeChainRelayReqType must be registered by init()")
	}

	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "entry-a"}, &proto.Node{Name: "exit-b"})

	// 1. ReqProvisionChainRelay success
	provReqBytes, err := pb.Marshal(&proto.ProvisionChainRelayReq{
		Container:        "hysteria",
		InboundTag:       "hysteria-default",
		SourceNodeId:     "id-a",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-hy",
	})
	if err != nil {
		t.Fatalf("marshal ProvisionChainRelayReq: %v", err)
	}
	mc := &mockChainRelayEndNodeAccessClient{
		provRsp: &proto.ProvisionChainRelayRsp{
			Code:         0,
			RelayId:      "relay-123",
			OutboundUri:  "hy2://secret-token@203.0.113.2:28001#exit-b-hysteria-default",
			BindPort:     28001,
			Protocol:     "hysteria2",
			ExitNodeId:   "id-b",
			ExitNodeName: "exit-b",
		},
	}
	res, err := ReqProvisionChainRelay(context.Background(), provReqBytes, mc, auth, "tok")
	if err != nil {
		t.Fatalf("ReqProvisionChainRelay failed: %v", err)
	}
	rsp, ok := res.(*proto.ProvisionChainRelayRsp)
	if !ok || rsp.GetRelayId() != "relay-123" || rsp.GetBindPort() != 28001 || rsp.GetOutboundUri() == "" {
		t.Fatalf("unexpected ProvisionChainRelayRsp: %#v", res)
	}
	if mc.gotProv == nil || mc.gotProv.GetNodeAuthInfo() == nil {
		t.Fatal("ReqProvisionChainRelay must stamp NodeAuthInfo")
	}

	// 2. ReqProvisionChainRelay business error & transport error
	mcErr := &mockChainRelayEndNodeAccessClient{
		provRsp: &proto.ProvisionChainRelayRsp{Code: 1101, Msg: "nesting forbidden"},
	}
	if _, err := ReqProvisionChainRelay(context.Background(), provReqBytes, mcErr, auth, "tok"); err == nil || err.Error() != "nesting forbidden" {
		t.Fatalf("expected 'nesting forbidden', got %v", err)
	}
	mcNetErr := &mockChainRelayEndNodeAccessClient{provErr: context.DeadlineExceeded}
	if _, err := ReqProvisionChainRelay(context.Background(), provReqBytes, mcNetErr, auth, "tok"); err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// 3. ReqRevokeChainRelay success, business error, transport error
	revReqBytes, _ := pb.Marshal(&proto.RevokeChainRelayReq{RelayId: "relay-123"})
	mcRev := &mockChainRelayEndNodeAccessClient{
		revokeRsp: &proto.RevokeChainRelayRsp{Code: 0},
	}
	if got, err := ReqRevokeChainRelay(context.Background(), revReqBytes, mcRev, auth, "tok"); err != nil || got != nil {
		t.Fatalf("ReqRevokeChainRelay failed: got=%v err=%v", got, err)
	}
	if mcRev.gotRevoke == nil || mcRev.gotRevoke.GetRelayId() != "relay-123" {
		t.Fatalf("unexpected outgoing RevokeChainRelayReq: %+v", mcRev.gotRevoke)
	}
	mcRevErr := &mockChainRelayEndNodeAccessClient{
		revokeRsp: &proto.RevokeChainRelayRsp{Code: 1101, Msg: "relay store down"},
	}
	if _, err := ReqRevokeChainRelay(context.Background(), revReqBytes, mcRevErr, auth, "tok"); err == nil || err.Error() != "relay store down" {
		t.Fatalf("expected 'relay store down', got %v", err)
	}

	// 4. ReqDeleteInboundByName preserves 602 conflict code prefix and message, and forwards DeleteOutbound
	delReqBytes, _ := pb.Marshal(&proto.DeleteInboundByNameReq{Container: "hysteria", Name: "hysteria-default", DeleteOutbound: true})
	conflictMsg := "inbound hysteria:hysteria-default is referenced by active chain inbound(s): entry-a:chain-hy; delete upstream chain inbound(s) first or pass force=true"
	mcDel := &mockChainRelayEndNodeAccessClient{
		delRsp: &proto.InboundOpRsp{Code: 602, Msg: conflictMsg},
	}
	if _, err := ReqDeleteInboundByName(context.Background(), delReqBytes, mcDel, auth, "tok"); err == nil || err.Error() != "[code=602] "+conflictMsg {
		t.Fatalf("expected conflict message %q, got %v", "[code=602] "+conflictMsg, err)
	}
	if mcDel.gotDel == nil || !mcDel.gotDel.GetDeleteOutbound() {
		t.Fatalf("expected DeleteOutbound=true forwarded, got %+v", mcDel.gotDel)
	}
	mcDelEmpty := &mockChainRelayEndNodeAccessClient{
		delRsp: &proto.InboundOpRsp{Code: 602, Msg: ""},
	}
	wantEmpty602 := "[code=602] inbound is referenced by active chain inbound(s)"
	if _, err := ReqDeleteInboundByName(context.Background(), delReqBytes, mcDelEmpty, auth, "tok"); err == nil || err.Error() != wantEmpty602 {
		t.Fatalf("expected empty 602 fallback %q, got %v", wantEmpty602, err)
	}
}

func TestReqFastAddInbound_ReturnsResponseAndSanitizesErrors(t *testing.T) {
	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})
	const secretURI = "socks5://alice:super-secret-pass@203.0.113.10:1080#hk"
	reqBytes, err := pb.Marshal(&proto.FastAddInboundReq{
		ContainerType: "xray",
		Tag:           "chain-in",
		InboundType:   "chain",
		ChainUri:      secretURI,
		OutboundTag:   "hk-exit",
	})
	if err != nil {
		t.Fatalf("marshal FastAddInboundReq: %v", err)
	}

	mOK := &mockFastAddEndNodeAccessClient{
		rsp: &proto.FastAddInboundRsp{Code: 0, OutboundTag: "chain-chain-in"},
	}
	res, err := ReqFastAddInbound(context.Background(), reqBytes, mOK, auth, "tok")
	if err != nil {
		t.Fatalf("ReqFastAddInbound unexpected err: %v", err)
	}
	rsp, ok := res.(*proto.FastAddInboundRsp)
	if !ok || rsp == nil || rsp.GetOutboundTag() != "chain-chain-in" {
		t.Fatalf("expected *proto.FastAddInboundRsp with OutboundTag=chain-chain-in, got %#v", res)
	}
	if mOK.gotReq == nil || mOK.gotReq.GetOutboundTag() != "hk-exit" {
		t.Fatalf("expected OutboundTag=hk-exit forwarded, got %+v", mOK.gotReq)
	}

	mCodeErr := &mockFastAddEndNodeAccessClient{
		rsp: &proto.FastAddInboundRsp{Code: 601, Msg: "bad uri " + secretURI + " pass=super-secret-pass"},
	}
	if _, err := ReqFastAddInbound(context.Background(), reqBytes, mCodeErr, auth, "tok"); err == nil || strings.Contains(err.Error(), "super-secret-pass") {
		t.Fatalf("expected sanitized business error, got %v", err)
	}

	mNetErr := &mockFastAddEndNodeAccessClient{
		err: errors.New("dial failed for " + secretURI),
	}
	if _, err := ReqFastAddInbound(context.Background(), reqBytes, mNetErr, auth, "tok"); err == nil || strings.Contains(err.Error(), "super-secret-pass") {
		t.Fatalf("expected sanitized transport error, got %v", err)
	}
}

type mockCertAndTokenEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	getCertsRsp   *proto.GetCertsRsp
	getCertsErr   error
	resetTokenRsp *proto.ResetAuthTokenRsp
	resetTokenErr error
}

func (m *mockCertAndTokenEndNodeAccessClient) GetCerts(ctx context.Context, in *proto.GetCertsReq, opts ...grpc.CallOption) (*proto.GetCertsRsp, error) {
	return m.getCertsRsp, m.getCertsErr
}

func (m *mockCertAndTokenEndNodeAccessClient) ResetAuthToken(ctx context.Context, in *proto.ResetAuthTokenReq, opts ...grpc.CallOption) (*proto.ResetAuthTokenRsp, error) {
	return m.resetTokenRsp, m.resetTokenErr
}

func TestReqGetCerts_And_ReqResetAuthToken_CheckCode(t *testing.T) {
	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})

	getCertsReq, _ := pb.Marshal(&proto.GetCertsReq{})
	// Code != 0 returns error with Msg
	mcFail := &mockCertAndTokenEndNodeAccessClient{
		getCertsRsp: &proto.GetCertsRsp{Code: 400, Msg: "auth err > bad token"},
	}
	if _, err := ReqGetCerts(context.Background(), getCertsReq, mcFail, auth, "tok"); err == nil || err.Error() != "auth err > bad token" {
		t.Fatalf("expected 'auth err > bad token', got %v", err)
	}
	// Code == 0 returns certs
	mcOK := &mockCertAndTokenEndNodeAccessClient{
		getCertsRsp: &proto.GetCertsRsp{Code: 0, Certs: []*proto.Cert{{Domain: "a.example.com"}}},
	}
	res, err := ReqGetCerts(context.Background(), getCertsReq, mcOK, auth, "tok")
	if err != nil {
		t.Fatalf("ReqGetCerts unexpected err: %v", err)
	}
	certs, ok := res.([]*proto.Cert)
	if !ok || len(certs) != 1 || certs[0].GetDomain() != "a.example.com" {
		t.Fatalf("unexpected certs: %#v", res)
	}
	// Transport error propagates
	mcNet := &mockCertAndTokenEndNodeAccessClient{getCertsErr: errors.New("dial fail")}
	if _, err := ReqGetCerts(context.Background(), getCertsReq, mcNet, auth, "tok"); err == nil || err.Error() != "dial fail" {
		t.Fatalf("expected dial fail, got %v", err)
	}

	// ReqResetAuthToken Code != 0 returns error with Msg
	resetReq, _ := pb.Marshal(&proto.ResetAuthTokenReq{Username: "alice", NewToken: "tok-1"})
	mcResetFail := &mockCertAndTokenEndNodeAccessClient{
		resetTokenRsp: &proto.ResetAuthTokenRsp{Code: 300, Msg: "user alice not found"},
	}
	if _, err := ReqResetAuthToken(context.Background(), resetReq, mcResetFail, auth, "tok"); err == nil || err.Error() != "user alice not found" {
		t.Fatalf("expected 'user alice not found', got %v", err)
	}
	// Code == 0 succeeds
	mcResetOK := &mockCertAndTokenEndNodeAccessClient{
		resetTokenRsp: &proto.ResetAuthTokenRsp{Code: 0, AuthToken: "tok-1"},
	}
	resetRes, err := ReqResetAuthToken(context.Background(), resetReq, mcResetOK, auth, "tok")
	if err != nil {
		t.Fatalf("ReqResetAuthToken unexpected err: %v", err)
	}
	if rsp, ok := resetRes.(*proto.ResetAuthTokenRsp); !ok || rsp.GetAuthToken() != "tok-1" {
		t.Fatalf("unexpected ResetAuthTokenRsp: %#v", resetRes)
	}
}

func TestReqToMultiEndNodeServer_UnregisteredRecordedInFailedList(t *testing.T) {
	namedUnreg := &cluster.Node{
		Node:       &proto.Node{Name: "peer-unreg", Host: "127.0.0.1", Port: 19991, NodeId: "id-u1"},
		CreateTime: time.Now().Unix(),
	}
	anonUnreg := &cluster.Node{
		Node:       &proto.Node{Host: "::1", Port: 19992},
		CreateTime: time.Now().Unix(),
	}
	local := &cluster.LocalNode{Node: proto.Node{Name: "self", Host: "127.0.0.1", Port: 19000, NodeId: "id-self"}}
	c := NewEndNodeClient([]*cluster.Node{namedUnreg, anonUnreg}, local)

	succ, failed, err := c.ReqToMultiEndNodeServer(context.Background(), AddUsersReqType, &proto.UserOpReq{}, "tok")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(succ) != 0 {
		t.Fatalf("expected empty succList, got %+v", succ)
	}
	if failed["peer-unreg"] != "node not registered with cluster yet" {
		t.Fatalf("expected peer-unreg in failedList, got %+v", failed)
	}
	if failed["[::1]:19992"] != "node not registered with cluster yet" {
		t.Fatalf("expected [::1]:19992 in failedList for unnamed node, got %+v", failed)
	}
}

func TestSanitizeChainURIError_PluginOptsAndReality(t *testing.T) {
	cases := []struct {
		name    string
		rawURI  string
		errMsg  string
		secrets []string
	}{
		{
			name:    "shadow_tls_plugin_password_escaped",
			rawURI:  "ss://YWVzLTI1Ni1nY206c3Mtc2VjcmV0@203.0.113.10:8388/?plugin=shadow-tls%3Bversion%3D3%3Bhost%3Dexample.com%3Bpassword%3Dstls-secret-pw-1",
			errMsg:  "sing-box check failed: invalid shadowtls password stls-secret-pw-1 and ss-secret",
			secrets: []string{"stls-secret-pw-1", "ss-secret"},
		},
		{
			name:    "shadow_tls_plugin_passwd_raw_semicolon",
			rawURI:  "ss://YWVzLTI1Ni1nY206c3Mtc2VjcmV0Mg==@203.0.113.10:8388/?plugin=shadow-tls;version=3;host=example.com;passwd=stls-passwd-2",
			errMsg:  "subprocess echoed passwd stls-passwd-2 while validating",
			secrets: []string{"stls-passwd-2"},
		},
		{
			name:    "vless_reality_public_key_and_short_id",
			rawURI:  "vless://11111111-2222-3333-4444-555555555555@203.0.113.10:443?security=reality&sni=example.com&pbk=RealityPubKeySecretABC123&sid=deadbeefcafebabe",
			errMsg:  "xray api ado rejected uuid 11111111-2222-3333-4444-555555555555 pbk RealityPubKeySecretABC123 sid deadbeefcafebabe",
			secrets: []string{"11111111-2222-3333-4444-555555555555", "RealityPubKeySecretABC123", "deadbeefcafebabe"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeChainURIError(tc.errMsg, tc.rawURI)
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("SanitizeChainURIError leaked %q in %q", secret, got)
				}
			}
			if !strings.Contains(got, "[REDACTED]") {
				t.Errorf("expected [REDACTED] marker in %q", got)
			}
		})
	}
}

type mockRoutingRuleEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotAdd     *proto.RoutingRuleOpReq
	gotUpdate  *proto.RoutingRuleOpReq
	gotDelete  *proto.DeleteRoutingRuleReq
	gotList    *proto.ListRoutingRulesReq
	gotRefresh *proto.RefreshRoutingRulesReq
	opRsp      *proto.RoutingRuleOpRsp
	listRsp    *proto.ListRoutingRulesRsp
	refreshRsp *proto.RefreshRoutingRulesRsp
	err        error
}

func (m *mockRoutingRuleEndNodeAccessClient) AddRoutingRule(_ context.Context, in *proto.RoutingRuleOpReq, _ ...grpc.CallOption) (*proto.RoutingRuleOpRsp, error) {
	m.gotAdd = in
	return m.opRsp, m.err
}
func (m *mockRoutingRuleEndNodeAccessClient) UpdateRoutingRule(_ context.Context, in *proto.RoutingRuleOpReq, _ ...grpc.CallOption) (*proto.RoutingRuleOpRsp, error) {
	m.gotUpdate = in
	return m.opRsp, m.err
}
func (m *mockRoutingRuleEndNodeAccessClient) DeleteRoutingRule(_ context.Context, in *proto.DeleteRoutingRuleReq, _ ...grpc.CallOption) (*proto.RoutingRuleOpRsp, error) {
	m.gotDelete = in
	return m.opRsp, m.err
}
func (m *mockRoutingRuleEndNodeAccessClient) ListRoutingRules(_ context.Context, in *proto.ListRoutingRulesReq, _ ...grpc.CallOption) (*proto.ListRoutingRulesRsp, error) {
	m.gotList = in
	return m.listRsp, m.err
}
func (m *mockRoutingRuleEndNodeAccessClient) RefreshRoutingRules(_ context.Context, in *proto.RefreshRoutingRulesReq, _ ...grpc.CallOption) (*proto.RefreshRoutingRulesRsp, error) {
	m.gotRefresh = in
	return m.refreshRsp, m.err
}

func TestRoutingRuleClientRPC(t *testing.T) {
	for _, rt := range []ReqToEndNodeType{
		AddRoutingRuleReqType,
		UpdateRoutingRuleReqType,
		DeleteRoutingRuleReqType,
		ListRoutingRulesReqType,
		RefreshRoutingRulesReqType,
	} {
		if getReqAndCallbakcFunc(rt) == nil {
			t.Fatalf("req type %v must be registered by init()", rt)
		}
	}

	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})
	rule := &proto.RoutingRuleInfo{Tag: "r-hk", Container: "xray", Priority: 10, Enabled: true, OutboundTag: "hk-exit"}
	mc := &mockRoutingRuleEndNodeAccessClient{
		opRsp:      &proto.RoutingRuleOpRsp{Code: 0, Rule: rule},
		listRsp:    &proto.ListRoutingRulesRsp{Code: 0, Rules: []*proto.RoutingRuleInfo{rule}},
		refreshRsp: &proto.RefreshRoutingRulesRsp{Code: 0, Changed: true},
	}

	opBytes, _ := pb.Marshal(&proto.RoutingRuleOpReq{Container: "xray", Tag: "r-hk", Priority: 10, Enabled: true, OutboundTag: "hk-exit"})
	if res, err := ReqAddRoutingRule(context.Background(), opBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqAddRoutingRule failed: %v", err)
	} else if rsp, ok := res.(*proto.RoutingRuleOpRsp); !ok || rsp.GetRule().GetTag() != "r-hk" || mc.gotAdd.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected AddRoutingRule response: %#v", res)
	}

	if res, err := ReqUpdateRoutingRule(context.Background(), opBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqUpdateRoutingRule failed: %v", err)
	} else if rsp, ok := res.(*proto.RoutingRuleOpRsp); !ok || rsp.GetRule().GetTag() != "r-hk" || mc.gotUpdate.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected UpdateRoutingRule response: %#v", res)
	}

	delBytes, _ := pb.Marshal(&proto.DeleteRoutingRuleReq{Container: "xray", Tag: "r-hk"})
	if res, err := ReqDeleteRoutingRule(context.Background(), delBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqDeleteRoutingRule failed: %v", err)
	} else if _, ok := res.(*proto.RoutingRuleOpRsp); !ok || mc.gotDelete.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected DeleteRoutingRule response: %#v", res)
	}

	listBytes, _ := pb.Marshal(&proto.ListRoutingRulesReq{Container: "xray"})
	if res, err := ReqListRoutingRules(context.Background(), listBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqListRoutingRules failed: %v", err)
	} else if rsp, ok := res.(*proto.ListRoutingRulesRsp); !ok || len(rsp.GetRules()) != 1 || mc.gotList.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected ListRoutingRules response: %#v", res)
	}

	refBytes, _ := pb.Marshal(&proto.RefreshRoutingRulesReq{Container: "xray", Tag: "r-hk"})
	if res, err := ReqRefreshRoutingRules(context.Background(), refBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqRefreshRoutingRules failed: %v", err)
	} else if rsp, ok := res.(*proto.RefreshRoutingRulesRsp); !ok || !rsp.GetChanged() || mc.gotRefresh.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected RefreshRoutingRules response: %#v", res)
	}

	// Non-zero code formats [code=N] msg and redacts embedded credentials.
	mcErr := &mockRoutingRuleEndNodeAccessClient{
		opRsp:      &proto.RoutingRuleOpRsp{Code: 601, Msg: "bad rule socks5://alice:supersecret@1.2.3.4:1080"},
		listRsp:    &proto.ListRoutingRulesRsp{Code: 604, Msg: ""},
		refreshRsp: &proto.RefreshRoutingRulesRsp{Code: 605, Msg: "fetch failed"},
	}
	if _, err := ReqAddRoutingRule(context.Background(), opBytes, mcErr, auth, "tok"); err == nil ||
		!strings.HasPrefix(err.Error(), "[code=601] ") || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("unexpected AddRoutingRule error: %v", err)
	}
	if _, err := ReqListRoutingRules(context.Background(), listBytes, mcErr, auth, "tok"); err == nil ||
		err.Error() != "[code=604] routing rule rpc failed with code 604" {
		t.Fatalf("unexpected ListRoutingRules error: %v", err)
	}
	if _, err := ReqRefreshRoutingRules(context.Background(), refBytes, mcErr, auth, "tok"); err == nil ||
		err.Error() != "[code=605] fetch failed" {
		t.Fatalf("unexpected RefreshRoutingRules error: %v", err)
	}

	// Transport error propagates.
	mcNet := &mockRoutingRuleEndNodeAccessClient{err: context.DeadlineExceeded}
	if _, err := ReqUpdateRoutingRule(context.Background(), opBytes, mcNet, auth, "tok"); err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}

type mockBandwidthEndNodeAccessClient struct {
	proto.EndNodeAccessClient
	gotGet        *proto.GetNodeBandwidthReq
	gotSetNode    *proto.SetNodeBandwidthReq
	gotSetInbound *proto.SetInboundBandwidthReq
	getRsp        *proto.GetNodeBandwidthRsp
	setNodeRsp    *proto.SetNodeBandwidthRsp
	setInboundRsp *proto.SetInboundBandwidthRsp
	err           error
}

func (m *mockBandwidthEndNodeAccessClient) GetNodeBandwidth(_ context.Context, in *proto.GetNodeBandwidthReq, _ ...grpc.CallOption) (*proto.GetNodeBandwidthRsp, error) {
	m.gotGet = in
	return m.getRsp, m.err
}

func (m *mockBandwidthEndNodeAccessClient) SetNodeBandwidth(_ context.Context, in *proto.SetNodeBandwidthReq, _ ...grpc.CallOption) (*proto.SetNodeBandwidthRsp, error) {
	m.gotSetNode = in
	return m.setNodeRsp, m.err
}

func (m *mockBandwidthEndNodeAccessClient) SetInboundBandwidth(_ context.Context, in *proto.SetInboundBandwidthReq, _ ...grpc.CallOption) (*proto.SetInboundBandwidthRsp, error) {
	m.gotSetInbound = in
	return m.setInboundRsp, m.err
}

func TestBandwidthClientRPC(t *testing.T) {
	for _, rt := range []ReqToEndNodeType{
		GetNodeBandwidthReqType,
		SetNodeBandwidthReqType,
		SetInboundBandwidthReqType,
	} {
		if getReqAndCallbakcFunc(rt) == nil {
			t.Fatalf("req type %v must be registered by init()", rt)
		}
	}

	auth := NewNodeAuthInfo("tok", &proto.Node{Name: "n1"}, &proto.Node{Name: "dst"})
	mc := &mockBandwidthEndNodeAccessClient{
		getRsp:        &proto.GetNodeBandwidthRsp{Code: 0, UploadBps: 1000, DownloadBps: 2000},
		setNodeRsp:    &proto.SetNodeBandwidthRsp{Code: 0, UploadBps: 3000, DownloadBps: 0},
		setInboundRsp: &proto.SetInboundBandwidthRsp{Code: 0, UploadBps: 500, DownloadBps: 1500},
	}

	getBytes, _ := pb.Marshal(&proto.GetNodeBandwidthReq{})
	if res, err := ReqGetNodeBandwidth(context.Background(), getBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqGetNodeBandwidth failed: %v", err)
	} else if rsp, ok := res.(*proto.GetNodeBandwidthRsp); !ok || rsp.GetUploadBps() != 1000 || rsp.GetDownloadBps() != 2000 || mc.gotGet.GetNodeAuthInfo() == nil {
		t.Fatalf("unexpected GetNodeBandwidth response: %#v", res)
	}

	setNodeBytes, _ := pb.Marshal(&proto.SetNodeBandwidthReq{UploadBps: 3000, DownloadBps: -1})
	if res, err := ReqSetNodeBandwidth(context.Background(), setNodeBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqSetNodeBandwidth failed: %v", err)
	} else if rsp, ok := res.(*proto.SetNodeBandwidthRsp); !ok || rsp.GetUploadBps() != 3000 || rsp.GetDownloadBps() != 0 ||
		mc.gotSetNode.GetNodeAuthInfo() == nil || mc.gotSetNode.GetUploadBps() != 3000 || mc.gotSetNode.GetDownloadBps() != -1 {
		t.Fatalf("unexpected SetNodeBandwidth response/req: rsp=%#v req=%+v", res, mc.gotSetNode)
	}

	setInbBytes, _ := pb.Marshal(&proto.SetInboundBandwidthReq{Container: "xray", Name: "vless-1", UploadBps: 500, DownloadBps: 1500})
	if res, err := ReqSetInboundBandwidth(context.Background(), setInbBytes, mc, auth, "tok"); err != nil {
		t.Fatalf("ReqSetInboundBandwidth failed: %v", err)
	} else if rsp, ok := res.(*proto.SetInboundBandwidthRsp); !ok || rsp.GetUploadBps() != 500 || rsp.GetDownloadBps() != 1500 ||
		mc.gotSetInbound.GetNodeAuthInfo() == nil || mc.gotSetInbound.GetContainer() != "xray" || mc.gotSetInbound.GetName() != "vless-1" {
		t.Fatalf("unexpected SetInboundBandwidth response/req: rsp=%#v req=%+v", res, mc.gotSetInbound)
	}

	// Non-zero code returns [code=N] msg (or fallback when msg is empty).
	mcErr := &mockBandwidthEndNodeAccessClient{
		getRsp:        &proto.GetNodeBandwidthRsp{Code: 500, Msg: "store error"},
		setNodeRsp:    &proto.SetNodeBandwidthRsp{Code: 400, Msg: ""},
		setInboundRsp: &proto.SetInboundBandwidthRsp{Code: 604, Msg: "inbound not found"},
	}
	if _, err := ReqGetNodeBandwidth(context.Background(), getBytes, mcErr, auth, "tok"); err == nil || err.Error() != "[code=500] store error" {
		t.Fatalf("unexpected GetNodeBandwidth error: %v", err)
	}
	if _, err := ReqSetNodeBandwidth(context.Background(), setNodeBytes, mcErr, auth, "tok"); err == nil || err.Error() != "[code=400] bandwidth rpc failed with code 400" {
		t.Fatalf("unexpected SetNodeBandwidth error: %v", err)
	}
	if _, err := ReqSetInboundBandwidth(context.Background(), setInbBytes, mcErr, auth, "tok"); err == nil || err.Error() != "[code=604] inbound not found" {
		t.Fatalf("unexpected SetInboundBandwidth error: %v", err)
	}

	// Transport errors propagate.
	mcNet := &mockBandwidthEndNodeAccessClient{err: context.DeadlineExceeded}
	if _, err := ReqGetNodeBandwidth(context.Background(), getBytes, mcNet, auth, "tok"); err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded from GetNodeBandwidth, got %v", err)
	}
	if _, err := ReqSetNodeBandwidth(context.Background(), setNodeBytes, mcNet, auth, "tok"); err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded from SetNodeBandwidth, got %v", err)
	}
	if _, err := ReqSetInboundBandwidth(context.Background(), setInbBytes, mcNet, auth, "tok"); err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded from SetInboundBandwidth, got %v", err)
	}

	// Invalid protobuf bytes fail to unmarshal.
	if _, err := ReqGetNodeBandwidth(context.Background(), []byte{0xff}, mc, auth, "tok"); err == nil {
		t.Fatal("expected unmarshal error from GetNodeBandwidth")
	}
	if _, err := ReqSetNodeBandwidth(context.Background(), []byte{0xff}, mc, auth, "tok"); err == nil {
		t.Fatal("expected unmarshal error from SetNodeBandwidth")
	}
	if _, err := ReqSetInboundBandwidth(context.Background(), []byte{0xff}, mc, auth, "tok"); err == nil {
		t.Fatal("expected unmarshal error from SetInboundBandwidth")
	}
}

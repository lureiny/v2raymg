package client

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

type stubGetSubRPCClient struct {
	proto.EndNodeAccessClient
	gotReq *proto.GetSubReq
	rsp    *proto.GetSubRsp
	err    error
}

func (c *stubGetSubRPCClient) GetSub(_ context.Context, in *proto.GetSubReq, _ ...grpc.CallOption) (*proto.GetSubRsp, error) {
	c.gotReq = in
	return c.rsp, c.err
}

func TestReqGetSub_ReturnsFullGetSubRspAndChecksCode(t *testing.T) {
	specJSON, err := json.Marshal(contracts.SubscriptionSpec{
		URI:      "anytls://pw@example.com:443#n",
		Protocol: contracts.ProtocolAnyTLS,
		Host:     "example.com",
		Port:     443,
		Password: "pw",
		Extensions: map[string]any{
			"utls_fingerprint":             "firefox",
			"idle_session_timeout_seconds": 45,
		},
	})
	require.NoError(t, err)

	reqBytes, err := pb.Marshal(&proto.GetSubReq{
		User:   &proto.User{Name: "alice"},
		UseSni: true,
	})
	require.NoError(t, err)

	stub := &stubGetSubRPCClient{
		rsp: &proto.GetSubRsp{
			Code:      0,
			Uris:      []string{"anytls://pw@example.com:443#n"},
			SpecsJson: [][]byte{specJSON},
		},
	}

	rawRsp, err := ReqGetSub(context.Background(), reqBytes, stub, &proto.NodeAuthInfo{Token: "tok"}, "tok")
	require.NoError(t, err)

	rsp, ok := rawRsp.(*proto.GetSubRsp)
	require.True(t, ok, "expected *proto.GetSubRsp, got %T", rawRsp)
	assert.Equal(t, []string{"anytls://pw@example.com:443#n"}, rsp.GetUris())
	require.Len(t, rsp.GetSpecsJson(), 1)
	assert.Equal(t, "alice", stub.gotReq.GetUser().GetName())
	assert.True(t, stub.gotReq.GetUseSni())

	// Non-zero GetSubRsp code surfaces as an error instead of returning broken specs.
	stubErr := &stubGetSubRPCClient{
		rsp: &proto.GetSubRsp{
			Code: 500,
			Msg:  "user lookup failed",
		},
	}
	_, err = ReqGetSub(context.Background(), reqBytes, stubErr, &proto.NodeAuthInfo{Token: "tok"}, "tok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "user lookup failed")
}

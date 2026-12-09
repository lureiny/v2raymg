package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rpcSubMockContainer struct {
	*container.BaseContainer
	specs []contracts.SubscriptionSpec
}

func newRPCSubMockContainer(ct contracts.ContainerType, specs []contracts.SubscriptionSpec) *rpcSubMockContainer {
	c := &rpcSubMockContainer{specs: specs}
	c.BaseContainer = container.NewBaseContainer(ct, c)
	return c
}

func (c *rpcSubMockContainer) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (c *rpcSubMockContainer) Init(any) error     { return nil }
func (c *rpcSubMockContainer) Reload() error      { return nil }
func (c *rpcSubMockContainer) Version() string    { return "test" }
func (c *rpcSubMockContainer) ConfigFile() string { return "" }
func (c *rpcSubMockContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *rpcSubMockContainer) RemoveInboundConfig(string) error                 { return nil }
func (c *rpcSubMockContainer) GetInboundConfig(string) (inbound.Inbound, error) { return nil, nil }
func (c *rpcSubMockContainer) ListInboundConfigs() []inbound.Inbound            { return nil }
func (c *rpcSubMockContainer) FastAddInbound(string, map[string]any) error      { return nil }
func (c *rpcSubMockContainer) UserEventChannel() <-chan usermanager.UserEvent   { return nil }
func (c *rpcSubMockContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return c.specs, nil
}
func (c *rpcSubMockContainer) Close() {}

func TestEndNodeServer_GetSub_PopulatesSpecsJsonAndUris(t *testing.T) {
	um := usermanager.NewUserManager(nil, "node-a")
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pw",
	}))

	cm := container.NewContainerMgr(nil, container.BuildOptions{})
	expectedSpecs := []contracts.SubscriptionSpec{
		{
			URI:        "hy2://hy-pw@hy.example.com:443?sni=hy.example.com#hy1",
			Protocol:   contracts.ProtocolHysteria2,
			Host:       "hy.example.com",
			Port:       443,
			Password:   "hy-pw",
			InboundTag: "hy-in",
			Extensions: map[string]any{
				"server_name": "hy.example.com",
				"mport":       "40000-50000",
				"pinSHA256":   "DEADBEEF",
				"up":          "50 Mbps",
			},
		},
		{
			URI:        "anytls://any-pw@any.example.com:443?sni=any.example.com#any1",
			Protocol:   contracts.ProtocolAnyTLS,
			Host:       "any.example.com",
			Port:       443,
			Password:   "any-pw",
			InboundTag: "any-in",
			Extensions: map[string]any{
				"server_name":                         "any.example.com",
				"utls_fingerprint":                    "chrome",
				"idle_session_check_interval_seconds": 30,
				"idle_session_timeout_seconds":        60,
			},
		},
	}
	cm.SetForTest(contracts.ContainerHysteria, newRPCSubMockContainer(contracts.ContainerHysteria, expectedSpecs))

	srv := &EndNodeServer{
		Name:         "node-a",
		userMgr:      um,
		containerMgr: cm,
		subMgr:       subscription.NewManager(cm, um),
	}

	// Proto3 default request omits UseSni (wire zero-value false); GetSub must preserve
	// Extensions["server_name"] so legacy/direct RPC callers do not silently lose SNI.
	rsp, err := srv.GetSub(context.Background(), &proto.GetSubReq{
		User: &proto.User{Name: "alice"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp.GetCode())
	assert.Equal(t, []string{
		expectedSpecs[0].URI,
		expectedSpecs[1].URI,
	}, rsp.GetUris())

	require.Len(t, rsp.GetSpecsJson(), 2)
	var got0, got1 contracts.SubscriptionSpec
	require.NoError(t, json.Unmarshal(rsp.GetSpecsJson()[0], &got0))
	require.NoError(t, json.Unmarshal(rsp.GetSpecsJson()[1], &got1))

	assert.Equal(t, "hy.example.com", got0.Extensions["server_name"])
	assert.Equal(t, "40000-50000", got0.Extensions["mport"])
	assert.Equal(t, "DEADBEEF", got0.Extensions["pinSHA256"])
	assert.Equal(t, "50 Mbps", got0.Extensions["up"])

	assert.Equal(t, "any.example.com", got1.Extensions["server_name"])
	assert.Equal(t, "chrome", got1.Extensions["utls_fingerprint"])
	assert.Equal(t, float64(60), got1.Extensions["idle_session_timeout_seconds"])
}

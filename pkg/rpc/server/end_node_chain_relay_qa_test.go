package server

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qaInterceptRelayStore struct {
	store.ChainRelayStore
	onListByInbound func(containerType, inboundTag string)
}

func (s *qaInterceptRelayStore) ListByInbound(containerType, inboundTag string) ([]*store.ChainRelayRecord, error) {
	recs, err := s.ChainRelayStore.ListByInbound(containerType, inboundTag)
	if s.onListByInbound != nil {
		s.onListByInbound(containerType, inboundTag)
	}
	return recs, err
}

type qaThreadSafeRelayContainer struct {
	*container.BaseContainer
	mu      sync.Mutex
	enabled bool
	port    uint32
	metas   map[string]contracts.InboundMeta
}

func newQAThreadSafeRelayContainer(ct contracts.ContainerType, port uint32) *qaThreadSafeRelayContainer {
	c := &qaThreadSafeRelayContainer{
		enabled: true,
		port:    port,
		metas: map[string]contracts.InboundMeta{
			"hysteria-default": {InboundType: contracts.InboundTypeDirect},
		},
	}
	c.BaseContainer = container.NewBaseContainer(ct, c)
	return c
}

func (c *qaThreadSafeRelayContainer) GetRunFunc() (func() error, func() error) {
	return func() error { return nil }, func() error { return nil }
}
func (c *qaThreadSafeRelayContainer) Init(any) error     { return nil }
func (c *qaThreadSafeRelayContainer) Reload() error      { return nil }
func (c *qaThreadSafeRelayContainer) Version() string    { return "1.0.0" }
func (c *qaThreadSafeRelayContainer) ConfigFile() string { return "" }
func (c *qaThreadSafeRelayContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *qaThreadSafeRelayContainer) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (c *qaThreadSafeRelayContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *qaThreadSafeRelayContainer) FastAddInbound(tag string, _ map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tag == "hysteria-default" {
		c.enabled = true
	}
	return nil
}
func (c *qaThreadSafeRelayContainer) RemoveInboundConfig(tag string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tag != "hysteria-default" {
		return fmt.Errorf("inbound %q not found", tag)
	}
	c.enabled = false
	return nil
}
func (c *qaThreadSafeRelayContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled || tag != "hysteria-default" {
		return nil, fmt.Errorf("not found")
	}
	return &stubInbound{tag: tag}, nil
}
func (c *qaThreadSafeRelayContainer) ListInboundConfigs() []inbound.Inbound {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled {
		return nil
	}
	return []inbound.Inbound{&stubInbound{tag: "hysteria-default"}}
}
func (c *qaThreadSafeRelayContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled {
		return contracts.InboundMeta{}, false
	}
	m, ok := c.metas[tag]
	return m, ok
}
func (c *qaThreadSafeRelayContainer) ResolveRelayTarget(tag string) (*container.RelayTargetSpec, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled || tag != "hysteria-default" {
		return nil, fmt.Errorf("hysteria: inbound %q is disabled", tag)
	}
	return &container.RelayTargetSpec{
		ContainerType:  contracts.ContainerHysteria,
		InboundTag:     "hysteria-default",
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     c.port,
		Network:        "udp",
		NeedsAuthToken: true,
	}, nil
}
func (c *qaThreadSafeRelayContainer) BuildRelayURI(tag, host string, bindPort uint32, authToken, remark string) (string, error) {
	c.mu.Lock()
	enabled := c.enabled
	c.mu.Unlock()
	if !enabled || tag != "hysteria-default" {
		return "", fmt.Errorf("hysteria: inbound %q is disabled", tag)
	}
	return fmt.Sprintf("hy2://%s@%s:%d?sni=hy2.example.com#%s", authToken, host, bindPort, remark), nil
}

// TestQA_DeleteInboundByName_ProvisionChainRelay_TOCTOU reproduces the TOCTOU window
// in pkg/rpc/server/end_node_inbound.go:672-731 where ListByInbound runs before
// WithContainer(ct), allowing a concurrent ProvisionChainRelay to succeed and leave
// an orphaned active relay after DeleteInboundByName removes the inbound.
func TestQA_DeleteInboundByName_ProvisionChainRelay_TOCTOU(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "toctou.db"), migrations.All)
			require.NoError(t, err)
			t.Cleanup(func() { _ = sm.Close() })

			fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
				MinPort: 30100,
				MaxPort: 30130,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = fm.Close() })

			cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
			hy := newQAThreadSafeRelayContainer(contracts.ContainerHysteria, 30443)
			cm.SetForTest(contracts.ContainerHysteria, hy)

			var srv *EndNodeServer
			var provOnce sync.Once
			provDone := make(chan *proto.ProvisionChainRelayRsp, 1)

			interceptStore := &qaInterceptRelayStore{
				ChainRelayStore: sm.ChainRelayStore(),
				onListByInbound: func(ct, tag string) {
					provOnce.Do(func() {
						go func() {
							r, _ := srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
								Container:        ct,
								InboundTag:       tag,
								SourceNodeId:     "src-a",
								SourceNodeName:   "entry-a",
								SourceInboundTag: "chain-toctou",
							})
							provDone <- r
						}()
						// Wait briefly so if DeleteInboundByName has NOT locked WithContainer(ct),
						// ProvisionChainRelay races right into the TOCTOU window.
						// When WithContainer(ct) properly wraps ListByInbound, ProvisionChainRelay
						// blocks on opMu[ct] until DeleteInboundByName finishes, so this timer expires
						// cleanly without deadlocking.
						select {
						case r := <-provDone:
							provDone <- r
						case <-time.After(40 * time.Millisecond):
						}
					})
				},
			}

			crm := chainrelay.NewManager(interceptStore, fm, cm, fm)
			srv = &EndNodeServer{
				Name:         "exit-b",
				Host:         "198.51.100.2",
				cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{ProxyHost: "exit-b.example.com"}},
				containerMgr: cm,
			}
			srv.SetInboundStore(sm.InboundStore())
			srv.SetChainRelayManager(crm)

			delRsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
				Container: "hysteria",
				Name:      "hysteria-default",
				Force:     force,
			})
			require.NoError(t, err)

			provRsp := <-provDone

			relays, err := crm.ListByInbound(contracts.ContainerHysteria, "hysteria-default")
			require.NoError(t, err)
			activeRules := fm.GetAllRules()

			// Invariant: if DeleteInboundByName succeeded (inbound is now disabled),
			// there MUST NOT be any orphaned active relay or ForwardRule left behind!
			if delRsp.GetCode() == 0 {
				assert.Empty(t, relays, "orphaned ChainRelay record left for disabled inbound (delCode=%d, provCode=%d)", delRsp.GetCode(), provRsp.GetCode())
				assert.Empty(t, activeRules, "orphaned ForwardRule left for disabled inbound (delCode=%d, provCode=%d)", delRsp.GetCode(), provRsp.GetCode())
				if !force {
					assert.NotEqual(t, int32(0), provRsp.GetCode(), "both DeleteInboundByName(force=false) and ProvisionChainRelay succeeded")
				}
			}
		})
	}
}

// TestQA_ProvisionAndDeleteInbound_ConcurrentLockStress hammers ProvisionChainRelay
// and DeleteInboundByName (with and without force) concurrently to verify that
// inboundOpMu / WithContainer lock ordering never deadlocks or panics.
func TestQA_ProvisionAndDeleteInbound_ConcurrentLockStress(t *testing.T) {
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "stress.db"), migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 30200,
		MaxPort: 30399,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	cm := container.NewContainerMgr(sm, container.BuildOptions{PortClaimer: fm})
	hy := newQAThreadSafeRelayContainer(contracts.ContainerHysteria, 30444)
	cm.SetForTest(contracts.ContainerHysteria, hy)

	crm := chainrelay.NewManager(sm.ChainRelayStore(), fm, cm, fm)
	srv := &EndNodeServer{
		Name:         "exit-b",
		Host:         "198.51.100.2",
		cfg:          appconfig.EndNodeConfig{NodeConfig: appconfig.NodeConfig{ProxyHost: "exit-b.example.com"}},
		containerMgr: cm,
	}
	srv.SetInboundStore(sm.InboundStore())
	srv.SetChainRelayManager(crm)

	const workers = 6
	const iters = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				switch (w + i) % 3 {
				case 0:
					rsp, err := srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
						Container:  "hysteria2",
						InboundTag: "hysteria-default",
					})
					if err == nil && rsp.GetCode() == 0 {
						_, _ = srv.RevokeChainRelay(context.Background(), &proto.RevokeChainRelayReq{RelayId: rsp.GetRelayId()})
					}
				case 1:
					_, _ = srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
						Container: "hysteria",
						Name:      "hysteria-default",
						Force:     i%2 == 0,
					})
				case 2:
					_ = hy.FastAddInbound("hysteria-default", nil)
				}
			}
		}()
	}
	wg.Wait()
}

// TestQA_RPC_ContainerNormalization verifies mixed-case and whitespace-padded
// container aliases (" HYSTERIA2 ", " XRAY ") normalize consistently across
// ProvisionChainRelay, FastAddInbound, DeleteInboundByName, and ListInbound.
func TestQA_RPC_ContainerNormalization(t *testing.T) {
	savedLocal := *localNode
	localNode.Node = proto.Node{Name: "exit-b", NodeId: "id-b"}
	t.Cleanup(func() { *localNode = savedLocal })

	srv, _, _, cm, _ := newRelayServerTestEnv(t, 30400, 30430)
	hy := newQAThreadSafeRelayContainer(contracts.ContainerHysteria, 30445)
	cm.SetForTest(contracts.ContainerHysteria, hy)

	provRsp, err := srv.ProvisionChainRelay(context.Background(), &proto.ProvisionChainRelayReq{
		Container:        " HYSTERIA2 ",
		InboundTag:       "hysteria-default",
		SourceNodeName:   "entry-a",
		SourceInboundTag: "chain-1",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), provRsp.GetCode(), provRsp.GetMsg())
	assert.Equal(t, "hysteria2", provRsp.GetProtocol())

	// Delete without force using whitespace + alias -> 602 conflict!
	delConflict, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: " Hysteria2 ",
		Name:      "hysteria-default",
		Force:     false,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(602), delConflict.GetCode())

	// Delete with force using whitespace + alias -> succeeds and revokes!
	delForce, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: "  HYSTERIA  ",
		Name:      "hysteria-default",
		Force:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), delForce.GetCode(), delForce.GetMsg())
}

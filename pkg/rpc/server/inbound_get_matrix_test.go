package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/hysteria"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/mihomo"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/snell"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman/command"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// fakeXrayHandlerServer implements xray's HandlerServiceServer in-process so a
// real *xray.Executor can add and retain multi-protocol inbounds without a live
// xray-core daemon.
type fakeXrayHandlerServer struct {
	command.UnimplementedHandlerServiceServer
	mu       sync.Mutex
	inbounds map[string]*proxyman.InboundHandlerConfig
}

func (f *fakeXrayHandlerServer) AddInbound(_ context.Context, req *command.AddInboundRequest) (*command.AddInboundResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inbounds == nil {
		f.inbounds = make(map[string]*proxyman.InboundHandlerConfig)
	}
	if req.GetInbound() != nil {
		f.inbounds[req.GetInbound().GetTag()] = req.GetInbound()
	}
	return &command.AddInboundResponse{}, nil
}

func (f *fakeXrayHandlerServer) RemoveInbound(_ context.Context, req *command.RemoveInboundRequest) (*command.RemoveInboundResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.inbounds, req.GetTag())
	return &command.RemoveInboundResponse{}, nil
}

func (f *fakeXrayHandlerServer) AlterInbound(_ context.Context, _ *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	return &command.AlterInboundResponse{}, nil
}

func (f *fakeXrayHandlerServer) ListInbounds(_ context.Context, _ *command.ListInboundsRequest) (*command.ListInboundsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*proxyman.InboundHandlerConfig, 0, len(f.inbounds))
	for _, ib := range f.inbounds {
		out = append(out, ib)
	}
	return &command.ListInboundsResponse{Inbounds: out}, nil
}

// mockSingboxInbound implements inbound.Inbound + TransportSecurityProvider for
// a hypothetical 5th container type ("singbox") to prove zero RPC/HTTP changes
// are needed when future containers are registered.
type mockSingboxInbound struct {
	tag        string
	protocol   contracts.Protocol
	port       uint32
	listenAddr string
	transport  contracts.Transport
	security   contracts.Security
	extra      map[string]any
	native     []byte
}

func (m *mockSingboxInbound) Tag() string                    { return m.tag }
func (m *mockSingboxInbound) Protocol() contracts.Protocol   { return m.protocol }
func (m *mockSingboxInbound) Port() uint32                   { return m.port }
func (m *mockSingboxInbound) ListenAddr() string             { return m.listenAddr }
func (m *mockSingboxInbound) Transport() contracts.Transport { return m.transport }
func (m *mockSingboxInbound) Security() contracts.Security   { return m.security }
func (m *mockSingboxInbound) Config() *inbound.Config {
	return &inbound.Config{Tag: m.tag, Protocol: m.protocol, Port: m.port, ListenAddr: m.listenAddr}
}
func (m *mockSingboxInbound) Extra() map[string]any     { return m.extra }
func (m *mockSingboxInbound) ToNative() ([]byte, error) { return m.native, nil }
func (m *mockSingboxInbound) Validate() error           { return nil }

type mockSingboxContainer struct {
	kind     contracts.ContainerType
	inbounds map[string]inbound.Inbound
	metas    map[string]contracts.InboundMeta
}

func (c *mockSingboxContainer) Init(any) error                              { return nil }
func (c *mockSingboxContainer) Start() error                                { return nil }
func (c *mockSingboxContainer) Stop() error                                 { return nil }
func (c *mockSingboxContainer) Restart() error                              { return nil }
func (c *mockSingboxContainer) Reload() error                               { return nil }
func (c *mockSingboxContainer) IsRunning() bool                             { return true }
func (c *mockSingboxContainer) Version() string                             { return "singbox-1.10" }
func (c *mockSingboxContainer) Type() contracts.ContainerType               { return c.kind }
func (c *mockSingboxContainer) ConfigFile() string                          { return "" }
func (c *mockSingboxContainer) GetRunFunc() (func() error, func() error)    { return nil, nil }
func (c *mockSingboxContainer) RemoveInboundConfig(string) error            { return nil }
func (c *mockSingboxContainer) FastAddInbound(string, map[string]any) error { return nil }
func (c *mockSingboxContainer) UserEventChannel() <-chan usermanager.UserEvent {
	return nil
}
func (c *mockSingboxContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, container.ErrNotSupported
}
func (c *mockSingboxContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *mockSingboxContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	inb, ok := c.inbounds[tag]
	if !ok {
		return nil, container.ErrInboundNotFound
	}
	return inb, nil
}
func (c *mockSingboxContainer) ListInboundConfigs() []inbound.Inbound {
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}
func (c *mockSingboxContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	meta, ok := c.metas[tag]
	return meta, ok
}

func TestGetInbound_AllFiveContainersMatrix(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "matrix.db")
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   31000,
		MaxPort:   31999,
		UseRandom: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fm.Close() })

	// 1. Real Xray Executor backed by an in-process HandlerService gRPC server and
	// a stub binary for `xray api ado/adrules` routing CLI calls.
	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	command.RegisterHandlerServiceServer(grpcSrv, &fakeXrayHandlerServer{})
	go func() {
		_ = grpcSrv.Serve(grpcLn)
	}()
	t.Cleanup(grpcSrv.Stop)

	fakeXrayBin := filepath.Join(tmpDir, "fake-xray")
	require.NoError(t, os.WriteFile(fakeXrayBin, []byte("#!/bin/sh\ncat >/dev/null\nexit 0\n"), 0o755))

	xrayExec, err := xray.NewExecutor(xray.ExecutorConfig{
		BinaryPath:     fakeXrayBin,
		ConfigFilePath: filepath.Join(tmpDir, "xray.json"),
		ContainerType:  contracts.ContainerXray,
		GRPCAPIAddress: grpcLn.Addr().String(),
		PortClaimer:    fm,
		StoreMgr:       sm,
	})
	require.NoError(t, err)

	// 2. Real Mihomo container (restClient == nil skips REST push in unit tests).
	mihomoDataDir := filepath.Join(tmpDir, "mihomo-data")
	require.NoError(t, os.MkdirAll(mihomoDataDir, 0o755))
	mihomoC, err := mihomo.NewMihomoContainer(mihomo.MihomoConfig{
		BinaryPath:         "/unused/mihomo",
		ConfigFilePath:     filepath.Join(tmpDir, "mihomo.yaml"),
		DataDir:            mihomoDataDir,
		ExternalController: "127.0.0.1:9090",
		ReleaseTag:         "Prerelease-Alpha",
		AutoDownload:       false,
	}, mihomo.WithStoreMgr(sm), mihomo.WithPortClaimer(fm))
	require.NoError(t, err)

	// 3. Real Snell container.
	const snellSecretPSK = "matrix-snell-psk-secret-value"
	snellC, err := snell.NewSnellContainer(snell.SnellConfig{
		BinaryPath:     "/unused/snell-server",
		ConfigFilePath: filepath.Join(tmpDir, "snell.conf"),
		Listen:         "0.0.0.0",
		Port:           16160,
		PSK:            snellSecretPSK,
		Version:        "v5.0.1",
	}, snell.WithStoreMgr(sm))
	require.NoError(t, err)
	require.NoError(t, snellC.FastAddInbound("snell-default", map[string]any{
		"access_tags": []string{"snell-vip"},
		"remark":      "Matrix Snell",
	}))

	// 4. Real Hysteria container with TrafficStatsSecret configured (must never leak).
	const hysteriaStatsSecret = "hy-traffic-stats-secret-never-leak"
	hysteriaC, err := hysteria.NewHysteriaContainer(hysteria.HysteriaConfig{
		BinaryPath:         "/unused/hysteria",
		ConfigFilePath:     filepath.Join(tmpDir, "hysteria.yaml"),
		Listen:             "0.0.0.0",
		Port:               9443,
		Domain:             "hy.matrix.example",
		TrafficStatsPort:   9999,
		TrafficStatsSecret: hysteriaStatsSecret,
		Version:            "app/v2.7.1",
	}, hysteria.WithStoreMgr(sm))
	require.NoError(t, err)
	require.NoError(t, hysteriaC.FastAddInbound("hysteria-default", map[string]any{
		"access_tags": []string{"hy-vip"},
		"remark":      "Matrix Hy2",
	}))

	// 5. Mock 5th container "singbox" proving zero RPC/HTTP code changes needed for future containers.
	const containerSingbox contracts.ContainerType = "singbox"
	const singboxChainSecret = "singbox-chain-password-never-leak"
	singboxC := &mockSingboxContainer{
		kind: containerSingbox,
		inbounds: map[string]inbound.Inbound{
			"sb-tuic": &mockSingboxInbound{
				tag:        "sb-tuic",
				protocol:   contracts.ProtocolTUIC,
				port:       20443,
				listenAddr: "127.0.0.1",
				transport:  contracts.TransportQUIC,
				security:   contracts.SecurityTLS,
				extra: map[string]any{
					"congestion_controller": "bbr",
					"chain_uri":             "trojan://u:" + singboxChainSecret + "@198.51.100.88:443",
				},
				native: []byte(`{"type":"tuic","tag":"sb-tuic","listen":"127.0.0.1","listen_port":20443,"users":[{"uuid":"sb-tuic-uuid","password":"sb-tuic-password"}]}`),
			},
		},
		metas: map[string]contracts.InboundMeta{
			"sb-tuic": {
				InboundType:      contracts.InboundTypeChain,
				AccessTags:       []string{"sg"},
				ChainOutboundURI: "trojan://sbuser:" + singboxChainSecret + "@198.51.100.88:443#SB-SG",
				Remark:           "SingBox Exit",
			},
		},
	}

	mgr := container.NewContainerMgr(sm, container.BuildOptions{})
	mgr.SetForTest(contracts.ContainerXray, xrayExec)
	mgr.SetForTest(contracts.ContainerMihomo, mihomoC)
	mgr.SetForTest(contracts.ContainerSnell, snellC)
	mgr.SetForTest(contracts.ContainerHysteria, hysteriaC)
	mgr.SetForTest(containerSingbox, singboxC)

	srv := &EndNodeServer{
		containerMgr: mgr,
		certManager:  &noopCertMgr{},
		inboundStore: sm.InboundStore(),
	}

	const (
		xrayChainSecret   = "xray-chain-secret-never-leak"
		mihomoChainSecret = "mihomo-chain-secret-never-leak"
	)

	// Populate multiple protocols + chain inbounds via real EndNodeServer.FastAddInbound.
	fastAddReqs := []*proto.FastAddInboundReq{
		{
			ContainerType:      "xray",
			Tag:                "xray-vless-reality",
			InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
			Transport:          "tcp",
			Security:           "reality",
			Domain:             "www.microsoft.com",
			RealityTarget:      "www.microsoft.com:443",
			RealityServerNames: []string{"www.microsoft.com"},
			RealityShortIds:    []string{"0123456789abcdef"},
		},
		{
			ContainerType:      "xray",
			Tag:                "xray-vmess-ws",
			InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
			Transport:          "ws",
			Security:           "none",
			ExtraParams:        map[string]string{"ws_path": "/xvm"},
		},
		{
			ContainerType:      "xray",
			Tag:                "xray-ss",
			InboundBuilderType: proto.BuilderType_SSSettingBuilderType,
			Security:           "none",
			ExtraParams:        map[string]string{"method": "2022-blake3-aes-256-gcm"},
		},
		{
			ContainerType:      "xray",
			Tag:                "xray-chain-vless",
			InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
			Transport:          "tcp",
			Security:           "none",
			InboundType:        "chain",
			ChainUri:           "socks5://xchain:" + xrayChainSecret + "@198.51.100.11:1080#Xray-Chain",
			AccessTags:         []string{"vip"},
			Remark:             "Xray Chain",
		},
		{
			ContainerType:      "mihomo",
			Tag:                "mh-vless-ws",
			InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
			Transport:          "ws",
			Security:           "tls",
			ExtraParams:        map[string]string{"ws_path": "/mhws"},
		},
		{
			ContainerType:      "mihomo",
			Tag:                "mh-hy2",
			InboundBuilderType: proto.BuilderType_Hysteria2SettingBuilderType,
			Security:           "tls",
			ExtraParams:        map[string]string{"obfs": "salamander", "obfs_password": "mh-hy2-obfs-password"},
		},
		{
			ContainerType:      "mihomo",
			Tag:                "mh-tuic",
			InboundBuilderType: proto.BuilderType_TUICSettingBuilderType,
			Security:           "tls",
			ExtraParams:        map[string]string{"congestion_controller": "bbr", "udp_relay_mode": "native"},
		},
		{
			ContainerType:      "mihomo",
			Tag:                "mh-anytls",
			InboundBuilderType: proto.BuilderType_AnyTLSSettingBuilderType,
			Security:           "tls",
		},
		{
			ContainerType:      "mihomo",
			Tag:                "mh-chain-ss",
			InboundBuilderType: proto.BuilderType_SSSettingBuilderType,
			Security:           "none",
			InboundType:        "chain",
			ChainUri:           "hy2://mchain:" + mihomoChainSecret + "@198.51.100.22:28443?sni=bing.com#Mihomo-Chain",
			AccessTags:         []string{"hk", "vip"},
			Remark:             "Mihomo Chain",
			ExtraParams:        map[string]string{"method": "aes-256-gcm"},
		},
	}
	for _, req := range fastAddReqs {
		rsp, err := srv.FastAddInbound(context.Background(), req)
		require.NoError(t, err, "FastAddInbound(%s)", req.Tag)
		require.Equal(t, int32(0), rsp.GetCode(), "FastAddInbound(%s) failed: %s", req.Tag, rsp.GetMsg())
	}

	assertNoRawSecretsLeak := func(t *testing.T, raw string) {
		t.Helper()
		for _, forbidden := range []string{
			xrayChainSecret,
			mihomoChainSecret,
			singboxChainSecret,
			hysteriaStatsSecret,
			"traffic_stats_secret",
			"chain_outbound_uri",
		} {
			assert.NotContains(t, raw, forbidden, "GetInbound output leaked %q", forbidden)
		}
		assert.NotContains(t, raw, `"chain_uri"`, "GetInbound output exposed raw chain_uri field")
	}

	t.Run("lookup by tag across all 5 containers", func(t *testing.T) {
		cases := []struct {
			tag               string
			wantContainer     contracts.ContainerType
			wantProtocol      contracts.Protocol
			wantTransport     contracts.Transport
			wantSecurity      contracts.Security
			wantInboundType   contracts.InboundType
			wantChainProtocol string
			wantChainTarget   string
			wantAccessTags    []string
			wantRemark        string
		}{
			{
				tag:             "xray-vless-reality",
				wantContainer:   contracts.ContainerXray,
				wantProtocol:    contracts.ProtocolVLess,
				wantTransport:   contracts.TransportTCP,
				wantSecurity:    contracts.SecurityReality,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:             "xray-vmess-ws",
				wantContainer:   contracts.ContainerXray,
				wantProtocol:    contracts.ProtocolVMess,
				wantTransport:   contracts.TransportWS,
				wantSecurity:    contracts.SecurityNone,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:             "xray-ss",
				wantContainer:   contracts.ContainerXray,
				wantProtocol:    contracts.ProtocolShadowsocks,
				wantTransport:   contracts.TransportTCP,
				wantSecurity:    contracts.SecurityNone,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:               "xray-chain-vless",
				wantContainer:     contracts.ContainerXray,
				wantProtocol:      contracts.ProtocolVLess,
				wantTransport:     contracts.TransportTCP,
				wantSecurity:      contracts.SecurityNone,
				wantInboundType:   contracts.InboundTypeChain,
				wantChainProtocol: "socks5",
				wantChainTarget:   "198.51.100.11:1080",
				wantAccessTags:    []string{"vip"},
				wantRemark:        "Xray Chain",
			},
			{
				tag:             "mh-vless-ws",
				wantContainer:   contracts.ContainerMihomo,
				wantProtocol:    contracts.ProtocolVLess,
				wantTransport:   contracts.TransportWS,
				wantSecurity:    contracts.SecurityTLS,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:             "mh-hy2",
				wantContainer:   contracts.ContainerMihomo,
				wantProtocol:    contracts.ProtocolHysteria2,
				wantTransport:   contracts.TransportQUIC,
				wantSecurity:    contracts.SecurityTLS,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:             "mh-tuic",
				wantContainer:   contracts.ContainerMihomo,
				wantProtocol:    contracts.ProtocolTUIC,
				wantTransport:   contracts.TransportQUIC,
				wantSecurity:    contracts.SecurityTLS,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:             "mh-anytls",
				wantContainer:   contracts.ContainerMihomo,
				wantProtocol:    contracts.ProtocolAnyTLS,
				wantTransport:   contracts.TransportTCP,
				wantSecurity:    contracts.SecurityTLS,
				wantInboundType: contracts.InboundTypeDirect,
			},
			{
				tag:               "mh-chain-ss",
				wantContainer:     contracts.ContainerMihomo,
				wantProtocol:      contracts.ProtocolShadowsocks,
				wantTransport:     contracts.TransportTCP,
				wantSecurity:      contracts.SecurityNone,
				wantInboundType:   contracts.InboundTypeChain,
				wantChainProtocol: "hysteria2",
				wantChainTarget:   "198.51.100.22:28443",
				wantAccessTags:    []string{"hk", "vip"},
				wantRemark:        "Mihomo Chain",
			},
			{
				tag:             "snell-default",
				wantContainer:   contracts.ContainerSnell,
				wantProtocol:    contracts.ProtocolSnell,
				wantTransport:   contracts.TransportTCP,
				wantSecurity:    contracts.SecurityNone,
				wantInboundType: contracts.InboundTypeDirect,
				wantAccessTags:  []string{"snell-vip"},
				wantRemark:      "Matrix Snell",
			},
			{
				tag:             "hysteria-default",
				wantContainer:   contracts.ContainerHysteria,
				wantProtocol:    contracts.ProtocolHysteria2,
				wantTransport:   contracts.TransportQUIC,
				wantSecurity:    contracts.SecurityTLS,
				wantInboundType: contracts.InboundTypeDirect,
				wantAccessTags:  []string{"hy-vip"},
				wantRemark:      "Matrix Hy2",
			},
			{
				tag:               "sb-tuic",
				wantContainer:     containerSingbox,
				wantProtocol:      contracts.ProtocolTUIC,
				wantTransport:     contracts.TransportQUIC,
				wantSecurity:      contracts.SecurityTLS,
				wantInboundType:   contracts.InboundTypeChain,
				wantChainProtocol: "trojan",
				wantChainTarget:   "198.51.100.88:443",
				wantAccessTags:    []string{"sg"},
				wantRemark:        "SingBox Exit",
			},
		}

		for _, tc := range cases {
			t.Run(tc.tag, func(t *testing.T) {
				rsp, err := srv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: tc.tag})
				require.NoError(t, err)
				require.Equal(t, int32(0), rsp.GetCode(), "msg=%s", rsp.GetMsg())
				assertNoRawSecretsLeak(t, rsp.GetData())

				var d inbound.Detail
				require.NoError(t, json.Unmarshal([]byte(rsp.GetData()), &d))
				assert.Equal(t, tc.wantContainer, d.Container)
				assert.Equal(t, tc.tag, d.Tag)
				assert.Equal(t, tc.wantProtocol, d.Protocol)
				assert.NotZero(t, d.Port)
				assert.Equal(t, "127.0.0.1", d.ListenAddr)
				assert.Equal(t, tc.wantTransport, d.Transport)
				assert.Equal(t, tc.wantSecurity, d.Security)
				assert.Equal(t, tc.wantInboundType, d.InboundType)
				assert.Equal(t, tc.wantChainProtocol, d.ChainProtocol)
				assert.Equal(t, tc.wantChainTarget, d.ChainTarget)
				assert.Equal(t, tc.wantAccessTags, d.AccessTags)
				assert.Equal(t, tc.wantRemark, d.Remark)
				assert.True(t, json.Valid(d.Native), "Native must be valid JSON: %s", string(d.Native))
			})
		}
	})

	t.Run("missing tag returns Code 901", func(t *testing.T) {
		rsp, err := srv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: "does-not-exist"})
		require.NoError(t, err)
		assert.Equal(t, int32(901), rsp.GetCode())
		assert.Contains(t, rsp.GetMsg(), "does-not-exist")
		assert.Empty(t, rsp.GetData())
	})

	t.Run("empty tag returns deterministic sorted JSON array across all 5 containers", func(t *testing.T) {
		for _, tagInput := range []string{"", "   "} {
			rsp, err := srv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: tagInput})
			require.NoError(t, err)
			require.Equal(t, int32(0), rsp.GetCode(), "msg=%s", rsp.GetMsg())
			assertNoRawSecretsLeak(t, rsp.GetData())

			var list []inbound.Detail
			require.NoError(t, json.Unmarshal([]byte(rsp.GetData()), &list))
			gotOrder := make([]string, 0, len(list))
			for _, d := range list {
				gotOrder = append(gotOrder, string(d.Container)+":"+d.Tag)
				assert.True(t, json.Valid(d.Native), "Native invalid for %s:%s", d.Container, d.Tag)
			}
			wantOrder := []string{
				"hysteria:hysteria-default",
				"mihomo:mh-anytls",
				"mihomo:mh-chain-ss",
				"mihomo:mh-hy2",
				"mihomo:mh-tuic",
				"mihomo:mh-vless-ws",
				"singbox:sb-tuic",
				"snell:snell-default",
				"xray:xray-chain-vless",
				"xray:xray-ss",
				"xray:xray-vless-reality",
				"xray:xray-vmess-ws",
			}
			assert.True(t, slices.Equal(gotOrder, wantOrder), "got order=%v, want %v", gotOrder, wantOrder)
		}
	})

	t.Run("nil containerMgr returns Code 901 and empty ContainerMgr returns []", func(t *testing.T) {
		nilSrv := &EndNodeServer{}
		rspNil, err := nilSrv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: "any"})
		require.NoError(t, err)
		assert.Equal(t, int32(901), rspNil.GetCode())
		assert.Contains(t, rspNil.GetMsg(), "container manager not initialized")

		emptyMgr := container.NewContainerMgr(nil, container.BuildOptions{})
		emptySrv := &EndNodeServer{containerMgr: emptyMgr}
		rspEmpty, err := emptySrv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: ""})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rspEmpty.GetCode())
		assert.Equal(t, "[]", strings.TrimSpace(rspEmpty.GetData()))
	})

	t.Run("ErrInboundToNativeNotImplemented propagates for both tag lookup and list", func(t *testing.T) {
		unimplMgr := container.NewContainerMgr(nil, container.BuildOptions{})
		unimplMgr.SetForTest("singbox", &mockSingboxContainer{
			kind: "singbox",
			inbounds: map[string]inbound.Inbound{
				"unimpl-inb": inbound.NewDefaultInbound("unimpl-inb", contracts.ProtocolTUIC, 20444),
			},
		})
		unimplSrv := &EndNodeServer{containerMgr: unimplMgr}

		rspTag, err := unimplSrv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: "unimpl-inb"})
		require.NoError(t, err)
		assert.Equal(t, int32(901), rspTag.GetCode())
		assert.Contains(t, rspTag.GetMsg(), inbound.ErrInboundToNativeNotImplemented.Error())

		rspList, err := unimplSrv.GetInbound(context.Background(), &proto.GetInboundReq{Tag: ""})
		require.NoError(t, err)
		assert.Equal(t, int32(902), rspList.GetCode())
		assert.Contains(t, rspList.GetMsg(), inbound.ErrInboundToNativeNotImplemented.Error())
	})
}

type trackingDeleteTagContainer struct {
	captureContainer
	deletedTags []string
	deleteErr   error
	tagUpdates  []string
	tagErr      error
}

func (c *trackingDeleteTagContainer) RemoveInboundConfig(tag string) error {
	c.deletedTags = append(c.deletedTags, tag)
	return c.deleteErr
}

func (c *trackingDeleteTagContainer) SetInboundAccessTags(tag string, tags []string) error {
	c.tagUpdates = append(c.tagUpdates, tag+":"+strings.Join(tags, ","))
	return c.tagErr
}

func TestDeleteInboundByName_NormalizationAndEmptyRejection(t *testing.T) {
	xray := &trackingDeleteTagContainer{captureContainer: captureContainer{kind: contracts.ContainerXray}}
	hysteria := &trackingDeleteTagContainer{captureContainer: captureContainer{kind: contracts.ContainerHysteria}}
	snell := &captureContainer{kind: contracts.ContainerSnell}

	mgr := container.NewContainerMgr(nil, container.BuildOptions{})
	mgr.SetForTest(contracts.ContainerXray, xray)
	mgr.SetForTest(contracts.ContainerHysteria, hysteria)
	mgr.SetForTest(contracts.ContainerSnell, snell)
	srv := &EndNodeServer{containerMgr: mgr}

	// Empty / whitespace-only container MUST be rejected with 601 and never default to xray.
	for _, rawCT := range []string{"", "   "} {
		rsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
			Container: rawCT,
			Name:      "some-tag",
		})
		require.NoError(t, err)
		assert.Equal(t, int32(601), rsp.GetCode(), "empty container %q must return 601", rawCT)
		assert.Contains(t, rsp.GetMsg(), "container is required")
		assert.Empty(t, xray.deletedTags, "empty container %q must not fall back to xray", rawCT)
	}

	// Missing name rejected with 601.
	rspNoName, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: "xray",
		Name:      "",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), rspNoName.GetCode())
	assert.Contains(t, rspNoName.GetMsg(), "name is required")

	// Normalized aliases ("hysteria2", " HYSTERIA ", " XRAY ") route to the canonical container.
	for _, tc := range []struct {
		rawCT string
		name  string
		want  *trackingDeleteTagContainer
	}{
		{"hysteria2", "hysteria-default", hysteria},
		{" HYSTERIA ", "hysteria-default", hysteria},
		{" XRAY ", "vless-1", xray},
	} {
		rsp, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
			Container: tc.rawCT,
			Name:      tc.name,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), rsp.GetCode(), "container %q failed: %s", tc.rawCT, rsp.GetMsg())
	}
	assert.Equal(t, []string{"hysteria-default", "hysteria-default"}, hysteria.deletedTags)
	assert.Equal(t, []string{"vless-1"}, xray.deletedTags)

	// Container RemoveInboundConfig failure returns 601 with "delete inbound failed".
	hysteria.deleteErr = errors.New("not found")
	rspErr, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: "hysteria2",
		Name:      "missing",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), rspErr.GetCode())
	assert.Contains(t, rspErr.GetMsg(), "delete inbound failed")

	// Unknown container returns 601.
	rspUnknown, err := srv.DeleteInboundByName(context.Background(), &proto.DeleteInboundByNameReq{
		Container: "bogus",
		Name:      "x",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), rspUnknown.GetCode())
	assert.Contains(t, rspUnknown.GetMsg(), "not found")

	// SetInboundAccessTags preserves 600 vs 601 and normalizes container aliases.
	rspTagOK, err := srv.SetInboundAccessTags(context.Background(), &proto.SetInboundAccessTagsReq{
		Container:  "  HYSTERIA2 ",
		Name:       "hysteria-default",
		AccessTags: []string{"vip"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rspTagOK.GetCode(), "msg=%s", rspTagOK.GetMsg())
	assert.Equal(t, []string{"hysteria-default:vip"}, hysteria.tagUpdates)

	rspUnsupported, err := srv.SetInboundAccessTags(context.Background(), &proto.SetInboundAccessTagsReq{
		Container:  "snell",
		Name:       "snell-default",
		AccessTags: []string{"vip"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(600), rspUnsupported.GetCode())

	hysteria.tagErr = errors.New("store error")
	rspTagErr, err := srv.SetInboundAccessTags(context.Background(), &proto.SetInboundAccessTagsReq{
		Container:  "hysteria",
		Name:       "hysteria-default",
		AccessTags: []string{"vip"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(601), rspTagErr.GetCode())
	assert.Contains(t, rspTagErr.GetMsg(), "set inbound access tags failed")

	// getContainerByType normalizes whitespace/case/aliases while preserving "" -> xray.
	gotHy, err := srv.getContainerByType(" HYSTERIA2 ")
	require.NoError(t, err)
	assert.Same(t, hysteria, gotHy)
	gotDefault, err := srv.getContainerByType("   ")
	require.NoError(t, err)
	assert.Same(t, xray, gotDefault)
}

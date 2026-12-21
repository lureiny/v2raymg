package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman/command"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const testChainVLESSURI = "vless://11111111-1111-4111-8111-111111111111@hk.example.com:443?security=tls&type=ws&path=%2Fws#HK-Node"

// memNodeGroupsStore is an in-memory NodeGroupsStore for testing group isolation.
type memNodeGroupsStore struct {
	mu     sync.Mutex
	groups []string
}

func (m *memNodeGroupsStore) List() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.groups), nil
}

func (m *memNodeGroupsStore) Set(groups []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.groups = slices.Clone(groups)
	return nil
}

// chainTestHarness bundles an in-process fake xray HandlerService gRPC server,
// an injectable routing CLI recorder, a SQLite StoreManager, and a real
// DefaultForwardManager (acting as both relay manager and PortClaimer).
type chainTestHarness struct {
	command.UnimplementedHandlerServiceServer

	grpcAddr string
	grpcSrv  *grpc.Server
	storeMgr *store.StoreManager
	fm       forward.ForwardManager
	userMgr  *usermanager.UserManager

	mu                sync.Mutex
	events            []string
	grpcInbounds      map[string]*proxyman.InboundHandlerConfig
	cliOutbounds      map[string]json.RawMessage
	cliRules          map[string]string
	failAddInbErr     error
	addInbErrKeepLive bool
	failRemoveInbErr  error
	failListInbErr    error
	failCLI           func(subcmd string, args []string, stdin []byte) error
}

func newChainTestHarness(t *testing.T, withUserMgr bool) *chainTestHarness {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	dbPath := filepath.Join(t.TempDir(), "chain_test.db")
	storeMgr, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort:   36000,
		MaxPort:   36999,
		UseRandom: true,
	})
	require.NoError(t, err)

	h := &chainTestHarness{
		grpcAddr:     ln.Addr().String(),
		grpcSrv:      grpc.NewServer(),
		storeMgr:     storeMgr,
		fm:           fm,
		grpcInbounds: make(map[string]*proxyman.InboundHandlerConfig),
		cliOutbounds: make(map[string]json.RawMessage),
		cliRules:     make(map[string]string),
	}

	if withUserMgr {
		um, umErr := usermanager.NewUserManagerWithStore(fm, storeMgr, "local-node")
		require.NoError(t, umErr)
		ngs := &memNodeGroupsStore{}
		um.EnableClusterSync("default", ngs)
		require.NoError(t, um.SetNodeGroups([]string{"vip"}))
		h.userMgr = um
	}

	command.RegisterHandlerServiceServer(h.grpcSrv, h)
	go func() {
		_ = h.grpcSrv.Serve(ln)
	}()

	t.Cleanup(func() {
		h.grpcSrv.Stop()
		_ = h.fm.Close()
		_ = h.storeMgr.Close()
	})

	return h
}

func (h *chainTestHarness) AddInbound(ctx context.Context, req *command.AddInboundRequest) (*command.AddInboundResponse, error) {
	if req.GetInbound() == nil {
		return nil, fmt.Errorf("nil inbound")
	}
	tag := req.GetInbound().GetTag()

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failAddInbErr != nil {
		if h.addInbErrKeepLive {
			h.grpcInbounds[tag] = req.GetInbound()
		}
		return nil, h.failAddInbErr
	}
	if _, exists := h.grpcInbounds[tag]; exists {
		return nil, fmt.Errorf("existing tag found: %s", tag)
	}
	h.events = append(h.events, "grpc:AddInbound:"+tag)
	h.grpcInbounds[tag] = req.GetInbound()
	return &command.AddInboundResponse{}, nil
}

func (h *chainTestHarness) RemoveInbound(ctx context.Context, req *command.RemoveInboundRequest) (*command.RemoveInboundResponse, error) {
	tag := req.GetTag()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, "grpc:RemoveInbound:"+tag)
	if h.failRemoveInbErr != nil {
		return nil, h.failRemoveInbErr
	}
	delete(h.grpcInbounds, tag)
	return &command.RemoveInboundResponse{}, nil
}

func (h *chainTestHarness) AlterInbound(ctx context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, "grpc:AlterInbound:"+req.GetTag())
	return &command.AlterInboundResponse{}, nil
}

func (h *chainTestHarness) ListInbounds(ctx context.Context, req *command.ListInboundsRequest) (*command.ListInboundsResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failListInbErr != nil {
		return nil, h.failListInbErr
	}
	out := make([]*proxyman.InboundHandlerConfig, 0, len(h.grpcInbounds))
	for _, inb := range h.grpcInbounds {
		out = append(out, inb)
	}
	return &command.ListInboundsResponse{Inbounds: out}, nil
}

func (h *chainTestHarness) cliRunner() cliRunner {
	return func(ctx context.Context, binaryPath string, args []string, stdin []byte) ([]byte, error) {
		if len(args) < 2 || args[0] != "api" {
			return nil, fmt.Errorf("unexpected cli args: %v", args)
		}
		subcmd := args[1]

		h.mu.Lock()
		failFn := h.failCLI
		h.mu.Unlock()
		if failFn != nil {
			if err := failFn(subcmd, args, stdin); err != nil {
				return []byte("mock error"), err
			}
		}

		h.mu.Lock()
		defer h.mu.Unlock()

		switch subcmd {
		case "rmrules":
			rTag := args[len(args)-1]
			h.events = append(h.events, "cli:rmrules:"+rTag)
			delete(h.cliRules, rTag)
		case "rmo":
			outTag := args[len(args)-1]
			h.events = append(h.events, "cli:rmo:"+outTag)
			delete(h.cliOutbounds, outTag)
		case "ado":
			var payload struct {
				Outbounds []json.RawMessage `json:"outbounds"`
			}
			if err := json.Unmarshal(stdin, &payload); err != nil || len(payload.Outbounds) != 1 {
				return nil, fmt.Errorf("invalid ado stdin: %v", err)
			}
			var meta struct {
				Tag string `json:"tag"`
			}
			if err := json.Unmarshal(payload.Outbounds[0], &meta); err != nil {
				return nil, err
			}
			h.events = append(h.events, "cli:ado:"+meta.Tag)
			h.cliOutbounds[meta.Tag] = payload.Outbounds[0]
		case "adrules":
			var payload struct {
				Routing struct {
					Rules []struct {
						RuleTag     string   `json:"ruleTag"`
						InboundTag  []string `json:"inboundTag"`
						OutboundTag string   `json:"outboundTag"`
					} `json:"rules"`
				} `json:"routing"`
			}
			if err := json.Unmarshal(stdin, &payload); err != nil || len(payload.Routing.Rules) != 1 {
				return nil, fmt.Errorf("invalid adrules stdin: %v", err)
			}
			r := payload.Routing.Rules[0]
			h.events = append(h.events, fmt.Sprintf("cli:adrules:%s:%s->%s", r.RuleTag, strings.Join(r.InboundTag, ","), r.OutboundTag))
			h.cliRules[r.RuleTag] = r.OutboundTag
		default:
			return nil, fmt.Errorf("unsupported subcmd %s", subcmd)
		}
		return []byte("ok"), nil
	}
}

func (h *chainTestHarness) snapshotEvents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

func (h *chainTestHarness) clearEvents() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = nil
}

func (h *chainTestHarness) newExecutor(t *testing.T, binaryPath, configPath string) *Executor {
	t.Helper()
	if binaryPath == "" {
		binaryPath = "/nonexistent/xray"
	}
	if configPath == "" {
		configPath = filepath.Join(t.TempDir(), "xray.json")
	}
	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:        binaryPath,
		ConfigFilePath:    configPath,
		ContainerType:     container.ContainerXray,
		GRPCAPIAddress:    h.grpcAddr,
		PortClaimer:       h.fm,
		StoreMgr:          h.storeMgr,
		UserManager:       h.userMgr,
		ReconcileInterval: 0,
	})
	require.NoError(t, err)
	exec.routingRunner = h.cliRunner()
	t.Cleanup(func() {
		exec.Close()
	})
	return exec
}

func mustXrayInbound(t *testing.T, exec *Executor, tag string) *XrayInbound {
	t.Helper()
	inb, err := exec.GetInboundConfig(tag)
	require.NoError(t, err, "expected inbound %q to exist", tag)
	xi, ok := inb.(*XrayInbound)
	require.True(t, ok, "expected *XrayInbound for %q", tag)
	return xi
}

func assertNoInbound(t *testing.T, exec *Executor, tag string) {
	t.Helper()
	_, err := exec.GetInboundConfig(tag)
	assert.Error(t, err, "expected inbound %q not to exist", tag)
}

func TestEnsureConfig_RoutingServiceAndWarnings(t *testing.T) {
	t.Run("creates fresh config containing RoutingService", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		cfgPath := filepath.Join(t.TempDir(), "fresh.json")
		exec := h.newExecutor(t, "", cfgPath)

		require.NoError(t, exec.EnsureConfig())
		generatedPath := exec.ConfigFile()
		t.Cleanup(func() { _ = os.Remove(generatedPath) })
		data, err := os.ReadFile(generatedPath)
		require.NoError(t, err)

		var cfg map[string]any
		require.NoError(t, json.Unmarshal(data, &cfg))
		apiMap := cfg["api"].(map[string]any)
		services := apiMap["services"].([]any)
		assert.Contains(t, services, "RoutingService")
		assert.Contains(t, services, "HandlerService")
	})

	t.Run("patches missing RoutingService into existing config cleanly", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		cfgPath := filepath.Join(t.TempDir(), "existing.json")
		existing := `{
  "api": {
    "tag": "api",
    "services": ["HandlerService", "LoggerService", "StatsService"]
  },
  "outbounds": [
    {"tag": "proxy-first", "protocol": "socks"},
    {"tag": "direct", "protocol": "freedom"}
  ],
  "routing": {
    "rules": [
      {"type": "field", "network": "tcp,udp", "outboundTag": "proxy-first"}
    ]
  }
}`
		require.NoError(t, os.WriteFile(cfgPath, []byte(existing), 0644))

		exec := h.newExecutor(t, "", cfgPath)
		require.NoError(t, exec.EnsureConfig())

		data, err := os.ReadFile(cfgPath)
		require.NoError(t, err)

		var cfg map[string]any
		require.NoError(t, json.Unmarshal(data, &cfg))
		apiMap := cfg["api"].(map[string]any)
		assert.Equal(t, "api", apiMap["tag"])
		assert.ElementsMatch(t,
			[]any{"HandlerService", "LoggerService", "StatsService", "RoutingService"},
			apiMap["services"].([]any),
		)

		// Existing outbounds & rules stay preserved.
		outbounds := cfg["outbounds"].([]any)
		require.Len(t, outbounds, 2)
		assert.Equal(t, "proxy-first", outbounds[0].(map[string]any)["tag"])
	})
}

func TestChainCapable_InterfaceAndValidation(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")

	var cc container.ChainCapable = exec
	var tagUpdater container.InboundGroupUpdater = exec
	var metaProvider container.InboundMetaProvider = exec
	assert.True(t, cc.SupportsChainOutbound())
	_ = tagUpdater
	_ = metaProvider

	validURIs := []string{
		testChainVLESSURI,
		"trojan://supersecret@trojan.example.com:443?sni=trojan.example.com#TR",
		"ss://YWVzLTI1Ni1nY206c3VwZXJzZWNyZXQ@ss.example.com:8388#SS",
		"socks5://user:pass@socks.example.com:1080#S5",
		"http://user:pass@http.example.com:8080#HTTP",
	}
	for _, uri := range validURIs {
		assert.NoError(t, exec.ValidateChainURI(uri), "expected valid URI: %s", uri)
	}

	// Unsupported xray protocols suggest mihomo and never leak credentials.
	err := exec.ValidateChainURI("hy2://secret-hy2-token@hy2.example.com:443#HY2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.NotContains(t, err.Error(), "secret-hy2-token")

	err = exec.ValidateChainURI("tuic://11111111-1111-4111-8111-111111111111:tuicpass@tuic.example.com:443#TUIC")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.NotContains(t, err.Error(), "tuicpass")

	err = exec.ValidateChainURI("ss://YWVzLTI1Ni1nY206c3VwZXJzZWNyZXQ@ss.example.com:8388?plugin=obfs-local%3Bobfs%3Dhttp#SSPlugin")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.NotContains(t, err.Error(), "supersecret")

	// Xray 26.2.6 removed allowInsecure, network=http (h2), and security=xtls.
	err = exec.ValidateChainURI("vless://11111111-1111-4111-8111-111111111111@hk.example.com:443?security=tls&insecure=1#Insec")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.NotContains(t, err.Error(), "11111111-1111-4111-8111-111111111111")

	err = exec.ValidateChainURI("trojan://secret-h2@hk.example.com:443?security=tls&type=h2&path=%2Fh2#H2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.Contains(t, err.Error(), "xhttp")
	assert.NotContains(t, err.Error(), "secret-h2")

	err = exec.ValidateChainURI("vless://22222222-2222-4222-8222-222222222222@hk.example.com:443?security=xtls#XTLS")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mihomo")
	assert.NotContains(t, err.Error(), "22222222-2222-4222-8222-222222222222")
}

func TestFastAddInbound_ListenDefaultAndChainValidation(t *testing.T) {
	t.Run("direct defaults listen to 127.0.0.1 and allows 0.0.0.0 override", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		require.NoError(t, exec.FastAddInbound("direct-def", map[string]any{
			"protocol": "vmess",
			"security": "none",
		}))
		inDef := mustXrayInbound(t, exec, "direct-def")
		assert.Equal(t, "127.0.0.1", inDef.ListenAddr())
		assert.Equal(t, contracts.InboundTypeDirect, inDef.GetInboundType())

		require.NoError(t, exec.FastAddInbound("direct-pub", map[string]any{
			"protocol": "vmess",
			"security": "none",
			"listen":   "0.0.0.0",
			"port":     int32(36588),
		}))
		inPub := mustXrayInbound(t, exec, "direct-pub")
		assert.Equal(t, "0.0.0.0", inPub.ListenAddr())
		assert.Equal(t, uint32(36588), inPub.Port(), "int32 port from RPC FastAddInboundReq must be honored")
	})

	t.Run("chain validation rejects non-127.0.0.1 listen, invalid tag, mismatched fields", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		// Reject reserved __ prefix tag.
		err := exec.FastAddInbound("__chain_bad", map[string]any{
			"protocol": "vmess",
			"security": "none",
		})
		require.Error(t, err)

		// Reject explicit non-127.0.0.1 listen on chain inbound.
		err = exec.FastAddInbound("chain-pub", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
			"listen":       "0.0.0.0",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "127.0.0.1")

		// Reject explicit non-127.0.0.1 listen_addr on chain inbound.
		err = exec.FastAddInbound("chain-pub-addr", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
			"listen_addr":  "0.0.0.0",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "127.0.0.1")

		// Reject direct inbound with non-empty chain_uri.
		err = exec.FastAddInbound("direct-with-uri", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "direct",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)

		// Reject chain inbound with empty chain_uri.
		err = exec.FastAddInbound("chain-no-uri", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "chain",
		})
		require.Error(t, err)

		// Reject invalid groups.
		err = exec.FastAddInbound("bad-tags", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"groups":       []string{"bad:tag"},
			"inbound_type": "direct",
		})
		require.Error(t, err)

		// No CLI calls were made on validation failures.
		assert.Empty(t, h.snapshotEvents())
	})

	t.Run("chain defaults remark from URI fragment, forces sniffing routeOnly=true, and duplicate add does not touch live routing", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		require.NoError(t, exec.FastAddInbound("ch-sniff", map[string]any{
			"protocol":         "vmess",
			"security":         "none",
			"inbound_type":     "chain",
			"chain_uri":        testChainVLESSURI,
			"groups":           []string{"vip", "hk", "vip"},
			"sniffing_enabled": true,
		}))

		xi := mustXrayInbound(t, exec, "ch-sniff")
		assert.Equal(t, "127.0.0.1", xi.ListenAddr())
		assert.Equal(t, contracts.InboundTypeChain, xi.GetInboundType())
		assert.Equal(t, "HK-Node", xi.GetRemark())
		assert.Equal(t, []string{"hk", "vip"}, xi.GetGroups())

		var native map[string]any
		require.NoError(t, json.Unmarshal(xi.nativeJSON, &native))
		assert.Equal(t, "127.0.0.1", native["listen"])
		sniffing, ok := native["sniffing"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, sniffing["enabled"])
		assert.Equal(t, true, sniffing["routeOnly"])

		// Duplicate FastAddInbound on existing tag fails before running cleanup CLI commands.
		h.clearEvents()
		err := exec.FastAddInbound("ch-sniff", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)
		assert.Empty(t, h.snapshotEvents())
	})
}

func TestFastAddInbound_ChainZeroLeakOrderAndRollbacks(t *testing.T) {
	t.Run("strict zero-leak add sequence and metadata persistence", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("ch1", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36501,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
			"groups":       []string{"vip", "asia"},
			"remark":       "CustomRemark",
		})
		require.NoError(t, err)

		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch1",
			"cli:rmo:__out__:chain-ch1",
			"cli:ado:__out__:chain-ch1",
			"cli:adrules:__chain_rule__:ch1:ch1->__out__:chain-ch1",
			"grpc:AddInbound:ch1",
		}, h.snapshotEvents())

		rec, err := h.storeMgr.InboundStore().Get("ch1")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "chain", rec.InboundType)
		assert.Equal(t, []string{"asia", "vip"}, rec.Groups)
		assert.Equal(t, "chain-ch1", rec.OutboundTag)
		assert.Empty(t, rec.ChainOutboundURI)
		assert.Empty(t, rec.ChainRefJSON)
		assert.Equal(t, "CustomRemark", rec.Remark)

		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch1")
		require.NoError(t, obErr)
		require.NotNil(t, obRec)
		assert.Equal(t, testChainVLESSURI, obRec.URI)
		assert.Equal(t, "CustomRemark", obRec.Remark)
		assert.Equal(t, contracts.OutboundManagedByChainInbound, obRec.ManagedBy)

		meta, ok := exec.GetInboundMeta("ch1")
		require.True(t, ok)
		assert.Equal(t, "chain-ch1", meta.OutboundTag)
		assert.Equal(t, testChainVLESSURI, meta.ChainOutboundURI)
	})

	t.Run("AddRule failure rolls back RemoveOutbound and releases port", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		h.mu.Lock()
		h.failCLI = func(subcmd string, args []string, stdin []byte) error {
			if subcmd == "adrules" {
				return errors.New("boom adrules")
			}
			return nil
		}
		h.mu.Unlock()
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("ch-rb1", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36502,
			"inbound_type": "chain",
			"chain_uri":    "trojan://very-secret-pwd@tr.example.com:443#TR",
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "very-secret-pwd")

		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch-rb1",
			"cli:rmo:__out__:chain-ch-rb1",
			"cli:ado:__out__:chain-ch-rb1",
			"cli:rmo:__out__:chain-ch-rb1",
		}, h.snapshotEvents())
		assertNoInbound(t, exec, "ch-rb1")
		_, hasOb := exec.GetOutbound("chain-ch-rb1")
		assert.False(t, hasOb)
		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch-rb1")
		require.NoError(t, obErr)
		assert.Nil(t, obRec)
		rec, getErr := h.storeMgr.InboundStore().Get("ch-rb1")
		require.NoError(t, getErr)
		assert.Nil(t, rec)

		// Port 36502 must be freed back to PortClaimer.
		require.NoError(t, h.fm.AllocateSpecificPort(36502))
		h.fm.ReleasePort(36502)
	})

	t.Run("grpc AddInbound failure rolls back RemoveRule + RemoveOutbound + port", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		h.mu.Lock()
		h.failAddInbErr = errors.New("grpc add failed")
		h.mu.Unlock()
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("ch-rb2", map[string]any{
			"protocol":     "vless",
			"security":     "tls",
			"self_signed":  true,
			"port":         36503,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)

		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch-rb2",
			"cli:rmo:__out__:chain-ch-rb2",
			"cli:ado:__out__:chain-ch-rb2",
			"cli:adrules:__chain_rule__:ch-rb2:ch-rb2->__out__:chain-ch-rb2",
			"cli:rmrules:__chain_rule__:ch-rb2",
			"cli:rmo:__out__:chain-ch-rb2",
		}, h.snapshotEvents())
		assertNoInbound(t, exec, "ch-rb2")
		_, hasOb := exec.GetOutbound("chain-ch-rb2")
		assert.False(t, hasOb)
		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch-rb2")
		require.NoError(t, obErr)
		assert.Nil(t, obRec)

		// Port 36503 must be freed.
		require.NoError(t, h.fm.AllocateSpecificPort(36503))
		h.fm.ReleasePort(36503)
	})

	t.Run("store Save failure rolls back grpc AddInbound + RemoveRule + RemoveOutbound + port", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		// Inject SQLite trigger so INSERT into inbounds fails cleanly.
		_, sqlErr := h.storeMgr.DB().DB().Exec(`CREATE TRIGGER fail_inbound_insert BEFORE INSERT ON inbounds BEGIN SELECT RAISE(ABORT, 'disk full'); END;`)
		require.NoError(t, sqlErr)

		err := exec.FastAddInbound("ch-rb3", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36504,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)

		assert.Equal(t, []string{
			"cli:rmrules:__chain_rule__:ch-rb3",
			"cli:rmo:__out__:chain-ch-rb3",
			"cli:ado:__out__:chain-ch-rb3",
			"cli:adrules:__chain_rule__:ch-rb3:ch-rb3->__out__:chain-ch-rb3",
			"grpc:AddInbound:ch-rb3",
			"grpc:RemoveInbound:ch-rb3",
			"cli:rmrules:__chain_rule__:ch-rb3",
			"cli:rmo:__out__:chain-ch-rb3",
		}, h.snapshotEvents())
		assertNoInbound(t, exec, "ch-rb3")
		_, hasOb := exec.GetOutbound("chain-ch-rb3")
		assert.False(t, hasOb)
		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch-rb3")
		require.NoError(t, obErr)
		assert.Nil(t, obRec)

		require.NoError(t, h.fm.AllocateSpecificPort(36504))
		h.fm.ReleasePort(36504)
	})
}

func TestRemoveInboundConfig_ChainCleanupOrder(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := h.newExecutor(t, "", "")

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))

	require.NoError(t, exec.FastAddInbound("ch-del", map[string]any{
		"protocol":     "vless",
		"security":     "tls",
		"self_signed":  true,
		"port":         36505,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"groups":       []string{"vip"},
	}))

	xi := mustXrayInbound(t, exec, "ch-del")
	require.Len(t, xi.tempCertFiles, 2)
	certPath := xi.tempCertFiles[0]
	keyPath := xi.tempCertFiles[1]
	_, certErr := os.Stat(certPath)
	require.NoError(t, certErr)

	// Reconcile so alice holds an active forward port bound to ch-del.
	exec.reconcileUsers()
	require.Len(t, h.fm.GetAllRules(), 1)

	h.clearEvents()
	require.NoError(t, exec.RemoveInboundConfig("ch-del"))

	assert.Equal(t, []string{
		"grpc:RemoveInbound:ch-del",
		"cli:rmrules:__chain_rule__:ch-del",
	}, h.snapshotEvents())

	// Unified Stage 2 chain inbound keeps its __out__:chain-<tag> outbound alive on RemoveInboundConfig.
	_, ok := exec.GetOutbound("chain-ch-del")
	assert.True(t, ok, "RemoveInboundConfig must leave unified outbound intact")
	h.mu.Lock()
	_, hasOut := h.cliOutbounds["__out__:chain-ch-del"]
	h.mu.Unlock()
	assert.True(t, hasOut, "RemoveInboundConfig must leave live outbound intact")

	// Store record, memory map, forward rules, temp cert files, and port claim must all be cleaned.
	rec, err := h.storeMgr.InboundStore().Get("ch-del")
	require.NoError(t, err)
	assert.Nil(t, rec)
	assertNoInbound(t, exec, "ch-del")
	assert.Empty(t, h.fm.GetAllRules())
	assert.True(t, os.IsNotExist(statErr(certPath)))
	assert.True(t, os.IsNotExist(statErr(keyPath)))

	require.NoError(t, h.fm.AllocateSpecificPort(36505))
	h.fm.ReleasePort(36505)
}

func TestRestore_Restart_And_AddInboundNativePreservesMeta(t *testing.T) {
	t.Run("AddInboundNative preserves existing store InboundMeta and Restore replays chain in order", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec1 := h.newExecutor(t, "", "")

		// Persist one direct and one TLS self-signed chain inbound.
		require.NoError(t, exec1.FastAddInbound("a-chain", map[string]any{
			"protocol":     "vless",
			"security":     "tls",
			"self_signed":  true,
			"port":         36506,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
			"groups":       []string{"vip"},
			"remark":       "SG",
		}))
		require.NoError(t, exec1.FastAddInbound("b-direct", map[string]any{
			"protocol": "vmess",
			"security": "none",
			"port":     36507,
			"groups":   []string{"basic"},
		}))

		// Simulate AddInboundNative called against existing tag in store (preserving chain meta).
		native := mustXrayInbound(t, exec1, "a-chain").nativeJSON
		h.mu.Lock()
		delete(h.grpcInbounds, "a-chain")
		h.mu.Unlock()
		require.NoError(t, exec1.AddInboundNative(native))
		metaAfterNative, ok := exec1.GetInboundMeta("a-chain")
		require.True(t, ok)
		assert.Equal(t, contracts.InboundTypeChain, metaAfterNative.InboundType)
		assert.Equal(t, []string{"vip"}, metaAfterNative.Groups)
		assert.Equal(t, "chain-a-chain", metaAfterNative.OutboundTag)
		assert.Equal(t, testChainVLESSURI, metaAfterNative.ChainOutboundURI)
		assert.Equal(t, "SG", metaAfterNative.Remark)

		// Now simulate fresh process Restore on a brand-new harness gRPC state & Executor sharing the DB.
		h.mu.Lock()
		h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
		h.cliOutbounds = make(map[string]json.RawMessage)
		h.cliRules = make(map[string]string)
		h.events = nil
		h.mu.Unlock()
		// Release ports from fm as if fresh process restarted.
		h.fm.ReleasePort(36506)
		h.fm.ReleasePort(36507)

		exec2 := h.newExecutor(t, "", "")
		require.NoError(t, exec2.Restore(context.Background()))

		assert.Equal(t, []string{
			"cli:ado:__out__:chain-a-chain",
			"cli:rmrules:__chain_rule__:a-chain",
			"cli:adrules:__chain_rule__:a-chain:a-chain->__out__:chain-a-chain",
			"grpc:AddInbound:a-chain",
			"grpc:AddInbound:b-direct",
		}, h.snapshotEvents())

		meta, ok := exec2.GetInboundMeta("a-chain")
		require.True(t, ok)
		assert.Equal(t, contracts.InboundTypeChain, meta.InboundType)
		assert.Equal(t, []string{"vip"}, meta.Groups)
		assert.Equal(t, "chain-a-chain", meta.OutboundTag)
		assert.Equal(t, testChainVLESSURI, meta.ChainOutboundURI)
		assert.Equal(t, "SG", meta.Remark)
		// Returned Groups slice must be a clone.
		meta.Groups[0] = "mutated"
		metaCheck, _ := exec2.GetInboundMeta("a-chain")
		assert.Equal(t, []string{"vip"}, metaCheck.Groups)

		// Calling Restore again replaces existing temp cert files cleanly without port conflict.
		oldCertFiles := slices.Clone(mustXrayInbound(t, exec2, "a-chain").tempCertFiles)
		require.Len(t, oldCertFiles, 2)
		h.mu.Lock()
		delete(h.grpcInbounds, "a-chain")
		delete(h.grpcInbounds, "b-direct")
		h.mu.Unlock()
		require.NoError(t, exec2.Restore(context.Background()))
		for _, oldFile := range oldCertFiles {
			assert.True(t, os.IsNotExist(statErr(oldFile)))
		}
		newCertFiles := mustXrayInbound(t, exec2, "a-chain").tempCertFiles
		require.Len(t, newCertFiles, 2)
		assert.NotEqual(t, oldCertFiles, newCertFiles)
	})

	t.Run("Executor.Restart triggers Restore of persisted chain inbound", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		tmpDir := t.TempDir()
		scriptPath := filepath.Join(tmpDir, "fake-xray")
		require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo \"Xray 26.2.6\"\n  exit 0\nfi\nexec sleep 30\n"), 0755))
		cfgPath := filepath.Join(tmpDir, "xray.json")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), 0644))

		exec := h.newExecutor(t, scriptPath, cfgPath)
		require.NoError(t, exec.EnsureConfig())
		require.NoError(t, exec.FastAddInbound("ch-restart", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36508,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		// Start the dummy subprocess via embedded Runner so Start()'s stale-port SIGKILL
		// does not target our in-process fake gRPC test server.
		require.NoError(t, exec.Runner.Start())
		t.Cleanup(func() { _ = exec.Runner.Stop() })

		// Simulate xray process losing in-process state on restart.
		h.mu.Lock()
		h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
		h.cliOutbounds = make(map[string]json.RawMessage)
		h.cliRules = make(map[string]string)
		h.events = nil
		h.mu.Unlock()

		require.NoError(t, exec.Restart())
		assert.True(t, exec.IsRunning())
		assert.Equal(t, []string{
			"cli:ado:__out__:chain-ch-restart",
			"cli:rmrules:__chain_rule__:ch-restart",
			"cli:adrules:__chain_rule__:ch-restart:ch-restart->__out__:chain-ch-restart",
			"grpc:AddInbound:ch-restart",
		}, h.snapshotEvents())
	})
}

func TestSetInboundGroups_NoRestartImmediateReconcileAndRollback(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, h.userMgr.SetNodeGroups([]string{"vip", "basic"}))

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "basic", // in node.groups, blocked on groups=["vip"]
	}))
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "bob",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))

	require.NoError(t, exec.FastAddInbound("ch-tag", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36509,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"groups":       []string{"vip"},
	}))
	exec.reconcileUsers()

	xi := mustXrayInbound(t, exec, "ch-tag")
	assert.False(t, xi.hasAddedUser("alice"))
	assert.True(t, xi.hasAddedUser("bob"))
	require.Len(t, h.fm.GetAllRules(), 1)

	// Clear events so we can assert zero gRPC/CLI calls during group update.
	h.clearEvents()

	// Clear groups -> inherits node.groups; alice immediately gets bound.
	require.NoError(t, exec.SetInboundGroups("ch-tag", nil))
	assert.Empty(t, h.snapshotEvents(), "SetInboundGroups must not restart or mutate xray runtime")
	assert.Empty(t, xi.GetGroups())
	assert.True(t, xi.hasAddedUser("alice"))
	assert.True(t, xi.hasAddedUser("bob"))
	assert.Len(t, h.fm.GetAllRules(), 2)

	// Re-apply ["vip"] -> alice immediately revoked, bob remains.
	require.NoError(t, exec.SetInboundGroups("ch-tag", []string{"vip", "vip"}))
	assert.Empty(t, h.snapshotEvents())
	assert.Equal(t, []string{"vip"}, xi.GetGroups())
	assert.False(t, xi.hasAddedUser("alice"))
	assert.True(t, xi.hasAddedUser("bob"))
	assert.Len(t, h.fm.GetAllRules(), 1)

	// Store Save (INSERT OR REPLACE) error rollback preserves previous groups in memory.
	_, sqlErr := h.storeMgr.DB().DB().Exec(`CREATE TRIGGER fail_inbound_save BEFORE INSERT ON inbounds BEGIN SELECT RAISE(ABORT, 'disk full'); END;`)
	require.NoError(t, sqlErr)
	err := exec.SetInboundGroups("ch-tag", []string{"other"})
	require.Error(t, err)
	assert.Equal(t, []string{"vip"}, xi.GetGroups())
}

func TestGroupIsolation_UserEventsReconcileAndSubscription(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, h.userMgr.SetNodeGroups([]string{"vip", "basic"}))

	// Three inbounds:
	// - ch-vip: chain, groups=["vip"], remark="Tokyo"
	// - ch-noremark: chain, groups=["vip"], remark=""
	// - direct-open: direct, groups=[] (inherits node.groups)
	require.NoError(t, exec.FastAddInbound("ch-vip", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36510,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"groups":       []string{"vip"},
		"remark":       "Tokyo",
	}))
	require.NoError(t, exec.FastAddInbound("ch-noremark", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36511,
		"inbound_type": "chain",
		"chain_uri":    "vless://11111111-1111-4111-8111-111111111111@jp.example.com:443?security=tls",
		"groups":       []string{"vip"},
	}))
	require.NoError(t, exec.FastAddInbound("direct-open", map[string]any{
		"protocol": "vmess",
		"security": "none",
		"port":     36512,
	}))

	// 1. User in node group "basic" -> allowed on direct-open (node.groups), denied on ch-vip/ch-noremark (groups=["vip"]).
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_vip_notags",
		Password: "pass1",
		Role:     "user",
		Group:    "basic",
	}))
	// 2. User in group "other" -> denied on all inbounds.
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_basic_viptag",
		Password: "pass2",
		Role:     "user",
		Group:    "other",
	}))
	// 3. User in group "vip" -> allowed on all inbounds.
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_both",
		Password: "pass3",
		Role:     "user",
		Group:    "vip",
	}))

	for _, uname := range []string{"u_vip_notags", "u_basic_viptag", "u_both"} {
		u := h.userMgr.GetUserForSync(uname)
		require.NotNil(t, u)
		require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
			Type:     usermanager.UserEventAdd,
			Username: uname,
			User:     u,
		}))
	}

	chVIP := mustXrayInbound(t, exec, "ch-vip")
	chNoRem := mustXrayInbound(t, exec, "ch-noremark")
	directOpen := mustXrayInbound(t, exec, "direct-open")

	// "basic" allowed on direct-open, blocked on groups=["vip"]:
	assert.False(t, chVIP.hasAddedUser("u_vip_notags"))
	assert.False(t, chNoRem.hasAddedUser("u_vip_notags"))
	assert.True(t, directOpen.hasAddedUser("u_vip_notags"))

	// Unauthorized group "other" denies all inbounds:
	assert.False(t, chVIP.hasAddedUser("u_basic_viptag"))
	assert.False(t, chNoRem.hasAddedUser("u_basic_viptag"))
	assert.False(t, directOpen.hasAddedUser("u_basic_viptag"))

	// Authorized user added to all three:
	assert.True(t, chVIP.hasAddedUser("u_both"))
	assert.True(t, chNoRem.hasAddedUser("u_both"))
	assert.True(t, directOpen.hasAddedUser("u_both"))

	// Subscription gating + anti-collision NodeName checks:
	// Pass minimal UserSpec (only Username) to verify CanUserAccessInboundByUsername lookup!
	uNoTagsSpec := contracts.UserSpec{Username: "u_vip_notags"}
	_, err := chVIP.GetSub(contracts.SubscriptionRequest{User: uNoTagsSpec, Host: "edge.example.com", NodeName: "NodeA"})
	require.Error(t, err)

	subsNoTags, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{User: uNoTagsSpec, Host: "edge.example.com", NodeName: "NodeA"})
	require.NoError(t, err)
	require.Len(t, subsNoTags, 1)
	assert.Equal(t, "direct-open", subsNoTags[0].InboundTag)
	assert.Equal(t, "NodeA", subsNoTags[0].NodeName)

	// Anti-collision NodeName across chain with remark, chain without remark, and direct.
	subsBoth, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_both"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	require.Len(t, subsBoth, 3)
	nodeNames := map[string]string{}
	for _, s := range subsBoth {
		nodeNames[s.InboundTag] = s.NodeName
	}
	assert.Equal(t, "Tokyo", nodeNames["ch-vip"])
	assert.Equal(t, "ch-noremark", nodeNames["ch-noremark"])
	assert.Equal(t, "NodeA", nodeNames["direct-open"])

	// When req.NodeName == "":
	subsEmptyPrefix, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User: contracts.UserSpec{Username: "u_both"},
		Host: "edge.example.com",
	})
	require.NoError(t, err)
	emptyNames := map[string]string{}
	for _, s := range subsEmptyPrefix {
		emptyNames[s.InboundTag] = s.NodeName
	}
	assert.Equal(t, "Tokyo", emptyNames["ch-vip"])
	assert.Equal(t, "ch-noremark", emptyNames["ch-noremark"])
	assert.Equal(t, "direct-open", emptyNames["direct-open"])

	// Even if a stale port mapping existed for u_vip_notags on chVIP's port, GetSub denies via CanUserAccessInboundByUsername.
	h.userMgr.SetPortMappingForTest("u_vip_notags", chVIP.Port(), 36999)
	_, err = chVIP.GetSub(contracts.SubscriptionRequest{User: uNoTagsSpec, Host: "edge.example.com", NodeName: "NodeA"})
	require.Error(t, err)

	// UserEventUpdate: move u_both to "basic" and move u_vip_notags to "vip".
	require.NoError(t, h.userMgr.SetUserGroup("u_both", "basic"))
	require.NoError(t, h.userMgr.SetUserGroup("u_vip_notags", "vip"))
	require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_both",
		User:     h.userMgr.GetUserForSync("u_both"),
	}))
	require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_vip_notags",
		User:     h.userMgr.GetUserForSync("u_vip_notags"),
	}))

	assert.False(t, chVIP.hasAddedUser("u_both"))
	assert.False(t, chNoRem.hasAddedUser("u_both"))
	assert.True(t, directOpen.hasAddedUser("u_both"))

	assert.True(t, chVIP.hasAddedUser("u_vip_notags"))
	assert.True(t, chNoRem.hasAddedUser("u_vip_notags"))
	assert.True(t, directOpen.hasAddedUser("u_vip_notags"))
}

func statErr(path string) error {
	_, err := os.Stat(path)
	return err
}

func TestGenerateDefaultConfig_UsesConfiguredGRPCPort(t *testing.T) {
	h := newChainTestHarness(t, false)
	cfgPath := filepath.Join(t.TempDir(), "custom-port.json")
	exec, err := NewExecutor(ExecutorConfig{
		BinaryPath:     "/nonexistent/xray",
		ConfigFilePath: cfgPath,
		ContainerType:  container.ContainerXray,
		GRPCAPIAddress: "127.0.0.1:54321",
		PortClaimer:    h.fm,
		StoreMgr:       h.storeMgr,
	})
	require.NoError(t, err)
	t.Cleanup(func() { exec.Close() })

	require.NoError(t, exec.EnsureConfig())
	generatedPath := exec.ConfigFile()
	t.Cleanup(func() { _ = os.Remove(generatedPath) })

	data, err := os.ReadFile(generatedPath)
	require.NoError(t, err)

	var cfg map[string]any
	require.NoError(t, json.Unmarshal(data, &cfg))
	inbounds, ok := cfg["inbounds"].([]any)
	require.True(t, ok)
	foundAPI := false
	for _, raw := range inbounds {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if m["tag"] == "api" {
			foundAPI = true
			assert.Equal(t, float64(54321), m["port"], "api inbound port should match configured GRPCAPIAddress")
		}
	}
	assert.True(t, foundAPI, "generated config must include api inbound")
}

func TestRestore_EvictsStaleInboundsAndClampsChainListen(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := h.newExecutor(t, "", "")

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pass123",
		Role:     "user",
		Group:    "vip",
	}))

	require.NoError(t, exec.FastAddInbound("a-chain", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36520,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"groups":       []string{"vip"},
	}))
	require.NoError(t, exec.FastAddInbound("b-stale", map[string]any{
		"protocol":    "vless",
		"security":    "tls",
		"self_signed": true,
		"port":        36521,
	}))
	exec.reconcileUsers()
	require.Len(t, h.fm.GetAllRules(), 2)

	staleCerts := slices.Clone(mustXrayInbound(t, exec, "b-stale").tempCertFiles)
	require.Len(t, staleCerts, 2)

	// Tamper persisted native_json for a-chain to have "listen": "0.0.0.0" to verify Restore clamps it to 127.0.0.1.
	recA, err := h.storeMgr.InboundStore().Get("a-chain")
	require.NoError(t, err)
	var nativeA map[string]any
	require.NoError(t, json.Unmarshal(recA.NativeJSON, &nativeA))
	nativeA["listen"] = "0.0.0.0"
	recA.NativeJSON, err = json.Marshal(nativeA)
	require.NoError(t, err)
	require.NoError(t, h.storeMgr.InboundStore().Save(recA))

	// Simulate b-stale failing/disappearing on restart: remove from store and clear xray runtime.
	require.NoError(t, h.storeMgr.InboundStore().Delete("b-stale"))
	h.mu.Lock()
	h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	h.cliOutbounds = make(map[string]json.RawMessage)
	h.cliRules = make(map[string]string)
	h.events = nil
	h.mu.Unlock()

	require.NoError(t, exec.Restore(context.Background()))

	// a-chain restored with listen clamped to 127.0.0.1.
	xiA := mustXrayInbound(t, exec, "a-chain")
	assert.Equal(t, "127.0.0.1", xiA.ListenAddr())
	var restoredNativeA map[string]any
	require.NoError(t, json.Unmarshal(xiA.nativeJSON, &restoredNativeA))
	assert.Equal(t, "127.0.0.1", restoredNativeA["listen"])

	// b-stale evicted from memory, forward rules released, temp cert files deleted.
	assertNoInbound(t, exec, "b-stale")
	assert.Nil(t, h.fm.GetRule("xray:b-stale:alice"), "stale inbound forward rule must be released")
	assert.NotNil(t, h.fm.GetRule("xray:a-chain:alice"), "restored inbound forward rule must remain active")
	for _, f := range staleCerts {
		assert.True(t, os.IsNotExist(statErr(f)), "stale temp cert file %s should be cleaned", f)
	}

	// Now simulate a persisted inbound that fails grpc AddInbound during Restore:
	// Restore must return an error AND evict it from e.inbounds / release its forward rules.
	h.mu.Lock()
	h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	h.failAddInbErr = errors.New("grpc rejected inbound")
	h.mu.Unlock()

	err = exec.Restore(context.Background())
	require.Error(t, err)
	assertNoInbound(t, exec, "a-chain")
	assert.Nil(t, h.fm.GetRule("xray:a-chain:alice"), "failed-to-restore inbound must have forward rule released")
}

func TestConcurrency_FastAddSameTagChainAndLifecycleOps(t *testing.T) {
	t.Run("concurrent same-tag FastAddInbound preserves winner routing and outbound", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		exec := h.newExecutor(t, "", "")

		// Inject a tiny delay in CLI calls so unsynchronized callers would interleave rmrules/rmo with winner's ado/adrules.
		baseRunner := h.cliRunner()
		exec.routingRunner = func(ctx context.Context, binaryPath string, args []string, stdin []byte) ([]byte, error) {
			time.Sleep(5 * time.Millisecond)
			return baseRunner(ctx, binaryPath, args, stdin)
		}

		const workers = 6
		var successes atomic.Int32
		var failures atomic.Int32
		var wg sync.WaitGroup
		startCh := make(chan struct{})

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				err := exec.FastAddInbound("race-chain", map[string]any{
					"protocol":     "vmess",
					"security":     "none",
					"port":         36600 + idx,
					"inbound_type": "chain",
					"chain_uri":    testChainVLESSURI,
				})
				if err == nil {
					successes.Add(1)
				} else {
					failures.Add(1)
				}
			}(i)
		}
		close(startCh)
		wg.Wait()

		assert.Equal(t, int32(1), successes.Load(), "exactly one concurrent same-tag FastAddInbound must succeed")
		assert.Equal(t, int32(workers-1), failures.Load(), "all losing concurrent callers must return error")

		// Winner's inbound, outbound, and routing rule MUST all remain intact (no direct traffic leak).
		_ = mustXrayInbound(t, exec, "race-chain")
		h.mu.Lock()
		_, hasInb := h.grpcInbounds["race-chain"]
		_, hasOut := h.cliOutbounds["__out__:chain-race-chain"]
		outTag, hasRule := h.cliRules["__chain_rule__:race-chain"]
		h.mu.Unlock()
		assert.True(t, hasInb, "winner grpc inbound missing")
		assert.True(t, hasOut, "winner chain outbound was clobbered by concurrent loser")
		assert.True(t, hasRule, "winner chain routing rule was clobbered by concurrent loser")
		assert.Equal(t, "__out__:chain-race-chain", outTag)
	})

	t.Run("concurrent FastAddInbound, SetInboundGroups, RemoveInboundConfig, and handleUserEvent", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		exec := h.newExecutor(t, "", "")

		require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
			Username: "alice",
			Password: "pass123",
			Role:     "user",
			Group:    "vip",
		}))
		require.NoError(t, exec.FastAddInbound("shared-chain", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36620,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
			"groups":       []string{"vip"},
		}))

		var wg sync.WaitGroup
		tagSets := [][]string{{"vip"}, {"other"}, {"vip", "other"}, nil}

		// Goroutines mutating groups on shared-chain
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					_ = exec.SetInboundGroups("shared-chain", tagSets[(id+i)%len(tagSets)])
					_, _ = exec.GetInboundMeta("shared-chain")
				}
			}(g)
		}

		// Goroutines adding and removing distinct chain inbounds
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				tag := fmt.Sprintf("dyn-chain-%d", id)
				for i := 0; i < 5; i++ {
					if err := exec.FastAddInbound(tag, map[string]any{
						"protocol":     "vmess",
						"security":     "none",
						"port":         36630 + id*10 + i,
						"inbound_type": "chain",
						"chain_uri":    testChainVLESSURI,
					}); err == nil {
						_ = exec.RemoveInboundConfig(tag)
					}
				}
			}(g)
		}

		// Goroutine firing user events concurrently
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				u := h.userMgr.GetUserForSync("alice")
				if u != nil {
					_ = exec.handleUserEvent(usermanager.UserEvent{
						Type:     usermanager.UserEventUpdate,
						Username: "alice",
						User:     u,
					})
				}
			}
		}()

		wg.Wait()
		// shared-chain should still be healthy and consistent.
		_ = mustXrayInbound(t, exec, "shared-chain")
		// Removed dynamic inbounds must not leak orphan forward rules.
		for g := 0; g < 3; g++ {
			tag := fmt.Sprintf("dyn-chain-%d", g)
			assert.Nil(t, h.fm.GetRule("xray:"+tag+":alice"), "removed inbound %s leaked orphan forward rule", tag)
		}
	})

	t.Run("AddUser on removed inbound does not leak forward rule", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		exec := h.newExecutor(t, "", "")
		require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
			Username: "alice",
			Password: "pass123",
			Role:     "user",
			Group:    "vip",
		}))
		require.NoError(t, exec.FastAddInbound("ephemeral", map[string]any{
			"protocol": "vmess",
			"security": "none",
			"port":     36690,
		}))
		xi := mustXrayInbound(t, exec, "ephemeral")
		require.NoError(t, exec.RemoveInboundConfig("ephemeral"))
		assert.Nil(t, h.fm.GetRule("xray:ephemeral:alice"))

		// Stale pointer captured before RemoveInboundConfig must not create a new forward rule.
		u := h.userMgr.GetUserForSync("alice")
		port, err := xi.AddUser("alice", u)
		require.NoError(t, err)
		assert.Equal(t, uint32(0), port)
		assert.Nil(t, h.fm.GetRule("xray:ephemeral:alice"))
	})
}

func TestWaitForAPIReady_RespectsCancelledAndExpiredContext(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, h.storeMgr.InboundStore().Save(&store.InboundRecord{
		Tag:           "saved-in",
		ContainerType: string(contracts.ContainerXray),
		NativeJSON:    []byte(`{"tag":"saved-in","port":36695,"protocol":"vmess"}`),
	}))
	// Point to an unused address so WaitForReady would block 5s if ctx were ignored.
	exec.grpcAPIAddress = "127.0.0.1:1"

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := exec.WaitForAPIReady(canceledCtx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), time.Second, "cancelled ctx must return immediately")

	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	start = time.Now()
	err = exec.WaitForAPIReady(expiredCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second, "expired ctx must return immediately")

	// Empty store (0 persisted non-API inbounds) must STILL probe grpcAPIAddress.
	emptyHarness := newChainTestHarness(t, false)
	emptyExec := emptyHarness.newExecutor(t, "", "")
	emptyExec.grpcAPIAddress = "127.0.0.1:1"
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelProbe()
	err = emptyExec.WaitForAPIReady(probeCtx)
	require.Error(t, err, "WaitForAPIReady must probe even with 0 persisted inbounds")

	emptyExec.grpcAPIAddress = emptyHarness.grpcAddr
	require.NoError(t, emptyExec.WaitForAPIReady(context.Background()))

	// EnsureBinary(nil) must not panic on nil context.
	fakeBin := filepath.Join(t.TempDir(), "fake-xray")
	require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\necho Xray 26.2.6\n"), 0755))
	nilCtxExec := emptyHarness.newExecutor(t, fakeBin, "")
	require.NoError(t, nilCtxExec.EnsureBinary(nil)) //nolint:staticcheck // intentional nil ctx guard test
}

func TestInboundGroupsOverrideNodeGroups(t *testing.T) {
	h := newChainTestHarness(t, true)
	exec := h.newExecutor(t, "", "")
	require.NoError(t, h.userMgr.SetNodeGroups([]string{"default"}))

	// direct-def inherits node.groups=["default"]; chain-spec overrides with ["special"].
	require.NoError(t, exec.FastAddInbound("direct-def", map[string]any{
		"protocol": "vmess",
		"security": "none",
		"port":     36550,
	}))
	require.NoError(t, exec.FastAddInbound("chain-spec", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36551,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"groups":       []string{"special"},
	}))

	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_def",
		Password: "pw1",
		Role:     "user",
		Group:    "default",
	}))
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_spec",
		Password: "pw2",
		Role:     "user",
		Group:    "special",
	}))
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_other",
		Password: "pw3",
		Role:     "user",
		Group:    "other",
	}))

	for _, uname := range []string{"u_def", "u_spec", "u_other"} {
		u := h.userMgr.GetUserForSync(uname)
		require.NotNil(t, u)
		require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
			Type:     usermanager.UserEventAdd,
			Username: uname,
			User:     u,
		}))
	}

	// Also add u_spec2 without firing handleUserEvent to prove reconcileUsers uses ListAllUsers().
	require.NoError(t, h.userMgr.AddUser(usermanager.AddUserRequest{
		Username: "u_spec2",
		Password: "pw4",
		Role:     "user",
		Group:    "special",
	}))
	exec.reconcileUsers()

	directDef := mustXrayInbound(t, exec, "direct-def")
	chainSpec := mustXrayInbound(t, exec, "chain-spec")

	// u_spec / u_spec2 are denied on direct-def (groups=[]) and allowed ONLY on chain-spec (groups=["special"]).
	assert.NotNil(t, h.fm.GetRule("xray:direct-def:u_def"))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_def"))

	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_spec"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_spec"))
	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_spec2"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_spec2"))

	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_other"))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_other"))

	// XrayInbound.ListUsers must include override-authorized users even when not in node.groups.
	defUsers := directDef.ListUsers()
	assert.Contains(t, defUsers, "u_def")
	assert.NotContains(t, defUsers, "u_spec")
	assert.NotContains(t, defUsers, "u_spec2")
	specUsers := chainSpec.ListUsers()
	assert.Contains(t, specUsers, "u_spec")
	assert.Contains(t, specUsers, "u_spec2")
	assert.NotContains(t, specUsers, "u_def")

	subsSpec, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_spec"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	require.Len(t, subsSpec, 1)
	assert.Equal(t, "chain-spec", subsSpec[0].InboundTag)

	subsDef, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_def"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	require.Len(t, subsDef, 1)
	assert.Equal(t, "direct-def", subsDef[0].InboundTag)

	subsOther, err := exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_other"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	assert.Empty(t, subsOther)

	// Dynamic SetInboundGroups: clear override -> falls back to node.groups=["default"].
	require.NoError(t, exec.SetInboundGroups("chain-spec", nil))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_spec"))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_spec2"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_def"))
	subsSpec, err = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_spec"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	assert.Empty(t, subsSpec)

	// Restore override -> ["special"].
	require.NoError(t, exec.SetInboundGroups("chain-spec", []string{"special"}))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_spec"))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_def"))

	// Dynamic SetUserGroup + UserEventUpdate.
	require.NoError(t, h.userMgr.SetUserGroup("u_other", "special"))
	require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_other",
		User:     h.userMgr.GetUserForSync("u_other"),
	}))
	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_other"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_other"))
	subsOther, err = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_other"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	require.Len(t, subsOther, 1)
	assert.Equal(t, "chain-spec", subsOther[0].InboundTag)

	require.NoError(t, h.userMgr.SetUserGroup("u_other", "other"))
	require.NoError(t, exec.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_other",
		User:     h.userMgr.GetUserForSync("u_other"),
	}))
	assert.Nil(t, h.fm.GetRule("xray:chain-spec:u_other"))

	// Dynamic SetNodeGroups: adding "special" to node.groups grants direct-def to u_spec.
	require.NoError(t, h.userMgr.SetNodeGroups([]string{"default", "special"}))
	exec.reconcileUsers()
	assert.NotNil(t, h.fm.GetRule("xray:direct-def:u_spec"))

	// Strict empty node.groups: groups=[] fails closed while groups=["special"] still allows u_spec.
	require.NoError(t, h.userMgr.SetNodeGroups([]string{}))
	exec.reconcileUsers()
	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_def"))
	assert.Nil(t, h.fm.GetRule("xray:direct-def:u_spec"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_spec"))
	assert.NotNil(t, h.fm.GetRule("xray:chain-spec:u_spec2"))
	assert.Contains(t, chainSpec.ListUsers(), "u_spec")
	assert.Empty(t, directDef.ListUsers())

	subsDef, err = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_def"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	assert.Empty(t, subsDef)

	subsSpec, err = exec.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "u_spec"},
		Host:     "edge.example.com",
		NodeName: "NodeA",
	})
	require.NoError(t, err)
	require.Len(t, subsSpec, 1)
	assert.Equal(t, "chain-spec", subsSpec[0].InboundTag)

	// Stale/disallowed port mappings seeded in UserManager must still be filtered out by XrayInbound.ListUsers.
	chainSpec.SetUserPortForTest("u_other", 36998)
	directDef.SetUserPortForTest("u_spec", 36999)
	specUsersAfterStale := chainSpec.ListUsers()
	assert.Contains(t, specUsersAfterStale, "u_spec")
	assert.Contains(t, specUsersAfterStale, "u_spec2")
	assert.NotContains(t, specUsersAfterStale, "u_other")
	assert.Empty(t, directDef.ListUsers())
}

func TestRestore_LiveTagSkipped_AndFailClosedChainRollback(t *testing.T) {
	t.Run("Restore skips already-live tags without replaying CLI routing or gRPC AddInbound", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec1 := h.newExecutor(t, "", "")
		require.NoError(t, exec1.FastAddInbound("live-chain", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36551,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		// Simulate container manager reboot where xray process & gRPC inbound stayed live.
		h.clearEvents()
		exec2 := h.newExecutor(t, "", "")
		require.NoError(t, exec2.Restore(context.Background()))
		// Outbound is replayed into exec2's runtime state, while the already-live inbound
		// skips rule/inbound replay.
		assert.Equal(t, []string{"cli:ado:__out__:chain-live-chain"}, h.snapshotEvents(),
			"already-live inbound must not replay CLI routing or gRPC AddInbound during Restore")

		inb, err := exec2.GetInboundConfig("live-chain")
		require.NoError(t, err)
		assert.Equal(t, uint32(36551), inb.Port())
		meta, ok := exec2.GetInboundMeta("live-chain")
		require.True(t, ok)
		assert.Equal(t, "chain-live-chain", meta.OutboundTag)
		assert.Equal(t, testChainVLESSURI, meta.ChainOutboundURI)
	})

	t.Run("chain rollback removes live inbound before removing rule and outbound", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec1 := h.newExecutor(t, "", "")
		require.NoError(t, exec1.FastAddInbound("ch-rb-live", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36552,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		// Wipe live state to force replay, then make AddInbound keep tag live and error.
		h.mu.Lock()
		h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
		h.cliOutbounds = make(map[string]json.RawMessage)
		h.cliRules = make(map[string]string)
		h.events = nil
		h.failAddInbErr = errors.New("client timeout after xray added")
		h.addInbErrKeepLive = true
		h.mu.Unlock()
		h.fm.ReleasePort(36552)

		exec2 := h.newExecutor(t, "", "")
		err := exec2.Restore(context.Background())
		require.Error(t, err)

		assert.Equal(t, []string{
			"cli:ado:__out__:chain-ch-rb-live",
			"cli:rmrules:__chain_rule__:ch-rb-live",
			"cli:adrules:__chain_rule__:ch-rb-live:ch-rb-live->__out__:chain-ch-rb-live",
			"grpc:RemoveInbound:ch-rb-live",
			"cli:rmrules:__chain_rule__:ch-rb-live",
		}, h.snapshotEvents())
		h.mu.Lock()
		_, stillLive := h.grpcInbounds["ch-rb-live"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-rb-live"]
		h.mu.Unlock()
		assert.False(t, stillLive)
		assert.True(t, hasOut, "Restore rollback must not delete unified outbound")
	})

	t.Run("chain rollback aborts rule/outbound deletion when live inbound cannot be removed (Fail-Closed)", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec1 := h.newExecutor(t, "", "")
		require.NoError(t, exec1.FastAddInbound("ch-fail-closed", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36553,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		h.mu.Lock()
		h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
		h.cliOutbounds = make(map[string]json.RawMessage)
		h.cliRules = make(map[string]string)
		h.events = nil
		h.failAddInbErr = errors.New("client timeout after xray added")
		h.addInbErrKeepLive = true
		h.failRemoveInbErr = errors.New("remove inbound refused")
		h.mu.Unlock()
		h.fm.ReleasePort(36553)

		exec2 := h.newExecutor(t, "", "")
		err := exec2.Restore(context.Background())
		require.Error(t, err)

		h.mu.Lock()
		_, stillLive := h.grpcInbounds["ch-fail-closed"]
		_, hasRule := h.cliRules["__chain_rule__:ch-fail-closed"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-fail-closed"]
		h.mu.Unlock()

		assert.True(t, stillLive)
		assert.True(t, hasRule, "rule must stay intact while chain inbound remains live (fail-closed)")
		assert.True(t, hasOut, "outbound must stay intact while chain inbound remains live (fail-closed)")
	})
}

func TestFailClosed_FastAddInbound_RemoveInboundConfig_And_Restore(t *testing.T) {
	t.Run("FastAddInbound AddInbound failure keeping live tag refuses to strip rule/outbound when RemoveInbound fails", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		h.mu.Lock()
		h.failAddInbErr = errors.New("timeout after xray created inbound")
		h.addInbErrKeepLive = true
		h.failRemoveInbErr = errors.New("remove failed")
		h.mu.Unlock()
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("ch-fast-add-fc", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36560,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)

		h.mu.Lock()
		_, stillLive := h.grpcInbounds["ch-fast-add-fc"]
		_, hasRule := h.cliRules["__chain_rule__:ch-fast-add-fc"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-fast-add-fc"]
		h.mu.Unlock()

		assert.True(t, stillLive)
		assert.True(t, hasRule, "rule must remain intact while inbound is live (fail-closed)")
		assert.True(t, hasOut, "outbound must remain intact while inbound is live (fail-closed)")
		_, hasMemOb := exec.GetOutbound("chain-ch-fast-add-fc")
		assert.True(t, hasMemOb, "in-memory outbound must remain intact while inbound is live (fail-closed)")
		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch-fast-add-fc")
		require.NoError(t, obErr)
		assert.NotNil(t, obRec, "persisted outbound must remain intact while inbound is live (fail-closed)")
	})

	t.Run("FastAddInbound store Save error refuses to strip rule/outbound when RemoveInbound fails", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		_, sqlErr := h.storeMgr.DB().DB().Exec(`CREATE TRIGGER fail_inbound_insert_fc BEFORE INSERT ON inbounds BEGIN SELECT RAISE(ABORT, 'disk full'); END;`)
		require.NoError(t, sqlErr)
		h.mu.Lock()
		h.failRemoveInbErr = errors.New("remove refused")
		h.mu.Unlock()

		err := exec.FastAddInbound("ch-save-fc", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36561,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		})
		require.Error(t, err)

		h.mu.Lock()
		_, stillLive := h.grpcInbounds["ch-save-fc"]
		_, hasRule := h.cliRules["__chain_rule__:ch-save-fc"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-save-fc"]
		h.mu.Unlock()

		assert.True(t, stillLive)
		assert.True(t, hasRule, "rule must remain intact while live inbound could not be removed")
		assert.True(t, hasOut, "outbound must remain intact while live inbound could not be removed")
		_, hasMemOb := exec.GetOutbound("chain-ch-save-fc")
		assert.True(t, hasMemOb, "in-memory outbound must remain intact while live inbound could not be removed")
		obRec, obErr := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ch-save-fc")
		require.NoError(t, obErr)
		assert.NotNil(t, obRec, "persisted outbound must remain intact while live inbound could not be removed")
	})

	t.Run("RemoveInboundConfig fails closed when RemoveInbound or post-check ListInbounds fails, and retries cleanly", func(t *testing.T) {
		h := newChainTestHarness(t, true)
		exec := h.newExecutor(t, "", "")
		require.NoError(t, exec.FastAddInbound("ch-rm-fc", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36562,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		// Failure mode 1: RemoveInbound itself errors -> fail-closed.
		h.mu.Lock()
		h.failRemoveInbErr = errors.New("grpc remove error")
		h.events = nil
		h.mu.Unlock()

		err := exec.RemoveInboundConfig("ch-rm-fc")
		require.Error(t, err)

		h.mu.Lock()
		_, stillLive := h.grpcInbounds["ch-rm-fc"]
		_, hasRule := h.cliRules["__chain_rule__:ch-rm-fc"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-rm-fc"]
		h.mu.Unlock()
		assert.True(t, stillLive)
		assert.True(t, hasRule)
		assert.True(t, hasOut)
		rec, storeErr := h.storeMgr.InboundStore().Get("ch-rm-fc")
		require.NoError(t, storeErr)
		assert.NotNil(t, rec, "store record must stay intact on fail-closed RemoveInboundConfig abort")

		// Failure mode 2: ListInbounds fails so liveness after RemoveInbound cannot be confirmed -> fail-closed.
		h.mu.Lock()
		h.failRemoveInbErr = nil
		h.failListInbErr = errors.New("list timeout")
		h.mu.Unlock()

		err = exec.RemoveInboundConfig("ch-rm-fc")
		require.Error(t, err)
		h.mu.Lock()
		_, hasRuleAfterListErr := h.cliRules["__chain_rule__:ch-rm-fc"]
		_, hasOutAfterListErr := h.cliOutbounds["__out__:chain-ch-rm-fc"]
		h.mu.Unlock()
		assert.True(t, hasRuleAfterListErr)
		assert.True(t, hasOutAfterListErr)

		// Recovery: once gRPC ListInbounds recovers, retry succeeds cleanly.
		h.mu.Lock()
		h.failListInbErr = nil
		h.mu.Unlock()
		require.NoError(t, exec.RemoveInboundConfig("ch-rm-fc"))
		assertNoInbound(t, exec, "ch-rm-fc")
		recAfter, err := h.storeMgr.InboundStore().Get("ch-rm-fc")
		require.NoError(t, err)
		assert.Nil(t, recAfter)
	})

	t.Run("Restore refuses to delete chain rule/outbound when ListInbounds fails", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec1 := h.newExecutor(t, "", "")
		require.NoError(t, exec1.FastAddInbound("ch-list-fc", map[string]any{
			"protocol":     "vmess",
			"security":     "none",
			"port":         36563,
			"inbound_type": "chain",
			"chain_uri":    testChainVLESSURI,
		}))

		// Simulate inbound, rule, and outbound still live in xray while ListInbounds fails.
		h.mu.Lock()
		h.failListInbErr = errors.New("list failed")
		h.failRemoveInbErr = errors.New("remove failed")
		h.events = nil
		h.mu.Unlock()
		h.fm.ReleasePort(36563)

		exec2 := h.newExecutor(t, "", "")
		err := exec2.Restore(context.Background())
		require.Error(t, err)

		h.mu.Lock()
		_, hasRule := h.cliRules["__chain_rule__:ch-list-fc"]
		_, hasOut := h.cliOutbounds["__out__:chain-ch-list-fc"]
		h.mu.Unlock()
		assert.True(t, hasRule, "Restore must not strip chain rule when ListInbounds fails")
		assert.True(t, hasOut, "Restore must not strip chain outbound when ListInbounds fails")
		for _, ev := range h.snapshotEvents() {
			assert.NotContains(t, ev, "cli:rmrules:")
			assert.NotContains(t, ev, "cli:rmo:")
		}
	})
}

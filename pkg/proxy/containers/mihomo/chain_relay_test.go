package mihomo

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMihomoContainer_ChainRelayEndpointProvider(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	var provider container.ChainRelayEndpointProvider = c
	require.NotNil(t, provider)

	const (
		vlessUUID  = "11111111-1111-4111-8111-111111111111"
		vmessUUID  = "22222222-2222-4222-8222-222222222222"
		tuicUUID   = "33333333-3333-4333-8333-333333333333"
		trojanPass = "trojan-mihomo-secret"
		ssPass     = "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE="
		hy2Pass    = "hy2-mihomo-secret"
		tuicPass   = "tuic-mihomo-secret"
		anytlsPass = "anytls-mihomo-secret"
	)

	require.NoError(t, c.FastAddInbound("d-vless", map[string]any{
		"protocol":    "vless",
		"port":        21001,
		"uuid":        vlessUUID,
		"security":    "tls",
		"cert_file":   "/tmp/cert.pem",
		"key_file":    "/tmp/key.pem",
		"cert_source": "self_signed",
		"sni":         "vless.example.com",
		"remark":      "InboundOwnRemark",
	}))
	require.NoError(t, c.FastAddInbound("d-vmess", map[string]any{
		"protocol":  "vmess",
		"port":      21002,
		"uuid":      vmessUUID,
		"transport": "ws",
		"ws_path":   "/vm",
	}))
	require.NoError(t, c.FastAddInbound("d-trojan", map[string]any{
		"protocol":    "trojan",
		"port":        21003,
		"password":    trojanPass,
		"cert_file":   "/tmp/cert.pem",
		"key_file":    "/tmp/key.pem",
		"cert_source": "file",
		"sni":         "trojan.example.com",
	}))
	require.NoError(t, c.FastAddInbound("d-ss", map[string]any{
		"protocol": "shadowsocks",
		"port":     21004,
		"cipher":   "2022-blake3-aes-256-gcm",
		"password": ssPass,
	}))
	require.NoError(t, c.FastAddInbound("d-hy2", map[string]any{
		"protocol":      "hysteria2",
		"port":          21005,
		"password":      hy2Pass,
		"cert_file":     "/tmp/cert.pem",
		"key_file":      "/tmp/key.pem",
		"cert_source":   "self_signed",
		"sni":           "hy2.example.com",
		"obfs":          "salamander",
		"obfs_password": "obfs-secret",
	}))
	require.NoError(t, c.FastAddInbound("d-tuic", map[string]any{
		"protocol":    "tuic",
		"port":        21006,
		"uuid":        tuicUUID,
		"password":    tuicPass,
		"cert_file":   "/tmp/cert.pem",
		"key_file":    "/tmp/key.pem",
		"cert_source": "self_signed",
		"sni":         "tuic.example.com",
	}))
	require.NoError(t, c.FastAddInbound("d-anytls", map[string]any{
		"protocol":    "anytls",
		"port":        21007,
		"password":    anytlsPass,
		"cert_file":   "/tmp/cert.pem",
		"key_file":    "/tmp/key.pem",
		"cert_source": "self_signed",
		"sni":         "anytls.example.com",
	}))
	require.NoError(t, c.FastAddInbound("c-vless", map[string]any{
		"protocol":     "vless",
		"port":         21008,
		"uuid":         vlessUUID,
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.10:1080#ChainOut",
	}))

	// Verify TCP vs UDP network resolution.
	for _, tc := range []struct {
		tag      string
		protocol contracts.Protocol
		port     uint32
		network  string
	}{
		{"d-vless", contracts.ProtocolVLess, 21001, "tcp"},
		{"d-vmess", contracts.ProtocolVMess, 21002, "tcp"},
		{"d-trojan", contracts.ProtocolTrojan, 21003, "tcp"},
		{"d-ss", contracts.ProtocolShadowsocks, 21004, "tcp"},
		{"d-hy2", contracts.ProtocolHysteria2, 21005, "udp"},
		{"d-tuic", contracts.ProtocolTUIC, 21006, "udp"},
		{"d-anytls", contracts.ProtocolAnyTLS, 21007, "tcp"},
	} {
		spec, err := c.ResolveRelayTarget(tc.tag)
		require.NoError(t, err, tc.tag)
		assert.Equal(t, contracts.ContainerMihomo, spec.ContainerType)
		assert.Equal(t, tc.tag, spec.InboundTag)
		assert.Equal(t, tc.protocol, spec.Protocol)
		assert.Equal(t, tc.port, spec.TargetPort)
		assert.Equal(t, tc.network, spec.Network)
		assert.False(t, spec.NeedsAuthToken)
	}

	// Missing inbound error.
	_, err := c.ResolveRelayTarget("missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Chain inbound nesting forbidden.
	_, err = c.ResolveRelayTarget("c-vless")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting forbidden")

	_, err = c.BuildRelayURI("c-vless", "203.0.113.10", 41008, "", "bad")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting forbidden")

	// BuildRelayURI across all 7 protocols + remark handling (never double-appending inbound remark).
	t.Run("vless overrides inbound remark cleanly", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-vless", "203.0.113.20", 42001, "", "exit-vless")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolVLess, parsed.Protocol)
		assert.Equal(t, "203.0.113.20", parsed.Host)
		assert.Equal(t, uint32(42001), parsed.Port)
		assert.Equal(t, vlessUUID, parsed.UUID)
		assert.Equal(t, "exit-vless", parsed.Remark)
		assert.NotContains(t, parsed.Remark, "InboundOwnRemark")
		assert.True(t, parsed.SkipCertVerify)

		// Empty remark falls back to inboundTag rather than inbound's own remark.
		rawFallback, err := c.BuildRelayURI("d-vless", "203.0.113.20", 42001, "", "")
		require.NoError(t, err)
		parsedFallback, err := chain.ParseURI(rawFallback)
		require.NoError(t, err)
		assert.Equal(t, "d-vless", parsedFallback.Remark)
	})

	t.Run("vmess", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-vmess", "203.0.113.21", 42002, "", "exit-vmess")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolVMess, parsed.Protocol)
		assert.Equal(t, "203.0.113.21", parsed.Host)
		assert.Equal(t, uint32(42002), parsed.Port)
		assert.Equal(t, vmessUUID, parsed.UUID)
		assert.Equal(t, "exit-vmess", parsed.Remark)
		assert.Equal(t, "/vm", parsed.WSPath)
	})

	t.Run("trojan", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-trojan", "203.0.113.22", 42003, "", "exit-trojan")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolTrojan, parsed.Protocol)
		assert.Equal(t, "203.0.113.22", parsed.Host)
		assert.Equal(t, uint32(42003), parsed.Port)
		assert.Equal(t, trojanPass, parsed.Password)
		assert.Equal(t, "exit-trojan", parsed.Remark)
	})

	t.Run("shadowsocks", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-ss", "203.0.113.23", 42004, "", "exit-ss")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolShadowsocks, parsed.Protocol)
		assert.Equal(t, "203.0.113.23", parsed.Host)
		assert.Equal(t, uint32(42004), parsed.Port)
		assert.Equal(t, ssPass, parsed.Password)
		assert.Equal(t, "2022-blake3-aes-256-gcm", parsed.Method)
		assert.Equal(t, "exit-ss", parsed.Remark)
	})

	t.Run("hysteria2", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-hy2", "203.0.113.24", 42005, "", "exit-hy2")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolHysteria2, parsed.Protocol)
		assert.Equal(t, "203.0.113.24", parsed.Host)
		assert.Equal(t, uint32(42005), parsed.Port)
		assert.Equal(t, hy2Pass, parsed.Password)
		assert.Equal(t, "hy2.example.com", parsed.SNI)
		assert.Equal(t, "salamander", parsed.Obfs)
		assert.Equal(t, "obfs-secret", parsed.ObfsPassword)
		assert.True(t, parsed.SkipCertVerify)
		assert.Equal(t, "exit-hy2", parsed.Remark)
	})

	t.Run("tuic", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-tuic", "203.0.113.25", 42006, "", "exit-tuic")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolTUIC, parsed.Protocol)
		assert.Equal(t, "203.0.113.25", parsed.Host)
		assert.Equal(t, uint32(42006), parsed.Port)
		assert.Equal(t, tuicUUID, parsed.UUID)
		assert.Equal(t, tuicPass, parsed.Password)
		assert.Equal(t, "tuic.example.com", parsed.SNI)
		assert.True(t, parsed.SkipCertVerify)
		assert.Equal(t, "exit-tuic", parsed.Remark)
	})

	t.Run("anytls", func(t *testing.T) {
		rawURI, err := c.BuildRelayURI("d-anytls", "[2001:db8::9]", 42007, "", "exit-anytls")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolAnyTLS, parsed.Protocol)
		assert.Equal(t, "2001:db8::9", parsed.Host)
		assert.Equal(t, uint32(42007), parsed.Port)
		assert.Equal(t, anytlsPass, parsed.Password)
		assert.Equal(t, "anytls.example.com", parsed.SNI)
		assert.True(t, parsed.SkipCertVerify)
		assert.Equal(t, "exit-anytls", parsed.Remark)
	})

	// Removed inbound fails both ResolveRelayTarget and BuildRelayURI.
	c.inboundsMu.Lock()
	c.inbounds["d-ss"].removed.Store(true)
	c.inboundsMu.Unlock()
	_, err = c.ResolveRelayTarget("d-ss")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "removed"))
	_, err = c.BuildRelayURI("d-ss", "203.0.113.23", 42004, "", "exit-ss")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "removed"))
}

func TestMihomoContainer_ChainRefPersistenceAndRestore(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "chainref.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Close() })

	cfg := MihomoConfig{
		BinaryPath:         "/unused",
		ConfigFilePath:     "/unused",
		DataDir:            "/unused",
		ExternalController: "127.0.0.1:9090",
		ReleaseTag:         "Prerelease-Alpha",
	}
	c1, err := NewMihomoContainer(cfg, WithStoreMgr(sm))
	require.NoError(t, err)
	srv1 := newCapturingRESTServer(t, nil)
	attachRunningREST(c1, srv1.URL())

	refPtr := &contracts.ChainRef{
		ExitNodeID:     "exit-node-1",
		ExitNodeName:   "hk-exit",
		ExitContainer:  "hysteria",
		ExitInboundTag: "hysteria-default",
		RelayID:        "relay-1",
	}
	refVal := contracts.ChainRef{
		ExitNodeID:     "exit-node-2",
		ExitNodeName:   "sg-exit",
		ExitContainer:  "xray",
		ExitInboundTag: "vless-main",
		RelayID:        "relay-2",
	}

	require.NoError(t, c1.FastAddInbound("chain-ptr", map[string]any{
		"protocol":     "vless",
		"port":         22001,
		"uuid":         "11111111-1111-4111-8111-111111111111",
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.10:1080#Exit1",
		"chain_ref":    refPtr,
	}))
	refPtr.RelayID = "mutated-caller"

	require.NoError(t, c1.FastAddInbound("chain-val", map[string]any{
		"protocol":     "vless",
		"port":         22002,
		"uuid":         "22222222-2222-4222-8222-222222222222",
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.11:1080#Exit2",
		"chain_ref":    refVal,
	}))
	require.NoError(t, c1.FastAddInbound("direct-ignore-ref", map[string]any{
		"protocol":     "vmess",
		"port":         22003,
		"uuid":         "33333333-3333-4333-8333-333333333333",
		"inbound_type": "direct",
		"chain_ref":    refVal,
	}))
	require.NoError(t, c1.FastAddInbound("chain-wrong-type", map[string]any{
		"protocol":     "vless",
		"port":         22004,
		"uuid":         "44444444-4444-4444-8444-444444444444",
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.12:1080#Exit3",
		"chain_ref":    12345,
	}))

	// GetInboundMeta returns cloned ChainRef and inbound.BuildDetail picks it up.
	metaPtr, ok := c1.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, metaPtr.ChainRef)
	assert.Equal(t, "relay-1", metaPtr.ChainRef.RelayID)
	metaPtr.ChainRef.RelayID = "mutated-getmeta"
	metaPtrCheck, _ := c1.GetInboundMeta("chain-ptr")
	assert.Equal(t, "relay-1", metaPtrCheck.ChainRef.RelayID)

	inbPtr, err := c1.GetInboundConfig("chain-ptr")
	require.NoError(t, err)
	detail, err := inbound.BuildDetail(contracts.ContainerMihomo, inbPtr, &metaPtrCheck, chain.SummarizeURI)
	require.NoError(t, err)
	require.NotNil(t, detail.ChainRef)
	assert.Equal(t, "relay-1", detail.ChainRef.RelayID)

	// SetInboundGroups preserves ChainRef in memory and SQLite.
	require.NoError(t, c1.SetInboundGroups("chain-ptr", []string{"vip"}))
	metaAfterTag, ok := c1.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, metaAfterTag.ChainRef)
	assert.Equal(t, "relay-1", metaAfterTag.ChainRef.RelayID)

	metaVal, ok := c1.GetInboundMeta("chain-val")
	require.True(t, ok)
	require.NotNil(t, metaVal.ChainRef)
	assert.Equal(t, refVal, *metaVal.ChainRef)

	metaDirect, ok := c1.GetInboundMeta("direct-ignore-ref")
	require.True(t, ok)
	assert.Nil(t, metaDirect.ChainRef)

	metaWrongType, ok := c1.GetInboundMeta("chain-wrong-type")
	require.True(t, ok)
	assert.Nil(t, metaWrongType.ChainRef)

	recDirect, err := sm.InboundStore().Get("direct-ignore-ref")
	require.NoError(t, err)
	require.NotNil(t, recDirect)
	assert.Empty(t, recDirect.ChainRefJSON)

	// Corrupt ChainRefJSON on chain-wrong-type to verify restore tolerates bad JSON.
	recBad, err := sm.InboundStore().Get("chain-wrong-type")
	require.NoError(t, err)
	recBad.ChainRefJSON = "{broken"
	require.NoError(t, sm.InboundStore().Save(recBad))

	// Simulate fresh restart and restoreAndPushInbounds.
	c2, err := NewMihomoContainer(cfg, WithStoreMgr(sm))
	require.NoError(t, err)
	srv2 := newCapturingRESTServer(t, nil)
	attachRunningREST(c2, srv2.URL())
	require.NoError(t, c2.restoreAndPushInbounds())

	restoredPtr, ok := c2.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, restoredPtr.ChainRef)
	assert.Equal(t, "relay-1", restoredPtr.ChainRef.RelayID)
	assert.Equal(t, "hk-exit", restoredPtr.ChainRef.ExitNodeName)
	assert.Equal(t, []string{"vip"}, restoredPtr.Groups)

	restoredVal, ok := c2.GetInboundMeta("chain-val")
	require.True(t, ok)
	require.NotNil(t, restoredVal.ChainRef)
	assert.Equal(t, refVal, *restoredVal.ChainRef)

	restoredDirect, ok := c2.GetInboundMeta("direct-ignore-ref")
	require.True(t, ok)
	assert.Nil(t, restoredDirect.ChainRef)

	restoredBad, ok := c2.GetInboundMeta("chain-wrong-type")
	require.True(t, ok)
	assert.Nil(t, restoredBad.ChainRef)
}

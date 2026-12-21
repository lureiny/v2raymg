package xray

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutor_ChainRelayEndpointProvider_ResolveAndBuildURI(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")

	// Ensure interface compliance.
	var provider container.ChainRelayEndpointProvider = exec
	require.NotNil(t, provider)

	const (
		vlessUUID  = "11111111-1111-4111-8111-111111111111"
		vmessUUID  = "22222222-2222-4222-8222-222222222222"
		trojanPass = "trojan-relay-secret"
		ssPass     = "dGVzdHBhc3N3b3JkMTIzNDU2Nzg5MDEyMzQ1Njc4OTA="
	)

	require.NoError(t, exec.FastAddInbound("direct-vless", map[string]any{
		"protocol":    "vless",
		"security":    "tls",
		"transport":   "ws",
		"ws_path":     "/vless-ws",
		"server_name": "edge.example.com",
		"self_signed": true,
		"uuid":        vlessUUID,
		"port":        36601,
	}))
	require.NoError(t, exec.FastAddInbound("direct-vmess", map[string]any{
		"protocol":    "vmess",
		"security":    "tls",
		"transport":   "ws",
		"ws_path":     "/vmess-ws",
		"server_name": "vmess.example.com",
		"self_signed": true,
		"uuid":        vmessUUID,
		"port":        36602,
	}))
	require.NoError(t, exec.FastAddInbound("direct-trojan", map[string]any{
		"protocol":    "trojan",
		"security":    "tls",
		"server_name": "trojan.example.com",
		"self_signed": true,
		"password":    trojanPass,
		"port":        36603,
	}))
	require.NoError(t, exec.FastAddInbound("direct-ss", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
		"password": ssPass,
		"port":     36604,
	}))
	require.NoError(t, exec.FastAddInbound("direct-http", map[string]any{
		"protocol": "http",
		"security": "none",
		"port":     36605,
	}))
	require.NoError(t, exec.FastAddInbound("direct-socks5", map[string]any{
		"protocol": "socks5",
		"security": "none",
		"port":     36606,
	}))
	require.NoError(t, exec.FastAddInbound("chain-vless", map[string]any{
		"protocol":     "vless",
		"security":     "tls",
		"self_signed":  true,
		"port":         36607,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
	}))

	// Direct protocols resolve cleanly.
	for _, tc := range []struct {
		tag      string
		protocol contracts.Protocol
		port     uint32
	}{
		{"direct-vless", contracts.ProtocolVLess, 36601},
		{"direct-vmess", contracts.ProtocolVMess, 36602},
		{"direct-trojan", contracts.ProtocolTrojan, 36603},
		{"direct-ss", contracts.ProtocolShadowsocks, 36604},
	} {
		spec, err := exec.ResolveRelayTarget(tc.tag)
		require.NoError(t, err, tc.tag)
		assert.Equal(t, contracts.ContainerXray, spec.ContainerType)
		assert.Equal(t, tc.tag, spec.InboundTag)
		assert.Equal(t, tc.protocol, spec.Protocol)
		assert.Equal(t, tc.port, spec.TargetPort)
		assert.Equal(t, "tcp", spec.Network)
		assert.False(t, spec.NeedsAuthToken)
	}

	// Missing inbound fails.
	_, err := exec.ResolveRelayTarget("does-not-exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Chain inbound fails with explicit nesting forbidden error.
	_, err = exec.ResolveRelayTarget("chain-vless")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting forbidden")

	// Unsupported protocols fail descriptively.
	for _, badTag := range []string{"direct-http", "direct-socks5"} {
		_, err = exec.ResolveRelayTarget(badTag)
		require.Error(t, err, badTag)
		assert.Contains(t, err.Error(), "does not support")
	}

	// BuildRelayURI rewrites host, port, and remark cleanly while preserving credentials.
	t.Run("vless", func(t *testing.T) {
		rawURI, err := exec.BuildRelayURI("direct-vless", "203.0.113.10", 40101, "", "exit-vless")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolVLess, parsed.Protocol)
		assert.Equal(t, "203.0.113.10", parsed.Host)
		assert.Equal(t, uint32(40101), parsed.Port)
		assert.Equal(t, vlessUUID, parsed.UUID)
		assert.Equal(t, "exit-vless", parsed.Remark)
		assert.Equal(t, "/vless-ws", parsed.WSPath)
		assert.Equal(t, "edge.example.com", parsed.SNI)
	})

	t.Run("vmess", func(t *testing.T) {
		rawURI, err := exec.BuildRelayURI("direct-vmess", "203.0.113.11", 40102, "", "  ")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolVMess, parsed.Protocol)
		assert.Equal(t, "203.0.113.11", parsed.Host)
		assert.Equal(t, uint32(40102), parsed.Port)
		assert.Equal(t, mustXrayInbound(t, exec, "direct-vmess").DefaultClientUUID(), parsed.UUID)
		assert.Equal(t, "direct-vmess", parsed.Remark)
	})

	t.Run("trojan", func(t *testing.T) {
		rawURI, err := exec.BuildRelayURI("direct-trojan", "203.0.113.12", 40103, "", "exit-trojan")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolTrojan, parsed.Protocol)
		assert.Equal(t, "203.0.113.12", parsed.Host)
		assert.Equal(t, uint32(40103), parsed.Port)
		assert.Equal(t, trojanPass, parsed.Password)
		assert.Equal(t, "exit-trojan", parsed.Remark)
	})

	t.Run("shadowsocks", func(t *testing.T) {
		rawURI, err := exec.BuildRelayURI("direct-ss", "203.0.113.13", 40104, "", "exit-ss")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(rawURI)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolShadowsocks, parsed.Protocol)
		assert.Equal(t, "203.0.113.13", parsed.Host)
		assert.Equal(t, uint32(40104), parsed.Port)
		assert.Equal(t, ssPass, parsed.Password)
		assert.Equal(t, "2022-blake3-aes-256-gcm", parsed.Method)
		assert.Equal(t, "exit-ss", parsed.Remark)
		_ = base64.StdEncoding // keep base64 if needed
	})

	t.Run("ipv6 host", func(t *testing.T) {
		vlessURI, err := exec.BuildRelayURI("direct-vless", "2001:db8::1", 40105, "", "v6")
		require.NoError(t, err)
		parsed, err := chain.ParseURI(vlessURI)
		require.NoError(t, err)
		assert.Equal(t, "2001:db8::1", parsed.Host)
		assert.Equal(t, uint32(40105), parsed.Port)

		vmessURI, err := exec.BuildRelayURI("direct-vmess", "[2001:db8::2]", 40106, "", "v6-vmess")
		require.NoError(t, err)
		parsedVM, err := chain.ParseURI(vmessURI)
		require.NoError(t, err)
		assert.Equal(t, "2001:db8::2", parsedVM.Host)
		assert.Equal(t, uint32(40106), parsedVM.Port)
	})

	// BuildRelayURI rejects chain inbound and removed inbound.
	_, err = exec.BuildRelayURI("chain-vless", "203.0.113.10", 40101, "", "nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting forbidden")

	mustXrayInbound(t, exec, "direct-ss").removed.Store(true)
	_, err = exec.ResolveRelayTarget("direct-ss")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "removed")
	_, err = exec.BuildRelayURI("direct-ss", "203.0.113.13", 40104, "", "exit-ss")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "removed")
}

func TestExecutor_ChainRefPersistenceAndRestore(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec1 := h.newExecutor(t, "", "")

	refPtr := &contracts.ChainRef{
		ExitNodeID:     "exit-uuid-1",
		ExitNodeName:   "hk-exit",
		ExitContainer:  "hysteria",
		ExitInboundTag: "hysteria-default",
		RelayID:        "relay-uuid-1",
	}
	refVal := contracts.ChainRef{
		ExitNodeID:     "exit-uuid-2",
		ExitNodeName:   "jp-exit",
		ExitContainer:  "snell",
		ExitInboundTag: "snell-default",
		RelayID:        "relay-uuid-2",
	}

	require.NoError(t, exec1.FastAddInbound("chain-ptr", map[string]any{
		"protocol":     "vless",
		"security":     "tls",
		"self_signed":  true,
		"port":         36620,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"chain_ref":    refPtr,
	}))
	// Mutating caller's refPtr must not mutate stored inbound state.
	refPtr.RelayID = "mutated-by-caller"

	require.NoError(t, exec1.FastAddInbound("chain-val", map[string]any{
		"protocol":     "vless",
		"security":     "tls",
		"self_signed":  true,
		"port":         36621,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"chain_ref":    refVal,
	}))
	// Direct inbound with non-empty or wrong-typed chain_ref must keep storage clean.
	require.NoError(t, exec1.FastAddInbound("direct-ignore-ref", map[string]any{
		"protocol":     "vmess",
		"security":     "none",
		"port":         36622,
		"inbound_type": "direct",
		"chain_ref":    refVal,
	}))
	require.NoError(t, exec1.FastAddInbound("chain-bad-ref-type", map[string]any{
		"protocol":     "vless",
		"security":     "tls",
		"self_signed":  true,
		"port":         36623,
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"chain_ref":    "wrong-type",
	}))

	metaPtr, ok := exec1.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, metaPtr.ChainRef)
	assert.Equal(t, "relay-uuid-1", metaPtr.ChainRef.RelayID)
	assert.Equal(t, "hk-exit", metaPtr.ChainRef.ExitNodeName)
	// Cloned on GetMeta.
	metaPtr.ChainRef.RelayID = "mutated-from-getmeta"
	metaPtrCheck, _ := exec1.GetInboundMeta("chain-ptr")
	assert.Equal(t, "relay-uuid-1", metaPtrCheck.ChainRef.RelayID)

	// inbound.BuildDetail automatically picks up ChainRef.
	inbObj, err := exec1.GetInboundConfig("chain-ptr")
	require.NoError(t, err)
	detail, err := inbound.BuildDetail(contracts.ContainerXray, inbObj, &metaPtrCheck, chain.SummarizeURI)
	require.NoError(t, err)
	require.NotNil(t, detail.ChainRef)
	assert.Equal(t, "relay-uuid-1", detail.ChainRef.RelayID)

	metaVal, ok := exec1.GetInboundMeta("chain-val")
	require.True(t, ok)
	require.NotNil(t, metaVal.ChainRef)
	assert.Equal(t, refVal, *metaVal.ChainRef)

	metaDirect, ok := exec1.GetInboundMeta("direct-ignore-ref")
	require.True(t, ok)
	assert.Nil(t, metaDirect.ChainRef)

	metaBadType, ok := exec1.GetInboundMeta("chain-bad-ref-type")
	require.True(t, ok)
	assert.Nil(t, metaBadType.ChainRef)

	// Verify SQLite records (Stage 2 stores ChainRef in outbounds and clears inbounds.chain_ref_json).
	recPtr, err := h.storeMgr.InboundStore().Get("chain-ptr")
	require.NoError(t, err)
	require.NotNil(t, recPtr)
	assert.Equal(t, "chain-ptr", recPtr.OutboundTag)
	assert.Empty(t, recPtr.ChainRefJSON)
	assert.Empty(t, recPtr.ChainOutboundURI)

	obPtr, err := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-ptr")
	require.NoError(t, err)
	require.NotNil(t, obPtr)
	assert.NotEmpty(t, obPtr.ChainRefJSON)
	assert.Equal(t, contracts.OutboundManagedByChainInbound, obPtr.ManagedBy)

	recDirect, err := h.storeMgr.InboundStore().Get("direct-ignore-ref")
	require.NoError(t, err)
	require.NotNil(t, recDirect)
	assert.Empty(t, recDirect.ChainRefJSON)

	// AddInboundNative against existing record preserves OutboundTag (and dynamic ChainRef enrichment).
	native := mustXrayInbound(t, exec1, "chain-ptr").nativeJSON
	h.mu.Lock()
	delete(h.grpcInbounds, "chain-ptr")
	h.mu.Unlock()
	require.NoError(t, exec1.AddInboundNative(native))
	metaAfterNative, ok := exec1.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, metaAfterNative.ChainRef)
	assert.Equal(t, "relay-uuid-1", metaAfterNative.ChainRef.RelayID)

	// Simulate fresh process Restore.
	h.mu.Lock()
	h.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	h.cliOutbounds = make(map[string]json.RawMessage)
	h.cliRules = make(map[string]string)
	h.mu.Unlock()
	h.fm.ReleasePort(36620)
	h.fm.ReleasePort(36621)
	h.fm.ReleasePort(36622)
	h.fm.ReleasePort(36623)

	// Corrupt ChainRefJSON on the outbound backing chain-bad-ref-type to verify graceful degradation.
	obBad, err := h.storeMgr.OutboundStore().Get(string(contracts.ContainerXray), "chain-bad-ref-type")
	require.NoError(t, err)
	require.NotNil(t, obBad)
	obBad.ChainRefJSON = "{not-valid-json"
	require.NoError(t, h.storeMgr.OutboundStore().Save(obBad))

	exec2 := h.newExecutor(t, "", "")
	require.NoError(t, exec2.Restore(context.Background()))

	restoredMeta, ok := exec2.GetInboundMeta("chain-ptr")
	require.True(t, ok)
	require.NotNil(t, restoredMeta.ChainRef)
	assert.Equal(t, "relay-uuid-1", restoredMeta.ChainRef.RelayID)
	assert.Equal(t, "exit-uuid-1", restoredMeta.ChainRef.ExitNodeID)

	restoredBadMeta, ok := exec2.GetInboundMeta("chain-bad-ref-type")
	require.True(t, ok)
	assert.Nil(t, restoredBadMeta.ChainRef)
}

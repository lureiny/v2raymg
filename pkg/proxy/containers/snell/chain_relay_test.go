package snell

import (
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnellContainer_ChainRelayEndpointProvider(t *testing.T) {
	sc, err := NewSnellContainer(SnellConfig{
		Listen:  "127.0.0.1",
		Port:    16160,
		PSK:     "snell-test-psk-001",
		Version: "v5.0.1",
	})
	require.NoError(t, err)

	var provider container.ChainRelayEndpointProvider = sc
	require.NotNil(t, provider)

	// Enabled default inbound resolves cleanly.
	spec, err := sc.ResolveRelayTarget(defaultInboundTag)
	require.NoError(t, err)
	assert.Equal(t, contracts.ContainerSnell, spec.ContainerType)
	assert.Equal(t, defaultInboundTag, spec.InboundTag)
	assert.Equal(t, contracts.ProtocolSnell, spec.Protocol)
	assert.Equal(t, uint32(16160), spec.TargetPort)
	assert.Equal(t, "tcp", spec.Network)
	assert.False(t, spec.NeedsAuthToken)

	// Unknown tag fails.
	_, err = sc.ResolveRelayTarget("other-snell")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	_, err = sc.BuildRelayURI("other-snell", "203.0.113.10", 30001, "", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Version parsing across v3/v4/v5/empty and remark fallback.
	for _, tc := range []struct {
		name       string
		cfgVersion string
		host       string
		port       uint32
		remark     string
		wantVer    int
		wantRemark string
	}{
		{"v5.0.1 with remark", "v5.0.1", "203.0.113.10", 31001, "hk-snell", 5, "hk-snell"},
		{"v4 with empty remark", "v4", "203.0.113.11", 31002, "", 4, defaultInboundTag},
		{"4 numeric", "4", "203.0.113.12", 31003, "sg-snell", 4, "sg-snell"},
		{"v3", "v3", "203.0.113.13", 31004, "jp-snell", 3, "jp-snell"},
		{"empty defaults to 5", "", "[2001:db8::5]", 31005, "v6-snell", 5, "v6-snell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc.mu.Lock()
			sc.cfg.Version = tc.cfgVersion
			sc.mu.Unlock()

			rawURI, err := sc.BuildRelayURI(defaultInboundTag, tc.host, tc.port, "", tc.remark)
			require.NoError(t, err)
			parsed, err := chain.ParseURI(rawURI)
			require.NoError(t, err)
			assert.Equal(t, contracts.ProtocolSnell, parsed.Protocol)
			assert.Equal(t, "snell-test-psk-001", parsed.Password)
			assert.Equal(t, tc.port, parsed.Port)
			assert.Equal(t, tc.wantVer, parsed.SnellVersion)
			assert.Equal(t, tc.wantRemark, parsed.Remark)
			proxyMap, err := chain.RenderMihomoProxy("test-snell", parsed)
			require.NoError(t, err)
			assert.Equal(t, "snell", proxyMap["type"])
			assert.Equal(t, tc.wantVer, proxyMap["version"])
		})
	}

	// Disabled inbound rejects both ResolveRelayTarget and BuildRelayURI.
	require.NoError(t, sc.RemoveInboundConfig(defaultInboundTag))
	_, err = sc.ResolveRelayTarget(defaultInboundTag)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")
	_, err = sc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 31001, "", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")

	// Re-enabled via FastAddInbound works again; empty PSK is rejected.
	require.NoError(t, sc.FastAddInbound(defaultInboundTag, nil))
	_, err = sc.ResolveRelayTarget(defaultInboundTag)
	require.NoError(t, err)

	sc.mu.Lock()
	sc.psk = ""
	sc.mu.Unlock()
	_, err = sc.ResolveRelayTarget(defaultInboundTag)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "psk")
	_, err = sc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 31001, "", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "psk")
}

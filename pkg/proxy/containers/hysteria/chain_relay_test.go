package hysteria

import (
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHysteriaContainer_ChainRelayEndpointProvider(t *testing.T) {
	hc, err := NewHysteriaContainer(HysteriaConfig{
		Listen:   "127.0.0.1",
		Port:     9443,
		Domain:   "hy2.example.com",
		CertFile: "/etc/certs/hy2.crt",
		KeyFile:  "/etc/certs/hy2.key",
	})
	require.NoError(t, err)

	var provider container.ChainRelayEndpointProvider = hc
	require.NotNil(t, provider)

	// Enabled default inbound resolves with NeedsAuthToken=true and udp network.
	spec, err := hc.ResolveRelayTarget(defaultInboundTag)
	require.NoError(t, err)
	assert.Equal(t, contracts.ContainerHysteria, spec.ContainerType)
	assert.Equal(t, defaultInboundTag, spec.InboundTag)
	assert.Equal(t, contracts.ProtocolHysteria2, spec.Protocol)
	assert.Equal(t, uint32(9443), spec.TargetPort)
	assert.Equal(t, "udp", spec.Network)
	assert.True(t, spec.NeedsAuthToken)

	// Unknown tag fails.
	_, err = hc.ResolveRelayTarget("unknown-hy2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	_, err = hc.BuildRelayURI("unknown-hy2", "203.0.113.10", 35001, "tok-1", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Empty authToken must be rejected.
	_, err = hc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 35001, "", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authToken")
	_, err = hc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 35001, "   ", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authToken")

	// Valid self-signed cert URI encodes sni + insecure=1 + fragment cleanly and parses back.
	rawURI, err := hc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 35001, "relay-tok-123", "HK Exit 01")
	require.NoError(t, err)
	parsed, err := chain.ParseURI(rawURI)
	require.NoError(t, err)
	assert.Equal(t, contracts.ProtocolHysteria2, parsed.Protocol)
	assert.Equal(t, "203.0.113.10", parsed.Host)
	assert.Equal(t, uint32(35001), parsed.Port)
	assert.Equal(t, "relay-tok-123", parsed.Password)
	assert.Equal(t, "hy2.example.com", parsed.SNI)
	assert.True(t, parsed.SkipCertVerify)
	assert.Equal(t, "HK Exit 01", parsed.Remark)
	proxyMap, err := chain.RenderMihomoProxy("hy2-relay", parsed)
	require.NoError(t, err)
	assert.Equal(t, "hysteria2", proxyMap["type"])
	assert.Equal(t, true, proxyMap["skip-cert-verify"])

	// ACME/domain-only (no CertFile) must NOT emit insecure=1, and empty remark falls back to tag.
	hcACME, err := NewHysteriaContainer(HysteriaConfig{
		Listen: "127.0.0.1",
		Port:   9444,
		Domain: "acme.example.com",
	})
	require.NoError(t, err)
	acmeURI, err := hcACME.BuildRelayURI(defaultInboundTag, "2001:db8::8", 35002, "tok-acme", "")
	require.NoError(t, err)
	assert.NotContains(t, acmeURI, "insecure=1")
	parsedACME, err := chain.ParseURI(acmeURI)
	require.NoError(t, err)
	assert.Equal(t, "2001:db8::8", parsedACME.Host)
	assert.Equal(t, uint32(35002), parsedACME.Port)
	assert.Equal(t, "tok-acme", parsedACME.Password)
	assert.Equal(t, "acme.example.com", parsedACME.SNI)
	assert.False(t, parsedACME.SkipCertVerify)
	assert.Equal(t, defaultInboundTag, parsedACME.Remark)

	// Disabled inbound rejects both ResolveRelayTarget and BuildRelayURI.
	require.NoError(t, hc.RemoveInboundConfig(defaultInboundTag))
	_, err = hc.ResolveRelayTarget(defaultInboundTag)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")
	_, err = hc.BuildRelayURI(defaultInboundTag, "203.0.113.10", 35001, "relay-tok-123", "exit")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disabled")

	// Re-enabling works.
	require.NoError(t, hc.FastAddInbound(defaultInboundTag, nil))
	_, err = hc.ResolveRelayTarget(defaultInboundTag)
	require.NoError(t, err)
}

package singbox

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

var _ container.ChainRelayEndpointProvider = (*SingboxContainer)(nil)

// ResolveRelayTarget resolves the local inbound target metadata for cluster-internal
// chain relay provisioning. Only active direct inbounds may be exposed as relay targets.
func (c *SingboxContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if c == nil {
		return nil, fmt.Errorf("singbox: container is nil")
	}
	if c.isClosed() {
		return nil, fmt.Errorf("singbox: container is closed")
	}
	if inboundTag == "" {
		return nil, fmt.Errorf("singbox: inbound tag must not be empty")
	}

	inb, err := c.snapshotRelayInbound(inboundTag)
	if err != nil {
		return nil, err
	}
	port := inb.Port()
	if port == 0 || port > 65535 {
		return nil, fmt.Errorf("singbox: inbound %q has invalid port %d", inboundTag, port)
	}
	proto := inb.Protocol()
	if !isSingboxRelayProtocolSupported(proto) {
		return nil, fmt.Errorf("singbox: inbound %q protocol %q does not support cluster chain relay downstream", inboundTag, proto)
	}

	network := "tcp"
	if proto == contracts.ProtocolHysteria2 || proto == contracts.ProtocolTUIC {
		network = "udp"
	}

	return &container.RelayTargetSpec{
		ContainerType:  contracts.ContainerSingbox,
		InboundTag:     inboundTag,
		Protocol:       proto,
		TargetPort:     port,
		Network:        network,
		NeedsAuthToken: false,
	}, nil
}

// BuildRelayURI constructs a client-side outbound URI targeting the provisioned
// forward relay endpoint (host:bindPort) using the inbound's credentials and
// transport/security settings.
func (c *SingboxContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, _ string, remark string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("singbox: container is nil")
	}
	if c.isClosed() {
		return "", fmt.Errorf("singbox: container is closed")
	}
	if inboundTag == "" {
		return "", fmt.Errorf("singbox: inbound tag must not be empty")
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return "", fmt.Errorf("singbox: relay host must not be empty")
	}
	if bindPort == 0 || bindPort > 65535 {
		return "", fmt.Errorf("singbox: invalid relay bind port %d", bindPort)
	}

	inb, err := c.snapshotRelayInbound(inboundTag)
	if err != nil {
		return "", err
	}

	nodeName := strings.TrimSpace(remark)
	if nodeName == "" {
		nodeName = inboundTag
	}

	spec, err := buildSubscriptionSpecWithNodeName(inb, host, bindPort, "", nodeName)
	if err != nil {
		return "", err
	}
	return spec.URI, nil
}

func (c *SingboxContainer) snapshotRelayInbound(inboundTag string) (*SingboxInbound, error) {
	c.inboundsMu.Lock()
	inb, ok := c.inbounds[inboundTag]
	c.inboundsMu.Unlock()
	if !ok || inb == nil {
		return nil, fmt.Errorf("singbox: inbound %q not found", inboundTag)
	}
	if inb.removed.Load() {
		return nil, fmt.Errorf("singbox: inbound %q has been removed", inboundTag)
	}
	if inb.Meta().InboundType == contracts.InboundTypeChain {
		return nil, fmt.Errorf("nesting forbidden: inbound %q is a chain inbound; only direct inbounds can be chain targets", inboundTag)
	}
	return inb, nil
}

func isSingboxRelayProtocolSupported(p contracts.Protocol) bool {
	switch p {
	case contracts.ProtocolVLess,
		contracts.ProtocolVMess,
		contracts.ProtocolTrojan,
		contracts.ProtocolShadowsocks,
		contracts.ProtocolHysteria2,
		contracts.ProtocolTUIC,
		contracts.ProtocolAnyTLS:
		return true
	default:
		return false
	}
}

func extractChainRefParam(params map[string]any) *contracts.ChainRef {
	if len(params) == 0 {
		return nil
	}
	raw, ok := params["chain_ref"]
	if !ok || raw == nil {
		return nil
	}
	var ref *contracts.ChainRef
	switch v := raw.(type) {
	case *contracts.ChainRef:
		if v != nil {
			ref = v.Clone()
		}
	case contracts.ChainRef:
		ref = v.Clone()
	default:
		return nil
	}
	if ref == nil || ref.IsEmpty() {
		return nil
	}
	return ref
}

func marshalChainRefJSON(ref *contracts.ChainRef) string {
	if ref == nil || ref.IsEmpty() {
		return ""
	}
	b, err := json.Marshal(ref)
	if err != nil {
		return ""
	}
	return string(b)
}

func unmarshalChainRefJSON(raw string) (*contracts.ChainRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var ref contracts.ChainRef
	if err := json.Unmarshal([]byte(trimmed), &ref); err != nil {
		return nil, err
	}
	if ref.IsEmpty() {
		return nil, nil
	}
	return &ref, nil
}

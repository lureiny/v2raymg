package xray

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

var _ container.ChainRelayEndpointProvider = (*Executor)(nil)

// ResolveRelayTarget resolves the local inbound target metadata for cluster-internal
// chain relay provisioning. Only active direct inbounds using supported protocols
// may be exposed as relay targets.
func (e *Executor) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if e == nil {
		return nil, fmt.Errorf("xray: executor is nil")
	}
	if inboundTag == "" {
		return nil, fmt.Errorf("xray: inbound tag must not be empty")
	}

	in, err := e.snapshotRelayInbound(inboundTag)
	if err != nil {
		return nil, err
	}
	if in.port == 0 || in.port > 65535 {
		return nil, fmt.Errorf("xray: inbound %q has invalid port %d", inboundTag, in.port)
	}
	if !isXrayRelayProtocolSupported(in.protocol) {
		return nil, fmt.Errorf("xray: inbound %q protocol %q does not support cluster chain relay downstream (supported: vless, vmess, trojan, shadowsocks)", inboundTag, in.protocol)
	}
	if _, err := extractCredential(in, contracts.UserSpec{}); err != nil {
		return nil, fmt.Errorf("xray: inbound %q missing relay credential: %w", inboundTag, err)
	}

	return &container.RelayTargetSpec{
		ContainerType:  contracts.ContainerXray,
		InboundTag:     inboundTag,
		Protocol:       in.protocol,
		TargetPort:     in.port,
		Network:        "tcp",
		NeedsAuthToken: false,
	}, nil
}

// BuildRelayURI constructs a client-side outbound URI targeting the provisioned
// forward relay endpoint (host:bindPort) with the inbound's credentials and
// transport/security settings.
func (e *Executor) BuildRelayURI(inboundTag, host string, bindPort uint32, _ string, remark string) (string, error) {
	if e == nil {
		return "", fmt.Errorf("xray: executor is nil")
	}
	if inboundTag == "" {
		return "", fmt.Errorf("xray: inbound tag must not be empty")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("xray: relay host must not be empty")
	}
	if bindPort == 0 || bindPort > 65535 {
		return "", fmt.Errorf("xray: invalid relay bind port %d", bindPort)
	}

	in, err := e.snapshotRelayInbound(inboundTag)
	if err != nil {
		return "", err
	}
	if !isXrayRelayProtocolSupported(in.protocol) {
		return "", fmt.Errorf("xray: inbound %q protocol %q does not support cluster chain relay downstream (supported: vless, vmess, trojan, shadowsocks)", inboundTag, in.protocol)
	}

	password, err := extractCredential(in, contracts.UserSpec{})
	if err != nil {
		return "", err
	}
	extensions := buildSubscriptionExtensions(in, contracts.UserSpec{})

	nodeName := strings.TrimSpace(remark)
	if nodeName == "" {
		nodeName = inboundTag
	}

	targetHost := formatXrayRelayHost(in.protocol, host)
	spec := contracts.SubscriptionSpec{
		Protocol:   in.protocol,
		Host:       targetHost,
		Port:       bindPort,
		Password:   password,
		NodeName:   nodeName,
		InboundTag: inboundTag,
		Extensions: extensions,
	}
	return generateURI(spec)
}

func (e *Executor) snapshotRelayInbound(inboundTag string) (*XrayInbound, error) {
	e.inboundsMu.RLock()
	in, ok := e.inbounds[inboundTag]
	e.inboundsMu.RUnlock()
	if !ok || in == nil {
		return nil, fmt.Errorf("xray: inbound %q not found", inboundTag)
	}
	if in.removed.Load() {
		return nil, fmt.Errorf("xray: inbound %q has been removed", inboundTag)
	}
	if in.GetInboundType() == contracts.InboundTypeChain {
		return nil, fmt.Errorf("nesting forbidden: inbound %q is a chain inbound; only direct inbounds can be chain targets", inboundTag)
	}
	return in, nil
}

func isXrayRelayProtocolSupported(p contracts.Protocol) bool {
	switch p {
	case contracts.ProtocolVLess,
		contracts.ProtocolVMess,
		contracts.ProtocolTrojan,
		contracts.ProtocolShadowsocks:
		return true
	default:
		return false
	}
}

func formatXrayRelayHost(protocol contracts.Protocol, host string) string {
	trimmed := strings.TrimSpace(host)
	if protocol == contracts.ProtocolVMess {
		return strings.Trim(trimmed, "[]")
	}
	if strings.Contains(trimmed, ":") && !strings.HasPrefix(trimmed, "[") {
		return "[" + trimmed + "]"
	}
	return trimmed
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

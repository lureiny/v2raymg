package snell

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
)

var _ container.ChainRelayEndpointProvider = (*SnellContainer)(nil)

// ResolveRelayTarget resolves the default Snell inbound target for
// cluster-internal chain relay provisioning.
func (sc *SnellContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if sc == nil {
		return nil, fmt.Errorf("snell: container is nil")
	}
	if inboundTag != defaultInboundTag {
		return nil, fmt.Errorf("snell: inbound %q not found", inboundTag)
	}

	sc.mu.Lock()
	enabled := sc.inboundEnabled
	port := sc.cfg.Port
	psk := sc.psk
	sc.mu.Unlock()

	if !enabled {
		return nil, fmt.Errorf("snell: inbound %q is disabled", inboundTag)
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("snell: invalid port %d", port)
	}
	if psk == "" {
		return nil, fmt.Errorf("snell: psk is empty")
	}

	return &container.RelayTargetSpec{
		ContainerType:  contracts.ContainerSnell,
		InboundTag:     defaultInboundTag,
		Protocol:       contracts.ProtocolSnell,
		TargetPort:     uint32(port),
		Network:        "tcp",
		NeedsAuthToken: false,
	}, nil
}

// BuildRelayURI constructs a snell:// outbound URI targeting the provisioned
// forward relay endpoint (host:bindPort) using the container's PSK and version.
func (sc *SnellContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, _ string, remark string) (string, error) {
	if sc == nil {
		return "", fmt.Errorf("snell: container is nil")
	}
	if inboundTag != defaultInboundTag {
		return "", fmt.Errorf("snell: inbound %q not found", inboundTag)
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return "", fmt.Errorf("snell: relay host must not be empty")
	}
	if bindPort == 0 || bindPort > 65535 {
		return "", fmt.Errorf("snell: invalid relay bind port %d", bindPort)
	}

	sc.mu.Lock()
	enabled := sc.inboundEnabled
	psk := sc.psk
	version := sc.cfg.Version
	sc.mu.Unlock()

	if !enabled {
		return "", fmt.Errorf("snell: inbound %q is disabled", inboundTag)
	}
	if psk == "" {
		return "", fmt.Errorf("snell: psk is empty")
	}

	nodeName := strings.TrimSpace(remark)
	if nodeName == "" {
		nodeName = defaultInboundTag
	}

	node := &codec.SnellNode{
		NodeName: nodeName,
		Host:     host,
		Port:     bindPort,
		PSK:      psk,
		Version:  parseSnellVersionNumber(version),
	}
	return node.Encode(), nil
}

func parseSnellVersionNumber(raw string) int {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return 5
	}
	if dot := strings.IndexByte(v, '.'); dot >= 0 {
		v = v[:dot]
	}
	switch v {
	case "3":
		return 3
	case "4":
		return 4
	case "5":
		return 5
	default:
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 5 {
			return n
		}
		return 5
	}
}

package hysteria

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

var _ container.ChainRelayEndpointProvider = (*HysteriaContainer)(nil)

// ResolveRelayTarget resolves the default Hysteria2 inbound target for
// cluster-internal chain relay provisioning. Hysteria2 requires a per-relay
// authToken validated via the local HTTP auth callback.
func (hc *HysteriaContainer) ResolveRelayTarget(inboundTag string) (*container.RelayTargetSpec, error) {
	if hc == nil {
		return nil, fmt.Errorf("hysteria: container is nil")
	}
	if inboundTag != defaultInboundTag {
		return nil, fmt.Errorf("hysteria: inbound %q not found", inboundTag)
	}

	hc.mu.Lock()
	enabled := hc.inboundEnabled
	port := hc.cfg.Port
	hc.mu.Unlock()

	if !enabled {
		return nil, fmt.Errorf("hysteria: inbound %q is disabled", inboundTag)
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("hysteria: invalid port %d", port)
	}

	return &container.RelayTargetSpec{
		ContainerType:  contracts.ContainerHysteria,
		InboundTag:     defaultInboundTag,
		Protocol:       contracts.ProtocolHysteria2,
		TargetPort:     uint32(port),
		Network:        "udp",
		NeedsAuthToken: true,
	}, nil
}

// BuildRelayURI constructs a hysteria2:// outbound URI targeting the provisioned
// UDP forward relay endpoint (host:bindPort) using the minted authToken.
func (hc *HysteriaContainer) BuildRelayURI(inboundTag, host string, bindPort uint32, authToken, remark string) (string, error) {
	if hc == nil {
		return "", fmt.Errorf("hysteria: container is nil")
	}
	if inboundTag != defaultInboundTag {
		return "", fmt.Errorf("hysteria: inbound %q not found", inboundTag)
	}
	if strings.TrimSpace(authToken) == "" {
		return "", fmt.Errorf("hysteria: authToken is required for relay URI")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("hysteria: relay host must not be empty")
	}
	if bindPort == 0 || bindPort > 65535 {
		return "", fmt.Errorf("hysteria: invalid relay bind port %d", bindPort)
	}

	hc.mu.Lock()
	enabled := hc.inboundEnabled
	certFile := hc.cfg.CertFile
	domain := hc.cfg.Domain
	cfgHost := hc.cfg.Host
	hc.mu.Unlock()

	if !enabled {
		return "", fmt.Errorf("hysteria: inbound %q is disabled", inboundTag)
	}

	nodeName := strings.TrimSpace(remark)
	if nodeName == "" {
		nodeName = defaultInboundTag
	}
	sni := strings.TrimSpace(domain)
	if sni == "" {
		sni = strings.TrimSpace(cfgHost)
	}

	return buildHysteria2URI(authToken, host, bindPort, certFile, sni, nodeName), nil
}

func buildHysteria2URI(password, host string, port uint32, certFile, sni, nodeName string) string {
	q := url.Values{}
	if sni != "" {
		q.Set("sni", sni)
	}
	if certFile != "" {
		// self-signed cert → insecure=1
		q.Set("insecure", "1")
	}
	suffix := "/"
	if encoded := q.Encode(); encoded != "" {
		suffix = "/?" + encoded
	}
	hp := net.JoinHostPort(strings.Trim(strings.TrimSpace(host), "[]"), strconv.FormatUint(uint64(port), 10))
	return fmt.Sprintf("hysteria2://%s@%s%s#%s",
		url.User(password).String(),
		hp,
		suffix,
		(&url.URL{Fragment: nodeName}).EscapedFragment(),
	)
}

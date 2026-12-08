package protocolparams

import (
	"fmt"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// parseTrojan fills the Trojan slot of a ProtocolParams from the raw request map.
//
// Contract:
//
//   - KeyPassword is required — caller-supplied or fabricated by FillDefaults.
//   - Transport defaults to TCP. All transports accepted by parseTransport
//     (tcp, ws, grpc, httpupgrade, xhttp, splithttp, h2) are allowed here;
//     container-specific listener restrictions (such as mihomo accepting
//     only tcp / ws / grpc) are enforced at the container validation layer.
//   - Security defaults to TLS. Trojan is TLS-based at the wire level; explicit
//     security=none is rejected. Reality is allowed and carries its key material
//     through SecuritySpec.Reality.
func parseTrojan(raw map[string]any, pp *ProtocolParams) error {
	password, err := requireString(raw, KeyPassword)
	if err != nil {
		return fmt.Errorf("trojan: %w", err)
	}

	transport, err := parseTransport(raw)
	if err != nil {
		return fmt.Errorf("trojan: %w", err)
	}
	if transport == nil {
		transport = &TransportSpec{Kind: contracts.TransportTCP}
	}

	security, err := parseSecurity(raw)
	if err != nil {
		return fmt.Errorf("trojan: %w", err)
	}
	if security == nil {
		tls, err := parseTLS(raw)
		if err != nil {
			return fmt.Errorf("trojan: %w", err)
		}
		security = &SecuritySpec{Kind: contracts.SecurityTLS, TLS: tls}
	}
	switch security.Kind {
	case contracts.SecurityTLS, contracts.SecurityReality:
		// ok
	case contracts.SecurityNone:
		return fmt.Errorf("%w: trojan requires tls or reality security", ErrInvalidCombination)
	default:
		return fmt.Errorf("%w: trojan security %q not supported", ErrInvalidCombination, security.Kind)
	}

	pp.Transport = transport
	pp.Security = security
	pp.Trojan = &TrojanParams{Password: password}
	return nil
}

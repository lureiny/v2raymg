package protocolparams

import (
	"fmt"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// parseVLESS fills in the VLESS-specific slot of a ProtocolParams from the
// raw request map.
//
// Contract:
//
//   - KeyUUID is required — either caller-supplied or fabricated by
//     FillDefaults (T-M-P1-10 extends FillDefaults to fill vless uuid).
//   - KeyFlow is optional — empty is canonical plain mode; callers that
//     want xtls-rprx-vision pass it explicitly. Validation of
//     flow×transport combinations is left to the container/adapter;
//     parseVLESS only enforces the shape.
//   - KeyDecryption is optional — defaults to "none" if unset.
//   - Transport defaults to TCP when KeyTransport is absent. All
//     transports accepted by parseTransport (tcp, ws, grpc, httpupgrade,
//     xhttp, splithttp, h2) are allowed here; container-specific listener
//     restrictions (such as mihomo rejecting httpupgrade/h2) are enforced
//     by each container's validation layer.
//   - Security may be none / tls / reality. Flow=xtls-rprx-vision is
//     conventional for reality but not enforced here.
func parseVLESS(raw map[string]any, pp *ProtocolParams) error {
	uuid, err := requireString(raw, KeyUUID)
	if err != nil {
		return fmt.Errorf("vless: %w", err)
	}

	transport, err := parseTransport(raw)
	if err != nil {
		return fmt.Errorf("vless: %w", err)
	}
	if transport == nil {
		transport = &TransportSpec{Kind: contracts.TransportTCP}
	}

	security, err := parseSecurity(raw)
	if err != nil {
		return fmt.Errorf("vless: %w", err)
	}

	decryption := optionalString(raw, KeyDecryption)
	if decryption == "" {
		decryption = "none"
	}

	pp.Transport = transport
	pp.Security = security
	pp.VLESS = &VLESSParams{
		UUID:       uuid,
		Flow:       optionalString(raw, KeyFlow),
		Decryption: decryption,
	}
	return nil
}

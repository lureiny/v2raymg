// Package codec provides typed Encode/Decode for proxy subscription URIs.
//
// Each supported protocol (VLESS, VMess, Trojan, Shadowsocks, Hysteria2,
// TUIC, Snell) has a concrete Node struct that implements the Node interface.
// Callers Decode a raw URI once to get a typed struct, then access its fields
// directly or Encode it back to a URI for another client format.
//
// Usage:
//
//	node, err := codec.Decode("vless://uuid@host:443?security=tls&...")
//	if vl, ok := node.(*VLessNode); ok {
//	    // access vl.Security, vl.Transport, vl.RealityPublicKey, etc.
//	}
package codec

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// ErrUnsupportedScheme is returned by Decode when the input does not look like
// a URI we can dispatch — either because the scheme prefix is missing entirely
// or because no decoder is registered for it. Callers can test
// errors.Is(err, ErrUnsupportedScheme) to distinguish "not our URI" (typical:
// silently skip) from a real decode failure on a known scheme (typical: log
// and investigate).
var ErrUnsupportedScheme = errors.New("unsupported URI scheme")

// Node is the common interface implemented by every protocol node struct.
// It carries only what's needed to dispatch and re-encode a node; richer field
// access is done by type-asserting to the concrete struct.
type Node interface {
	Protocol() contracts.Protocol
	Encode() string
}

// Decode dispatches a proxy URI to the protocol decoder matched by its scheme.
// The scheme is extracted by hand (not url.Parse) as a cheap dispatch; each
// concrete decoder still does a full parse of its own input.
func Decode(uri string) (Node, error) {
	idx := strings.Index(uri, "://")
	if idx <= 0 {
		return nil, fmt.Errorf("%w: missing scheme", ErrUnsupportedScheme)
	}
	rawScheme := uri[:idx]
	if !isValidURIScheme(rawScheme) {
		return nil, fmt.Errorf("%w: invalid scheme", ErrUnsupportedScheme)
	}
	scheme := strings.ToLower(rawScheme)
	dec, ok := decoders[scheme]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedScheme, scheme)
	}
	return dec(uri)
}

var decoders = map[string]func(string) (Node, error){
	"vless":     func(u string) (Node, error) { return DecodeVLess(u) },
	"vmess":     func(u string) (Node, error) { return DecodeVMess(u) },
	"trojan":    func(u string) (Node, error) { return DecodeTrojan(u) },
	"ss":        func(u string) (Node, error) { return DecodeShadowsocks(u) },
	"hysteria2": func(u string) (Node, error) { return DecodeHysteria2(u) },
	"hy2":       func(u string) (Node, error) { return DecodeHysteria2(u) },
	"tuic":      func(u string) (Node, error) { return DecodeTuic(u) },
	"anytls":    func(u string) (Node, error) { return DecodeAnyTLS(u) },
	"snell":     func(u string) (Node, error) { return DecodeSnell(u) },
	"socks5":    func(u string) (Node, error) { return DecodeSOCKS5(u) },
	"socks":     func(u string) (Node, error) { return DecodeSOCKS5(u) },
	"socks5h":   func(u string) (Node, error) { return DecodeSOCKS5(u) },
	"http":      func(u string) (Node, error) { return DecodeHTTP(u) },
	"https":     func(u string) (Node, error) { return DecodeHTTP(u) },
}

// hostPort formats host:port; wraps IPv6 literals in brackets per RFC 3986.
// If host already carries a single pair of outer brackets, it avoids double-bracketing.
func hostPort(host string, port uint32) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func parseValidPort(proto, portStr string) (uint32, error) {
	port, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil || port == 0 || port > 65535 {
		if proto == "" {
			return 0, errors.New("missing or invalid port")
		}
		return 0, fmt.Errorf("%s: missing or invalid port", proto)
	}
	return uint32(port), nil
}

func validateAuthorityHost(proto, rawAuthority, host string) error {
	prefix := ""
	if proto != "" {
		prefix = proto + ": "
	}
	if host == "" {
		return fmt.Errorf("%sempty host", prefix)
	}
	if strings.ContainsAny(host, "[]") {
		return fmt.Errorf("%sinvalid IPv6 host", prefix)
	}
	bracketed := strings.HasPrefix(rawAuthority, "[")
	if bracketed || strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return fmt.Errorf("%sinvalid IPv6 host", prefix)
		}
	}
	return nil
}

func parseURLHostPort(proto string, u *url.URL) (string, uint32, error) {
	host := u.Hostname()
	if err := validateAuthorityHost(proto, u.Host, host); err != nil {
		return "", 0, err
	}
	port, err := parseValidPort(proto, u.Port())
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// isValidURIScheme checks RFC 3986 §3.1 scheme syntax: ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ).
// Rejects malformed prefixes like "user:secret" so embedded credentials are never echoed as schemes.
func isValidURIScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 {
			if !isAlpha {
				return false
			}
			continue
		}
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// sanitizeURLError strips the raw URL/authority and any echoed URI fragments
// (such as `invalid port ":SECRET" after host`, escape bytes, or invalid host
// characters) from *url.Error / *net.AddrError so credentials inside malformed
// URIs never leak into error strings, RPC responses, or logs.
func sanitizeURLError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return sanitizeURLError(ue.Err)
	}
	var escErr url.EscapeError
	if errors.As(err, &escErr) {
		return errors.New("invalid URL escape")
	}
	var hostErr url.InvalidHostError
	if errors.As(err, &hostErr) {
		return errors.New("invalid character in host name")
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) && addrErr.Err != "" {
		return errors.New(addrErr.Err)
	}
	// Go's net/url.parseAuthority formats `invalid port %q after host`, which
	// echoes `:SECRET` verbatim when '@' is missing from `scheme://user:SECRET`.
	if strings.HasPrefix(err.Error(), "invalid port ") {
		return errors.New("invalid port after host")
	}
	return err
}

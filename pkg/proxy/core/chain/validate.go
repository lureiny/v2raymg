package chain

import (
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

var ipv4ThisNetworkPrefix = netip.MustParsePrefix("0.0.0.0/8")

// AddressPolicy implements Confirmed Decision #1 (Plan A) for backend chain targets:
//   - Unconditionally rejects empty host, out-of-range ports, unspecified, multicast,
//     broadcast, link-local / cloud metadata (169.254.0.0/16, fe80::/10), and any
//     target matching loopback or LocalHosts whose port is reserved or allocated.
//   - Allows public IPs, DDNS domains (without resolving/pinning DNS), Tailscale CGNAT
//     (100.64.0.0/10), RFC1918 private ranges, and IPv6 ULA (fc00::/7).
//   - Rejects loopback (127.0.0.0/8, ::1, localhost) unless AllowLoopback is true.
type AddressPolicy struct {
	AllowLoopback   bool
	LocalHosts      []string
	ReservedPorts   map[uint32]struct{}
	IsPortAllocated func(uint32) bool
}

// ParseAndValidate parses rawURI and validates the resulting OutboundSpec
// against policy.
func ParseAndValidate(rawURI string, policy AddressPolicy) (*OutboundSpec, error) {
	spec, err := ParseURI(rawURI)
	if err != nil {
		return nil, err
	}
	if err := ValidateSpec(spec, policy); err != nil {
		return nil, err
	}
	return spec, nil
}

// ValidateSpec validates spec against policy without performing DNS resolution.
func ValidateSpec(spec *OutboundSpec, policy AddressPolicy) error {
	if spec == nil {
		return fmt.Errorf("chain: nil outbound spec")
	}

	host := cleanHostLiteral(spec.Host)
	if host == "" {
		return fmt.Errorf("chain: empty target host")
	}
	if spec.Port == 0 || spec.Port > 65535 {
		return fmt.Errorf("chain: target port %d out of range [1, 65535]", spec.Port)
	}

	var portRanges []portRange
	if spec.Ports != "" {
		var err error
		portRanges, err = parsePortRanges(spec.Ports)
		if err != nil {
			return err
		}
	}

	// Check if host is an IP literal (handle IPv6 zones cleanly).
	if ip, err := netip.ParseAddr(host); err == nil {
		if err := validateIPTarget(ip, spec.Port, policy); err != nil {
			return err
		}
		normIP := ip.WithZone("").Unmap()
		if len(portRanges) > 0 && (normIP.IsLoopback() || policy.matchesLocalIP(normIP)) {
			return validateLocalPortRanges(normIP.String(), portRanges, policy)
		}
		return nil
	}

	// Domain / hostname validation (never resolve DNS so DDNS stays fresh).
	if err := validateDomainSyntax(host); err != nil {
		return err
	}

	// Reject trailing-dot IP literals (e.g. "127.0.0.1.", "169.254.169.254.")
	// and non-standard inet_aton numeric IPv4 forms (e.g. "127.1", "2130706433",
	// "0177.0.0.1", "0x7f000001") that would otherwise bypass IP policy checks.
	trimmedHost := strings.TrimRight(host, ".")
	if trimmedHost == "" {
		return fmt.Errorf("chain: empty target host")
	}
	if trimmedHost != host {
		if _, err := netip.ParseAddr(trimmedHost); err == nil {
			return fmt.Errorf("chain: trailing-dot IP literal %q is not allowed", spec.Host)
		}
	}
	if isNumericIPv4Literal(trimmedHost) {
		return fmt.Errorf("chain: non-standard numeric IPv4 host %q is not allowed", spec.Host)
	}

	isLoopbackHost := isLocalhostDomain(host)
	if isLoopbackHost && !policy.AllowLoopback {
		return fmt.Errorf("chain: loopback target %q rejected (allow_loopback_chain_target is disabled)", spec.Host)
	}

	if isLoopbackHost || policy.matchesLocalDomain(host) {
		if policy.isPortProtected(spec.Port) {
			return fmt.Errorf("chain: local target %s:%d hits reserved or allocated port", spec.Host, spec.Port)
		}
		if len(portRanges) > 0 {
			return validateLocalPortRanges(spec.Host, portRanges, policy)
		}
	}

	return nil
}

type portRange struct {
	start uint32
	end   uint32
}

func parsePortRanges(raw string) ([]portRange, error) {
	parts := strings.Split(raw, ",")
	out := make([]portRange, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		sepIdx := strings.IndexAny(token, "-:")
		if sepIdx < 0 {
			p, err := parsePortUint32(token)
			if err != nil {
				return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
			}
			out = append(out, portRange{start: p, end: p})
			continue
		}
		left := strings.TrimSpace(token[:sepIdx])
		right := strings.TrimSpace(token[sepIdx+1:])
		if strings.ContainsAny(right, "-:") {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		start, err := parsePortUint32(left)
		if err != nil {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		end, err := parsePortUint32(right)
		if err != nil || start > end {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		out = append(out, portRange{start: start, end: end})
	}
	return out, nil
}

func parsePortUint32(s string) (uint32, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port out of range")
	}
	return uint32(p), nil
}

func mergePortRanges(ranges []portRange) []portRange {
	if len(ranges) <= 1 {
		return ranges
	}
	sorted := append([]portRange(nil), ranges...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].start != sorted[j].start {
			return sorted[i].start < sorted[j].start
		}
		return sorted[i].end < sorted[j].end
	})
	merged := []portRange{sorted[0]}
	for _, r := range sorted[1:] {
		last := &merged[len(merged)-1]
		if r.start <= last.end+1 {
			if r.end > last.end {
				last.end = r.end
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func validateLocalPortRanges(host string, ranges []portRange, policy AddressPolicy) error {
	merged := mergePortRanges(ranges)
	for rp := range policy.ReservedPorts {
		for _, r := range merged {
			if rp >= r.start && rp <= r.end {
				return fmt.Errorf("chain: local target %s port range hits reserved port %d", host, rp)
			}
		}
	}
	if policy.IsPortAllocated != nil {
		for _, r := range merged {
			for p := r.start; p <= r.end; p++ {
				if policy.IsPortAllocated(p) {
					return fmt.Errorf("chain: local target %s port range hits allocated port %d", host, p)
				}
			}
		}
	}
	return nil
}

func validateIPTarget(rawIP netip.Addr, port uint32, policy AddressPolicy) error {
	ip := rawIP.WithZone("").Unmap()
	if !ip.IsValid() {
		return fmt.Errorf("chain: invalid IP address %q", rawIP.String())
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("chain: unspecified address %s is not allowed", ip)
	}
	if ip.Is4() && ipv4ThisNetworkPrefix.Contains(ip) {
		return fmt.Errorf("chain: this-network address %s (0.0.0.0/8) is not allowed", ip)
	}
	if ip.IsMulticast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return fmt.Errorf("chain: multicast address %s is not allowed", ip)
	}
	if ip.IsLinkLocalUnicast() {
		return fmt.Errorf("chain: link-local / cloud metadata address %s is not allowed", ip)
	}
	if ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return fmt.Errorf("chain: broadcast address %s is not allowed", ip)
	}
	if !ip.IsGlobalUnicast() && !ip.IsLoopback() {
		return fmt.Errorf("chain: non-unicast address %s is not allowed", ip)
	}

	isLoopback := ip.IsLoopback()
	if isLoopback && !policy.AllowLoopback {
		return fmt.Errorf("chain: loopback target %s rejected (allow_loopback_chain_target is disabled)", ip)
	}

	if (isLoopback || policy.matchesLocalIP(ip)) && policy.isPortProtected(port) {
		return fmt.Errorf("chain: local target %s:%d hits reserved or allocated port", ip, port)
	}

	return nil
}

func (p AddressPolicy) isPortProtected(port uint32) bool {
	if _, reserved := p.ReservedPorts[port]; reserved {
		return true
	}
	if p.IsPortAllocated != nil && p.IsPortAllocated(port) {
		return true
	}
	return false
}

func (p AddressPolicy) matchesLocalIP(target netip.Addr) bool {
	for _, entry := range p.LocalHosts {
		clean := cleanHostLiteral(entry)
		if clean == "" {
			continue
		}
		if addr, err := netip.ParseAddr(clean); err == nil {
			if addr.WithZone("").Unmap() == target {
				return true
			}
		}
	}
	return false
}

func (p AddressPolicy) matchesLocalDomain(target string) bool {
	normTarget := normalizeDomain(target)
	for _, entry := range p.LocalHosts {
		clean := cleanHostLiteral(entry)
		if clean == "" {
			continue
		}
		if _, err := netip.ParseAddr(clean); err == nil {
			continue
		}
		if normalizeDomain(clean) == normTarget {
			return true
		}
	}
	return false
}

func cleanHostLiteral(host string) string {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.TrimSpace(h)
}

func normalizeDomain(host string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
}

func isLocalhostDomain(host string) bool {
	d := normalizeDomain(host)
	return d == "localhost" || strings.HasSuffix(d, ".localhost")
}

func validateDomainSyntax(host string) error {
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return fmt.Errorf("chain: target host %q contains empty domain label", host)
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("chain: target host %q contains invalid whitespace or control character", host)
		}
		switch r {
		case '/', '\\', '?', '#', '@', ':', '[', ']', '%':
			return fmt.Errorf("chain: target host %q contains invalid delimiter %q", host, r)
		}
	}
	return nil
}

// isNumericIPv4Literal reports whether host looks like an inet_aton / WHATWG
// numeric IPv4 literal (1-4 dot-separated decimal, octal, or 0x-prefixed hex
// integers, e.g. "127.1", "2130706433", "0177.0.0.1", "0x7f000001").
func isNumericIPv4Literal(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if !isInetAtonPart(p) {
			return false
		}
	}
	return true
}

func isInetAtonPart(s string) bool {
	if s == "" {
		return false
	}
	if len(s) > 2 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
		for i := 2; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

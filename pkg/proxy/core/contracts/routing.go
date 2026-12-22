package contracts

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	// RoutingTargetDirect routes matched traffic directly without an outbound proxy.
	RoutingTargetDirect = "direct"
	// RoutingTargetBlock drops/rejects matched traffic.
	RoutingTargetBlock = "block"
	// RoutingRuleKernelTagPrefix prefixes custom routing rule tags inside container kernels.
	RoutingRuleKernelTagPrefix = "__route__:"
)

var (
	// ErrRoutingRuleExists is returned when adding a routing rule whose tag already exists.
	ErrRoutingRuleExists = errors.New("routing rule already exists")
	// ErrRoutingRuleNotFound is returned when referencing a routing rule tag that does not exist.
	ErrRoutingRuleNotFound = errors.New("routing rule not found")
	// ErrRoutingRuleNotSupported is returned when a container does not support routing rules.
	ErrRoutingRuleNotSupported = errors.New("routing rule not supported")
)

// RoutingRuleSpec defines a server-side routing rule scoped to a container.
// RemoteHash, RemoteUpdatedAt, RemoteEntryCount, and RemoteLastError are
// runtime-only status fields and are not persisted in SQLite.
type RoutingRuleSpec struct {
	Tag           string        `json:"tag"`
	ContainerType ContainerType `json:"container_type"`
	Priority      int32         `json:"priority"`
	Enabled       bool          `json:"enabled"`
	OutboundTag   string        `json:"outbound_tag"`
	Inbounds      []string      `json:"inbounds,omitempty"`
	Domain        []string      `json:"domain,omitempty"`
	DomainSuffix  []string      `json:"domain_suffix,omitempty"`
	DomainKeyword []string      `json:"domain_keyword,omitempty"`
	IPCIDR        []string      `json:"ip_cidr,omitempty"`
	Ports         []string      `json:"ports,omitempty"`
	Network       string        `json:"network,omitempty"`
	RemoteURL     string        `json:"remote_url,omitempty"`
	Remark        string        `json:"remark,omitempty"`
	CreatedAt     int64         `json:"created_at,omitempty"`
	UpdatedAt     int64         `json:"updated_at,omitempty"`

	// Runtime-only remote status fields (NOT persisted in SQLite).
	RemoteHash       string `json:"remote_hash,omitempty"`
	RemoteUpdatedAt  int64  `json:"remote_updated_at,omitempty"`
	RemoteEntryCount int    `json:"remote_entry_count,omitempty"`
	RemoteLastError  string `json:"remote_last_error,omitempty"`
}

// Clone returns a copy of s with all slice fields deep-copied.
func (s RoutingRuleSpec) Clone() RoutingRuleSpec {
	s.Inbounds = slices.Clone(s.Inbounds)
	s.Domain = slices.Clone(s.Domain)
	s.DomainSuffix = slices.Clone(s.DomainSuffix)
	s.DomainKeyword = slices.Clone(s.DomainKeyword)
	s.IPCIDR = slices.Clone(s.IPCIDR)
	s.Ports = slices.Clone(s.Ports)
	return s
}

// HasInlineDomainMatchers reports whether s carries any inline domain, suffix, or keyword matcher.
func (s RoutingRuleSpec) HasInlineDomainMatchers() bool {
	return len(s.Domain)+len(s.DomainSuffix)+len(s.DomainKeyword) > 0
}

// ValidateRoutingRuleTag validates a routing rule tag against ^[a-zA-Z0-9._-]{1,64}$
// and rejects the reserved "__" prefix.
func ValidateRoutingRuleTag(tag string) error {
	if strings.HasPrefix(tag, "__") {
		return fmt.Errorf("routing rule tag %q must not start with reserved prefix \"__\"", tag)
	}
	if err := validateToken("tag", tag); err != nil {
		return fmt.Errorf("invalid routing rule %w", err)
	}
	return nil
}

// ValidateRoutingTarget validates a routing target: "direct", "block" (case-insensitive),
// or a valid named outbound tag.
func ValidateRoutingTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	switch strings.ToLower(trimmed) {
	case RoutingTargetDirect, RoutingTargetBlock:
		return nil
	default:
		return ValidateOutboundTag(trimmed)
	}
}

// ValidateAndNormalizeRoutingRule validates and returns a normalized deep copy of spec.
func ValidateAndNormalizeRoutingRule(spec RoutingRuleSpec) (RoutingRuleSpec, error) {
	out := spec.Clone()

	out.Tag = strings.TrimSpace(out.Tag)
	if err := ValidateRoutingRuleTag(out.Tag); err != nil {
		return RoutingRuleSpec{}, err
	}

	if strings.TrimSpace(string(out.ContainerType)) != "" {
		out.ContainerType = NormalizeContainerType(string(out.ContainerType))
	} else {
		out.ContainerType = ""
	}

	target := strings.TrimSpace(out.OutboundTag)
	lowerTarget := strings.ToLower(target)
	if lowerTarget == RoutingTargetDirect || lowerTarget == RoutingTargetBlock {
		out.OutboundTag = lowerTarget
	} else {
		if err := ValidateOutboundTag(target); err != nil {
			return RoutingRuleSpec{}, fmt.Errorf("invalid routing target: %w", err)
		}
		out.OutboundTag = target
	}

	inbounds, err := normalizeRoutingInbounds(out.Inbounds)
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.Inbounds = inbounds

	domains, err := normalizeRoutingDomains(out.Domain, false, "domain")
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.Domain = domains

	suffixes, err := normalizeRoutingDomains(out.DomainSuffix, true, "domain_suffix")
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.DomainSuffix = suffixes

	keywords, err := normalizeRoutingKeywords(out.DomainKeyword)
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.DomainKeyword = keywords

	cidrs, err := normalizeRoutingIPCIDRs(out.IPCIDR)
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.IPCIDR = cidrs

	ports, err := normalizeRoutingPorts(out.Ports)
	if err != nil {
		return RoutingRuleSpec{}, err
	}
	out.Ports = ports

	out.Network = strings.ToLower(strings.TrimSpace(out.Network))
	switch out.Network {
	case "", "tcp", "udp":
	default:
		return RoutingRuleSpec{}, fmt.Errorf("invalid network %q: must be \"\", \"tcp\", or \"udp\"", spec.Network)
	}

	out.RemoteURL = strings.TrimSpace(out.RemoteURL)
	if out.RemoteURL != "" {
		u, err := url.Parse(out.RemoteURL)
		if err != nil {
			return RoutingRuleSpec{}, fmt.Errorf("invalid remote_url: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return RoutingRuleSpec{}, fmt.Errorf("invalid remote_url scheme %q: must be http or https", u.Scheme)
		}
		if u.Hostname() == "" {
			return RoutingRuleSpec{}, fmt.Errorf("invalid remote_url: empty hostname")
		}
	}

	out.Remark = strings.TrimSpace(out.Remark)

	if len(out.Domain) == 0 &&
		len(out.DomainSuffix) == 0 &&
		len(out.DomainKeyword) == 0 &&
		len(out.IPCIDR) == 0 &&
		len(out.Ports) == 0 &&
		out.Network == "" &&
		out.RemoteURL == "" {
		return RoutingRuleSpec{}, fmt.Errorf("routing rule %q must specify at least one condition", out.Tag)
	}

	return out, nil
}

// SortRoutingRules sorts rules in place by ascending Priority, tie-breaking by ascending Tag.
func SortRoutingRules(rules []RoutingRuleSpec) {
	slices.SortFunc(rules, func(a, b RoutingRuleSpec) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.Tag, b.Tag)
	})
}

func normalizeRoutingInbounds(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		tag := strings.TrimSpace(raw)
		if tag == "" {
			continue
		}
		if err := ValidateInboundTag(tag); err != nil {
			return nil, err
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsForbiddenMatcherChar(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ',' {
			return true
		}
	}
	return false
}

func normalizeRoutingDomains(in []string, stripLeadingDot bool, kind string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if containsControlChar(raw) {
			return nil, fmt.Errorf("invalid %s %q: must not contain control characters", kind, raw)
		}
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if containsForbiddenMatcherChar(item) {
			return nil, fmt.Errorf("invalid %s %q: must not contain whitespace, comma, or control characters", kind, raw)
		}
		if stripLeadingDot {
			if strings.HasPrefix(item, "+.") {
				item = item[2:]
			} else if strings.HasPrefix(item, ".") {
				item = item[1:]
			}
			if item == "" {
				return nil, fmt.Errorf("invalid %s %q: empty domain after stripping prefix", kind, raw)
			}
		}
		item = strings.ToLower(item)
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

func normalizeRoutingKeywords(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if containsControlChar(raw) {
			return nil, fmt.Errorf("invalid domain_keyword %q: must not contain control characters", raw)
		}
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if containsForbiddenMatcherChar(item) {
			return nil, fmt.Errorf("invalid domain_keyword %q: must not contain whitespace, comma, or control characters", raw)
		}
		item = strings.ToLower(item)
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

func normalizeRoutingIPCIDRs(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		var prefix netip.Prefix
		if p, err := netip.ParsePrefix(item); err == nil {
			prefix = p.Masked()
		} else if addr, err := netip.ParseAddr(item); err == nil && addr.Zone() == "" {
			prefix = netip.PrefixFrom(addr, addr.BitLen()).Masked()
		} else {
			return nil, fmt.Errorf("invalid ip_cidr %q", raw)
		}
		canonical := prefix.String()
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

func parsePortNumber(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty port")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-digit character in port %q", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("port %q out of range [1, 65535]", s)
	}
	return n, nil
}

func normalizeRoutingPorts(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		var canonical string
		if startStr, endStr, isRange := strings.Cut(item, "-"); isRange {
			if strings.Contains(endStr, "-") {
				return nil, fmt.Errorf("invalid port range %q", raw)
			}
			a, err := parsePortNumber(startStr)
			if err != nil {
				return nil, fmt.Errorf("invalid port range %q: %w", raw, err)
			}
			b, err := parsePortNumber(endStr)
			if err != nil {
				return nil, fmt.Errorf("invalid port range %q: %w", raw, err)
			}
			if a > b {
				return nil, fmt.Errorf("invalid port range %q: start > end", raw)
			}
			if a == b {
				canonical = strconv.Itoa(a)
			} else {
				canonical = fmt.Sprintf("%d-%d", a, b)
			}
		} else {
			n, err := parsePortNumber(item)
			if err != nil {
				return nil, fmt.Errorf("invalid port %q: %w", raw, err)
			}
			canonical = strconv.Itoa(n)
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

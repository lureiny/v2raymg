// Package contracts defines the core business models for the proxy refactor.
// It contains truly generic, implementation-agnostic types.
package contracts

import (
	"fmt"
	"sort"
	"strings"
)

// InboundType identifies the outbound routing mode of an inbound.
type InboundType string

const (
	// InboundTypeDirect routes inbound traffic directly to the internet (default).
	InboundTypeDirect InboundType = "direct"
	// InboundTypeChain binds the inbound 1:1 to a dedicated chained outbound proxy.
	InboundTypeChain InboundType = "chain"
)

// ChainRef holds topology metadata linking a chained inbound to its
// cluster-internal exit node inbound and provisioned chain relay.
type ChainRef struct {
	ExitNodeID     string `json:"exit_node_id,omitempty"`
	ExitNodeName   string `json:"exit_node_name,omitempty"`
	ExitContainer  string `json:"exit_container,omitempty"`
	ExitInboundTag string `json:"exit_inbound_tag,omitempty"`
	RelayID        string `json:"relay_id,omitempty"`
}

// Clone returns a copy of r, or nil when r is nil.
func (r *ChainRef) Clone() *ChainRef {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

// IsEmpty reports whether r is nil or all of its fields are empty.
func (r *ChainRef) IsEmpty() bool {
	return r == nil || (r.ExitNodeID == "" && r.ExitNodeName == "" && r.ExitContainer == "" && r.ExitInboundTag == "" && r.RelayID == "")
}

// InboundMeta holds chain-proxy and group-visibility metadata for an inbound.
type InboundMeta struct {
	InboundType      InboundType `json:"inbound_type,omitempty"`
	Groups           []string    `json:"groups,omitempty"`
	ChainOutboundURI string      `json:"chain_outbound_uri,omitempty"`
	OutboundTag      string      `json:"outbound_tag,omitempty"`
	Remark           string      `json:"remark,omitempty"`
	ChainRef         *ChainRef   `json:"chain_ref,omitempty"`
}

// NormalizeInboundType validates and normalizes a raw inbound type string.
// An empty string defaults to InboundTypeDirect.
func NormalizeInboundType(raw string) (InboundType, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(InboundTypeDirect):
		return InboundTypeDirect, nil
	case string(InboundTypeChain):
		return InboundTypeChain, nil
	default:
		return "", fmt.Errorf("invalid inbound_type %q: must be %q or %q", raw, InboundTypeDirect, InboundTypeChain)
	}
}

func isValidTagChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-'
}

func validateToken(kind, token string) error {
	if len(token) == 0 || len(token) > 64 {
		return fmt.Errorf("%s %q must be 1..64 characters", kind, token)
	}
	for i := 0; i < len(token); i++ {
		if !isValidTagChar(token[i]) {
			return fmt.Errorf("%s %q contains invalid character %q (allowed: a-zA-Z0-9._-)", kind, token, token[i])
		}
	}
	return nil
}

// ValidateInboundTag validates an inbound tag against ^[a-zA-Z0-9._-]{1,64}$
// and rejects the reserved "__" prefix used for internal chain resources.
func ValidateInboundTag(tag string) error {
	if strings.HasPrefix(tag, "__") {
		return fmt.Errorf("inbound tag %q must not start with reserved prefix \"__\"", tag)
	}
	if err := validateToken("tag", tag); err != nil {
		return fmt.Errorf("invalid inbound %w", err)
	}
	return nil
}

// NormalizeGroups trims whitespace, skips empty strings, validates each group name
// against ^[a-zA-Z0-9._-]{1,64}$, deduplicates, and sorts ascending.
func NormalizeGroups(groups []string) ([]string, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(groups))
	out := make([]string, 0, len(groups))
	for _, raw := range groups {
		group := strings.TrimSpace(raw)
		if group == "" {
			continue
		}
		if err := validateToken("group", group); err != nil {
			return nil, fmt.Errorf("invalid %w", err)
		}
		if _, dup := seen[group]; dup {
			continue
		}
		seen[group] = struct{}{}
		out = append(out, group)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

// InboundSpec is a minimal generic inbound specification.
// Only contains truly implementation-agnostic fields.
// Provider-specific fields should be stored in Extensions.
type InboundSpec struct {
	// Tag is the inbound tag.
	Tag string `json:"tag"`

	// Port is the listen port.
	Port uint32 `json:"port"`

	// Protocol is the proxy protocol.
	Protocol Protocol `json:"protocol"`

	// Extensions holds provider-specific configuration.
	// Keys are provider names (e.g., "xray", "sing-box"), values are provider-specific configs.
	Extensions map[string]any `json:"extensions,omitempty"`
}

// Validate performs basic validation on InboundSpec.
func (s *InboundSpec) Validate() error {
	if s.Tag == "" {
		return fmt.Errorf("inbound tag must not be empty")
	}
	if s.Port < 100 || s.Port > 65535 {
		return fmt.Errorf("port %d out of range [100, 65535]", s.Port)
	}
	return nil
}

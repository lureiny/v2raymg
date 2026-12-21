package contracts

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// OutboundManagedByStandalone marks a user-managed standalone outbound.
	OutboundManagedByStandalone = ""
	// OutboundManagedByChainInbound marks an outbound owned and lifecycle-bound to a chain inbound.
	OutboundManagedByChainInbound = "chain_inbound"
)

var (
	// ErrOutboundExists is returned when adding an outbound whose tag already exists.
	ErrOutboundExists = errors.New("outbound already exists")
	// ErrOutboundNotFound is returned when referencing an outbound tag that does not exist.
	ErrOutboundNotFound = errors.New("outbound not found")
	// ErrOutboundNotSupported is returned when a container does not support standalone outbounds.
	ErrOutboundNotSupported = errors.New("outbound not supported")
)

var reservedOutboundTags = map[string]struct{}{
	"direct":     {},
	"block":      {},
	"reject":     {},
	"api":        {},
	"proxy":      {},
	"pass":       {},
	"compatible": {},
	"global":     {},
}

// OutboundSpec defines a named outbound proxy configuration scoped to a container.
// URI is excluded from JSON serialization so raw proxy credentials never leak via JSON payloads.
type OutboundSpec struct {
	Tag           string        `json:"tag"`
	ContainerType ContainerType `json:"container_type"`
	URI           string        `json:"-"`
	Remark        string        `json:"remark,omitempty"`
	ChainRef      *ChainRef     `json:"chain_ref,omitempty"`
	ManagedBy     string        `json:"managed_by,omitempty"` // "" = standalone; "chain_inbound" reserved for Stage 2
	CreatedAt     int64         `json:"created_at,omitempty"`
	UpdatedAt     int64         `json:"updated_at,omitempty"`
}

// Clone returns a copy of s with ChainRef deep-copied.
func (s OutboundSpec) Clone() OutboundSpec {
	s.ChainRef = s.ChainRef.Clone()
	return s
}

// ValidateOutboundTag validates an outbound tag against ^[a-zA-Z0-9._-]{1,64}$,
// rejects the reserved "__" prefix, and rejects case-insensitive built-in/reserved names.
func ValidateOutboundTag(tag string) error {
	if strings.HasPrefix(tag, "__") {
		return fmt.Errorf("outbound tag %q must not start with reserved prefix \"__\"", tag)
	}
	if err := validateToken("tag", tag); err != nil {
		return fmt.Errorf("invalid outbound %w", err)
	}
	if _, reserved := reservedOutboundTags[strings.ToLower(tag)]; reserved {
		return fmt.Errorf("outbound tag %q is reserved", tag)
	}
	return nil
}

// DeriveChainOutboundTag derives a valid, collision-free outbound tag for a chain inbound.
// If inboundTag already starts with "chain-", it is kept as the base; otherwise "chain-" is prepended.
// The base is truncated to 64 characters and falls back to "chain-ob" if it fails ValidateOutboundTag.
// When exists reports a collision, numeric suffixes (-2, -3, ...) are appended while preserving the 64-character limit.
func DeriveChainOutboundTag(inboundTag string, exists func(string) bool) string {
	trimmed := strings.TrimSpace(inboundTag)
	base := trimmed
	if !strings.HasPrefix(base, "chain-") {
		base = "chain-" + base
	}
	if len(base) > 64 {
		base = base[:64]
	}
	if ValidateOutboundTag(base) != nil {
		base = "chain-ob"
	}
	if exists == nil || !exists(base) {
		return base
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf("-%d", n)
		prefix := base
		if len(prefix)+len(suffix) > 64 {
			prefix = prefix[:64-len(suffix)]
		}
		cand := prefix + suffix
		if !exists(cand) {
			return cand
		}
	}
}

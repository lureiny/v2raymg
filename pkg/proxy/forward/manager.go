package forward

import (
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// ScopeBandwidthController manages node-wide and per-inbound aggregate
// bandwidth limits. It is kept separate from ForwardManager so existing
// implementations and test mocks do not need to be expanded.
type ScopeBandwidthController interface {
	// SetNodeBandwidthLimit sets the aggregate node-wide bandwidth limit.
	// kind specifies "upload" or "download". bytesPerSec == 0 clears the limit.
	SetNodeBandwidthLimit(kind BandwidthLimitKind, bytesPerSec int64) error

	// GetNodeBandwidthLimit returns the node-wide bandwidth limit for kind.
	// Returns ok=false if not explicitly set.
	GetNodeBandwidthLimit(kind BandwidthLimitKind) (bytesPerSec int64, ok bool)

	// SetInboundBandwidthLimit sets the aggregate bandwidth limit for an inbound.
	// containerType is normalized via contracts.NormalizeContainerType.
	// bytesPerSec == 0 clears the limit.
	SetInboundBandwidthLimit(containerType contracts.ContainerType, inboundTag string, kind BandwidthLimitKind, bytesPerSec int64) error

	// GetInboundBandwidthLimit returns the aggregate bandwidth limit for an inbound.
	// Returns ok=false if not explicitly set or if the inbound key is empty.
	GetInboundBandwidthLimit(containerType contracts.ContainerType, inboundTag string, kind BandwidthLimitKind) (bytesPerSec int64, ok bool)

	// DropInboundBandwidth removes the stored inbound bandwidth entry.
	// Callers should remove the inbound's rules first; existing relays hold
	// direct pointers to the limiter objects so dropping does not cause UAF.
	// Returns true if an entry existed, false otherwise (including empty keys).
	DropInboundBandwidth(containerType contracts.ContainerType, inboundTag string) bool
}

// InboundBandwidthKey builds the canonical map key for inbound-scoped
// bandwidth limits by normalizing containerType (e.g. "sing-box" -> "singbox",
// "hysteria2" -> "hysteria") and trimming inboundTag. Returns "" if either
// side is empty.
func InboundBandwidthKey(containerType contracts.ContainerType, inboundTag string) string {
	ct := string(contracts.NormalizeContainerType(string(containerType)))
	tag := strings.TrimSpace(inboundTag)
	if ct == "" || tag == "" {
		return ""
	}
	return ct + ":" + tag
}

// ForwardManager manages all TCP forwarding rules for the entire process.
// It is intended to be a single shared instance to prevent port conflicts.
//
// This is a basic port-to-port forwarding layer that does not know about
// inbound concepts. Higher layers (like UserManager) handle user/inbound logic.
type ForwardManager interface {
	// AddRule adds a forwarding rule. If ListenPort is 0, one is auto-allocated.
	// Starts the relay immediately. Returns the rule with allocated port filled in.
	AddRule(rule ForwardRule) (*ForwardRule, error)

	// RemoveRule stops the relay and releases the port for the given rule key.
	// Rule key format: "container_type:inbound_tag:user_email".
	RemoveRule(ruleKey string) error

	// RemoveRulesByUser removes all rules for the given username.
	RemoveRulesByUser(username string) error

	// RemoveRulesByInbound removes all rules for the given inbound tag.
	// This is used when an inbound is stopped/destroyed.
	RemoveRulesByInbound(inboundTag string) error

	// GetRule returns the rule for the given key, or nil if not found.
	GetRule(ruleKey string) *ForwardRule

	// GetRulesByUser returns all rules for the given username.
	GetRulesByUser(username string) []*ForwardRule

	// GetAllRules returns all active rules.
	GetAllRules() []*ForwardRule

	// GetTraffic returns traffic stats for the given rule key.
	// If reset is true, counters are reset after reading.
	GetTraffic(ruleKey string, reset bool) (*TrafficSnapshot, error)

	// GetAllTraffic returns traffic stats for all rules.
	// If reset is true, counters are reset after reading.
	GetAllTraffic(reset bool) *ForwardManagerStats

	// GetAllTrafficRecords returns all traffic records with full metadata.
	// If reset is true, counters are reset after reading.
	// This is the primary method for forward-only stats collection.
	GetAllTrafficRecords(reset bool) []ForwardTrafficRecord

	// QueryTrafficStats queries traffic stats with filters and group-by.
	// Supports multi-dimensional aggregation based on GroupBy field.
	QueryTrafficStats(query TrafficQuery) TrafficQueryResult

	// UpdateRateLimit updates the rate limit for an existing rule.
	// The relay applies the new limit to new connections; existing connections
	// continue with the old limit until they close.
	UpdateRateLimit(ruleKey string, uploadBPS, downloadBPS int64) error

	// SetUserBandwidthLimit sets the aggregate bandwidth limit for a user.
	// This limit applies across all rules (inbounds) belonging to the same user.
	// kind specifies "upload" or "download". bytesPerSec <= 0 means unlimited.
	// Setting a value immediately applies to all existing and new rules.
	SetUserBandwidthLimit(username string, kind BandwidthLimitKind, bytesPerSec int64) error

	// GetUserBandwidthLimit returns the current bandwidth limit for a user.
	// Returns ok=false if no limit is set.
	GetUserBandwidthLimit(username string, kind BandwidthLimitKind) (bytesPerSec int64, ok bool)

	// SetUserClientLimitConfig sets the client limit config for a user.
	// This updates the limiter configuration for all existing rules of the user.
	SetUserClientLimitConfig(username string, config ClientLimitConfig) error

	// GetUserClientLimitConfig returns the current client limit config for a user.
	// Returns ok=false if no client limit is set.
	GetUserClientLimitConfig(username string) (config ClientLimitConfig, ok bool)

	// DropUser releases all per-user state (bandwidth limiter, client-limit
	// limiter, stored client-limit config). Callers MUST have removed all of
	// the user's rules first — otherwise active relays would be left holding
	// dangling references to the dropped limiter objects. Returns true if any
	// state was actually released.
	DropUser(username string) bool

	// AllocatePort reserves a port from the shared process-wide port pool
	// WITHOUT creating a forwarding rule or starting a relay. The returned
	// port is tracked in the same allocation table as AddRule, so no caller
	// — whether they went through AddRule or AllocatePort — can be handed
	// the same port twice.
	//
	// This is exclusively for callers that need the allocator's uniqueness
	// guarantee for a port they will bind themselves (e.g. a proxy container
	// that opens its own internal 127.0.0.1 listener per user). Traffic
	// forwarding is a separate concern — if you want client→listener relay,
	// use AddRule instead (or in addition, with GetBindPort on the user
	// manager side). Pairs with ReleasePort.
	AllocatePort() (uint32, error)

	// AllocateSpecificPort claims one exact port in the shared pool, again
	// WITHOUT creating a rule or starting a relay. Same allocation table as
	// AddRule and AllocatePort, so it is the single authority: once a port is
	// claimed here, no other caller can be handed it.
	//
	// Use this when the port is not ours to choose — an operator named it, or
	// it was persisted by a previous run and has to come back unchanged. A
	// claimed port is NEVER silently substituted; an occupied port is an error
	// the caller must surface, because whoever named it may already have it in
	// a firewall rule or a client config. Pairs with ReleasePort.
	//
	// Returns errs.ErrPortInUse when the port is already claimed or reserved,
	// and errs.ErrPortAllocationFail when it is outside the bindable range.
	AllocateSpecificPort(port uint32) error

	// ReleasePort returns a port previously obtained from AllocatePort to
	// the shared pool. It does NOT stop a relay and does NOT touch any
	// rule created via AddRule (those are released by RemoveRule). Safe on
	// ports not currently allocated (idempotent).
	ReleasePort(port uint32)

	// Close stops all relays and releases all ports. After Close, the manager
	// cannot be used.
	Close() error
}

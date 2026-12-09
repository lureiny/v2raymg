package usermanager

import (
	"slices"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// BandwidthStatsCollector wraps UserManager to implement the
// pkg/rpc/server.BandwidthStatsCollector interface.
// Each DrainStats() call returns all users' delta traffic since the last call
// and resets the delta counters (reset=true), matching the Prometheus scrape pattern.
type BandwidthStatsCollector struct {
	mgr *UserManager
}

// NewBandwidthStatsCollector creates a collector backed by the given UserManager.
func NewBandwidthStatsCollector(mgr *UserManager) *BandwidthStatsCollector {
	return &BandwidthStatsCollector{mgr: mgr}
}

func userTrafficToProtoStats(d UserTrafficStats) *proto.Stats {
	return &proto.Stats{
		Name:      d.Username,
		Type:      "user",
		Downlink:  d.DeltaDownlink,
		Uplink:    d.DeltaUplink,
		Source:    string(d.ContainerType) + ":" + d.InboundTag,
		Proxy:     d.InboundTag,
		Protocol:  string(d.Protocol),
		Container: string(d.ContainerType),
	}
}

// DrainStats returns all users' delta traffic as proto.Stats and resets the deltas.
// Users with no traffic (zero delta) are included with 0 values if visible.
// Non-zero drained deltas for users deleted or expired during the window are
// also emitted so final-window traffic is not lost.
// Satisfies pkg/rpc/server.BandwidthStatsCollector.
func (c *BandwidthStatsCollector) DrainStats() []*proto.Stats {
	if c.mgr == nil {
		return nil
	}

	// Get all active users (including users outside node default groups who may
	// have traffic via explicit inbound group overrides).
	users := c.mgr.ListAllUsers()

	// Get delta traffic per user-inbound (always drain even if no active users remain).
	deltas := c.mgr.GetAllDeltaTraffic(true /* reset */)
	if len(users) == 0 && len(deltas) == 0 {
		return nil
	}

	// Build lookup: username -> []UserTrafficStats
	deltaMap := make(map[string][]UserTrafficStats)
	for _, d := range deltas {
		deltaMap[d.Username] = append(deltaMap[d.Username], d)
	}

	activeSet := make(map[string]struct{}, len(users))
	stats := make([]*proto.Stats, 0, len(users))
	for _, u := range users {
		activeSet[u.Username] = struct{}{}
		userDeltas, hasDelta := deltaMap[u.Username]
		if !hasDelta {
			if !c.mgr.IsUserVisible(u) {
				continue
			}
			// Visible user has no traffic at all, return a single 0-value entry
			stats = append(stats, &proto.Stats{
				Name:      u.Username,
				Type:      "user",
				Downlink:  0,
				Uplink:    0,
				Source:    "",
				Proxy:     "",
				Protocol:  "",
				Container: "",
			})
			continue
		}
		// User has traffic entries, return each inbound separately
		for _, d := range userDeltas {
			stats = append(stats, userTrafficToProtoStats(d))
		}
	}

	// Emit non-zero drained deltas for users deleted or expired during this window.
	var extraUsers []string
	for username, userDeltas := range deltaMap {
		if _, active := activeSet[username]; active {
			continue
		}
		for _, d := range userDeltas {
			if d.DeltaUplink > 0 || d.DeltaDownlink > 0 {
				extraUsers = append(extraUsers, username)
				break
			}
		}
	}
	slices.Sort(extraUsers)
	for _, username := range extraUsers {
		for _, d := range deltaMap[username] {
			if d.DeltaUplink > 0 || d.DeltaDownlink > 0 {
				stats = append(stats, userTrafficToProtoStats(d))
			}
		}
	}
	return stats
}

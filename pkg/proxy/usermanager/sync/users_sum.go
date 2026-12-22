package sync

import (
	"crypto/sha256"
	"sort"
	"strconv"
)

// ComputeUsersSum returns a 32-byte SHA-256 digest over the given cluster user
// digests, plus the number of digests folded in.
//
// The input slice is copied before sorting canonically by
// (Username, UpdatedAtUs, OriginNode, Hash) so the caller's slice is never
// mutated and digest computation is independent of map iteration order. Each
// field is encoded with a 4-byte big-endian length prefix (matching
// cluster.ComputeNodesSum and ComputeHash) to prevent cross-field collisions.
//
// An empty input yields the real 32-byte SHA-256 of the empty string (never
// nil/empty), because empty bytes on the wire are the sentinel for a legacy
// peer or cluster_user.enabled=false.
func ComputeUsersSum(digests []UserDigest) ([]byte, int) {
	sorted := make([]UserDigest, len(digests))
	copy(sorted, digests)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Username != b.Username {
			return a.Username < b.Username
		}
		if a.UpdatedAtUs != b.UpdatedAtUs {
			return a.UpdatedAtUs < b.UpdatedAtUs
		}
		if a.OriginNode != b.OriginNode {
			return a.OriginNode < b.OriginNode
		}
		return a.Hash < b.Hash
	})

	h := sha256.New()
	writeField := func(s string) {
		b := []byte(s)
		l := uint32(len(b))
		h.Write([]byte{byte(l >> 24), byte(l >> 16), byte(l >> 8), byte(l)})
		h.Write(b)
	}
	for _, d := range sorted {
		writeField(d.Username)
		writeField(strconv.FormatInt(d.UpdatedAtUs, 10))
		writeField(d.OriginNode)
		writeField(d.Hash)
	}
	return h.Sum(nil), len(sorted)
}

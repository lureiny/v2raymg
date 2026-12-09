package server

import (
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// Anti-replay regressions for the cluster RPC interceptor.
//
// The center-node token-auth cases that used to live here went away with the
// center itself: end<->end is now the only cluster channel, and it is
// authenticated by the encryption codec plus AuthRemoteNode rather than by an
// app-layer per-cluster token map.

func authReq(nonce, dest, token string) *proto.HeartBeatReq {
	return &proto.HeartBeatReq{
		NodeAuthInfo: &proto.NodeAuthInfo{
			Token:       token,
			Node:        &proto.Node{Name: "n1"},
			TimestampUs: time.Now().UnixMicro(),
			Nonce:       []byte(nonce),
			DestNode:    dest,
		},
	}
}

func TestCheckReplay_ValidAndDuplicate(t *testing.T) {
	if err := checkReplay(authReq("b1-nonce-valid", "self", "tok"), "self", "", false); err != nil {
		t.Fatalf("valid request should pass: %v", err)
	}
	// Same nonce again = replay.
	if err := checkReplay(authReq("b1-nonce-valid", "self", "tok"), "self", "", false); err == nil {
		t.Fatal("duplicate nonce must be rejected as a replay")
	}
}

func TestCheckReplay_Rejections(t *testing.T) {
	// missing timestamp
	r := authReq("b1-nonce-ts", "self", "tok")
	r.NodeAuthInfo.TimestampUs = 0
	if err := checkReplay(r, "self", "", false); err == nil {
		t.Error("missing timestamp must be rejected")
	}
	// stale timestamp (> 30s)
	r = authReq("b1-nonce-stale", "self", "tok")
	r.NodeAuthInfo.TimestampUs = time.Now().Add(-60 * time.Second).UnixMicro()
	if err := checkReplay(r, "self", "", false); err == nil {
		t.Error("stale timestamp must be rejected")
	}
	// missing nonce
	r = authReq("", "self", "tok")
	if err := checkReplay(r, "self", "", false); err == nil {
		t.Error("missing nonce must be rejected")
	}
	// cross-node replay: dest bound to another node
	if err := checkReplay(authReq("b1-nonce-dest", "other-node", "tok"), "self", "", false); err == nil {
		t.Error("a request destined for another node must be rejected")
	}
}

// TestCheckReplay_DestNodeIDBinding: the identity binding is what still holds
// when two nodes are misconfigured with the same name, which the identity-keyed
// directory now permits rather than refusing outright.
func TestCheckReplay_DestNodeIDBinding(t *testing.T) {
	withDestID := func(nonce, destID string) *proto.HeartBeatReq {
		r := authReq(nonce, "self", "tok")
		r.NodeAuthInfo.DestNodeId = destID
		return r
	}

	if err := checkReplay(withDestID("b1-id-ok", "my-id"), "self", "my-id", false); err != nil {
		t.Errorf("matching dest_node_id was rejected: %v", err)
	}
	if err := checkReplay(withDestID("b1-id-bad", "other-id"), "self", "my-id", false); err == nil {
		t.Error("a request bound to another node's identity must be rejected")
	}
	// Absent on either side means "not known", not "mismatch": a pre-2.8 sender
	// never sets it, and a node without persistence has no id of its own.
	if err := checkReplay(withDestID("b1-id-empty-src", ""), "self", "my-id", false); err != nil {
		t.Errorf("an unset dest_node_id was rejected: %v", err)
	}
	if err := checkReplay(withDestID("b1-id-empty-self", "some-id"), "self", "", false); err != nil {
		t.Errorf("an unset local identity caused a rejection: %v", err)
	}
}

// TestCheckReplay_RegisterNodeIsExemptFromIdentityBinding is load-bearing, not a
// nicety. RegisterNode is the call that REPAIRS a stale identity: a peer whose
// database was rebuilt comes back with a new id, so everyone still holding the
// old one addresses it by that old id. Enforcing the binding here would reject
// the repair in the interceptor, the response carrying the responder's real
// identity would never come back, and the tombstone path could never fire — the
// whole mechanism would be unreachable in exactly the case it exists for.
func TestCheckReplay_RegisterNodeIsExemptFromIdentityBinding(t *testing.T) {
	r := authReq("b1-register-stale-id", "self", "tok")
	r.NodeAuthInfo.DestNodeId = "the-identity-this-node-used-to-have"

	if err := checkReplay(r, "self", "its-new-identity", true); err != nil {
		t.Errorf("RegisterNode was rejected for carrying a stale destination identity: %v", err)
	}

	// Both destination identity AND name bindings are exempted on RegisterNode so
	// a peer holding a stale cached name/id (after rename or same-IP replacement)
	// can still reach RegisterNode and learn the responder's real identity/name.
	// Nonce and timestamp replay protections still apply.
	other := authReq("b1-register-wrong-name", "someone-else", "tok")
	other.NodeAuthInfo.DestNodeId = "old-cached-id"
	if err := checkReplay(other, "self", "its-new-identity", true); err != nil {
		t.Errorf("RegisterNode was rejected for carrying a differing cached dest_node: %v", err)
	}
	if err := checkReplay(r, "self", "its-new-identity", true); err == nil {
		t.Error("nonce replay protection must still apply to RegisterNode")
	}
}

// TestCheckReplay_RenameWithMatchingDestNodeID verifies D6-3: when both
// dest_node_id and selfID are non-empty and match, a stale dest_node name (due
// to peer rename) is allowed on non-register RPCs so HeartBeat can proceed and
// return the new ResponderName for RefreshName.
func TestCheckReplay_RenameWithMatchingDestNodeID(t *testing.T) {
	r := authReq("b1-rename-hb", "old-peer-name", "tok")
	r.NodeAuthInfo.DestNodeId = "peer-stable-id"
	if err := checkReplay(r, "new-peer-name", "peer-stable-id", false); err != nil {
		t.Errorf("non-register RPC with matching dest_node_id and stale dest_node was rejected: %v", err)
	}

	// Mismatched dest_node_id must still be rejected even if dest_node happens
	// to match selfName.
	rBad := authReq("b1-rename-wrong-id", "new-peer-name", "tok")
	rBad.NodeAuthInfo.DestNodeId = "other-id"
	if err := checkReplay(rBad, "new-peer-name", "peer-stable-id", false); err == nil {
		t.Error("mismatched dest_node_id must still be rejected when dest_node matches")
	}
}

// TestCheckReplay_LegacyEmptyIDFallback verifies D6-3: when either
// dest_node_id or selfID is empty, checkReplay falls back to dest_node == selfName
// and rejects mismatched destination names.
func TestCheckReplay_LegacyEmptyIDFallback(t *testing.T) {
	// Empty dest_node_id + mismatched dest_node -> rejected
	r1 := authReq("b1-legacy-empty-destid", "wrong-name", "tok")
	if err := checkReplay(r1, "self", "self-id", false); err == nil {
		t.Error("expected rejection when dest_node_id is empty and dest_node mismatches")
	}

	// Empty selfID + mismatched dest_node -> rejected
	r2 := authReq("b1-legacy-empty-selfid", "wrong-name", "tok")
	r2.NodeAuthInfo.DestNodeId = "some-id"
	if err := checkReplay(r2, "self", "", false); err == nil {
		t.Error("expected rejection when selfID is empty and dest_node mismatches")
	}

	// Empty both IDs + mismatched dest_node -> rejected
	r3 := authReq("b1-legacy-both-empty", "wrong-name", "tok")
	if err := checkReplay(r3, "self", "", false); err == nil {
		t.Error("expected rejection when both IDs are empty and dest_node mismatches")
	}

	// Empty dest_node_id + empty dest_node (unconfirmed static seed) -> allowed
	r4 := authReq("b1-legacy-unconfirmed-seed", "", "tok")
	if err := checkReplay(r4, "self", "self-id", false); err != nil {
		t.Errorf("unconfirmed seed without dest_node should pass: %v", err)
	}
}

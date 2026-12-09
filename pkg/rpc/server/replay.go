package server

import (
	"fmt"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// authInfoCarrier is satisfied by every cluster RPC request (all carry a
// NodeAuthInfo), so the interceptor can validate anti-replay fields generically.
type authInfoCarrier interface {
	GetNodeAuthInfo() *proto.NodeAuthInfo
}

// nonceCache remembers recently-seen request nonces to reject duplicates within
// the accepted timestamp window. Entries older than 2x the window are swept.
type nonceCache struct {
	mu        sync.Mutex
	seen      map[string]int64 // nonce -> first-seen unix micros
	lastSwept int64
}

func newNonceCache() *nonceCache {
	return &nonceCache{seen: make(map[string]int64)}
}

// seenOrAdd records the nonce and returns an error if it was already seen within
// the window (a replay). windowUs is the retention/acceptance window.
func (c *nonceCache) seenOrAdd(nonce string, nowUs, windowUs int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if nowUs-c.lastSwept > windowUs {
		for k, ts := range c.seen {
			if nowUs-ts > 2*windowUs {
				delete(c.seen, k)
			}
		}
		c.lastSwept = nowUs
	}
	if _, dup := c.seen[nonce]; dup {
		return fmt.Errorf("replayed request (duplicate nonce)")
	}
	c.seen[nonce] = nowUs
	return nil
}

// serverNonceCache is a process-wide cache shared by the end/center interceptors.
var serverNonceCache = newNonceCache()

// checkReplay validates a request's anti-replay fields: a fresh timestamp within
// the drift window, a destination binding (so a frame captured for another node
// cannot be replayed here), and a non-duplicate nonce.
//
// When both the wire dest_node_id and selfID are non-empty, identity is the
// authoritative destination binding: dest_node_id == selfID suffices and the
// mutable dest_node name check is skipped so a peer holding a stale cached name
// can still reach a renamed node (and learn its new name from ResponderName).
// The dest_node name check is kept only as a fallback when either dest_node_id
// or selfID is empty (legacy peers or unconfirmed seeds).
//
// isRegister exempts RegisterNode from both destination identity and name
// bindings. That call is precisely the one that REPAIRS a stale identity or
// cached name: a peer whose database was rebuilt (or another node replacing a
// decommissioned IP under a new name and id) comes back with a new id/name, so
// callers still holding the old entry address RegisterNode to it. Enforcing
// either binding here would reject the repair at the interceptor, the response
// carrying the responder's real identity and name would never come back, and the
// tombstone/rename path could never fire.
//
// The exemption is narrow: RegisterNodeReq carries no payload beyond the auth
// info, the request is still encrypted under the cluster token, and the nonce,
// timestamp, and dest_method bindings all still apply.
func checkReplay(req interface{}, selfName, selfID string, isRegister bool) error {
	carrier, ok := req.(authInfoCarrier)
	if !ok || carrier.GetNodeAuthInfo() == nil {
		return fmt.Errorf("missing node auth info")
	}
	ai := carrier.GetNodeAuthInfo()

	nowUs := time.Now().UnixMicro()
	ts := ai.GetTimestampUs()
	if ts == 0 {
		return fmt.Errorf("missing request timestamp")
	}
	drift := nowUs - ts
	if drift < 0 {
		drift = -drift
	}
	if drift > heartbeatMaxDriftUs {
		return fmt.Errorf("request timestamp out of window (drift %dms)", drift/1000)
	}

	if !isRegister {
		destID := ai.GetDestNodeId()
		if destID != "" && selfID != "" {
			if destID != selfID {
				return fmt.Errorf("request destined for node_id %q, not this node %q", destID, selfID)
			}
		} else if dest := ai.GetDestNode(); dest != "" && selfName != "" && dest != selfName {
			return fmt.Errorf("request destined for %q, not this node %q", dest, selfName)
		}
	}

	if len(ai.GetNonce()) == 0 {
		return fmt.Errorf("missing request nonce")
	}
	return serverNonceCache.seenOrAdd(string(ai.GetNonce()), nowUs, int64(heartbeatMaxDriftUs))
}

package cluster_test

import (
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc/connectivity"
)

// TestResolveRegistration_TLSSwitchOnSameHostPort verifies D6-4:
// toggling Tls on the same host:port must not take the ResolveSame fast path;
// it must retire the stale grpc.ClientConn and apply the new Tls flag.
func TestResolveRegistration_TLSSwitchOnSameHostPort(t *testing.T) {
	now := time.Now().Unix()
	nm := cluster.NewNodeManager()

	first := nm.ResolveRegistration(&proto.Node{
		Name:   "proxy-peer",
		NodeId: "peer-tls-id",
		Host:   "proxy.example.com",
		Port:   443,
		Tls:    false,
	}, "tok-1", now)
	if first.Outcome != cluster.ResolveNew {
		t.Fatalf("initial outcome = %v, want new", first.Outcome)
	}
	plainConn, err := first.Node.GetGrpcClientConn()
	if err != nil {
		t.Fatalf("GetGrpcClientConn plaintext: %v", err)
	}
	t.Cleanup(func() { _ = plainConn.Close() })

	// Same host, port, name, and node_id, but switched to TLS.
	switchedTLS := nm.ResolveRegistration(&proto.Node{
		Name:   "proxy-peer",
		NodeId: "peer-tls-id",
		Host:   "proxy.example.com",
		Port:   443,
		Tls:    true,
	}, "tok-2", now)
	if switchedTLS.Outcome != cluster.ResolveMoved {
		t.Fatalf("tls enable outcome = %v, want moved", switchedTLS.Outcome)
	}
	if switchedTLS.Node == first.Node {
		t.Fatal("expected replacement *Node when Tls changes")
	}
	if !switchedTLS.Node.GetTls() {
		t.Fatal("new entry did not apply Tls=true")
	}
	if len(switchedTLS.RetiredConns) != 1 || switchedTLS.RetiredConns[0] != plainConn {
		t.Fatalf("RetiredConns = %v, want [%v]", switchedTLS.RetiredConns, plainConn)
	}
	for _, c := range switchedTLS.RetiredConns {
		_ = c.Close()
	}
	if plainConn.GetState() != connectivity.Shutdown {
		t.Errorf("old plaintext conn state = %v, want Shutdown", plainConn.GetState())
	}

	tlsConn, err := switchedTLS.Node.GetGrpcClientConn()
	if err != nil {
		t.Fatalf("GetGrpcClientConn tls: %v", err)
	}
	t.Cleanup(func() { _ = tlsConn.Close() })
	if tlsConn == plainConn {
		t.Fatal("new entry reused the retired plaintext connection")
	}

	// Unchanged Tls=true must still take the ResolveSame fast path.
	repeat := nm.ResolveRegistration(&proto.Node{
		Name:   "proxy-peer",
		NodeId: "peer-tls-id",
		Host:   "proxy.example.com",
		Port:   443,
		Tls:    true,
	}, "tok-3", now)
	if repeat.Outcome != cluster.ResolveSame || !repeat.Repeat {
		t.Fatalf("repeat outcome=(%v, repeat=%v), want (same, true)", repeat.Outcome, repeat.Repeat)
	}
	if len(repeat.RetiredConns) != 0 {
		t.Fatalf("repeat unexpectedly retired %d conns", len(repeat.RetiredConns))
	}

	// Switch back grpcs:// -> grpc:// on the same host:port.
	switchedPlain := nm.ResolveRegistration(&proto.Node{
		Name:   "proxy-peer",
		NodeId: "peer-tls-id",
		Host:   "proxy.example.com",
		Port:   443,
		Tls:    false,
	}, "tok-4", now)
	if switchedPlain.Outcome != cluster.ResolveMoved {
		t.Fatalf("tls disable outcome = %v, want moved", switchedPlain.Outcome)
	}
	if switchedPlain.Node.GetTls() {
		t.Fatal("new entry did not apply Tls=false")
	}
	if len(switchedPlain.RetiredConns) != 1 || switchedPlain.RetiredConns[0] != tlsConn {
		t.Fatalf("RetiredConns = %v, want [%v]", switchedPlain.RetiredConns, tlsConn)
	}
	for _, c := range switchedPlain.RetiredConns {
		_ = c.Close()
	}
	if tlsConn.GetState() != connectivity.Shutdown {
		t.Errorf("old TLS conn state = %v, want Shutdown", tlsConn.GetState())
	}
}

// TestAdoptIdentity_OverwritesExistingNodeID_RetiresConnAndPreservesIsLocal verifies D6-12:
// when AdoptIdentity resolves a provisional entry into a nodeID that already has
// an entry in the directory, the old entry's gRPC conn is closed outside the lock
// and isLocal is preserved as existing.isLocal || incoming.isLocal.
func TestAdoptIdentity_OverwritesExistingNodeID_RetiresConnAndPreservesIsLocal(t *testing.T) {
	t.Run("static seed overwrites dynamic entry at old address", func(t *testing.T) {
		pinLocalNode(t, "self", "10.99.99.99", 9999)
		nm := cluster.NewNodeManager()

		// Existing dynamic entry under peer-id pointing to an old address with an open conn.
		existing := &cluster.Node{
			Node:       &proto.Node{Name: "peer", NodeId: "peer-id", Host: "10.0.0.2", Port: 5000},
			CreateTime: time.Now().Unix(),
		}
		nm.Add(existing)
		oldConn, err := existing.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("GetGrpcClientConn old: %v", err)
		}
		t.Cleanup(func() { _ = oldConn.Close() })

		// Static seed at the new address (isLocal=true) with an open conn from the outbound dial.
		if err := nm.LoadStaticNode([]cluster.StaticNode{{Host: "10.0.0.1", Port: 5000}}); err != nil {
			t.Fatalf("LoadStaticNode: %v", err)
		}
		seed := nm.FindByAddr("10.0.0.1", 5000)
		if seed == nil {
			t.Fatal("seed not loaded")
		}
		newConn, err := seed.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("GetGrpcClientConn new: %v", err)
		}
		t.Cleanup(func() { _ = newConn.Close() })

		adopted, changed := nm.AdoptIdentity("10.0.0.1", 5000, "peer-id", "peer")
		if !changed {
			t.Fatal("AdoptIdentity reported no change")
		}
		if adopted.GetHost() != "10.0.0.1" {
			t.Errorf("host = %q, want 10.0.0.1", adopted.GetHost())
		}
		if !adopted.IsLocal() {
			t.Error("expected isLocal=true from static seed")
		}
		if oldConn.GetState() != connectivity.Shutdown {
			t.Errorf("old conn state = %v, want Shutdown after overwrite", oldConn.GetState())
		}
		gotConn, err := adopted.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("adopted.GetGrpcClientConn: %v", err)
		}
		if gotConn != newConn || gotConn.GetState() == connectivity.Shutdown {
			t.Errorf("adopted conn = %v (state %v), want live newConn %v", gotConn, gotConn.GetState(), newConn)
		}
	})

	t.Run("non-local provisional entry preserves existing isLocal", func(t *testing.T) {
		pinLocalNode(t, "self", "10.99.99.99", 9999)
		nm := cluster.NewNodeManager()

		// Existing static entry already identified as peer-id at 10.0.0.2:5000.
		if err := nm.LoadStaticNode([]cluster.StaticNode{{Host: "10.0.0.2", Port: 5000}}); err != nil {
			t.Fatalf("LoadStaticNode: %v", err)
		}
		existing, ok := nm.AdoptIdentity("10.0.0.2", 5000, "peer-id", "peer")
		if !ok || !existing.IsLocal() {
			t.Fatalf("precondition failed: ok=%v isLocal=%v", ok, existing.IsLocal())
		}
		oldConn, err := existing.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("GetGrpcClientConn old: %v", err)
		}
		t.Cleanup(func() { _ = oldConn.Close() })

		// Non-local provisional entry (e.g. legacy DB row) at 10.0.0.3:5000.
		provisional := &cluster.Node{
			Node:       &proto.Node{Host: "10.0.0.3", Port: 5000},
			CreateTime: time.Now().Unix(),
		}
		nm.Add(provisional)

		adopted, changed := nm.AdoptIdentity("10.0.0.3", 5000, "peer-id", "peer")
		if !changed {
			t.Fatal("AdoptIdentity reported no change")
		}
		if !adopted.IsLocal() {
			t.Error("AdoptIdentity dropped existing.isLocal when overwriting with non-local provisional entry")
		}
		if oldConn.GetState() != connectivity.Shutdown {
			t.Errorf("old conn state = %v, want Shutdown", oldConn.GetState())
		}
	})

	t.Run("same address duplicate deterministic and retires existing conn", func(t *testing.T) {
		for iter := 0; iter < 16; iter++ {
			pinLocalNode(t, "self", "10.99.99.99", 9999)
			nm := cluster.NewNodeManager()
			if err := nm.LoadStaticNode([]cluster.StaticNode{{Host: "10.0.0.1", Port: 5000}}); err != nil {
				t.Fatalf("LoadStaticNode: %v", err)
			}
			// Also file an identified non-local entry at the exact same address.
			dup := &cluster.Node{
				Node:       &proto.Node{Name: "peer", NodeId: "peer-id", Host: "10.0.0.1", Port: 5000},
				CreateTime: time.Now().Unix(),
			}
			nm.Add(dup)
			dupConn, err := dup.GetGrpcClientConn()
			if err != nil {
				t.Fatalf("GetGrpcClientConn dup: %v", err)
			}

			adopted, changed := nm.AdoptIdentity("10.0.0.1", 5000, "peer-id", "peer")
			if !changed {
				_ = dupConn.Close()
				t.Fatalf("iter %d: AdoptIdentity should deterministically resolve provisional entry", iter)
			}
			if !adopted.IsLocal() {
				_ = dupConn.Close()
				t.Fatalf("iter %d: expected isLocal=true", iter)
			}
			if dupConn.GetState() != connectivity.Shutdown {
				_ = dupConn.Close()
				t.Fatalf("iter %d: dup conn state = %v, want Shutdown", iter, dupConn.GetState())
			}
		}
	})

	t.Run("never overwrites self entry", func(t *testing.T) {
		pinLocalNode(t, "self", "10.99.99.99", 9999)
		mgr, _, err := cluster.NewEndNodeClusterManagerFromConfig(
			cluster.ClusterInitConfig{ClusterToken: "tok"},
			cluster.NodeInitConfig{Name: "self", Host: "10.99.99.99", Port: 9999, ID: "self-id"},
		)
		if err != nil {
			t.Fatalf("NewEndNodeClusterManagerFromConfig: %v", err)
		}
		mgr.Add(&cluster.Node{
			Node:       &proto.Node{Host: "10.0.0.1", Port: 5000},
			CreateTime: time.Now().Unix(),
		})
		got, changed := mgr.AdoptIdentity("10.0.0.1", 5000, "self-id", "self")
		if changed {
			t.Error("AdoptIdentity overwrote self entry")
		}
		if got == nil || !got.IsSelf() {
			t.Error("expected self entry to remain intact")
		}
	})
}

// TestResolveRegistration_AbsorbingStaticSeedPropagatesIsLocal verifies D6-12:
// when ResolveRegistration registers a peer onto the address of an existing
// static seed (e.g., peer previously learned elsewhere moves onto seed addr, or
// inc==nil path absorbs a seed), the resulting entry keeps isLocal=true and
// retires any connection held by the absorbed seed.
func TestResolveRegistration_AbsorbingStaticSeedPropagatesIsLocal(t *testing.T) {
	t.Run("peer known at another address moves onto static seed", func(t *testing.T) {
		pinLocalNode(t, "self", "10.99.99.99", 9999)
		nm := cluster.NewNodeManager()
		if err := nm.LoadStaticNode([]cluster.StaticNode{{Host: "10.0.0.1", Port: 5000}}); err != nil {
			t.Fatalf("LoadStaticNode: %v", err)
		}
		seed := nm.FindByAddr("10.0.0.1", 5000)
		seedConn, err := seed.GetGrpcClientConn()
		if err != nil {
			t.Fatalf("seed.GetGrpcClientConn: %v", err)
		}
		t.Cleanup(func() { _ = seedConn.Close() })

		now := time.Now().Unix()
		nm.ResolveRegistration(claim("actual", "actual-id", "10.0.0.2", 5000), "tok-a", now)
		res := nm.ResolveRegistration(claim("actual", "actual-id", "10.0.0.1", 5000), "tok-b", now)
		for _, c := range res.RetiredConns {
			_ = c.Close()
		}

		if len(res.Absorbed) == 0 {
			t.Fatal("expected static seed at 10.0.0.1:5000 to be absorbed")
		}
		if !res.Node.IsLocal() {
			t.Error("absorbing a static seed dropped isLocal; seed would now be evicted on timeout")
		}
		if seedConn.GetState() != connectivity.Shutdown {
			t.Errorf("absorbed seed conn state = %v, want Shutdown", seedConn.GetState())
		}
	})

	t.Run("same-address identified entry absorbs leftover static seed", func(t *testing.T) {
		pinLocalNode(t, "self", "10.99.99.99", 9999)
		nm := cluster.NewNodeManager()
		now := time.Now().Unix()
		first := nm.ResolveRegistration(claim("actual", "actual-id", "10.0.0.1", 5000), "tok-a", now)
		if first.Node.IsLocal() {
			t.Fatal("precondition: initial dynamic node must not be isLocal")
		}
		if err := nm.LoadStaticNode([]cluster.StaticNode{{Host: "10.0.0.1", Port: 5000}}); err != nil {
			t.Fatalf("LoadStaticNode: %v", err)
		}

		res := nm.ResolveRegistration(claim("actual", "actual-id", "10.0.0.1", 5000), "tok-b", now)
		for _, c := range res.RetiredConns {
			_ = c.Close()
		}
		if len(res.Absorbed) == 0 {
			t.Fatal("expected leftover static seed to be absorbed")
		}
		if !res.Node.IsLocal() {
			t.Error("expected isLocal=true after absorbing static seed")
		}
		if !res.Repeat || res.Token != "tok-a" {
			t.Errorf("repeat=%v token=%q, want (true, tok-a)", res.Repeat, res.Token)
		}
	})
}

func TestAdoptIdentity_ConcurrentWithGetGrpcClientConn(t *testing.T) {
	pinLocalNode(t, "self", "10.99.99.99", 9999)
	nm := cluster.NewNodeManager()
	existing := &cluster.Node{
		Node:       &proto.Node{Name: "peer", NodeId: "peer-id", Host: "10.0.0.2", Port: 5000},
		CreateTime: time.Now().Unix(),
	}
	nm.Add(existing)
	nm.Add(&cluster.Node{
		Node:       &proto.Node{Host: "10.0.0.1", Port: 5000},
		CreateTime: time.Now().Unix(),
	})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if n := nm.Get("peer-id"); n != nil {
				_, _ = n.GetGrpcClientConn()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			nm.AdoptIdentity("10.0.0.1", 5000, "peer-id", "peer")
		}
	}()
	wg.Wait()
	if n := nm.Get("peer-id"); n != nil {
		n.CloseConn()
	}
	existing.CloseConn()
}

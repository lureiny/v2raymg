package cluster

import (
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func TestNode_UsersSumMismatchAndLegacyFlag(t *testing.T) {
	n := &Node{Node: &proto.Node{Name: "peer-1", Host: "10.0.0.1", Port: 2000}}

	if got := n.BumpUsersSumMismatch(); got != 1 {
		t.Fatalf("first bump = %d, want 1", got)
	}
	if got := n.BumpUsersSumMismatch(); got != 2 {
		t.Fatalf("second bump = %d, want 2", got)
	}
	n.ResetUsersSumMismatch()
	if got := n.BumpUsersSumMismatch(); got != 1 {
		t.Fatalf("bump after reset = %d, want 1", got)
	}

	if n.IsPeerLegacyUserSync() {
		t.Fatal("expected default peerLegacyUserSync to be false")
	}
	n.SetPeerLegacyUserSync(true)
	if !n.IsPeerLegacyUserSync() {
		t.Fatal("expected peerLegacyUserSync to be true after SetPeerLegacyUserSync(true)")
	}
	n.SetPeerLegacyUserSync(false)
	if n.IsPeerLegacyUserSync() {
		t.Fatal("expected peerLegacyUserSync to be false after SetPeerLegacyUserSync(false)")
	}
}

func TestNode_HandOffRuntimeTo_TransfersUsersSumState(t *testing.T) {
	src := &Node{Node: &proto.Node{Name: "peer-1", Host: "10.0.0.1", Port: 2000}}
	src.SetInToken("in-tok")
	src.SetOutToken("out-tok")
	src.BumpUsersSumMismatch()
	src.BumpUsersSumMismatch()
	src.SetPeerLegacyUserSync(true)

	dst := &Node{Node: &proto.Node{Name: "peer-1", NodeId: "id-1", Host: "10.0.0.1", Port: 2000}}
	src.handOffRuntimeTo(dst)

	if dst.usersSumMismatchRounds != 2 {
		t.Fatalf("dst.usersSumMismatchRounds = %d, want 2", dst.usersSumMismatchRounds)
	}
	if !dst.IsPeerLegacyUserSync() {
		t.Fatal("dst.IsPeerLegacyUserSync() = false, want true")
	}
	if got := dst.BumpUsersSumMismatch(); got != 3 {
		t.Fatalf("dst.BumpUsersSumMismatch() = %d, want 3", got)
	}
}

func TestNode_AdoptIdentity_TransfersUsersSumState(t *testing.T) {
	ln := GetLocalNode()
	prevName, prevHost, prevPort, prevID := ln.GetName(), ln.GetHost(), ln.GetPort(), ln.GetNodeId()
	ln.Node = proto.Node{Name: "self", Host: "10.99.99.99", Port: 9999}
	t.Cleanup(func() {
		ln.Node = proto.Node{Name: prevName, Host: prevHost, Port: prevPort, NodeId: prevID}
	})

	nm := NewNodeManager()
	if err := nm.LoadStaticNode([]StaticNode{{Host: "10.0.0.1", Port: 5000}}); err != nil {
		t.Fatalf("LoadStaticNode: %v", err)
	}
	seed := nm.FindByAddr("10.0.0.1", 5000)
	if seed == nil {
		t.Fatal("seed not found")
	}
	seed.BumpUsersSumMismatch()
	seed.BumpUsersSumMismatch()
	seed.BumpUsersSumMismatch()
	seed.SetPeerLegacyUserSync(true)

	adopted, changed := nm.AdoptIdentity("10.0.0.1", 5000, "peer-id-1", "peer-name")
	if !changed {
		t.Fatal("AdoptIdentity reported changed=false, want true")
	}
	if !adopted.IsPeerLegacyUserSync() {
		t.Fatal("adopted.IsPeerLegacyUserSync() = false, want true")
	}
	if got := adopted.BumpUsersSumMismatch(); got != 4 {
		t.Fatalf("adopted.BumpUsersSumMismatch() = %d, want 4", got)
	}
}

func TestNode_UsersSumState_Concurrent(t *testing.T) {
	n := &Node{Node: &proto.Node{Name: "peer-1", Host: "10.0.0.1", Port: 2000}}
	const iters = 2000
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			n.BumpUsersSumMismatch()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			n.ResetUsersSumMismatch()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			n.SetPeerLegacyUserSync(i%2 == 0)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			_ = n.IsPeerLegacyUserSync()
			_ = n.IsCompleteRegister()
		}
	}()

	wg.Wait()
}

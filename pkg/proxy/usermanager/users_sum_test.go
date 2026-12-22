package usermanager

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"

	usync "github.com/lureiny/v2raymg/pkg/proxy/usermanager/sync"
)

func TestListDigestsAndSum_EmptyManager(t *testing.T) {
	mgr := NewUserManager(nil, "node-a")
	digests, sum := mgr.ListDigestsAndSum()
	if len(digests) != 0 {
		t.Fatalf("len(digests) = %d, want 0", len(digests))
	}
	empty := sha256.Sum256(nil)
	if !bytes.Equal(sum, empty[:]) {
		t.Fatalf("sum = %x, want SHA256(\"\") = %x", sum, empty)
	}
	if !bytes.Equal(mgr.UsersSum(), empty[:]) {
		t.Fatalf("UsersSum() = %x, want SHA256(\"\") = %x", mgr.UsersSum(), empty)
	}
}

func TestListDigestsAndSum_SnapshotAndTombstones(t *testing.T) {
	mgr := NewUserManager(nil, "node-a")
	if err := mgr.AddUser(AddUserRequest{Username: "alice", Password: "password123"}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if err := mgr.AddUser(AddUserRequest{Username: "bob", Password: "password123"}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}

	digestsBefore, sumBefore := mgr.ListDigestsAndSum()
	if len(digestsBefore) != 2 {
		t.Fatalf("len(digestsBefore) = %d, want 2", len(digestsBefore))
	}
	recomputedBefore, _ := usync.ComputeUsersSum(digestsBefore)
	if !bytes.Equal(sumBefore, recomputedBefore) {
		t.Fatalf("sum mismatch before remove: got %x, want %x", sumBefore, recomputedBefore)
	}
	if !bytes.Equal(mgr.UsersSum(), sumBefore) {
		t.Fatalf("UsersSum() mismatch before remove")
	}

	if err := mgr.RemoveUser(RemoveUserRequest{Username: "bob"}); err != nil {
		t.Fatalf("RemoveUser bob: %v", err)
	}

	digestsAfter, sumAfter := mgr.ListDigestsAndSum()
	if len(digestsAfter) != 2 {
		t.Fatalf("len(digestsAfter) = %d, want 2 (tombstone must be included)", len(digestsAfter))
	}
	recomputedAfter, _ := usync.ComputeUsersSum(digestsAfter)
	if !bytes.Equal(sumAfter, recomputedAfter) {
		t.Fatalf("sum mismatch after remove: got %x, want %x", sumAfter, recomputedAfter)
	}
	if bytes.Equal(sumBefore, sumAfter) {
		t.Fatal("removing a user (tombstone) did not change users sum")
	}
	if !bytes.Equal(mgr.UsersSum(), sumAfter) {
		t.Fatalf("UsersSum() mismatch after remove")
	}

	foundBob := false
	for _, d := range digestsAfter {
		if d.Username == "bob" {
			foundBob = true
			break
		}
	}
	if !foundBob {
		t.Fatal("tombstoned user bob missing from ListDigestsAndSum()")
	}
}

func TestListDigestsAndSum_ConcurrentReadWrite(t *testing.T) {
	mgr := NewUserManager(nil, "node-a")
	const iters = 150
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			name := fmt.Sprintf("user-%d", i%20)
			if i%3 == 0 {
				_ = mgr.RemoveUser(RemoveUserRequest{Username: name})
			} else {
				_ = mgr.AddUser(AddUserRequest{Username: name, Password: "password123"})
			}
		}
	}()

	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				digests, sum := mgr.ListDigestsAndSum()
				recomputed, _ := usync.ComputeUsersSum(digests)
				if !bytes.Equal(sum, recomputed) {
					t.Errorf("snapshot invariant violated: sum=%x, recomputed=%x", sum, recomputed)
					return
				}
				if s := mgr.UsersSum(); len(s) != sha256.Size {
					t.Errorf("UsersSum() len = %d, want %d", len(s), sha256.Size)
					return
				}
			}
		}()
	}

	wg.Wait()
}

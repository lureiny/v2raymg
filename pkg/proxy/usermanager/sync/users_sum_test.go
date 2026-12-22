package sync

import (
	"bytes"
	"crypto/sha256"
	"math/rand"
	"slices"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func sampleUserDigests() []UserDigest {
	return []UserDigest{
		{Username: "alice", UpdatedAtUs: 1000, OriginNode: "node-a", Hash: "h1"},
		{Username: "bob", UpdatedAtUs: 2000, OriginNode: "node-b", Hash: "h2"},
		{Username: "carol", UpdatedAtUs: 3000, OriginNode: "node-c", Hash: "h3"},
		{Username: "dave", UpdatedAtUs: 3000, OriginNode: "node-a", Hash: "h4"},
		{Username: "dave", UpdatedAtUs: 3000, OriginNode: "node-b", Hash: "h5"},
		{Username: "dave", UpdatedAtUs: 3000, OriginNode: "node-b", Hash: "h6"},
		{Username: "dave", UpdatedAtUs: 4000, OriginNode: "node-a", Hash: "h7"},
	}
}

func TestComputeUsersSum_OrderIndependent(t *testing.T) {
	base := sampleUserDigests()
	want, wantCount := ComputeUsersSum(base)
	if wantCount != len(base) {
		t.Fatalf("count = %d, want %d", wantCount, len(base))
	}
	if len(want) != sha256.Size {
		t.Fatalf("len(sum) = %d, want %d", len(want), sha256.Size)
	}

	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 50; i++ {
		shuffled := sampleUserDigests()
		rng.Shuffle(len(shuffled), func(a, b int) {
			shuffled[a], shuffled[b] = shuffled[b], shuffled[a]
		})
		got, gotCount := ComputeUsersSum(shuffled)
		if !bytes.Equal(got, want) {
			t.Fatalf("shuffle %d produced different sum: got %x, want %x", i, got, want)
		}
		if gotCount != wantCount {
			t.Fatalf("shuffle %d count = %d, want %d", i, gotCount, wantCount)
		}
	}
}

func TestComputeUsersSum_EmptyAndNilReturnSHA256Empty(t *testing.T) {
	empty := sha256.Sum256(nil)
	for _, tc := range []struct {
		name  string
		input []UserDigest
	}{
		{name: "nil", input: nil},
		{name: "empty", input: []UserDigest{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum, count := ComputeUsersSum(tc.input)
			if count != 0 {
				t.Errorf("count = %d, want 0", count)
			}
			if len(sum) != sha256.Size {
				t.Fatalf("len(sum) = %d, want %d", len(sum), sha256.Size)
			}
			if !bytes.Equal(sum, empty[:]) {
				t.Errorf("sum = %x, want SHA256(\"\") = %x", sum, empty)
			}
		})
	}
}

func TestComputeUsersSum_LengthPrefixCollisionResistance(t *testing.T) {
	cases := []struct {
		name string
		a, b UserDigest
	}{
		{
			name: "origin_vs_hash",
			a:    UserDigest{Username: "u", UpdatedAtUs: 1, OriginNode: "ab", Hash: "c"},
			b:    UserDigest{Username: "u", UpdatedAtUs: 1, OriginNode: "a", Hash: "bc"},
		},
		{
			name: "username_vs_updated_at",
			a:    UserDigest{Username: "u1", UpdatedAtUs: 23, OriginNode: "n", Hash: "h"},
			b:    UserDigest{Username: "u", UpdatedAtUs: 123, OriginNode: "n", Hash: "h"},
		},
		{
			name: "updated_at_vs_origin",
			a:    UserDigest{Username: "u", UpdatedAtUs: 12, OriginNode: "3n", Hash: "h"},
			b:    UserDigest{Username: "u", UpdatedAtUs: 123, OriginNode: "n", Hash: "h"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sumA, _ := ComputeUsersSum([]UserDigest{tc.a})
			sumB, _ := ComputeUsersSum([]UserDigest{tc.b})
			if bytes.Equal(sumA, sumB) {
				t.Errorf("expected distinct sums for %+v vs %+v, both got %x", tc.a, tc.b, sumA)
			}
		})
	}
}

func TestComputeUsersSum_EveryFieldAndMembershipMatters(t *testing.T) {
	base, baseCount := ComputeUsersSum(sampleUserDigests())

	mutations := map[string]func(*UserDigest){
		"username":      func(d *UserDigest) { d.Username = "zara" },
		"updated_at_us": func(d *UserDigest) { d.UpdatedAtUs++ },
		"origin_node":   func(d *UserDigest) { d.OriginNode = "node-z" },
		"hash":          func(d *UserDigest) { d.Hash = "h-changed" },
	}
	for field, mutate := range mutations {
		t.Run("field_"+field, func(t *testing.T) {
			digests := sampleUserDigests()
			mutate(&digests[1])
			got, _ := ComputeUsersSum(digests)
			if bytes.Equal(got, base) {
				t.Errorf("changing %s did not change sum", field)
			}
		})
	}

	t.Run("extra_user", func(t *testing.T) {
		extra := append(sampleUserDigests(), UserDigest{
			Username: "eve", UpdatedAtUs: 5000, OriginNode: "node-e", Hash: "he",
		})
		got, count := ComputeUsersSum(extra)
		if bytes.Equal(got, base) {
			t.Error("adding a user did not change sum")
		}
		if count != baseCount+1 {
			t.Errorf("count = %d, want %d", count, baseCount+1)
		}
	})

	t.Run("missing_user", func(t *testing.T) {
		missing := sampleUserDigests()[:len(sampleUserDigests())-1]
		got, count := ComputeUsersSum(missing)
		if bytes.Equal(got, base) {
			t.Error("removing a user did not change sum")
		}
		if count != baseCount-1 {
			t.Errorf("count = %d, want %d", count, baseCount-1)
		}
	})

	t.Run("active_vs_tombstone_via_ComputeHash", func(t *testing.T) {
		active := &contracts.User{Username: "alice", AuthToken: "tok", UpdatedAtUs: 100}
		tombstone := &contracts.User{Username: "alice", AuthToken: "tok", UpdatedAtUs: 100}
		tombstone.MarkDeleting()

		sumActive, _ := ComputeUsersSum([]UserDigest{{
			Username: active.Username, UpdatedAtUs: active.UpdatedAtUs,
			OriginNode: "node-a", Hash: ComputeHash(active),
		}})
		sumTomb, _ := ComputeUsersSum([]UserDigest{{
			Username: tombstone.Username, UpdatedAtUs: tombstone.UpdatedAtUs,
			OriginNode: "node-a", Hash: ComputeHash(tombstone),
		}})
		if bytes.Equal(sumActive, sumTomb) {
			t.Error("active vs tombstone produced the same users sum")
		}
	})
}

func TestComputeUsersSum_DoesNotMutateCallerSlice(t *testing.T) {
	input := []UserDigest{
		{Username: "zara", UpdatedAtUs: 10, OriginNode: "n1", Hash: "h1"},
		{Username: "alice", UpdatedAtUs: 20, OriginNode: "n2", Hash: "h2"},
		{Username: "alice", UpdatedAtUs: 10, OriginNode: "n3", Hash: "h3"},
	}
	snapshot := slices.Clone(input)

	_, _ = ComputeUsersSum(input)

	if !slices.Equal(input, snapshot) {
		t.Fatalf("ComputeUsersSum mutated caller slice:\n got %+v\nwant %+v", input, snapshot)
	}
}

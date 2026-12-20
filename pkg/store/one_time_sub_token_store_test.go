package store_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openOneTimeSubTokenTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "ott.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestOneTimeSubTokenStore_Validation(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()

	for _, bad := range []*store.OneTimeSubTokenRecord{
		nil,
		{Username: "alice", TokenHash: "h1"},
		{ID: "id1", TokenHash: "h1"},
		{ID: "id1", Username: "alice"},
	} {
		if err := ots.Create(bad, 20, 1000); err == nil {
			t.Errorf("Create(%+v) expected validation error, got nil", bad)
		}
	}
}

func TestOneTimeSubTokenStore_CreateAndListActiveByUser(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()
	const now = int64(1000)

	records := []*store.OneTimeSubTokenRecord{
		{ID: "t-old", Username: "alice", TokenHash: "hash-old", TokenPrefix: "pfx-old", CreatedAt: 900, ExpiresAt: 1500},
		{ID: "t-tie-a", Username: "alice", TokenHash: "hash-tie-a", TokenPrefix: "pfx-a", CreatedAt: 1000, ExpiresAt: 2000},
		{ID: "t-tie-b", Username: "alice", TokenHash: "hash-tie-b", TokenPrefix: "pfx-b", CreatedAt: 1000, ExpiresAt: 0},
		{ID: "t-expired-eq", Username: "alice", TokenHash: "hash-exp-eq", TokenPrefix: "pfx-eq", CreatedAt: 950, ExpiresAt: now},
		{ID: "t-expired-lt", Username: "alice", TokenHash: "hash-exp-lt", TokenPrefix: "pfx-lt", CreatedAt: 950, ExpiresAt: now - 1},
		{ID: "t-other-user", Username: "bob", TokenHash: "hash-bob", TokenPrefix: "pfx-bob", CreatedAt: 1100, ExpiresAt: 0},
	}
	for _, r := range records {
		if err := ots.Create(r, 20, now); err != nil {
			t.Fatalf("Create(%s): %v", r.ID, err)
		}
	}

	got, err := ots.ListActiveByUser("alice", now)
	if err != nil {
		t.Fatalf("ListActiveByUser: %v", err)
	}
	wantIDs := []string{"t-tie-b", "t-tie-a", "t-old"}
	if len(got) != len(wantIDs) {
		t.Fatalf("ListActiveByUser len = %d, want %d (%+v)", len(got), len(wantIDs), got)
	}
	for i, wantID := range wantIDs {
		if got[i].ID != wantID {
			t.Errorf("got[%d].ID = %q, want %q", i, got[i].ID, wantID)
		}
		if got[i].Username != "alice" {
			t.Errorf("got[%d].Username = %q, want alice", i, got[i].Username)
		}
		if got[i].TokenHash != "" {
			t.Errorf("got[%d].TokenHash = %q, want empty", i, got[i].TokenHash)
		}
	}
	if got[0].ExpiresAt != 0 || got[0].TokenPrefix != "pfx-b" {
		t.Errorf("unexpected never-expiring record: %+v", got[0])
	}

	// expires_at = 0 remains active at a far-future timestamp.
	farFuture, err := ots.ListActiveByUser("alice", 9999999999)
	if err != nil {
		t.Fatalf("ListActiveByUser(farFuture): %v", err)
	}
	if len(farFuture) != 1 || farFuture[0].ID != "t-tie-b" {
		t.Fatalf("farFuture = %+v, want only t-tie-b", farFuture)
	}
}

func TestOneTimeSubTokenStore_LimitAndPrune(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()
	const maxActive = 20
	const now = int64(1000)

	// Insert 1 token expiring at now+50 and 19 tokens expiring much later.
	for i := 0; i < maxActive; i++ {
		exp := now + 500
		if i == 0 {
			exp = now + 50
		}
		rec := &store.OneTimeSubTokenRecord{
			ID:          fmt.Sprintf("tok-%02d", i),
			Username:    "alice",
			TokenHash:   fmt.Sprintf("hash-%02d", i),
			TokenPrefix: fmt.Sprintf("p%02d", i),
			CreatedAt:   now + int64(i),
			ExpiresAt:   exp,
		}
		if err := ots.Create(rec, maxActive, now); err != nil {
			t.Fatalf("Create(%s): %v", rec.ID, err)
		}
	}

	// 21st active token at now must hit the limit.
	extra := &store.OneTimeSubTokenRecord{
		ID:        "tok-extra",
		Username:  "alice",
		TokenHash: "hash-extra",
		CreatedAt: now + 100,
		ExpiresAt: now + 500,
	}
	if err := ots.Create(extra, maxActive, now); !errors.Is(err, store.ErrOneTimeSubTokenLimitReached) {
		t.Fatalf("Create(21st) err = %v, want ErrOneTimeSubTokenLimitReached", err)
	}

	// Another user is unaffected by alice's limit.
	bobRec := &store.OneTimeSubTokenRecord{
		ID:        "tok-bob",
		Username:  "bob",
		TokenHash: "hash-bob",
		CreatedAt: now + 100,
		ExpiresAt: now + 500,
	}
	if err := ots.Create(bobRec, maxActive, now); err != nil {
		t.Fatalf("Create(bob): %v", err)
	}

	// Once tok-00 expires at now+50, Create must prune it before checking the limit.
	if err := ots.Create(extra, maxActive, now+50); err != nil {
		t.Fatalf("Create(extra after expiry) unexpected error: %v", err)
	}

	var count int
	if err := sm.DB().DB().QueryRow(`SELECT COUNT(*) FROM one_time_sub_tokens WHERE id = 'tok-00'`).Scan(&count); err != nil {
		t.Fatalf("query pruned row: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected expired tok-00 to be pruned, got count=%d", count)
	}
}

func TestOneTimeSubTokenStore_DeleteByIDCrossUserIsolation(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()

	if err := ots.Create(&store.OneTimeSubTokenRecord{
		ID:          "id-alice",
		Username:    "alice",
		TokenHash:   "hash-alice",
		TokenPrefix: "pfx",
		CreatedAt:   100,
		ExpiresAt:   0,
	}, 20, 100); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := ots.DeleteByID("id-alice", "bob"); !errors.Is(err, store.ErrOneTimeSubTokenNotFound) {
		t.Fatalf("cross-user DeleteByID err = %v, want ErrOneTimeSubTokenNotFound", err)
	}
	if err := ots.DeleteByID("missing", "alice"); !errors.Is(err, store.ErrOneTimeSubTokenNotFound) {
		t.Fatalf("missing DeleteByID err = %v, want ErrOneTimeSubTokenNotFound", err)
	}

	// Record must still exist for alice.
	active, err := ots.ListActiveByUser("alice", 100)
	if err != nil {
		t.Fatalf("ListActiveByUser: %v", err)
	}
	if len(active) != 1 || active[0].ID != "id-alice" {
		t.Fatalf("expected id-alice to remain after cross-user delete, got %+v", active)
	}

	if err := ots.DeleteByID("id-alice", "alice"); err != nil {
		t.Fatalf("DeleteByID(alice): %v", err)
	}
	if err := ots.DeleteByID("id-alice", "alice"); !errors.Is(err, store.ErrOneTimeSubTokenNotFound) {
		t.Fatalf("second DeleteByID err = %v, want ErrOneTimeSubTokenNotFound", err)
	}
}

func TestOneTimeSubTokenStore_Consume(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()
	const now = int64(2000)

	if err := ots.Create(&store.OneTimeSubTokenRecord{
		ID:        "tok-valid",
		Username:  "alice",
		TokenHash: "hash-valid",
		CreatedAt: now,
		ExpiresAt: now + 60,
	}, 20, now); err != nil {
		t.Fatalf("Create(valid): %v", err)
	}
	if err := ots.Create(&store.OneTimeSubTokenRecord{
		ID:        "tok-never",
		Username:  "alice",
		TokenHash: "hash-never",
		CreatedAt: now,
		ExpiresAt: 0,
	}, 20, now); err != nil {
		t.Fatalf("Create(never): %v", err)
	}
	if err := ots.Create(&store.OneTimeSubTokenRecord{
		ID:        "tok-exp",
		Username:  "alice",
		TokenHash: "hash-exp",
		CreatedAt: now,
		ExpiresAt: now + 10,
	}, 20, now); err != nil {
		t.Fatalf("Create(exp): %v", err)
	}

	// Unknown token hash.
	if u, ok, err := ots.Consume("hash-unknown", now); err != nil || ok || u != "" {
		t.Fatalf("Consume(unknown) = (%q, %v, %v), want (\"\", false, nil)", u, ok, err)
	}

	// Happy path + second consume fails.
	u, ok, err := ots.Consume("hash-valid", now)
	if err != nil || !ok || u != "alice" {
		t.Fatalf("Consume(valid) = (%q, %v, %v), want (\"alice\", true, nil)", u, ok, err)
	}
	u, ok, err = ots.Consume("hash-valid", now)
	if err != nil || ok || u != "" {
		t.Fatalf("second Consume(valid) = (%q, %v, %v), want (\"\", false, nil)", u, ok, err)
	}

	// Expired token is deleted and returns ok=false.
	u, ok, err = ots.Consume("hash-exp", now+10)
	if err != nil || ok || u != "" {
		t.Fatalf("Consume(expired) = (%q, %v, %v), want (\"\", false, nil)", u, ok, err)
	}
	var count int
	if err := sm.DB().DB().QueryRow(`SELECT COUNT(*) FROM one_time_sub_tokens WHERE token_hash = 'hash-exp'`).Scan(&count); err != nil {
		t.Fatalf("query expired row: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected expired row to be deleted on Consume, got count=%d", count)
	}

	// Never-expiring token succeeds at far-future timestamp.
	u, ok, err = ots.Consume("hash-never", 9999999999)
	if err != nil || !ok || u != "alice" {
		t.Fatalf("Consume(never) = (%q, %v, %v), want (\"alice\", true, nil)", u, ok, err)
	}
}

func TestOneTimeSubTokenStore_PersistenceAcrossReopen(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "ott_reopen.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}

	rec := &store.OneTimeSubTokenRecord{
		ID:          "tok-persist",
		Username:    "alice",
		TokenHash:   "hash-persist",
		TokenPrefix: "pfx-p",
		CreatedAt:   1700000000,
		ExpiresAt:   1700003600,
	}
	if err := sm.OneTimeSubTokenStore().Create(rec, 20, 1700000000); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	sm2, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("reopen NewStoreManager: %v", err)
	}
	defer sm2.Close()

	list, err := sm2.OneTimeSubTokenStore().ListActiveByUser("alice", 1700000001)
	if err != nil {
		t.Fatalf("ListActiveByUser after reopen: %v", err)
	}
	if len(list) != 1 || list[0].ID != "tok-persist" || list[0].TokenPrefix != "pfx-p" || list[0].TokenHash != "" {
		t.Fatalf("unexpected list after reopen: %+v", list)
	}

	u, ok, err := sm2.OneTimeSubTokenStore().Consume("hash-persist", 1700000001)
	if err != nil || !ok || u != "alice" {
		t.Fatalf("Consume after reopen = (%q, %v, %v), want (\"alice\", true, nil)", u, ok, err)
	}
}

func TestOneTimeSubTokenStore_ConcurrentConsume(t *testing.T) {
	sm := openOneTimeSubTokenTestStore(t)
	ots := sm.OneTimeSubTokenStore()

	if err := ots.Create(&store.OneTimeSubTokenRecord{
		ID:        "tok-race",
		Username:  "alice",
		TokenHash: "hash-race",
		CreatedAt: 1000,
		ExpiresAt: 2000,
	}, 20, 1000); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const workers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins atomic.Int32
	var errs atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			u, ok, err := ots.Consume("hash-race", 1000)
			if err != nil {
				errs.Add(1)
				t.Errorf("concurrent Consume error: %v", err)
				return
			}
			if ok {
				if u != "alice" {
					t.Errorf("unexpected username %q on winning Consume", u)
				}
				wins.Add(1)
			}
		}()
	}

	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("expected 0 errors, got %d", errs.Load())
	}
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winning Consume, got %d", wins.Load())
	}
}

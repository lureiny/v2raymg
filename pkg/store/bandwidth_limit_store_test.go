package store_test

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openBandwidthLimitManager(t *testing.T) (*store.StoreManager, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "bandwidth.db")
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm, dbPath
}

func TestBandwidthLimitStore_EmptyListAndMissingGet(t *testing.T) {
	sm, _ := openBandwidthLimitManager(t)
	s := sm.BandwidthLimitStore()
	if s == nil {
		t.Fatal("StoreManager.BandwidthLimitStore() returned nil")
	}

	for _, scope := range []string{"", store.BandwidthScopeNode, store.BandwidthScopeInbound} {
		list, err := s.List(scope)
		if err != nil {
			t.Fatalf("List(%q): %v", scope, err)
		}
		if list == nil {
			t.Fatalf("List(%q) returned nil slice, want non-nil empty slice", scope)
		}
		if len(list) != 0 {
			t.Fatalf("List(%q) len = %d, want 0", scope, len(list))
		}
	}

	rec, err := s.Get(store.BandwidthScopeNode, "")
	if err != nil || rec != nil {
		t.Fatalf("Get missing node = (%+v, %v), want (nil, nil)", rec, err)
	}
	rec, err = s.Get(store.BandwidthScopeInbound, "xray:in-1")
	if err != nil || rec != nil {
		t.Fatalf("Get missing inbound = (%+v, %v), want (nil, nil)", rec, err)
	}

	provider := store.NewSQLiteProvider(sm.DB())
	if provider.BandwidthLimitStore() == nil {
		t.Fatal("SQLiteProvider.BandwidthLimitStore() returned nil")
	}
}

func TestBandwidthLimitStore_CRUDAndAutoDelete(t *testing.T) {
	sm, _ := openBandwidthLimitManager(t)
	s := sm.BandwidthLimitStore()

	before := time.Now().Unix()
	nodeRec := &store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeNode,
		TargetKey:   "",
		UploadBps:   1_000_000,
		DownloadBps: 2_000_000,
	}
	if err := s.Upsert(nodeRec); err != nil {
		t.Fatalf("Upsert node: %v", err)
	}
	after := time.Now().Unix()
	if nodeRec.UpdatedAt < before || nodeRec.UpdatedAt > after {
		t.Fatalf("UpdatedAt = %d, want within [%d, %d]", nodeRec.UpdatedAt, before, after)
	}

	got, err := s.Get(store.BandwidthScopeNode, "")
	if err != nil || got == nil {
		t.Fatalf("Get node = (%+v, %v)", got, err)
	}
	if !reflect.DeepEqual(got, nodeRec) {
		t.Fatalf("Get node = %+v, want %+v", got, nodeRec)
	}

	// Negative UpdatedAt also defaults to current Unix timestamp.
	upd := &store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeNode,
		TargetKey:   "",
		UploadBps:   500_000,
		DownloadBps: 0,
		UpdatedAt:   -5,
	}
	if err := s.Upsert(upd); err != nil {
		t.Fatalf("Upsert update node: %v", err)
	}
	if upd.UpdatedAt <= 0 {
		t.Fatalf("expected positive UpdatedAt after negative input, got %d", upd.UpdatedAt)
	}
	got, err = s.Get(store.BandwidthScopeNode, "")
	if err != nil || got == nil || got.UploadBps != 500_000 || got.DownloadBps != 0 {
		t.Fatalf("Get updated node = (%+v, %v)", got, err)
	}

	// Explicit positive UpdatedAt is preserved.
	inbRec := &store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeInbound,
		TargetKey:   "xray:vless-1",
		UploadBps:   0,
		DownloadBps: 4_000_000,
		UpdatedAt:   1700000123,
	}
	if err := s.Upsert(inbRec); err != nil {
		t.Fatalf("Upsert inbound: %v", err)
	}
	got, err = s.Get(store.BandwidthScopeInbound, "xray:vless-1")
	if err != nil || !reflect.DeepEqual(got, inbRec) {
		t.Fatalf("Get inbound = (%+v, %v), want %+v", got, err, inbRec)
	}

	// Upserting 0/0 automatically deletes the row without touching other rows.
	if err := s.Upsert(&store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeNode,
		TargetKey:   "",
		UploadBps:   0,
		DownloadBps: 0,
	}); err != nil {
		t.Fatalf("Upsert 0/0 node: %v", err)
	}
	got, err = s.Get(store.BandwidthScopeNode, "")
	if err != nil || got != nil {
		t.Fatalf("expected node deleted after 0/0 upsert, got (%+v, %v)", got, err)
	}
	got, err = s.Get(store.BandwidthScopeInbound, "xray:vless-1")
	if err != nil || got == nil {
		t.Fatalf("expected inbound intact after node 0/0 delete, got (%+v, %v)", got, err)
	}

	// Explicit Delete and idempotency when absent.
	if err := s.Delete(store.BandwidthScopeInbound, "xray:vless-1"); err != nil {
		t.Fatalf("Delete inbound: %v", err)
	}
	if err := s.Delete(store.BandwidthScopeInbound, "xray:vless-1"); err != nil {
		t.Fatalf("Delete missing inbound: %v", err)
	}
	if err := s.Upsert(&store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeInbound,
		TargetKey:   "xray:missing",
		UploadBps:   0,
		DownloadBps: 0,
	}); err != nil {
		t.Fatalf("Upsert 0/0 missing inbound: %v", err)
	}
	got, err = s.Get(store.BandwidthScopeInbound, "xray:vless-1")
	if err != nil || got != nil {
		t.Fatalf("expected inbound nil after Delete, got (%+v, %v)", got, err)
	}
}

func TestBandwidthLimitStore_ListFilteringAndOrdering(t *testing.T) {
	sm, _ := openBandwidthLimitManager(t)
	s := sm.BandwidthLimitStore()

	seed := []*store.BandwidthLimitRecord{
		{Scope: store.BandwidthScopeInbound, TargetKey: "xray:z-in", UploadBps: 10, DownloadBps: 20, UpdatedAt: 100},
		{Scope: store.BandwidthScopeNode, TargetKey: "", UploadBps: 30, DownloadBps: 40, UpdatedAt: 101},
		{Scope: store.BandwidthScopeInbound, TargetKey: "mihomo:a-in", UploadBps: 50, DownloadBps: 60, UpdatedAt: 102},
		{Scope: store.BandwidthScopeInbound, TargetKey: "xray:a-in", UploadBps: 70, DownloadBps: 80, UpdatedAt: 103},
	}
	for _, r := range seed {
		if err := s.Upsert(r); err != nil {
			t.Fatalf("Upsert(%+v): %v", r, err)
		}
	}

	all, err := s.List("")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	wantAll := []string{"inbound/mihomo:a-in", "inbound/xray:a-in", "inbound/xray:z-in", "node/"}
	gotAll := make([]string, len(all))
	for i, r := range all {
		gotAll[i] = r.Scope + "/" + r.TargetKey
	}
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("List all order = %v, want %v", gotAll, wantAll)
	}

	inbounds, err := s.List(store.BandwidthScopeInbound)
	if err != nil {
		t.Fatalf("List inbound: %v", err)
	}
	if len(inbounds) != 3 || inbounds[0].TargetKey != "mihomo:a-in" || inbounds[1].TargetKey != "xray:a-in" || inbounds[2].TargetKey != "xray:z-in" {
		t.Fatalf("unexpected inbound list: %+v", inbounds)
	}

	nodes, err := s.List(store.BandwidthScopeNode)
	if err != nil {
		t.Fatalf("List node: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Scope != store.BandwidthScopeNode || nodes[0].TargetKey != "" {
		t.Fatalf("unexpected node list: %+v", nodes)
	}
}

func TestBandwidthLimitStore_ValidationErrors(t *testing.T) {
	sm, _ := openBandwidthLimitManager(t)
	s := sm.BandwidthLimitStore()

	cases := []struct {
		name string
		rec  *store.BandwidthLimitRecord
	}{
		{name: "nil record", rec: nil},
		{name: "empty scope", rec: &store.BandwidthLimitRecord{Scope: "", UploadBps: 1}},
		{name: "unknown scope", rec: &store.BandwidthLimitRecord{Scope: "user", TargetKey: "alice", UploadBps: 1}},
		{name: "node with non-empty target", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeNode, TargetKey: "xray:in-1", UploadBps: 1}},
		{name: "inbound with empty target", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeInbound, TargetKey: "", UploadBps: 1}},
		{name: "inbound with whitespace target", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeInbound, TargetKey: "   ", UploadBps: 1}},
		{name: "negative upload", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeNode, UploadBps: -1}},
		{name: "negative download", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeInbound, TargetKey: "xray:in-1", DownloadBps: -1}},
		{name: "negative upload with zero/zero not treated as delete", rec: &store.BandwidthLimitRecord{Scope: store.BandwidthScopeNode, UploadBps: -1, DownloadBps: 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.Upsert(tc.rec); err == nil {
				t.Fatalf("Upsert(%+v) succeeded, want error", tc.rec)
			}
		})
	}
}

func TestBandwidthLimitStore_ReopenPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "persist.db")

	sm1, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("open sm1: %v", err)
	}
	wantNode := &store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeNode,
		TargetKey:   "",
		UploadBps:   100,
		DownloadBps: 200,
		UpdatedAt:   1700000001,
	}
	wantInbound := &store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeInbound,
		TargetKey:   "xray:hy2-main",
		UploadBps:   300,
		DownloadBps: 400,
		UpdatedAt:   1700000002,
	}
	if err := sm1.BandwidthLimitStore().Upsert(wantNode); err != nil {
		_ = sm1.Close()
		t.Fatalf("Upsert node: %v", err)
	}
	if err := sm1.BandwidthLimitStore().Upsert(wantInbound); err != nil {
		_ = sm1.Close()
		t.Fatalf("Upsert inbound: %v", err)
	}
	if err := sm1.Close(); err != nil {
		t.Fatalf("close sm1: %v", err)
	}

	sm2, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("reopen sm2: %v", err)
	}
	defer sm2.Close()

	providerStore := store.NewSQLiteProvider(sm2.DB()).BandwidthLimitStore()
	gotNode, err := providerStore.Get(store.BandwidthScopeNode, "")
	if err != nil || !reflect.DeepEqual(gotNode, wantNode) {
		t.Fatalf("reopened node = (%+v, %v), want %+v", gotNode, err, wantNode)
	}
	gotInbound, err := sm2.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:hy2-main")
	if err != nil || !reflect.DeepEqual(gotInbound, wantInbound) {
		t.Fatalf("reopened inbound = (%+v, %v), want %+v", gotInbound, err, wantInbound)
	}
}

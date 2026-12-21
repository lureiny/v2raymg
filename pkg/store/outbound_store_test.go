package store_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openOutboundTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "outbounds.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestOutboundStore_ValidationAndMissing(t *testing.T) {
	sm := openOutboundTestStore(t)
	os := sm.OutboundStore()
	if os == nil {
		t.Fatal("OutboundStore() returned nil")
	}

	for _, bad := range []*store.OutboundRecord{
		nil,
		{Tag: "hk-exit"},
		{ContainerType: "xray"},
	} {
		if err := os.Save(bad); err == nil {
			t.Errorf("Save(%+v) expected validation error, got nil", bad)
		}
	}

	if got, err := os.Get("", "hk-exit"); err != nil || got != nil {
		t.Errorf("Get(\"\", hk-exit) = (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := os.Get("xray", ""); err != nil || got != nil {
		t.Errorf("Get(xray, \"\") = (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := os.Get("xray", "missing"); err != nil || got != nil {
		t.Errorf("Get(xray, missing) = (%+v, %v), want (nil, nil)", got, err)
	}
	if err := os.Delete("", "hk-exit"); err != nil {
		t.Errorf("Delete(\"\", hk-exit) unexpected error: %v", err)
	}
	if err := os.Delete("xray", ""); err != nil {
		t.Errorf("Delete(xray, \"\") unexpected error: %v", err)
	}
	if err := os.Delete("xray", "missing"); err != nil {
		t.Errorf("Delete(xray, missing) unexpected error: %v", err)
	}
	if list, err := os.ListByContainer(""); err != nil || len(list) != 0 {
		t.Errorf("ListByContainer(\"\") = (%v, %v), want empty", list, err)
	}
	if list, err := os.Load(); err != nil || list == nil || len(list) != 0 {
		t.Errorf("Load() empty = (%#v, %v), want non-nil empty slice", list, err)
	}
}

func TestOutboundStore_CRUDCompositePKUpdateAndOrdering(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "outbounds_reopen.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	os := sm.OutboundStore()

	// Insert out of sorted order, reusing tag "shared" across two containers.
	recs := []*store.OutboundRecord{
		{
			ContainerType: "xray",
			Tag:           "shared",
			URI:           "socks5://xray-user:pw@1.1.1.1:1080",
			Remark:        "Xray Shared",
			ChainRefJSON:  `{"exit_node_id":"n1","relay_id":"r1"}`,
			ManagedBy:     "",
			CreatedAt:     1700000001,
			UpdatedAt:     1700000002,
		},
		{
			ContainerType: "xray",
			Tag:           "alpha",
			URI:           "vless://uuid@2.2.2.2:443",
			Remark:        "Xray Alpha",
			CreatedAt:     1700000003,
			UpdatedAt:     1700000004,
		},
		{
			ContainerType: "mihomo",
			Tag:           "shared",
			URI:           "hy2://pw@3.3.3.3:8443",
			Remark:        "Mihomo Shared",
			ManagedBy:     "chain_inbound",
			CreatedAt:     1700000005,
			UpdatedAt:     1700000006,
		},
		{
			ContainerType: "mihomo",
			Tag:           "beta",
			URI:           "ss://method:pw@4.4.4.4:8388",
			Remark:        "Mihomo Beta",
			CreatedAt:     1700000007,
			UpdatedAt:     1700000008,
		},
	}
	for _, r := range recs {
		if err := os.Save(r); err != nil {
			t.Fatalf("Save(%s, %s): %v", r.ContainerType, r.Tag, err)
		}
	}

	// Deterministic Load() ordering: (container_type ASC, tag ASC).
	all, err := os.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantAllOrder := []string{"mihomo:beta", "mihomo:shared", "xray:alpha", "xray:shared"}
	var gotAllOrder []string
	for _, r := range all {
		gotAllOrder = append(gotAllOrder, r.ContainerType+":"+r.Tag)
	}
	if !reflect.DeepEqual(gotAllOrder, wantAllOrder) {
		t.Fatalf("Load order = %v, want %v", gotAllOrder, wantAllOrder)
	}

	// Deterministic ListByContainer() ordering: tag ASC.
	xrayList, err := os.ListByContainer("xray")
	if err != nil {
		t.Fatalf("ListByContainer(xray): %v", err)
	}
	if len(xrayList) != 2 || xrayList[0].Tag != "alpha" || xrayList[1].Tag != "shared" {
		t.Fatalf("ListByContainer(xray) = %+v, want [alpha, shared]", xrayList)
	}

	// Composite PK isolation: Get returns distinct records for same tag across containers.
	gotXrayShared, err := os.Get("xray", "shared")
	if err != nil || !reflect.DeepEqual(gotXrayShared, recs[0]) {
		t.Fatalf("Get(xray, shared) = (%+v, %v), want %+v", gotXrayShared, err, recs[0])
	}
	gotMihomoShared, err := os.Get("mihomo", "shared")
	if err != nil || !reflect.DeepEqual(gotMihomoShared, recs[2]) {
		t.Fatalf("Get(mihomo, shared) = (%+v, %v), want %+v", gotMihomoShared, err, recs[2])
	}

	// Update preserves existing created_at even when caller passes CreatedAt: 0,
	// while updating all mutable fields cleanly and leaving the other container untouched.
	updated := &store.OutboundRecord{
		ContainerType: "xray",
		Tag:           "shared",
		URI:           "socks5://updated:pw@9.9.9.9:1080",
		Remark:        "Xray Shared Updated",
		ChainRefJSON:  `{"exit_node_id":"n2","relay_id":"r2"}`,
		ManagedBy:     "chain_inbound",
		CreatedAt:     0,
		UpdatedAt:     1700000099,
	}
	if err := os.Save(updated); err != nil {
		t.Fatalf("Save update: %v", err)
	}
	gotUpdated, err := os.Get("xray", "shared")
	if err != nil {
		t.Fatalf("Get updated: %v", err)
	}
	wantUpdated := *updated
	wantUpdated.CreatedAt = 1700000001
	if !reflect.DeepEqual(gotUpdated, &wantUpdated) {
		t.Fatalf("Get updated = %+v, want %+v", gotUpdated, &wantUpdated)
	}
	// Mihomo "shared" must remain unchanged.
	stillMihomo, err := os.Get("mihomo", "shared")
	if err != nil || !reflect.DeepEqual(stillMihomo, recs[2]) {
		t.Fatalf("mihomo:shared changed unexpectedly: (%+v, %v)", stillMihomo, err)
	}

	// Auto-timestamp defaults when both CreatedAt and UpdatedAt are 0 on insert.
	autoRec := &store.OutboundRecord{
		ContainerType: "hysteria",
		Tag:           "auto-ts",
		URI:           "hy2://pw@5.5.5.5:443",
	}
	if err := os.Save(autoRec); err != nil {
		t.Fatalf("Save(auto-ts): %v", err)
	}
	gotAuto, err := os.Get("hysteria", "auto-ts")
	if err != nil || gotAuto == nil {
		t.Fatalf("Get(hysteria, auto-ts) = (%+v, %v)", gotAuto, err)
	}
	if gotAuto.CreatedAt == 0 || gotAuto.UpdatedAt == 0 {
		t.Fatalf("expected auto timestamps to be non-zero, got created=%d updated=%d", gotAuto.CreatedAt, gotAuto.UpdatedAt)
	}

	// Delete only removes matching (container_type, tag), idempotent on repeat.
	if err := os.Delete("xray", "shared"); err != nil {
		t.Fatalf("Delete(xray, shared): %v", err)
	}
	if err := os.Delete("xray", "shared"); err != nil {
		t.Fatalf("second Delete(xray, shared): %v", err)
	}
	if gone, err := os.Get("xray", "shared"); err != nil || gone != nil {
		t.Fatalf("Get after delete = (%+v, %v), want (nil, nil)", gone, err)
	}
	if stillMihomo2, err := os.Get("mihomo", "shared"); err != nil || !reflect.DeepEqual(stillMihomo2, recs[2]) {
		t.Fatalf("deleting xray:shared affected mihomo:shared: (%+v, %v)", stillMihomo2, err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen DB and verify surviving data.
	sm2, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("reopen NewStoreManager: %v", err)
	}
	defer sm2.Close()

	reloaded, err := sm2.OutboundStore().Get("mihomo", "shared")
	if err != nil || !reflect.DeepEqual(reloaded, recs[2]) {
		t.Fatalf("after reopen Get(mihomo, shared) = (%+v, %v), want %+v", reloaded, err, recs[2])
	}
}

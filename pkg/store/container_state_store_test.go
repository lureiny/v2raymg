package store_test

import (
	"path/filepath"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openContainerStateTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "state.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestContainerStateStore_GetMissingAndEmpty(t *testing.T) {
	sm := openContainerStateTestStore(t)
	cs := sm.ContainerStateStore()
	if cs == nil {
		t.Fatal("ContainerStateStore() returned nil")
	}

	got, err := cs.Get("xray")
	if err != nil {
		t.Fatalf("Get missing: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for missing record, got %+v", got)
	}

	gotEmpty, err := cs.Get("")
	if err != nil {
		t.Fatalf("Get empty: %v", err)
	}
	if gotEmpty != nil {
		t.Fatalf("expected nil for empty container type, got %+v", gotEmpty)
	}

	list, err := cs.List()
	if err != nil {
		t.Fatalf("List empty: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected empty list, got %d items", len(list))
	}
}

func TestContainerStateStore_UpsertValidation(t *testing.T) {
	sm := openContainerStateTestStore(t)
	cs := sm.ContainerStateStore()

	if err := cs.Upsert(nil); err == nil {
		t.Fatal("expected error for nil record")
	}
	if err := cs.Upsert(&store.ContainerStateRecord{ContainerType: ""}); err == nil {
		t.Fatal("expected error for empty container_type")
	}
}

func TestContainerStateStore_UpsertGetUpdateAndListOrder(t *testing.T) {
	sm := openContainerStateTestStore(t)
	cs := sm.ContainerStateStore()

	// Insert out of alphabetical order; List must sort by container_type.
	recXray := &store.ContainerStateRecord{
		ContainerType: "xray",
		Enabled:       true,
		ConfigJSON:    `{"grpc_port":62789}`,
	}
	if err := cs.Upsert(recXray); err != nil {
		t.Fatalf("Upsert xray: %v", err)
	}
	if recXray.UpdatedAt == 0 {
		t.Fatal("expected Upsert to populate UpdatedAt when 0")
	}

	recHysteria := &store.ContainerStateRecord{
		ContainerType: "hysteria",
		Enabled:       false,
		ConfigJSON:    `{"port":9443}`,
		UpdatedAt:     1700000123,
	}
	if err := cs.Upsert(recHysteria); err != nil {
		t.Fatalf("Upsert hysteria: %v", err)
	}

	recMihomo := &store.ContainerStateRecord{
		ContainerType: "mihomo",
		Enabled:       true,
		ConfigJSON:    `{}`,
		UpdatedAt:     1700000456,
	}
	if err := cs.Upsert(recMihomo); err != nil {
		t.Fatalf("Upsert mihomo: %v", err)
	}

	gotHysteria, err := cs.Get("hysteria")
	if err != nil {
		t.Fatalf("Get hysteria: %v", err)
	}
	if gotHysteria == nil {
		t.Fatal("expected hysteria record")
	}
	if gotHysteria.Enabled || gotHysteria.ConfigJSON != `{"port":9443}` || gotHysteria.UpdatedAt != 1700000123 {
		t.Fatalf("unexpected hysteria record: %+v", gotHysteria)
	}

	// Update existing record
	if err := cs.Upsert(&store.ContainerStateRecord{
		ContainerType: "hysteria",
		Enabled:       true,
		ConfigJSON:    `{"port":9444}`,
		UpdatedAt:     1700000999,
	}); err != nil {
		t.Fatalf("Upsert update hysteria: %v", err)
	}

	gotUpdated, err := cs.Get("hysteria")
	if err != nil {
		t.Fatalf("Get updated hysteria: %v", err)
	}
	if !gotUpdated.Enabled || gotUpdated.ConfigJSON != `{"port":9444}` || gotUpdated.UpdatedAt != 1700000999 {
		t.Fatalf("unexpected updated hysteria record: %+v", gotUpdated)
	}

	list, err := cs.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 records, got %d", len(list))
	}
	wantOrder := []string{"hysteria", "mihomo", "xray"}
	for i, want := range wantOrder {
		if list[i].ContainerType != want {
			t.Errorf("list[%d].ContainerType = %q, want %q", i, list[i].ContainerType, want)
		}
	}
}

func TestContainerStateStore_SurvivesReopenAndClose(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "reopen.db")

	sm1, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager 1: %v", err)
	}
	if err := sm1.ContainerStateStore().Upsert(&store.ContainerStateRecord{
		ContainerType: "snell",
		Enabled:       true,
		ConfigJSON:    `{"port":16160}`,
		UpdatedAt:     1700001111,
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := sm1.ContainerStateStore().Close(); err != nil {
		t.Fatalf("ContainerStateStore.Close: %v", err)
	}
	if err := sm1.Close(); err != nil {
		t.Fatalf("StoreManager.Close: %v", err)
	}

	sm2, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager 2: %v", err)
	}
	defer sm2.Close()

	got, err := sm2.ContainerStateStore().Get("snell")
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got == nil || !got.Enabled || got.ConfigJSON != `{"port":16160}` || got.UpdatedAt != 1700001111 {
		t.Fatalf("unexpected record after reopen: %+v", got)
	}
}

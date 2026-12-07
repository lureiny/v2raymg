package store_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openChainRelayTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "relays.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestChainRelayStore_ValidationAndMissing(t *testing.T) {
	sm := openChainRelayTestStore(t)
	cs := sm.ChainRelayStore()
	if cs == nil {
		t.Fatal("ChainRelayStore() returned nil")
	}

	for _, bad := range []*store.ChainRelayRecord{
		nil,
		{ContainerType: "xray", InboundTag: "in1"},
		{RelayID: "r1", InboundTag: "in1"},
		{RelayID: "r1", ContainerType: "xray"},
	} {
		if err := cs.Create(bad); err == nil {
			t.Errorf("Create(%+v) expected validation error, got nil", bad)
		}
	}

	if got, err := cs.Get(""); err != nil || got != nil {
		t.Errorf("Get(\"\") = (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := cs.Get("does-not-exist"); err != nil || got != nil {
		t.Errorf("Get(missing) = (%+v, %v), want (nil, nil)", got, err)
	}
	if err := cs.Delete(""); err != nil {
		t.Errorf("Delete(\"\") unexpected error: %v", err)
	}
	if err := cs.Delete("does-not-exist"); err != nil {
		t.Errorf("Delete(missing) unexpected error: %v", err)
	}
	if list, err := cs.ListByContainer(""); err != nil || len(list) != 0 {
		t.Errorf("ListByContainer(\"\") = (%v, %v), want empty", list, err)
	}
	if list, err := cs.ListByInbound("", "in1"); err != nil || len(list) != 0 {
		t.Errorf("ListByInbound(\"\", in1) = (%v, %v), want empty", list, err)
	}
	if list, err := cs.ListByInbound("xray", ""); err != nil || len(list) != 0 {
		t.Errorf("ListByInbound(xray, \"\") = (%v, %v), want empty", list, err)
	}
}

func TestChainRelayStore_CreateGetListDeleteAndReopen(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "relays_reopen.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	cs := sm.ChainRelayStore()

	r1 := &store.ChainRelayRecord{
		RelayID:          "relay-b",
		ContainerType:    "hysteria",
		InboundTag:       "hysteria-default",
		BindPort:         31001,
		Network:          "udp",
		AuthToken:        "tok-1",
		SourceNodeID:     "src-id-1",
		SourceNodeName:   "src-node-1",
		SourceInboundTag: "chain-1",
		CreatedAt:        1700000020,
	}
	r2 := &store.ChainRelayRecord{
		RelayID:          "relay-a",
		ContainerType:    "xray",
		InboundTag:       "vless-in",
		BindPort:         31002,
		SourceNodeID:     "src-id-2",
		SourceNodeName:   "src-node-2",
		SourceInboundTag: "chain-2",
		CreatedAt:        1700000010, // earlier timestamp -> should sort first
	}
	r3 := &store.ChainRelayRecord{
		RelayID:       "relay-c",
		ContainerType: "hysteria",
		InboundTag:    "hysteria-alt",
		BindPort:      31003,
		Network:       "udp",
		CreatedAt:     1700000020, // same timestamp as relay-b -> tie-break by relay_id
	}

	for _, rec := range []*store.ChainRelayRecord{r1, r2, r3} {
		if err := cs.Create(rec); err != nil {
			t.Fatalf("Create(%s): %v", rec.RelayID, err)
		}
	}

	// Duplicate primary key must fail.
	if err := cs.Create(r1); err == nil {
		t.Fatal("expected duplicate relay_id Create to fail")
	}

	// Verify r2 defaulted Network to "tcp".
	got2, err := cs.Get("relay-a")
	if err != nil {
		t.Fatalf("Get(relay-a): %v", err)
	}
	if got2 == nil || got2.Network != "tcp" || got2.BindPort != 31002 || got2.SourceInboundTag != "chain-2" {
		t.Fatalf("unexpected relay-a record: %+v", got2)
	}

	got1, err := cs.Get("relay-b")
	if err != nil {
		t.Fatalf("Get(relay-b): %v", err)
	}
	if !reflect.DeepEqual(got1, r1) {
		t.Fatalf("Get(relay-b) = %+v, want %+v", got1, r1)
	}

	all, err := cs.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("List len = %d, want 3", len(all))
	}
	if all[0].RelayID != "relay-a" || all[1].RelayID != "relay-b" || all[2].RelayID != "relay-c" {
		t.Fatalf("List order = [%s %s %s], want [relay-a relay-b relay-c]", all[0].RelayID, all[1].RelayID, all[2].RelayID)
	}

	byContainer, err := cs.ListByContainer("hysteria")
	if err != nil {
		t.Fatalf("ListByContainer: %v", err)
	}
	if len(byContainer) != 2 || byContainer[0].RelayID != "relay-b" || byContainer[1].RelayID != "relay-c" {
		t.Fatalf("ListByContainer(hysteria) = %+v", byContainer)
	}

	byInbound, err := cs.ListByInbound("hysteria", "hysteria-default")
	if err != nil {
		t.Fatalf("ListByInbound: %v", err)
	}
	if len(byInbound) != 1 || byInbound[0].RelayID != "relay-b" {
		t.Fatalf("ListByInbound = %+v", byInbound)
	}

	// Default CreatedAt populated when 0.
	rAutoTS := &store.ChainRelayRecord{
		RelayID:       "relay-auto-ts",
		ContainerType: "snell",
		InboundTag:    "snell-default",
		BindPort:      31004,
	}
	if err := cs.Create(rAutoTS); err != nil {
		t.Fatalf("Create(relay-auto-ts): %v", err)
	}
	if rAutoTS.CreatedAt == 0 {
		t.Fatal("expected CreatedAt to be auto-populated when 0")
	}

	// Delete + idempotent re-delete.
	if err := cs.Delete("relay-a"); err != nil {
		t.Fatalf("Delete(relay-a): %v", err)
	}
	if err := cs.Delete("relay-a"); err != nil {
		t.Fatalf("second Delete(relay-a): %v", err)
	}
	if gone, err := cs.Get("relay-a"); err != nil || gone != nil {
		t.Fatalf("Get after Delete = (%+v, %v), want (nil, nil)", gone, err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen DB and verify surviving records.
	sm2, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("reopen NewStoreManager: %v", err)
	}
	defer sm2.Close()

	reloaded, err := sm2.ChainRelayStore().Get("relay-b")
	if err != nil || !reflect.DeepEqual(reloaded, r1) {
		t.Fatalf("after reopen Get(relay-b) = (%+v, %v), want %+v", reloaded, err, r1)
	}
}

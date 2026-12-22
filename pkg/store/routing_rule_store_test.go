package store_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openRoutingRuleTestStore(t *testing.T) *store.StoreManager {
	t.Helper()
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "routing_rules.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm
}

func TestRoutingRuleStore_ValidationAndMissing(t *testing.T) {
	sm := openRoutingRuleTestStore(t)
	rs := sm.RoutingRuleStore()
	if rs == nil {
		t.Fatal("RoutingRuleStore() returned nil")
	}

	for _, bad := range []*store.RoutingRuleRecord{
		nil,
		{Tag: "r1", OutboundTag: "direct"},
		{ContainerType: "xray", OutboundTag: "direct"},
		{ContainerType: "xray", Tag: "r1"},
	} {
		if err := rs.Save(bad); err == nil {
			t.Errorf("Save(%+v) expected validation error, got nil", bad)
		}
	}

	if got, err := rs.Get("", "r1"); err != nil || got != nil {
		t.Errorf("Get(\"\", r1) = (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := rs.Get("xray", ""); err != nil || got != nil {
		t.Errorf("Get(xray, \"\") = (%+v, %v), want (nil, nil)", got, err)
	}
	if got, err := rs.Get("xray", "missing"); err != nil || got != nil {
		t.Errorf("Get(xray, missing) = (%+v, %v), want (nil, nil)", got, err)
	}
	if list, err := rs.ListByContainer(""); err != nil || list == nil || len(list) != 0 {
		t.Errorf("ListByContainer(\"\") = (%#v, %v), want non-nil empty", list, err)
	}
	if list, err := rs.ListByOutbound("", "hk"); err != nil || list == nil || len(list) != 0 {
		t.Errorf("ListByOutbound(\"\", hk) = (%#v, %v), want non-nil empty", list, err)
	}
	if list, err := rs.ListByOutbound("xray", ""); err != nil || list == nil || len(list) != 0 {
		t.Errorf("ListByOutbound(xray, \"\") = (%#v, %v), want non-nil empty", list, err)
	}
	if list, err := rs.Load(); err != nil || list == nil || len(list) != 0 {
		t.Errorf("Load() empty = (%#v, %v), want non-nil empty", list, err)
	}
	if err := rs.Delete("", "r1"); err != nil {
		t.Errorf("Delete(\"\", r1) unexpected error: %v", err)
	}
	if err := rs.Delete("xray", "missing"); err != nil {
		t.Errorf("Delete(xray, missing) unexpected error: %v", err)
	}
}

func TestRoutingRuleStore_CRUDOrderingAndCreatedAtPreservation(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "routing_rules_reopen.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	rs := sm.RoutingRuleStore()

	recs := []*store.RoutingRuleRecord{
		{
			ContainerType: "xray",
			Tag:           "z-rule",
			Priority:      20,
			Enabled:       true,
			OutboundTag:   "hk-exit",
			Inbounds:      []string{"in1"},
			Domain:        []string{"a.com"},
			DomainSuffix:  []string{"b.com"},
			DomainKeyword: []string{"kw"},
			IPCIDR:        []string{"1.1.1.1/32"},
			Ports:         []string{"443"},
			Network:       "tcp",
			RemoteURL:     "https://example.com/list.txt",
			Remark:        "Xray Z",
			CreatedAt:     1700000001,
			UpdatedAt:     1700000002,
		},
		{
			ContainerType: "xray",
			Tag:           "a-rule",
			Priority:      20,
			Enabled:       false,
			OutboundTag:   "hk-exit",
			Network:       "udp",
			CreatedAt:     1700000003,
			UpdatedAt:     1700000004,
		},
		{
			ContainerType: "xray",
			Tag:           "top-rule",
			Priority:      5,
			Enabled:       true,
			OutboundTag:   "direct",
			Ports:         []string{"80"},
			CreatedAt:     1700000005,
			UpdatedAt:     1700000006,
		},
		{
			ContainerType: "mihomo",
			Tag:           "z-rule",
			Priority:      1,
			Enabled:       true,
			OutboundTag:   "block",
			IPCIDR:        []string{"8.8.8.8/32"},
			CreatedAt:     1700000007,
			UpdatedAt:     1700000008,
		},
	}
	for _, r := range recs {
		if err := rs.Save(r); err != nil {
			t.Fatalf("Save(%s, %s): %v", r.ContainerType, r.Tag, err)
		}
	}

	all, err := rs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantAll := []string{"mihomo:z-rule", "xray:top-rule", "xray:a-rule", "xray:z-rule"}
	gotAll := make([]string, len(all))
	for i, r := range all {
		gotAll[i] = r.ContainerType + ":" + r.Tag
	}
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("Load order = %v, want %v", gotAll, wantAll)
	}

	xrayList, err := rs.ListByContainer("xray")
	if err != nil {
		t.Fatalf("ListByContainer(xray): %v", err)
	}
	if len(xrayList) != 3 || xrayList[0].Tag != "top-rule" || xrayList[1].Tag != "a-rule" || xrayList[2].Tag != "z-rule" {
		t.Fatalf("ListByContainer(xray) unexpected order: %+v", xrayList)
	}

	byOB, err := rs.ListByOutbound("xray", "hk-exit")
	if err != nil {
		t.Fatalf("ListByOutbound: %v", err)
	}
	if len(byOB) != 2 || byOB[0].Tag != "a-rule" || byOB[1].Tag != "z-rule" {
		t.Fatalf("ListByOutbound(xray, hk-exit) = %+v, want [a-rule, z-rule]", byOB)
	}

	gotZ, err := rs.Get("xray", "z-rule")
	if err != nil || !reflect.DeepEqual(gotZ, recs[0]) {
		t.Fatalf("Get(xray, z-rule) = (%+v, %v), want %+v", gotZ, err, recs[0])
	}

	// Update preserves non-zero created_at even when caller passes CreatedAt: 0.
	updated := &store.RoutingRuleRecord{
		ContainerType: "xray",
		Tag:           "z-rule",
		Priority:      15,
		Enabled:       false,
		OutboundTag:   "block",
		Ports:         []string{"8443"},
		Remark:        "Updated",
		CreatedAt:     0,
		UpdatedAt:     1700000099,
	}
	if err := rs.Save(updated); err != nil {
		t.Fatalf("Save update: %v", err)
	}
	gotUpdated, err := rs.Get("xray", "z-rule")
	if err != nil {
		t.Fatalf("Get updated: %v", err)
	}
	wantUpdated := *updated
	wantUpdated.CreatedAt = 1700000001
	if !reflect.DeepEqual(gotUpdated, &wantUpdated) {
		t.Fatalf("Get updated = %+v, want %+v", gotUpdated, &wantUpdated)
	}

	// Composite PK isolation: mihomo:z-rule untouched.
	gotMihomo, err := rs.Get("mihomo", "z-rule")
	if err != nil || !reflect.DeepEqual(gotMihomo, recs[3]) {
		t.Fatalf("mihomo:z-rule mutated unexpectedly: (%+v, %v)", gotMihomo, err)
	}

	// Auto-timestamps when both zero on insert.
	auto := &store.RoutingRuleRecord{
		ContainerType: "singbox",
		Tag:           "auto-ts",
		OutboundTag:   "direct",
		Network:       "tcp",
	}
	if err := rs.Save(auto); err != nil {
		t.Fatalf("Save(auto-ts): %v", err)
	}
	gotAuto, err := rs.Get("singbox", "auto-ts")
	if err != nil || gotAuto == nil || gotAuto.CreatedAt == 0 || gotAuto.UpdatedAt == 0 {
		t.Fatalf("expected auto timestamps non-zero, got (%+v, %v)", gotAuto, err)
	}

	// Delete isolates by (container_type, tag).
	if err := rs.Delete("xray", "z-rule"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := rs.Delete("xray", "z-rule"); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if gone, err := rs.Get("xray", "z-rule"); err != nil || gone != nil {
		t.Fatalf("expected nil after delete, got (%+v, %v)", gone, err)
	}
	if still, err := rs.Get("mihomo", "z-rule"); err != nil || !reflect.DeepEqual(still, recs[3]) {
		t.Fatalf("mihomo:z-rule affected by delete: (%+v, %v)", still, err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sm2, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("reopen NewStoreManager: %v", err)
	}
	defer sm2.Close()

	reloaded, err := sm2.RoutingRuleStore().Get("mihomo", "z-rule")
	if err != nil || !reflect.DeepEqual(reloaded, recs[3]) {
		t.Fatalf("after reopen Get(mihomo, z-rule) = (%+v, %v), want %+v", reloaded, err, recs[3])
	}
}

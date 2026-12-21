package store_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func openInboundStore(t *testing.T) *store.SQLiteInboundStore {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return store.NewSQLiteInboundStore(db)
}

func TestInboundStore_SaveLoadGetDelete(t *testing.T) {
	s := openInboundStore(t)

	// Get nonexistent returns (nil, nil)
	gotMissing, err := s.Get("does-not-exist")
	if err != nil {
		t.Fatalf("Get missing: %v", err)
	}
	if gotMissing != nil {
		t.Fatalf("expected nil for missing inbound, got %+v", gotMissing)
	}

	// Default InboundType when empty -> "direct"
	directRec := &store.InboundRecord{
		Tag:           "vless-direct",
		ContainerType: "xray",
		CertSource:    "none",
		NativeJSON:    []byte(`{"tag":"vless-direct","port":"10001"}`),
	}
	if err := s.Save(directRec); err != nil {
		t.Fatalf("Save direct: %v", err)
	}

	chainRec := &store.InboundRecord{
		Tag:              "chain-sh",
		ContainerType:    "mihomo",
		CertSource:       "self_signed",
		CertDomain:       "example.com",
		NativeJSON:       []byte(`{"tag":"chain-sh","port":10002}`),
		InboundType:      "chain",
		Groups:           []string{"home-sh", "vip"},
		ChainOutboundURI: "hy2://user:pass@home.example:28443?sni=bing.com",
		Remark:           "SH Home",
		ChainRefJSON:     `{"exit_node_id":"exit-1","exit_node_name":"hk-exit","exit_container":"hysteria","exit_inbound_tag":"hysteria-default","relay_id":"relay-1"}`,
		OutboundTag:      "chain-sh-ob",
	}
	if err := s.Save(chainRec); err != nil {
		t.Fatalf("Save chain: %v", err)
	}

	// Load verifies both records
	all, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 records, got %d", len(all))
	}
	for _, rec := range all {
		if rec.Tag == "chain-sh" {
			if rec.ChainRefJSON != chainRec.ChainRefJSON {
				t.Errorf("Load ChainRefJSON = %q, want %q", rec.ChainRefJSON, chainRec.ChainRefJSON)
			}
			if rec.OutboundTag != "chain-sh-ob" {
				t.Errorf("Load OutboundTag = %q, want chain-sh-ob", rec.OutboundTag)
			}
		}
	}

	gotDirect, err := s.Get("vless-direct")
	if err != nil {
		t.Fatalf("Get direct: %v", err)
	}
	if gotDirect == nil {
		t.Fatal("expected vless-direct record")
	}
	if gotDirect.InboundType != "direct" {
		t.Errorf("direct InboundType = %q, want direct", gotDirect.InboundType)
	}
	if len(gotDirect.Groups) != 0 {
		t.Errorf("direct Groups = %v, want empty", gotDirect.Groups)
	}
	if gotDirect.ChainRefJSON != "" {
		t.Errorf("direct ChainRefJSON = %q, want empty", gotDirect.ChainRefJSON)
	}
	if gotDirect.OutboundTag != "" {
		t.Errorf("direct OutboundTag = %q, want empty", gotDirect.OutboundTag)
	}

	gotChain, err := s.Get("chain-sh")
	if err != nil {
		t.Fatalf("Get chain: %v", err)
	}
	if gotChain == nil {
		t.Fatal("expected chain-sh record")
	}
	if gotChain.InboundType != "chain" {
		t.Errorf("InboundType = %q, want chain", gotChain.InboundType)
	}
	if !reflect.DeepEqual(gotChain.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("Groups = %v, want [home-sh vip]", gotChain.Groups)
	}
	if gotChain.ChainOutboundURI != chainRec.ChainOutboundURI {
		t.Errorf("ChainOutboundURI = %q, want %q", gotChain.ChainOutboundURI, chainRec.ChainOutboundURI)
	}
	if gotChain.Remark != "SH Home" {
		t.Errorf("Remark = %q, want SH Home", gotChain.Remark)
	}
	if gotChain.ChainRefJSON != chainRec.ChainRefJSON {
		t.Errorf("ChainRefJSON = %q, want %q", gotChain.ChainRefJSON, chainRec.ChainRefJSON)
	}
	if gotChain.OutboundTag != "chain-sh-ob" {
		t.Errorf("OutboundTag = %q, want chain-sh-ob", gotChain.OutboundTag)
	}

	// Upsert updates groups (persisted in access_tags column), chain_ref_json, and outbound_tag back to empty
	chainRec.Groups = nil
	chainRec.ChainRefJSON = ""
	chainRec.OutboundTag = ""
	if err := s.Save(chainRec); err != nil {
		t.Fatalf("Save update: %v", err)
	}
	gotUpdated, err := s.Get("chain-sh")
	if err != nil {
		t.Fatalf("Get updated: %v", err)
	}
	if len(gotUpdated.Groups) != 0 {
		t.Errorf("expected empty Groups after clear, got %v", gotUpdated.Groups)
	}
	if gotUpdated.ChainRefJSON != "" {
		t.Errorf("expected empty ChainRefJSON after clear, got %q", gotUpdated.ChainRefJSON)
	}
	if gotUpdated.OutboundTag != "" {
		t.Errorf("expected empty OutboundTag after clear, got %q", gotUpdated.OutboundTag)
	}

	// Delete
	if err := s.Delete("chain-sh"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	gotDeleted, err := s.Get("chain-sh")
	if err != nil {
		t.Fatalf("Get after Delete: %v", err)
	}
	if gotDeleted != nil {
		t.Errorf("expected nil after Delete, got %+v", gotDeleted)
	}
}

func TestInboundStore_CorruptGroupsFailClosed(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "corrupt.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	s := store.NewSQLiteInboundStore(db)

	if err := s.Save(&store.InboundRecord{
		Tag:           "private-in",
		ContainerType: "xray",
		NativeJSON:    []byte(`{"tag":"private-in"}`),
		Groups:        []string{"vip"},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	for _, badJSON := range []string{"{not-json", "123", `"vip"`, "null", " null ", "\tnull\n", `["vip"`} {
		if _, err := db.DB().Exec(`UPDATE inbounds SET access_tags = ? WHERE tag = 'private-in'`, badJSON); err != nil {
			t.Fatalf("UPDATE access_tags=%q: %v", badJSON, err)
		}
		if rec, err := s.Get("private-in"); err == nil || rec != nil {
			t.Errorf("Get with corrupt access_tags=%q expected fail-closed error, got rec=%+v err=%v", badJSON, rec, err)
		}
		if recs, err := s.Load(); err == nil || len(recs) > 0 {
			t.Errorf("Load with corrupt access_tags=%q expected fail-closed error, got recs=%d err=%v", badJSON, len(recs), err)
		}
	}
}

func TestInboundStore_ListByOutbound(t *testing.T) {
	s := openInboundStore(t)

	for _, tc := range [][2]string{{"", "ob1"}, {"xray", ""}, {"", ""}, {"xray", "missing"}} {
		got, err := s.ListByOutbound(tc[0], tc[1])
		if err != nil {
			t.Fatalf("ListByOutbound(%q, %q) unexpected err: %v", tc[0], tc[1], err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("ListByOutbound(%q, %q) = %#v, want empty non-nil slice", tc[0], tc[1], got)
		}
	}

	rows := []*store.InboundRecord{
		{Tag: "z-chain", ContainerType: "xray", InboundType: "chain", OutboundTag: "hk-exit", NativeJSON: []byte(`{"tag":"z-chain"}`)},
		{Tag: "a-chain", ContainerType: "xray", InboundType: "chain", OutboundTag: "hk-exit", NativeJSON: []byte(`{"tag":"a-chain"}`)},
		{Tag: "other-ob", ContainerType: "xray", InboundType: "chain", OutboundTag: "us-exit", NativeJSON: []byte(`{"tag":"other-ob"}`)},
		{Tag: "other-ct", ContainerType: "mihomo", InboundType: "chain", OutboundTag: "hk-exit", NativeJSON: []byte(`{"tag":"other-ct"}`)},
	}
	for _, r := range rows {
		if err := s.Save(r); err != nil {
			t.Fatalf("Save(%s): %v", r.Tag, err)
		}
	}

	got, err := s.ListByOutbound("xray", "hk-exit")
	if err != nil {
		t.Fatalf("ListByOutbound(xray, hk-exit): %v", err)
	}
	if len(got) != 2 || got[0].Tag != "a-chain" || got[1].Tag != "z-chain" {
		t.Fatalf("ListByOutbound(xray, hk-exit) = %+v, want [a-chain, z-chain]", got)
	}
	if got[0].OutboundTag != "hk-exit" || got[1].OutboundTag != "hk-exit" {
		t.Errorf("unexpected outbound_tag in returned rows: %+v, %+v", got[0], got[1])
	}
}

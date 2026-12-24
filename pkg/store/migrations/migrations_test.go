package migrations_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func TestAll_VersionSequential(t *testing.T) {
	for i, m := range migrations.All {
		expected := i + 1
		if m.Version != expected {
			t.Errorf("migration[%d].Version = %d, want %d", i, m.Version, expected)
		}
	}
}

func TestAll_SQLNonEmpty(t *testing.T) {
	for i, m := range migrations.All {
		if strings.TrimSpace(m.SQL) == "" {
			t.Errorf("migration[%d] (version %d) has empty SQL", i, m.Version)
		}
	}
}

func TestAll_Count(t *testing.T) {
	if len(migrations.All) != 25 {
		t.Errorf("expected 25 migrations, got %d", len(migrations.All))
	}
}

func TestVersion25_BandwidthLimits(t *testing.T) {
	m := migrations.All[24] // version 25
	if m.Version != 25 {
		t.Fatalf("expected version 25, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS bandwidth_limits",
		"PRIMARY KEY (scope, target_key)",
		"idx_bandwidth_limits_scope",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 25 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v25.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v25: %v", err)
	}
	if !tableExists(t, db, "bandwidth_limits") {
		t.Fatal("bandwidth_limits table should exist after v25")
	}
	if !indexExists(t, db, "idx_bandwidth_limits_scope") {
		t.Fatal("idx_bandwidth_limits_scope index should exist after v25")
	}

	if _, err := db.DB().Exec(
		`INSERT INTO bandwidth_limits (scope, target_key) VALUES ('node', '')`,
	); err != nil {
		t.Fatalf("insert bandwidth_limits: %v", err)
	}
	var uploadBps, downloadBps, updatedAt int64
	if err := db.DB().QueryRow(
		`SELECT upload_bps, download_bps, updated_at FROM bandwidth_limits WHERE scope='node' AND target_key=''`,
	).Scan(&uploadBps, &downloadBps, &updatedAt); err != nil {
		t.Fatalf("scan bandwidth_limits defaults: %v", err)
	}
	if uploadBps != 0 || downloadBps != 0 || updatedAt != 0 {
		t.Errorf("unexpected bandwidth_limits defaults: upload=%d download=%d updated_at=%d",
			uploadBps, downloadBps, updatedAt)
	}

	// Re-running Migrate must be idempotent.
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("idempotent re-migrate v25 failed: %v", err)
	}
}

func TestVersion25_UpgradeFromV24(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v24-upgrade.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Migrate(db, migrations.All[:24]); err != nil {
		_ = db.Close()
		t.Fatalf("Migrate v1-24: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO routing_rules (container_type, tag, outbound_tag)
		VALUES ('xray', 'r-default', 'direct');
		INSERT INTO inbounds (tag, container_type, native_json, inbound_type)
		VALUES ('in-1', 'xray', '{"tag":"in-1","port":10001}', 'direct');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed v24 data: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v24 db: %v", err)
	}

	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager upgrade v24->v25: %v", err)
	}
	defer sm.Close()

	if !tableExists(t, sm.DB(), "bandwidth_limits") {
		t.Fatal("bandwidth_limits table missing after v24->v25 upgrade")
	}
	if !indexExists(t, sm.DB(), "idx_bandwidth_limits_scope") {
		t.Fatal("idx_bandwidth_limits_scope index missing after v24->v25 upgrade")
	}

	rule, err := sm.RoutingRuleStore().Get("xray", "r-default")
	if err != nil || rule == nil {
		t.Fatalf("existing routing rule lost after v24->v25 upgrade: (%+v, %v)", rule, err)
	}
	inb, err := sm.InboundStore().Get("in-1")
	if err != nil || inb == nil {
		t.Fatalf("existing inbound lost after v24->v25 upgrade: (%+v, %v)", inb, err)
	}

	if err := sm.BandwidthLimitStore().Upsert(&store.BandwidthLimitRecord{
		Scope:       store.BandwidthScopeInbound,
		TargetKey:   "xray:in-1",
		UploadBps:   1024,
		DownloadBps: 2048,
	}); err != nil {
		t.Fatalf("BandwidthLimitStore.Upsert after upgrade: %v", err)
	}
	got, err := sm.BandwidthLimitStore().Get(store.BandwidthScopeInbound, "xray:in-1")
	if err != nil || got == nil || got.UploadBps != 1024 || got.DownloadBps != 2048 {
		t.Fatalf("BandwidthLimitStore.Get after upgrade = (%+v, %v)", got, err)
	}

	if err := store.Migrate(sm.DB(), migrations.All); err != nil {
		t.Fatalf("idempotent re-migrate v25 failed: %v", err)
	}
}

func TestVersion24_RoutingRules(t *testing.T) {
	m := migrations.All[23] // version 24
	if m.Version != 24 {
		t.Fatalf("expected version 24, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS routing_rules",
		"PRIMARY KEY (container_type, tag)",
		"idx_routing_rules_container_prio",
		"idx_routing_rules_outbound",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 24 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v24.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v24: %v", err)
	}
	if !tableExists(t, db, "routing_rules") {
		t.Fatal("routing_rules table should exist after v24")
	}
	if !indexExists(t, db, "idx_routing_rules_container_prio") {
		t.Fatal("idx_routing_rules_container_prio index should exist after v24")
	}
	if !indexExists(t, db, "idx_routing_rules_outbound") {
		t.Fatal("idx_routing_rules_outbound index should exist after v24")
	}

	if _, err := db.DB().Exec(
		`INSERT INTO routing_rules (container_type, tag, outbound_tag) VALUES ('xray', 'r-default', 'direct')`,
	); err != nil {
		t.Fatalf("insert routing_rules: %v", err)
	}
	var prio, enabled int
	var inb, dom, suf, kw, cidr, ports, network, remoteURL, remark string
	var createdAt, updatedAt int64
	if err := db.DB().QueryRow(
		`SELECT priority, enabled, inbounds_json, domain_json, domain_suffix_json, domain_keyword_json, ip_cidr_json, ports_json, network, remote_url, remark, created_at, updated_at
		 FROM routing_rules WHERE container_type='xray' AND tag='r-default'`,
	).Scan(&prio, &enabled, &inb, &dom, &suf, &kw, &cidr, &ports, &network, &remoteURL, &remark, &createdAt, &updatedAt); err != nil {
		t.Fatalf("scan routing_rules defaults: %v", err)
	}
	if prio != 100 || enabled != 1 || inb != "[]" || dom != "[]" || suf != "[]" || kw != "[]" || cidr != "[]" || ports != "[]" ||
		network != "" || remoteURL != "" || remark != "" || createdAt != 0 || updatedAt != 0 {
		t.Errorf("unexpected routing_rules defaults: prio=%d enabled=%d json=(%s,%s,%s,%s,%s,%s) tail=(%q,%q,%q,%d,%d)",
			prio, enabled, inb, dom, suf, kw, cidr, ports, network, remoteURL, remark, createdAt, updatedAt)
	}
}

func TestVersion24_UpgradeFromV23(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v23-upgrade.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Migrate(db, migrations.All[:23]); err != nil {
		_ = db.Close()
		t.Fatalf("Migrate v1-23: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO outbounds (container_type, tag, uri, remark)
		VALUES ('xray', 'hk-exit', 'socks5://203.0.113.10:1080', 'HK');
		INSERT INTO inbounds (tag, container_type, native_json, inbound_type, outbound_tag)
		VALUES ('in-1', 'xray', '{"tag":"in-1","port":10001}', 'chain', 'hk-exit');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed v23 data: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v23 db: %v", err)
	}

	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager upgrade v23->v24: %v", err)
	}
	defer sm.Close()

	if !tableExists(t, sm.DB(), "routing_rules") {
		t.Fatal("routing_rules table missing after v23->v24 upgrade")
	}
	if !indexExists(t, sm.DB(), "idx_routing_rules_container_prio") || !indexExists(t, sm.DB(), "idx_routing_rules_outbound") {
		t.Fatal("routing_rules indexes missing after v23->v24 upgrade")
	}

	ob, err := sm.OutboundStore().Get("xray", "hk-exit")
	if err != nil || ob == nil {
		t.Fatalf("existing outbound lost after v23->v24 upgrade: (%+v, %v)", ob, err)
	}
	inb, err := sm.InboundStore().Get("in-1")
	if err != nil || inb == nil || inb.OutboundTag != "hk-exit" {
		t.Fatalf("existing inbound lost after v23->v24 upgrade: (%+v, %v)", inb, err)
	}

	if err := sm.RoutingRuleStore().Save(&store.RoutingRuleRecord{
		ContainerType: "xray",
		Tag:           "r-hk",
		Priority:      10,
		Enabled:       true,
		OutboundTag:   "hk-exit",
		DomainSuffix:  []string{"example.com"},
	}); err != nil {
		t.Fatalf("RoutingRuleStore.Save after upgrade: %v", err)
	}
	list, err := sm.RoutingRuleStore().ListByOutbound("xray", "hk-exit")
	if err != nil || len(list) != 1 || list[0].Tag != "r-hk" {
		t.Fatalf("ListByOutbound after upgrade = (%+v, %v)", list, err)
	}

	if err := store.Migrate(sm.DB(), migrations.All); err != nil {
		t.Fatalf("idempotent re-migrate v24 failed: %v", err)
	}
}

func TestVersion23_InboundOutboundTag(t *testing.T) {
	m := migrations.All[22] // version 23
	if m.Version != 23 {
		t.Fatalf("expected version 23, got %d", m.Version)
	}
	for _, want := range []string{
		"ALTER TABLE inbounds ADD COLUMN outbound_tag TEXT NOT NULL DEFAULT ''",
		"idx_inbounds_outbound",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 23 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v23.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v23: %v", err)
	}
	if !indexExists(t, db, "idx_inbounds_outbound") {
		t.Fatal("idx_inbounds_outbound index should exist after v23")
	}

	if _, err := db.DB().Exec(`INSERT INTO inbounds (tag, container_type, native_json) VALUES ('in-v23', 'xray', '{}')`); err != nil {
		t.Fatalf("insert inbound: %v", err)
	}
	var outboundTag string
	if err := db.DB().QueryRow(`SELECT outbound_tag FROM inbounds WHERE tag = 'in-v23'`).Scan(&outboundTag); err != nil {
		t.Fatalf("scan outbound_tag default: %v", err)
	}
	if outboundTag != "" {
		t.Errorf("outbound_tag default = %q, want empty", outboundTag)
	}
}

func TestVersion23_UpgradeFromV22(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v22-upgrade.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := store.Migrate(db, migrations.All[:22]); err != nil {
		_ = db.Close()
		t.Fatalf("Migrate v1-22: %v", err)
	}

	if _, err := db.DB().Exec(`
		INSERT INTO inbounds (
			tag, container_type, cert_source, cert_domain, native_json,
			inbound_type, access_tags, chain_outbound_uri, remark, chain_ref_json
		) VALUES
			('direct-1', 'xray', '', '', '{"tag":"direct-1","port":10001}', 'direct', '["vip"]', '', 'Direct 1', ''),
			('legacy-chain', 'mihomo', '', '', '{"tag":"legacy-chain","port":10002}', 'chain', '["vip"]', 'socks5://user:pass@203.0.113.10:1080#us', 'Legacy Chain', '{"exit_node_id":"node-b","relay_id":"relay-1"}');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed v22 data: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v22 db: %v", err)
	}

	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager upgrade v22->v23: %v", err)
	}
	defer sm.Close()

	if !indexExists(t, sm.DB(), "idx_inbounds_outbound") {
		t.Fatal("idx_inbounds_outbound index missing after v22->v23 upgrade")
	}

	direct, err := sm.InboundStore().Get("direct-1")
	if err != nil || direct == nil {
		t.Fatalf("Get direct-1: rec=%v err=%v", direct, err)
	}
	if direct.OutboundTag != "" {
		t.Errorf("direct-1 OutboundTag = %q, want empty", direct.OutboundTag)
	}

	chainInb, err := sm.InboundStore().Get("legacy-chain")
	if err != nil || chainInb == nil {
		t.Fatalf("Get legacy-chain: rec=%v err=%v", chainInb, err)
	}
	if chainInb.OutboundTag != "chain-legacy-chain" {
		t.Fatalf("legacy-chain OutboundTag = %q, want chain-legacy-chain", chainInb.OutboundTag)
	}
	if chainInb.ChainOutboundURI != "" || chainInb.ChainRefJSON != "" {
		t.Fatalf("legacy-chain legacy fields not cleared: uri=%q ref=%q", chainInb.ChainOutboundURI, chainInb.ChainRefJSON)
	}

	ob, err := sm.OutboundStore().Get("mihomo", "chain-legacy-chain")
	if err != nil || ob == nil {
		t.Fatalf("OutboundStore.Get(mihomo, chain-legacy-chain): rec=%v err=%v", ob, err)
	}
	if ob.ManagedBy != "chain_inbound" || ob.Remark != "Legacy Chain" || !strings.Contains(ob.ChainRefJSON, "relay-1") {
		t.Fatalf("unexpected migrated outbound: %+v", ob)
	}

	// Re-running Migrate must be idempotent.
	if err := store.Migrate(sm.DB(), migrations.All); err != nil {
		t.Fatalf("idempotent re-migrate v23 failed: %v", err)
	}
}

func TestVersion22_Outbounds(t *testing.T) {
	m := migrations.All[21] // version 22
	if m.Version != 22 {
		t.Fatalf("expected version 22, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS outbounds",
		"PRIMARY KEY (container_type, tag)",
		"idx_outbounds_container",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 22 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v22.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v22: %v", err)
	}

	if !tableExists(t, db, "outbounds") {
		t.Fatal("outbounds table should exist after v22")
	}
	if !indexExists(t, db, "idx_outbounds_container") {
		t.Fatal("idx_outbounds_container index should exist after v22")
	}

	if _, err := db.DB().Exec(
		`INSERT INTO outbounds (container_type, tag, uri) VALUES ('xray', 'hk-exit', 'socks5://1.2.3.4:1080')`,
	); err != nil {
		t.Fatalf("insert outbounds: %v", err)
	}
	var remark, chainRefJSON, managedBy string
	var createdAt, updatedAt int64
	if err := db.DB().QueryRow(
		`SELECT remark, chain_ref_json, managed_by, created_at, updated_at FROM outbounds WHERE container_type='xray' AND tag='hk-exit'`,
	).Scan(&remark, &chainRefJSON, &managedBy, &createdAt, &updatedAt); err != nil {
		t.Fatalf("scan outbounds defaults: %v", err)
	}
	if remark != "" || chainRefJSON != "" || managedBy != "" || createdAt != 0 || updatedAt != 0 {
		t.Errorf("unexpected outbounds defaults: remark=%q chain_ref=%q managed_by=%q created=%d updated=%d",
			remark, chainRefJSON, managedBy, createdAt, updatedAt)
	}
}

func TestVersion22_UpgradeFromV21(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v21-upgrade.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := store.Migrate(db, migrations.All[:21]); err != nil {
		_ = db.Close()
		t.Fatalf("Migrate v1-21: %v", err)
	}

	// Seed realistic pre-existing v21 rows across active tables.
	if _, err := db.DB().Exec(`
		INSERT INTO users (username, auth_token, role, login_password, target_group)
		VALUES
			('alice', 'tok-alice', 'normal', 'hash-alice', 'vip'),
			('admin1', 'tok-admin1', 'admin', 'hash-admin1', 'default');

		INSERT INTO inbounds (
			tag, container_type, cert_source, cert_domain, native_json,
			inbound_type, access_tags, chain_outbound_uri, remark, chain_ref_json
		) VALUES
			('direct-hk', 'xray', '', '', '{"tag":"direct-hk","port":10001}', 'direct', '["vip"]', '', 'Direct HK', ''),
			('chain-us', 'mihomo', '', '', '{"tag":"chain-us","port":10002}', 'chain', '["vip"]', 'socks5://user:pass@203.0.113.10:1080#us', 'Chain US', '{"exit_node_id":"node-b","exit_node_name":"b","exit_container":"xray","exit_inbound_tag":"direct-hk","relay_id":"relay-1"}');

		INSERT INTO container_states (container_type, enabled, config_json, updated_at)
		VALUES
			('xray', 1, '{}', 1700000001),
			('mihomo', 1, '{}', 1700000002),
			('singbox', 0, '{}', 1700000003);

		INSERT INTO chain_relays (
			relay_id, container_type, inbound_tag, bind_port, network,
			auth_token, source_node_id, source_node_name, source_inbound_tag, created_at
		) VALUES (
			'relay-1', 'xray', 'direct-hk', 28001, 'tcp',
			'relay-tok-1', 'node-a', 'a', 'chain-us', 1700000010
		);

		INSERT INTO one_time_sub_tokens (id, username, token_hash, token_prefix, created_at, expires_at)
		VALUES ('ott-1', 'alice', 'sha256-hash-1', 'ott_abc', 1700000020, 0);
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed v21 data: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v21 db: %v", err)
	}

	// Upgrade in place through NewStoreManager (runs v22).
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager upgrade v21->v22: %v", err)
	}
	defer sm.Close()

	if !tableExists(t, sm.DB(), "outbounds") {
		t.Fatal("outbounds table missing after v21->v22 upgrade")
	}
	if !indexExists(t, sm.DB(), "idx_outbounds_container") {
		t.Fatal("idx_outbounds_container index missing after v21->v22 upgrade")
	}

	// Verify all pre-existing v21 data survived intact via typed stores.
	users, err := sm.UserStore().Load()
	if err != nil {
		t.Fatalf("UserStore.Load: %v", err)
	}
	if len(users) != 2 {
		t.Fatalf("expected 2 users after upgrade, got %d", len(users))
	}

	inbounds, err := sm.InboundStore().Load()
	if err != nil {
		t.Fatalf("InboundStore.Load: %v", err)
	}
	if len(inbounds) != 2 {
		t.Fatalf("expected 2 inbounds after upgrade, got %d", len(inbounds))
	}
	chainInb, err := sm.InboundStore().Get("chain-us")
	if err != nil || chainInb == nil {
		t.Fatalf("InboundStore.Get(chain-us): rec=%v err=%v", chainInb, err)
	}
	if chainInb.InboundType != "chain" || chainInb.OutboundTag != "chain-us" || chainInb.ChainOutboundURI != "" || chainInb.Remark != "Chain US" || chainInb.ChainRefJSON != "" {
		t.Fatalf("chain-us fields unexpected after upgrade to latest: %+v", chainInb)
	}

	states, err := sm.ContainerStateStore().List()
	if err != nil {
		t.Fatalf("ContainerStateStore.List: %v", err)
	}
	if len(states) != 3 {
		t.Fatalf("expected 3 container_states after upgrade, got %d", len(states))
	}

	relays, err := sm.ChainRelayStore().List()
	if err != nil {
		t.Fatalf("ChainRelayStore.List: %v", err)
	}
	if len(relays) != 1 || relays[0].RelayID != "relay-1" || relays[0].BindPort != 28001 {
		t.Fatalf("unexpected chain_relays after upgrade: %+v", relays)
	}

	tokens, err := sm.OneTimeSubTokenStore().ListActiveByUser("alice", 1700000025)
	if err != nil {
		t.Fatalf("OneTimeSubTokenStore.ListActiveByUser: %v", err)
	}
	if len(tokens) != 1 || tokens[0].ID != "ott-1" || tokens[0].TokenPrefix != "ott_abc" {
		t.Fatalf("unexpected one_time_sub_tokens after upgrade: %+v", tokens)
	}

	// Legacy chain-us was auto-migrated to outbounds (mihomo, chain-us).
	migratedOB, err := sm.OutboundStore().Get("mihomo", "chain-us")
	if err != nil || migratedOB == nil {
		t.Fatalf("OutboundStore.Get(mihomo, chain-us): rec=%v err=%v", migratedOB, err)
	}
	if migratedOB.URI != "socks5://user:pass@203.0.113.10:1080#us" || migratedOB.ManagedBy != "chain_inbound" || !strings.Contains(migratedOB.ChainRefJSON, "relay-1") {
		t.Fatalf("unexpected migrated outbound for chain-us: %+v", migratedOB)
	}

	// Verify OutboundStore CRUD + composite PK isolation across all 3 containers.
	for _, ct := range []string{"xray", "mihomo", "singbox"} {
		if err := sm.OutboundStore().Save(&store.OutboundRecord{
			ContainerType: ct,
			Tag:           "shared-exit",
			URI:           "socks5://203.0.113.20:1080",
			Remark:        ct + "-exit",
		}); err != nil {
			t.Fatalf("OutboundStore.Save(%s): %v", ct, err)
		}
	}
	obs, err := sm.OutboundStore().Load()
	if err != nil || len(obs) != 4 { // 1 migrated (chain-us) + 3 shared-exit
		t.Fatalf("OutboundStore.Load: len=%d err=%v, want 4", len(obs), err)
	}
	if err := sm.OutboundStore().Delete("mihomo", "shared-exit"); err != nil {
		t.Fatalf("OutboundStore.Delete: %v", err)
	}
	if rec, err := sm.OutboundStore().Get("xray", "shared-exit"); err != nil || rec == nil {
		t.Fatalf("deleting mihomo row affected xray row: rec=%v err=%v", rec, err)
	}
	if rec, err := sm.OutboundStore().Get("singbox", "shared-exit"); err != nil || rec == nil {
		t.Fatalf("deleting mihomo row affected singbox row: rec=%v err=%v", rec, err)
	}
	// Existing inbounds and chain_relays remain intact.
	if remRelays, err := sm.ChainRelayStore().List(); err != nil || len(remRelays) != 1 {
		t.Fatalf("chain_relays affected by outbound CRUD: len=%d err=%v", len(remRelays), err)
	}

	// Re-running Migrate must be idempotent.
	if err := store.Migrate(sm.DB(), migrations.All); err != nil {
		t.Fatalf("idempotent re-migrate v22 failed: %v", err)
	}
}

func TestVersion21_OneTimeSubTokens(t *testing.T) {
	m := migrations.All[20] // version 21
	if m.Version != 21 {
		t.Fatalf("expected version 21, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS one_time_sub_tokens",
		"token_hash   TEXT NOT NULL UNIQUE",
		"idx_one_time_sub_tokens_user",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 21 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v21.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v21: %v", err)
	}

	if !tableExists(t, db, "one_time_sub_tokens") {
		t.Fatal("one_time_sub_tokens table should exist after v21")
	}
	if !indexExists(t, db, "idx_one_time_sub_tokens_user") {
		t.Fatal("idx_one_time_sub_tokens_user index should exist after v21")
	}
}

func TestVersion20_ChainRelaysAndChainRef(t *testing.T) {
	m := migrations.All[19] // version 20
	if m.Version != 20 {
		t.Fatalf("expected version 20, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS chain_relays",
		"idx_chain_relays_inbound",
		"ALTER TABLE inbounds ADD COLUMN chain_ref_json",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 20 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v20.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply v1-19, insert a legacy inbound, then migrate to v20.
	if err := store.Migrate(db, migrations.All[:19]); err != nil {
		t.Fatalf("Migrate v1-19: %v", err)
	}
	if _, err := db.DB().Exec(`INSERT INTO inbounds (tag, container_type, native_json) VALUES ('in1', 'xray', '{}')`); err != nil {
		t.Fatalf("insert legacy inbound: %v", err)
	}
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v20: %v", err)
	}

	if !tableExists(t, db, "chain_relays") {
		t.Fatal("chain_relays table should exist after v20")
	}
	if !indexExists(t, db, "idx_chain_relays_inbound") {
		t.Fatal("idx_chain_relays_inbound index should exist after v20")
	}

	var chainRefJSON string
	if err := db.DB().QueryRow(`SELECT chain_ref_json FROM inbounds WHERE tag='in1'`).Scan(&chainRefJSON); err != nil {
		t.Fatalf("scan chain_ref_json: %v", err)
	}
	if chainRefJSON != "" {
		t.Errorf("legacy inbound chain_ref_json = %q, want empty", chainRefJSON)
	}

	if _, err := db.DB().Exec(
		`INSERT INTO chain_relays (relay_id, container_type, inbound_tag, bind_port) VALUES ('r1', 'hysteria', 'hy2-default', 30001)`,
	); err != nil {
		t.Fatalf("insert chain_relays: %v", err)
	}
	var network, authToken, srcNodeID, srcNodeName, srcTag string
	var createdAt int64
	if err := db.DB().QueryRow(
		`SELECT network, auth_token, source_node_id, source_node_name, source_inbound_tag, created_at FROM chain_relays WHERE relay_id='r1'`,
	).Scan(&network, &authToken, &srcNodeID, &srcNodeName, &srcTag, &createdAt); err != nil {
		t.Fatalf("scan chain_relays defaults: %v", err)
	}
	if network != "tcp" || authToken != "" || srcNodeID != "" || srcNodeName != "" || srcTag != "" || createdAt != 0 {
		t.Errorf("unexpected chain_relays defaults: net=%q tok=%q src=(%q,%q,%q) ts=%d", network, authToken, srcNodeID, srcNodeName, srcTag, createdAt)
	}
}

func TestVersion19_ContainerStates(t *testing.T) {
	m := migrations.All[18] // version 19
	if m.Version != 19 {
		t.Fatalf("expected version 19, got %d", m.Version)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS container_states",
		"container_type TEXT PRIMARY KEY",
		"enabled INTEGER NOT NULL",
		"config_json TEXT NOT NULL DEFAULT ''",
		"updated_at INTEGER NOT NULL",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 19 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v19.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply v1-18, then migrate to v19.
	if err := store.Migrate(db, migrations.All[:18]); err != nil {
		t.Fatalf("Migrate v1-18: %v", err)
	}
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v19: %v", err)
	}

	if !tableExists(t, db, "container_states") {
		t.Fatal("container_states table should exist after v19")
	}

	// Verify insert without config_json picks up empty string default.
	if _, err := db.DB().Exec(
		`INSERT INTO container_states (container_type, enabled, updated_at) VALUES ('xray', 1, 1700000000)`,
	); err != nil {
		t.Fatalf("insert container_states: %v", err)
	}

	var enabled int
	var configJSON string
	var updatedAt int64
	if err := db.DB().QueryRow(
		`SELECT enabled, config_json, updated_at FROM container_states WHERE container_type = 'xray'`,
	).Scan(&enabled, &configJSON, &updatedAt); err != nil {
		t.Fatalf("scan container_states: %v", err)
	}
	if enabled != 1 || configJSON != "" || updatedAt != 1700000000 {
		t.Errorf("unexpected row values: enabled=%d config_json=%q updated_at=%d", enabled, configJSON, updatedAt)
	}
}

func TestVersion18_ChainProxyAndInboundTags(t *testing.T) {
	m := migrations.All[17] // version 18
	if m.Version != 18 {
		t.Fatalf("expected version 18, got %d", m.Version)
	}
	for _, want := range []string{
		"ALTER TABLE users ADD COLUMN inbound_tags",
		"ALTER TABLE inbounds ADD COLUMN inbound_type",
		"ALTER TABLE inbounds ADD COLUMN access_tags",
		"ALTER TABLE inbounds ADD COLUMN chain_outbound_uri",
		"ALTER TABLE inbounds ADD COLUMN remark",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 18 should contain %q", want)
		}
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "v18.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply v1-17, insert legacy user & inbound rows, then migrate to v18.
	if err := store.Migrate(db, migrations.All[:17]); err != nil {
		t.Fatalf("Migrate v1-17: %v", err)
	}
	if _, err := db.DB().Exec(`INSERT INTO users (username, auth_token) VALUES ('legacy', 'tok')`); err != nil {
		t.Fatalf("insert legacy user: %v", err)
	}
	if _, err := db.DB().Exec(`INSERT INTO inbounds (tag, container_type, native_json) VALUES ('in1', 'xray', '{}')`); err != nil {
		t.Fatalf("insert legacy inbound: %v", err)
	}
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v18: %v", err)
	}

	var inboundTags string
	if err := db.DB().QueryRow(`SELECT inbound_tags FROM users WHERE username='legacy'`).Scan(&inboundTags); err != nil {
		t.Fatalf("scan user inbound_tags: %v", err)
	}
	if inboundTags != "[]" {
		t.Errorf("user inbound_tags default = %q, want '[]'", inboundTags)
	}

	var inboundType, accessTags, chainURI, remark string
	if err := db.DB().QueryRow(`SELECT inbound_type, access_tags, chain_outbound_uri, remark FROM inbounds WHERE tag='in1'`).
		Scan(&inboundType, &accessTags, &chainURI, &remark); err != nil {
		t.Fatalf("scan inbound v18 cols: %v", err)
	}
	if inboundType != "direct" || accessTags != "[]" || chainURI != "" || remark != "" {
		t.Errorf("unexpected inbound v18 defaults: type=%q tags=%q uri=%q remark=%q", inboundType, accessTags, chainURI, remark)
	}
}

// Migration 17 carries the transport next to the address, so a peer behind a
// TLS-terminating reverse proxy survives a restart. Defaulting to 0 is what
// makes the upgrade silent: every existing row meant plaintext.
func TestVersion17_TLSColumnsAndSecrets(t *testing.T) {
	m := migrations.All[16] // version 17
	if m.Version != 17 {
		t.Fatalf("expected version 17, got %d", m.Version)
	}
	for _, want := range []string{
		"ALTER TABLE cluster_nodes ADD COLUMN tls",
		"ALTER TABLE cluster_seeds ADD COLUMN tls",
		"DEFAULT 0",
		"local_secrets",
	} {
		if !strings.Contains(m.SQL, want) {
			t.Errorf("version 17 should contain %q", want)
		}
	}
}

func TestVersion6_AlterColumns(t *testing.T) {
	m := migrations.All[5] // version 6
	if !strings.Contains(m.SQL, "role") {
		t.Error("version 6 should contain role column")
	}
	if !strings.Contains(m.SQL, "login_password") {
		t.Error("version 6 should contain login_password column")
	}
}

func TestVersion6_DefaultValues(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply only v1-5 first, then insert a user, then apply v6.
	if err := store.Migrate(db, migrations.All[:5]); err != nil {
		t.Fatalf("Migrate v1-5: %v", err)
	}
	if _, err := db.DB().Exec(
		`INSERT INTO users (username, password) VALUES ('legacy', 'pass')`,
	); err != nil {
		t.Fatalf("insert legacy user: %v", err)
	}
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate v6: %v", err)
	}

	var role, loginPassword string
	row := db.DB().QueryRow(`SELECT role, login_password FROM users WHERE username = 'legacy'`)
	if err := row.Scan(&role, &loginPassword); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if role != "normal" {
		t.Errorf("expected default role='normal', got %q", role)
	}
	if loginPassword != "" {
		t.Errorf("expected default login_password='', got %q", loginPassword)
	}
}

func TestVersion5_AlterTableStatements(t *testing.T) {
	m := migrations.All[4] // version 5
	if !strings.Contains(m.SQL, "traffic_total_uplink") {
		t.Error("version 5 should contain traffic_total_uplink ALTER")
	}
	if !strings.Contains(m.SQL, "traffic_total_downlink") {
		t.Error("version 5 should contain traffic_total_downlink ALTER")
	}
}

// ---------------------------------------------------------------------------
// v7-v11: ClusterUser schema tests
// ---------------------------------------------------------------------------

func openMigratedDB(t *testing.T, upTo int) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db, migrations.All[:upTo]); err != nil {
		t.Fatalf("Migrate to v%d: %v", upTo, err)
	}
	return db
}

func tableExists(t *testing.T, db *store.DB, table string) bool {
	t.Helper()
	var name string
	err := db.DB().QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&name)
	return err == nil && name == table
}

func indexExists(t *testing.T, db *store.DB, idx string) bool {
	t.Helper()
	var name string
	err := db.DB().QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx,
	).Scan(&name)
	return err == nil && name == idx
}

// TestVersion7_CreateClusterUsersTable: v7 creates cluster_users with expected columns
func TestVersion7_CreateClusterUsersTable(t *testing.T) {
	db := openMigratedDB(t, 7)

	if !tableExists(t, db, "cluster_users") {
		t.Fatal("cluster_users table should exist after v7")
	}

	// Verify key columns by inserting a minimal record
	_, err := db.DB().Exec(
		`INSERT INTO cluster_users
		 (username, password, updated_at_us, origin_node, hash, created_at, updated_at)
		 VALUES ('test-user', 'pw', 1000, 'node-1', 'h1', 0, 0)`,
	)
	if err != nil {
		t.Fatalf("insert into cluster_users failed: %v (column may be missing)", err)
	}
}

// TestVersion7_DefaultValues: default values for nullable columns
func TestVersion7_DefaultValues(t *testing.T) {
	db := openMigratedDB(t, 7)

	_, err := db.DB().Exec(
		`INSERT INTO cluster_users
		 (username, password, updated_at_us, origin_node, hash, created_at, updated_at)
		 VALUES ('def-user', 'pw', 1000, 'node-1', 'h1', 0, 0)`,
	)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	var role, targetGroup string
	var expire, deleted int64
	row := db.DB().QueryRow(
		`SELECT role, target_group, expire, deleted FROM cluster_users WHERE username='def-user'`,
	)
	if err := row.Scan(&role, &targetGroup, &expire, &deleted); err != nil {
		t.Fatalf("scan defaults: %v", err)
	}
	if role != "normal" {
		t.Errorf("expected default role='normal', got %q", role)
	}
	if targetGroup != "default" {
		t.Errorf("expected default target_group='default', got %q", targetGroup)
	}
	if expire != 0 {
		t.Errorf("expected default expire=0, got %d", expire)
	}
	if deleted != 0 {
		t.Errorf("expected default deleted=0, got %d", deleted)
	}
}

// TestVersion8To10_CreateClusterUsersIndexes: v8-v10 create the three indexes
func TestVersion8To10_CreateClusterUsersIndexes(t *testing.T) {
	db := openMigratedDB(t, 10)

	for _, idx := range []string{
		"idx_cluster_users_target_group",
		"idx_cluster_users_updated_at_us",
		"idx_cluster_users_group_deleted",
	} {
		if !indexExists(t, db, idx) {
			t.Errorf("expected index %q to exist after v10", idx)
		}
	}
}

// TestVersion11_CreateLocalNodeGroupsTable: v11 creates local_node_groups
func TestVersion11_CreateLocalNodeGroupsTable(t *testing.T) {
	db := openMigratedDB(t, 11)

	if !tableExists(t, db, "local_node_groups") {
		t.Fatal("local_node_groups table should exist after v11")
	}

	// Verify insert/read round-trip
	_, err := db.DB().Exec(
		`INSERT INTO local_node_groups (group_name, created_at, updated_at) VALUES ('grp-a', 0, 0)`,
	)
	if err != nil {
		t.Fatalf("insert into local_node_groups: %v", err)
	}
	var name string
	if err := db.DB().QueryRow(`SELECT group_name FROM local_node_groups WHERE group_name='grp-a'`).Scan(&name); err != nil {
		t.Fatalf("read back local_node_groups: %v", err)
	}
	if name != "grp-a" {
		t.Errorf("expected 'grp-a', got %q", name)
	}
}

// TestClusterUserMigrations_UpgradeFromLegacyDB: apply v1-6 first, insert legacy data,
// then upgrade to full v11 — legacy data coexists with new tables.
func TestClusterUserMigrations_UpgradeFromLegacyDB(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply legacy migrations (v1-v6)
	if err := store.Migrate(db, migrations.All[:6]); err != nil {
		t.Fatalf("Migrate v1-6: %v", err)
	}

	// Insert a legacy user
	if _, err := db.DB().Exec(
		`INSERT INTO users (username, password) VALUES ('legacy-user', 'pw')`,
	); err != nil {
		t.Fatalf("insert legacy user: %v", err)
	}

	// Upgrade to full migrations (v7-v11)
	if err := store.Migrate(db, migrations.All); err != nil {
		t.Fatalf("Migrate to v11: %v", err)
	}

	// Legacy user still readable
	var username string
	if err := db.DB().QueryRow(`SELECT username FROM users WHERE username='legacy-user'`).Scan(&username); err != nil {
		t.Fatalf("legacy user not found after upgrade: %v", err)
	}

	// New tables exist
	if !tableExists(t, db, "cluster_users") {
		t.Error("cluster_users should exist after full upgrade")
	}
	if !tableExists(t, db, "local_node_groups") {
		t.Error("local_node_groups should exist after full upgrade")
	}

	// New tables writable
	if _, err := db.DB().Exec(
		`INSERT INTO cluster_users
		 (username, password, updated_at_us, origin_node, hash, created_at, updated_at)
		 VALUES ('new-user', 'pw', 1000, 'node-1', 'h1', 0, 0)`,
	); err != nil {
		t.Fatalf("insert cluster_users after upgrade: %v", err)
	}
}

package store_test

import (
	"path/filepath"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

func TestMigrateLegacyChainInbounds_UpgradeFromV22(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-chain.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Migrate(db, migrations.All[:22]); err != nil {
		_ = db.Close()
		t.Fatalf("Migrate v1-22: %v", err)
	}

	// Seed disabled container state, standalone outbound colliding with derived tag,
	// legacy chain inbounds across multiple containers (including alias "sing-box"),
	// a direct inbound, and a chain inbound with empty URI.
	if _, err := db.DB().Exec(`
		INSERT INTO container_states (container_type, enabled, config_json, updated_at)
		VALUES
			('xray', 1, '{}', 1700000001),
			('mihomo', 1, '{}', 1700000002),
			('singbox', 0, '{}', 1700000003);

		INSERT INTO outbounds (container_type, tag, uri, remark, chain_ref_json, managed_by, created_at, updated_at)
		VALUES
			('xray', 'chain-hk', 'socks5://standalone:secret@198.51.100.1:1080#standalone', 'Standalone HK', '', '', 1700000000, 1700000000);

		INSERT INTO inbounds (
			tag, container_type, cert_source, cert_domain, native_json,
			inbound_type, access_tags, chain_outbound_uri, remark, chain_ref_json
		) VALUES
			('hk', 'xray', 'none', '', '{"tag":"hk","port":10001}', 'chain', '["vip"]', 'socks5://u1:p1@203.0.113.1:1080#HK%20Frag', 'Explicit HK', '{"exit_node_id":"exit-1","relay_id":"relay-1"}'),
			('chain-hk', 'xray', 'none', '', '{"tag":"chain-hk","port":10002}', 'chain', '[]', 'vless://uuid@203.0.113.2:443#FromFragment', '', ''),
			('sb-disabled', 'sing-box', 'none', '', '{"tag":"sb-disabled","port":10003}', 'chain', '["grp"]', 'ss://method:pass@203.0.113.3:8388', '', '{"exit_node_id":"exit-2","relay_id":"relay-2"}'),
			('mh-chain', 'mihomo', 'none', '', '{"tag":"mh-chain","port":10004}', 'chain', '[]', 'hy2://tok@203.0.113.4:443#MH%20Exit', '   ', '{"exit_container":"hysteria","relay_id":"relay-3"}'),
			('direct-in', 'xray', 'none', '', '{"tag":"direct-in","port":10005}', 'direct', '["vip"]', 'socks5://ignored@198.51.100.2:1080', 'Direct', ''),
			('chain-empty', 'xray', 'none', '', '{"tag":"chain-empty","port":10006}', 'chain', '[]', '', 'Empty URI', '');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed v22 rows: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v22 db: %v", err)
	}

	// NewStoreManager runs v23 migration + MigrateLegacyChainInbounds automatically.
	sm, err := store.NewStoreManager(dbPath, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	defer sm.Close()

	// Original standalone outbound must remain untouched.
	standalone, err := sm.OutboundStore().Get("xray", "chain-hk")
	if err != nil || standalone == nil {
		t.Fatalf("standalone outbound missing: rec=%v err=%v", standalone, err)
	}
	if standalone.ManagedBy != contracts.OutboundManagedByStandalone || standalone.Remark != "Standalone HK" {
		t.Errorf("standalone outbound modified: %+v", standalone)
	}

	// ORDER BY container_type ASC, tag ASC visits ("xray", "chain-hk") before ("xray", "hk"),
	// so "chain-hk" gets "chain-hk-2" and "hk" gets "chain-hk-3".
	inbChainHK, err := sm.InboundStore().Get("chain-hk")
	if err != nil || inbChainHK == nil {
		t.Fatalf("Get(chain-hk): rec=%v err=%v", inbChainHK, err)
	}
	if inbChainHK.OutboundTag != "chain-hk-2" || inbChainHK.ChainOutboundURI != "" || inbChainHK.ChainRefJSON != "" {
		t.Fatalf("unexpected chain-hk inbound after migration: %+v", inbChainHK)
	}
	obChainHK, err := sm.OutboundStore().Get("xray", "chain-hk-2")
	if err != nil || obChainHK == nil {
		t.Fatalf("Get outbound (xray, chain-hk-2): rec=%v err=%v", obChainHK, err)
	}
	if obChainHK.URI != "vless://uuid@203.0.113.2:443#FromFragment" || obChainHK.Remark != "FromFragment" || obChainHK.ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Errorf("unexpected outbound chain-hk-2: %+v", obChainHK)
	}
	if obChainHK.CreatedAt == 0 || obChainHK.UpdatedAt != obChainHK.CreatedAt {
		t.Errorf("unexpected timestamps on chain-hk-2: created=%d updated=%d", obChainHK.CreatedAt, obChainHK.UpdatedAt)
	}

	inbHK, err := sm.InboundStore().Get("hk")
	if err != nil || inbHK == nil {
		t.Fatalf("Get(hk): rec=%v err=%v", inbHK, err)
	}
	if inbHK.OutboundTag != "chain-hk-3" || inbHK.ChainOutboundURI != "" || inbHK.ChainRefJSON != "" {
		t.Fatalf("unexpected hk inbound after migration: %+v", inbHK)
	}
	obHK, err := sm.OutboundStore().Get("xray", "chain-hk-3")
	if err != nil || obHK == nil {
		t.Fatalf("Get outbound (xray, chain-hk-3): rec=%v err=%v", obHK, err)
	}
	if obHK.Remark != "Explicit HK" || obHK.ChainRefJSON != `{"exit_node_id":"exit-1","relay_id":"relay-1"}` || obHK.ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Errorf("unexpected outbound chain-hk-3: %+v", obHK)
	}

	// Disabled container alias "sing-box" is normalized to "singbox" on both tables.
	inbSB, err := sm.InboundStore().Get("sb-disabled")
	if err != nil || inbSB == nil {
		t.Fatalf("Get(sb-disabled): rec=%v err=%v", inbSB, err)
	}
	if inbSB.ContainerType != "singbox" || inbSB.OutboundTag != "chain-sb-disabled" || inbSB.ChainOutboundURI != "" || inbSB.ChainRefJSON != "" {
		t.Fatalf("unexpected sb-disabled inbound after migration: %+v", inbSB)
	}
	obSB, err := sm.OutboundStore().Get("singbox", "chain-sb-disabled")
	if err != nil || obSB == nil {
		t.Fatalf("Get outbound (singbox, chain-sb-disabled): rec=%v err=%v", obSB, err)
	}
	if obSB.Remark != "" || obSB.ChainRefJSON != `{"exit_node_id":"exit-2","relay_id":"relay-2"}` || obSB.ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Errorf("unexpected outbound chain-sb-disabled: %+v", obSB)
	}
	boundSB, err := sm.InboundStore().ListByOutbound("singbox", "chain-sb-disabled")
	if err != nil || len(boundSB) != 1 || boundSB[0].Tag != "sb-disabled" {
		t.Fatalf("ListByOutbound(singbox, chain-sb-disabled) = %+v err=%v, want [sb-disabled]", boundSB, err)
	}

	// Whitespace-only remark falls back to URL-decoded fragment.
	inbMH, err := sm.InboundStore().Get("mh-chain")
	if err != nil || inbMH == nil {
		t.Fatalf("Get(mh-chain): rec=%v err=%v", inbMH, err)
	}
	if inbMH.OutboundTag != "chain-mh-chain" || inbMH.ChainOutboundURI != "" || inbMH.ChainRefJSON != "" {
		t.Fatalf("unexpected mh-chain inbound after migration: %+v", inbMH)
	}
	obMH, err := sm.OutboundStore().Get("mihomo", "chain-mh-chain")
	if err != nil || obMH == nil {
		t.Fatalf("Get outbound (mihomo, chain-mh-chain): rec=%v err=%v", obMH, err)
	}
	if obMH.Remark != "MH Exit" || obMH.ChainRefJSON != `{"exit_container":"hysteria","relay_id":"relay-3"}` {
		t.Errorf("unexpected outbound chain-mh-chain: %+v", obMH)
	}

	// Direct inbound and empty-URI chain inbound must be untouched.
	inbDirect, err := sm.InboundStore().Get("direct-in")
	if err != nil || inbDirect == nil {
		t.Fatalf("Get(direct-in): rec=%v err=%v", inbDirect, err)
	}
	if inbDirect.OutboundTag != "" || inbDirect.ChainOutboundURI != "socks5://ignored@198.51.100.2:1080" {
		t.Errorf("direct-in was unexpectedly altered: %+v", inbDirect)
	}
	inbEmpty, err := sm.InboundStore().Get("chain-empty")
	if err != nil || inbEmpty == nil {
		t.Fatalf("Get(chain-empty): rec=%v err=%v", inbEmpty, err)
	}
	if inbEmpty.OutboundTag != "" || inbEmpty.Remark != "Empty URI" {
		t.Errorf("chain-empty was unexpectedly altered: %+v", inbEmpty)
	}

	// Verify ListByOutbound finds the migrated inbound.
	bound, err := sm.InboundStore().ListByOutbound("xray", "chain-hk-3")
	if err != nil || len(bound) != 1 || bound[0].Tag != "hk" {
		t.Fatalf("ListByOutbound(xray, chain-hk-3) = %+v err=%v, want [hk]", bound, err)
	}

	// Re-running migration must be idempotent and report 0 rows.
	count, err := sm.MigrateLegacyChainInbounds()
	if err != nil {
		t.Fatalf("second MigrateLegacyChainInbounds: %v", err)
	}
	if count != 0 {
		t.Fatalf("second MigrateLegacyChainInbounds count = %d, want 0", count)
	}
}

func TestMigrateLegacyChainInbounds_OlderSchemasNoOp(t *testing.T) {
	t.Run("v21 without outbounds table", func(t *testing.T) {
		sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "v21.db"), migrations.All[:21])
		if err != nil {
			t.Fatalf("NewStoreManager v21: %v", err)
		}
		defer sm.Close()

		count, err := sm.MigrateLegacyChainInbounds()
		if err != nil || count != 0 {
			t.Fatalf("MigrateLegacyChainInbounds on v21 = (%d, %v), want (0, nil)", count, err)
		}
	})

	t.Run("v22 without inbounds.outbound_tag column", func(t *testing.T) {
		sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "v22.db"), migrations.All[:22])
		if err != nil {
			t.Fatalf("NewStoreManager v22: %v", err)
		}
		defer sm.Close()

		count, err := sm.MigrateLegacyChainInbounds()
		if err != nil || count != 0 {
			t.Fatalf("MigrateLegacyChainInbounds on v22 = (%d, %v), want (0, nil)", count, err)
		}
	})
}

func TestMigrateLegacyChainInbounds_SkipsAlreadyBoundChainInbound(t *testing.T) {
	sm, err := store.NewStoreManager(filepath.Join(t.TempDir(), "bound.db"), migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	defer sm.Close()

	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:              "already-bound",
		ContainerType:    "xray",
		InboundType:      "chain",
		OutboundTag:      "existing-ob",
		ChainOutboundURI: "socks5://should-not-migrate@203.0.113.5:1080",
		NativeJSON:       []byte(`{"tag":"already-bound"}`),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	count, err := sm.MigrateLegacyChainInbounds()
	if err != nil || count != 0 {
		t.Fatalf("MigrateLegacyChainInbounds = (%d, %v), want (0, nil)", count, err)
	}
	obs, err := sm.OutboundStore().Load()
	if err != nil || len(obs) != 0 {
		t.Fatalf("expected 0 outbounds created, got %d (err=%v)", len(obs), err)
	}
}

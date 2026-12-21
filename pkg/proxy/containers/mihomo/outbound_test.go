package mihomo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
	"gopkg.in/yaml.v3"
)

func (c *capturingRESTServer) latestConfig(t *testing.T) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		t.Fatal("no PUT /configs body captured")
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(c.bodies[len(c.bodies)-1], &cfg); err != nil {
		t.Fatalf("unmarshal yaml: %v", err)
	}
	return cfg
}

func yamlMapSlice(t *testing.T, cfg map[string]any, key string) []map[string]any {
	t.Helper()
	raw, _ := cfg[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("%s entry is not map[string]any: %T", key, item)
		}
		out = append(out, m)
	}
	return out
}

func yamlStringSlice(t *testing.T, cfg map[string]any, key string) []string {
	t.Helper()
	raw, _ := cfg[key].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("%s entry is not string: %T", key, item)
		}
		out = append(out, s)
	}
	return out
}

func TestMihomoContainer_ImplementsOutboundManager(t *testing.T) {
	c := newTestContainer(t)
	if _, ok := any(c).(container.OutboundManager); !ok {
		t.Fatal("MihomoContainer must implement container.OutboundManager")
	}
}

func TestMihomoBuildConfigWithOutbounds_DeterministicAndChainCoexistence(t *testing.T) {
	c := newTestContainer(t)

	chainInb := NewMihomoInbound("in-chain", contracts.ProtocolTrojan, 10002, MihomoSharedCred{Password: "pw-chain"})
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://u:p@100.64.0.10:1080#ChainBackend",
	})

	baseNoOb, err := BuildConfig(c.buildBaseConfig(), []*MihomoInbound{chainInb})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	withNil, err := BuildConfigWithOutbounds(c.buildBaseConfig(), []*MihomoInbound{chainInb}, nil)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds(nil): %v", err)
	}
	if string(baseNoOb) != string(withNil) {
		t.Fatalf("BuildConfig wrapper mismatch:\n%s\nvs\n%s", baseNoOb, withNil)
	}

	ssCred := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:secret-pass"))
	obsA := []contracts.OutboundSpec{
		{Tag: "zebra", URI: "socks5://u:p@zebra.example.com:1080"},
		{Tag: "alpha", URI: "ss://" + ssCred + "@alpha.example.com:8388"},
		{Tag: "mid", URI: "snell://psk-v4@mid.example.com:4004?version=4"},
	}
	obsB := []contracts.OutboundSpec{obsA[1], obsA[2], obsA[0]}

	dataA, err := BuildConfigWithOutbounds(c.buildBaseConfig(), []*MihomoInbound{chainInb}, obsA)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds A: %v", err)
	}
	dataB, err := BuildConfigWithOutbounds(c.buildBaseConfig(), []*MihomoInbound{chainInb}, obsB)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds B: %v", err)
	}
	if string(dataA) != string(dataB) {
		t.Fatalf("output not deterministic:\n%s\nvs\n%s", dataA, dataB)
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(dataA, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	proxies := yamlMapSlice(t, cfg, "proxies")
	gotNames := make([]string, 0, len(proxies))
	for _, p := range proxies {
		gotNames = append(gotNames, p["name"].(string))
	}
	wantNames := []string{
		"__chain_out__:in-chain",
		"__out__:alpha",
		"__out__:mid",
		"__out__:zebra",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("proxies names = %v, want %v", gotNames, wantNames)
	}

	rules := yamlStringSlice(t, cfg, "rules")
	wantRules := []string{"IN-NAME,in-chain,__chain_out__:in-chain", "MATCH,DIRECT"}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("rules = %v, want %v", rules, wantRules)
	}
}

func TestMihomoOutbound_CRUD_Sort_Clone_PreserveFields(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	// Seed an existing chain inbound to confirm zero regression.
	if err := c.FastAddInbound("chain-in", map[string]any{
		"protocol":     "trojan",
		"port":         uint32(15100),
		"password":     "pw-in",
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.20:1080#ChainIn",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	ctx := context.Background()
	refZ := &contracts.ChainRef{ExitNodeID: "n-1", ExitInboundTag: "in-1", ExitContainer: "mihomo", RelayID: "r-1"}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:       "zebra",
		URI:       "socks5://u:secret-z@zebra.example.com:1080",
		Remark:    "Z node",
		ChainRef:  refZ,
		ManagedBy: "chain_inbound",
	}); err != nil {
		t.Fatalf("AddOutbound zebra: %v", err)
	}
	// Mutating caller ChainRef must not affect stored state.
	refZ.ExitNodeID = "mutated"

	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "alpha",
		URI:    "snell://psk-v4@alpha.example.com:4004?version=4",
		Remark: "A node",
	}); err != nil {
		t.Fatalf("AddOutbound alpha: %v", err)
	}

	// Duplicate returns ErrOutboundExists.
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "alpha",
		URI: "socks5://u:p@dup.example.com:1080",
	}); !errors.Is(err, contracts.ErrOutboundExists) {
		t.Fatalf("duplicate AddOutbound err = %v, want ErrOutboundExists", err)
	}

	// GetOutbound deep-clones ChainRef and sets metadata.
	gotZ, ok := c.GetOutbound("zebra")
	if !ok {
		t.Fatal("GetOutbound zebra not found")
	}
	if gotZ.ContainerType != contracts.ContainerMihomo || gotZ.CreatedAt == 0 || gotZ.UpdatedAt == 0 {
		t.Fatalf("unexpected metadata: %+v", gotZ)
	}
	if gotZ.ChainRef == nil || gotZ.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("ChainRef not isolated from caller mutation: %+v", gotZ.ChainRef)
	}
	gotZ.ChainRef.ExitNodeID = "mutated-after-get"
	gotZ2, _ := c.GetOutbound("zebra")
	if gotZ2.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("ChainRef not cloned on GetOutbound: %+v", gotZ2.ChainRef)
	}
	// JSON serialization omits URI.
	jsonBytes, err := json.Marshal(gotZ2)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(jsonBytes), "secret-z") {
		t.Fatalf("JSON marshaled OutboundSpec leaked URI: %s", jsonBytes)
	}

	// ListOutbounds sorted ascending and deep-cloned (includes auto-created chain-in outbound).
	list := c.ListOutbounds()
	if len(list) != 3 || list[0].Tag != "alpha" || list[1].Tag != "chain-in" || list[2].Tag != "zebra" {
		t.Fatalf("ListOutbounds = %+v, want [alpha, chain-in, zebra]", list)
	}
	if list[1].ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Fatalf("chain-in ManagedBy = %q, want %q", list[1].ManagedBy, contracts.OutboundManagedByChainInbound)
	}
	list[2].ChainRef.ExitNodeID = "mutated-after-list"
	gotZ3, _ := c.GetOutbound("zebra")
	if gotZ3.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("ChainRef not cloned on ListOutbounds: %+v", gotZ3.ChainRef)
	}

	// Verify live config contains unified chain-in outbound + both standalone outbounds.
	cfg := srv.latestConfig(t)
	proxies := yamlMapSlice(t, cfg, "proxies")
	if len(proxies) != 3 ||
		proxies[0]["name"] != "__out__:alpha" ||
		proxies[1]["name"] != "__out__:chain-in" ||
		proxies[2]["name"] != "__out__:zebra" {
		t.Fatalf("unexpected proxies after adds: %#v", proxies)
	}

	// Update preserves CreatedAt and ManagedBy.
	origCreated := gotZ2.CreatedAt
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:       "zebra",
		URI:       "socks5://u:new-secret@zebra2.example.com:2080",
		Remark:    "Z updated",
		ManagedBy: "should-not-overwrite",
		CreatedAt: 123,
	}); err != nil {
		t.Fatalf("UpdateOutbound zebra: %v", err)
	}
	updated, ok := c.GetOutbound("zebra")
	if !ok {
		t.Fatal("zebra missing after update")
	}
	if updated.CreatedAt != origCreated {
		t.Fatalf("CreatedAt changed: got %d, want %d", updated.CreatedAt, origCreated)
	}
	if updated.ManagedBy != "chain_inbound" {
		t.Fatalf("ManagedBy changed: got %q, want %q", updated.ManagedBy, "chain_inbound")
	}
	if updated.Remark != "Z updated" || updated.ChainRef != nil {
		t.Fatalf("unexpected updated fields: %+v", updated)
	}

	// Store reflects update.
	rec, err := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "zebra")
	if err != nil || rec == nil {
		t.Fatalf("OutboundStore.Get zebra: rec=%v err=%v", rec, err)
	}
	if rec.Remark != "Z updated" || rec.ManagedBy != "chain_inbound" || rec.CreatedAt != origCreated {
		t.Fatalf("unexpected store record: %+v", rec)
	}

	// Live config updated zebra server and kept chain-in untouched.
	cfg = srv.latestConfig(t)
	proxies = yamlMapSlice(t, cfg, "proxies")
	if proxies[2]["server"] != "zebra2.example.com" || proxies[2]["port"] != 2080 {
		t.Fatalf("zebra proxy not updated in live config: %#v", proxies[2])
	}
	rules := yamlStringSlice(t, cfg, "rules")
	if len(rules) != 2 || rules[0] != "IN-NAME,chain-in,__out__:chain-in" {
		t.Fatalf("chain inbound rules altered: %v", rules)
	}

	// Missing update / remove return ErrOutboundNotFound.
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag: "missing",
		URI: "socks5://u:p@m.example.com:1080",
	}); !errors.Is(err, contracts.ErrOutboundNotFound) {
		t.Fatalf("UpdateOutbound missing err = %v, want ErrOutboundNotFound", err)
	}
	if err := c.RemoveOutbound(ctx, "missing"); !errors.Is(err, contracts.ErrOutboundNotFound) {
		t.Fatalf("RemoveOutbound missing err = %v, want ErrOutboundNotFound", err)
	}

	// Remove zebra leaves alpha and chain-in intact.
	if err := c.RemoveOutbound(ctx, "zebra"); err != nil {
		t.Fatalf("RemoveOutbound zebra: %v", err)
	}
	if _, ok := c.GetOutbound("zebra"); ok {
		t.Fatal("zebra still in memory after RemoveOutbound")
	}
	rec, err = c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "zebra")
	if err != nil || rec != nil {
		t.Fatalf("zebra still in store: rec=%v err=%v", rec, err)
	}
	cfg = srv.latestConfig(t)
	proxies = yamlMapSlice(t, cfg, "proxies")
	if len(proxies) != 2 || proxies[0]["name"] != "__out__:alpha" || proxies[1]["name"] != "__out__:chain-in" {
		t.Fatalf("unexpected proxies after remove: %#v", proxies)
	}

	// RemoveInboundConfig leaves the auto-created chain-in outbound alive.
	if err := c.RemoveInboundConfig("chain-in"); err != nil {
		t.Fatalf("RemoveInboundConfig chain-in: %v", err)
	}
	if _, ok := c.GetOutbound("chain-in"); !ok {
		t.Fatal("RemoveInboundConfig must keep chain-in outbound alive")
	}
}

func TestMihomoOutbound_ValidationAndClosed(t *testing.T) {
	c := newTestContainer(t)
	ctx := context.Background()

	badTags := []string{"", "direct", "DIRECT", "block", "reject", "api", "proxy", "pass", "compatible", "global", "__reserved", "has space"}
	for _, tag := range badTags {
		err := c.AddOutbound(ctx, contracts.OutboundSpec{
			Tag: tag,
			URI: "socks5://u:p@exit.example.com:1080",
		})
		if err == nil {
			t.Errorf("AddOutbound(%q) expected tag validation error", tag)
		}
	}

	badURIs := []string{
		"",
		"1.2.3.4:1080",
		"vless://11111111-1111-4111-8111-111111111111@host.example.com:443?security=tls&type=httpupgrade&path=/up",
		"vless://11111111-1111-4111-8111-111111111111@host.example.com:443?security=tls&type=xhttp&path=/xh",
		"vless://11111111-1111-4111-8111-111111111111@host.example.com:443?security=tls&encryption=mlkem768x25519plus.native",
	}
	for _, rawURI := range badURIs {
		if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "valid-tag", URI: rawURI}); err == nil {
			t.Errorf("AddOutbound uri=%q expected error when stopped", rawURI)
		}
	}
	if got := c.ListOutbounds(); len(got) != 0 {
		t.Fatalf("expected 0 outbounds after invalid adds, got %d", len(got))
	}

	// Add valid while stopped, then test Update validation failure.
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ok-ob", URI: "socks5://u:p@ok.example.com:1080"}); err != nil {
		t.Fatalf("AddOutbound ok-ob while stopped: %v", err)
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "ok-ob", URI: badURIs[2]}); err == nil {
		t.Fatal("UpdateOutbound expected validation error")
	}

	c.Close()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "after-close", URI: "socks5://u:p@ok.example.com:1080"}); err == nil {
		t.Fatal("AddOutbound on closed container expected error")
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "ok-ob", URI: "socks5://u:p@ok.example.com:1080"}); err == nil {
		t.Fatal("UpdateOutbound on closed container expected error")
	}
	if err := c.RemoveOutbound(ctx, "ok-ob"); err == nil {
		t.Fatal("RemoveOutbound on closed container expected error")
	}
}

func TestMihomoOutbound_RollbackOnPutConfigsFailure(t *testing.T) {
	c := newTestContainer(t)
	var failNext atomic.Bool
	srv := newCapturingRESTServer(t, func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	// Add failure -> nothing in memory or DB.
	failNext.Store(true)
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ob-1", URI: "socks5://u:p@a.example.com:1080"}); err == nil {
		t.Fatal("expected AddOutbound PUT error")
	}
	if _, ok := c.GetOutbound("ob-1"); ok {
		t.Fatal("ob-1 committed in memory despite PUT failure")
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "ob-1"); rec != nil {
		t.Fatal("ob-1 persisted in DB despite PUT failure")
	}

	// Succeed Add.
	failNext.Store(false)
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "ob-1", URI: "socks5://u:p@a.example.com:1080", Remark: "orig"}); err != nil {
		t.Fatalf("AddOutbound ob-1: %v", err)
	}

	// Update failure -> original preserved in memory and DB.
	failNext.Store(true)
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "ob-1", URI: "socks5://u:p@b.example.com:2080", Remark: "new"}); err == nil {
		t.Fatal("expected UpdateOutbound PUT error")
	}
	if got, _ := c.GetOutbound("ob-1"); got.Remark != "orig" {
		t.Fatalf("memory updated despite PUT failure: %+v", got)
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "ob-1"); rec == nil || rec.Remark != "orig" {
		t.Fatalf("DB updated despite PUT failure: %+v", rec)
	}

	// Remove failure -> original preserved in memory and DB.
	if err := c.RemoveOutbound(ctx, "ob-1"); err == nil {
		t.Fatal("expected RemoveOutbound PUT error")
	}
	if _, ok := c.GetOutbound("ob-1"); !ok {
		t.Fatal("ob-1 deleted from memory despite PUT failure")
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "ob-1"); rec == nil {
		t.Fatal("ob-1 deleted from DB despite PUT failure")
	}
}

func TestMihomoOutbound_RollbackOnDBFailure(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@base.example.com:1080",
		Remark: "base-remark",
	}); err != nil {
		t.Fatalf("AddOutbound base: %v", err)
	}

	// Drop outbounds table to trigger deterministic DB errors.
	if _, err := c.storeMgr.DB().DB().Exec("DROP TABLE outbounds"); err != nil {
		t.Fatalf("DROP TABLE outbounds: %v", err)
	}

	// Add DB failure -> live config rolled back to [base], memory unchanged.
	before := srv.bodyCount()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "fail-add",
		URI: "socks5://u:p@fail.example.com:1080",
	}); err == nil {
		t.Fatal("expected AddOutbound DB error")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected forward push + rollback push (+2), got %d -> %d", before, srv.bodyCount())
	}
	if _, ok := c.GetOutbound("fail-add"); ok {
		t.Fatal("fail-add committed in memory despite DB failure")
	}
	proxies := yamlMapSlice(t, srv.latestConfig(t), "proxies")
	if len(proxies) != 1 || proxies[0]["name"] != "__out__:base" {
		t.Fatalf("rollback config mismatch after Add DB fail: %#v", proxies)
	}

	// Update DB failure -> live config rolled back to base.example.com, memory unchanged.
	before = srv.bodyCount()
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@changed.example.com:2080",
		Remark: "changed",
	}); err == nil {
		t.Fatal("expected UpdateOutbound DB error")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected forward push + rollback push (+2), got %d -> %d", before, srv.bodyCount())
	}
	if got, _ := c.GetOutbound("base"); got.Remark != "base-remark" {
		t.Fatalf("memory updated despite DB failure: %+v", got)
	}
	proxies = yamlMapSlice(t, srv.latestConfig(t), "proxies")
	if len(proxies) != 1 || proxies[0]["server"] != "base.example.com" {
		t.Fatalf("rollback config mismatch after Update DB fail: %#v", proxies)
	}

	// Remove DB failure -> live config rolled back to keep base, memory unchanged.
	before = srv.bodyCount()
	if err := c.RemoveOutbound(ctx, "base"); err == nil {
		t.Fatal("expected RemoveOutbound DB error")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected forward push + rollback push (+2), got %d -> %d", before, srv.bodyCount())
	}
	if _, ok := c.GetOutbound("base"); !ok {
		t.Fatal("base deleted from memory despite DB failure")
	}
	proxies = yamlMapSlice(t, srv.latestConfig(t), "proxies")
	if len(proxies) != 1 || proxies[0]["name"] != "__out__:base" {
		t.Fatalf("rollback config mismatch after Remove DB fail: %#v", proxies)
	}
}

func TestMihomoOutbound_RestoreLoadingCorruptSkipAndRetry(t *testing.T) {
	c := newTestContainer(t)
	var mu sync.Mutex
	failPush := true
	srv := newCapturingRESTServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shouldFail := failPush
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	attachRunningREST(c, srv.URL())

	// Persist a chain inbound.
	chainInb := NewMihomoInbound("in-chain", contracts.ProtocolTrojan, 15200, MihomoSharedCred{Password: "pw-c"})
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://u:p@100.64.0.30:1080#ChainIn",
	})
	if err := c.persistInbound(chainInb); err != nil {
		t.Fatalf("persistInbound: %v", err)
	}

	// Seed outbound store with valid, corrupt tag, corrupt URI, corrupt chain_ref_json, and other container.
	obStore := c.storeMgr.OutboundStore()
	seed := []*store.OutboundRecord{
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "good-a",
			URI:           "socks5://u:p@good-a.example.com:1080",
			Remark:        "good a",
			ChainRefJSON:  "{not-json",
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "good-b",
			URI:           "snell://psk-b@good-b.example.com:4004?version=4",
			Remark:        "good b",
			ChainRefJSON:  `{"exit_node_id":"n-b","exit_inbound_tag":"in-b","exit_container":"mihomo","relay_id":"r-b"}`,
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "__bad-tag",
			URI:           "socks5://u:p@bad.example.com:1080",
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "bad-uri",
			URI:           "vless://uuid@bad.example.com:443?security=tls&type=xhttp&path=/xh",
		},
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "other-container",
			URI:           "socks5://u:p@sb.example.com:1080",
		},
	}
	for _, rec := range seed {
		if err := obStore.Save(rec); err != nil {
			t.Fatalf("Save(%s/%s): %v", rec.ContainerType, rec.Tag, err)
		}
	}

	// Simulate stale in-memory outbound from a prior failed Start attempt.
	c.inboundsMu.Lock()
	c.outbounds["stale"] = contracts.OutboundSpec{Tag: "stale", URI: "socks5://u:p@stale.example.com:1080"}
	c.inboundsMu.Unlock()

	// First Restore fails at PUT /configs; state must not be corrupted and retry must succeed.
	if err := c.Restore(context.Background()); err == nil {
		t.Fatal("expected Restore failure when PUT /configs returns 500")
	}

	mu.Lock()
	failPush = false
	mu.Unlock()

	before := srv.bodyCount()
	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore retry: %v", err)
	}
	if srv.bodyCount() != before+1 {
		t.Fatalf("expected single combined PUT on Restore, got %d -> %d", before, srv.bodyCount())
	}

	list := c.ListOutbounds()
	if len(list) != 3 || list[0].Tag != "chain-in-chain" || list[1].Tag != "good-a" || list[2].Tag != "good-b" {
		t.Fatalf("ListOutbounds after Restore = %+v, want [chain-in-chain, good-a, good-b]", list)
	}
	if list[0].ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Fatalf("migrated outbound ManagedBy = %q, want %q", list[0].ManagedBy, contracts.OutboundManagedByChainInbound)
	}
	if list[1].ChainRef != nil {
		t.Fatalf("expected corrupt chain_ref_json to be ignored, got %+v", list[1].ChainRef)
	}
	if list[2].ChainRef == nil || list[2].ChainRef.ExitNodeID != "n-b" {
		t.Fatalf("expected valid chain_ref preserved, got %+v", list[2].ChainRef)
	}
	if _, ok := c.GetOutbound("stale"); ok {
		t.Fatal("stale outbound must be cleared on Restore")
	}

	cfg := srv.latestConfig(t)
	proxies := yamlMapSlice(t, cfg, "proxies")
	gotNames := make([]string, 0, len(proxies))
	for _, p := range proxies {
		gotNames = append(gotNames, p["name"].(string))
	}
	wantNames := []string{"__out__:chain-in-chain", "__out__:good-a", "__out__:good-b"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("restored proxies = %v, want %v", gotNames, wantNames)
	}
	rules := yamlStringSlice(t, cfg, "rules")
	wantRules := []string{"IN-NAME,in-chain,__out__:chain-in-chain", "MATCH,DIRECT"}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("restored rules = %v, want %v", rules, wantRules)
	}
}

func TestMihomoOutbound_ConcurrentRestoreAndMutations(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@base.example.com:1080",
		Remark: "base",
	}); err != nil {
		t.Fatalf("AddOutbound base: %v", err)
	}

	const rounds = 20
	errCh := make(chan error, rounds*3)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := c.Restore(ctx); err != nil {
				errCh <- fmt.Errorf("Restore[%d]: %w", i, err)
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			tag := fmt.Sprintf("ob-%02d", i)
			if err := c.AddOutbound(ctx, contracts.OutboundSpec{
				Tag:    tag,
				URI:    fmt.Sprintf("socks5://u:p@host-%02d.example.com:1080", i),
				Remark: fmt.Sprintf("r-%02d", i),
			}); err != nil {
				errCh <- fmt.Errorf("AddOutbound(%s): %w", tag, err)
				continue
			}
			if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
				Tag:    tag,
				URI:    fmt.Sprintf("socks5://u:p@host-%02d-v2.example.com:2080", i),
				Remark: fmt.Sprintf("r-%02d-v2", i),
			}); err != nil {
				errCh <- fmt.Errorf("UpdateOutbound(%s): %w", tag, err)
			}
			if i%2 == 0 {
				if err := c.RemoveOutbound(ctx, tag); err != nil {
					errCh <- fmt.Errorf("RemoveOutbound(%s): %w", tag, err)
				}
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Memory, SQLite store, and last pushed YAML must all match exactly.
	memList := c.ListOutbounds()
	memTags := make([]string, 0, len(memList))
	for _, ob := range memList {
		memTags = append(memTags, ob.Tag)
	}

	dbList, err := c.storeMgr.OutboundStore().ListByContainer(string(contracts.ContainerMihomo))
	if err != nil {
		t.Fatalf("ListByContainer: %v", err)
	}
	dbTags := make([]string, 0, len(dbList))
	for _, rec := range dbList {
		dbTags = append(dbTags, rec.Tag)
	}

	proxies := yamlMapSlice(t, srv.latestConfig(t), "proxies")
	proxyNames := make([]string, 0, len(proxies))
	for _, p := range proxies {
		proxyNames = append(proxyNames, p["name"].(string))
	}

	wantTags := []string{"base"}
	wantProxyNames := []string{"__out__:base"}
	for i := 1; i < rounds; i += 2 {
		tag := fmt.Sprintf("ob-%02d", i)
		wantTags = append(wantTags, tag)
		wantProxyNames = append(wantProxyNames, "__out__:"+tag)
	}
	if !reflect.DeepEqual(memTags, wantTags) {
		t.Fatalf("memory tags = %v, want %v", memTags, wantTags)
	}
	if !reflect.DeepEqual(dbTags, wantTags) {
		t.Fatalf("store tags = %v, want %v", dbTags, wantTags)
	}
	if !reflect.DeepEqual(proxyNames, wantProxyNames) {
		t.Fatalf("last pushed proxy names = %v, want %v", proxyNames, wantProxyNames)
	}
}

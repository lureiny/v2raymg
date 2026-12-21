package mihomo

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"gopkg.in/yaml.v3"
)

func TestMihomoChainUnification_PathAValidation(t *testing.T) {
	c, fm := newClaimingContainer(t, 27000, 27099)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	if err := c.AddOutbound(context.Background(), contracts.OutboundSpec{
		Tag:    "shared-exit",
		URI:    "socks5://u:p@exit.example.com:1080#FragExit",
		Remark: "",
	}); err != nil {
		t.Fatalf("AddOutbound shared-exit: %v", err)
	}

	errCases := []struct {
		name    string
		params  map[string]any
		wantErr error
		wantSub string
	}{
		{
			name: "mutual exclusion",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27001),
				"uuid":         "u-1",
				"chain_uri":    "socks5://1.2.3.4:1080",
				"outbound_tag": "shared-exit",
			},
			wantSub: "mutually exclusive",
		},
		{
			name: "direct rejects outbound_tag",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27002),
				"uuid":         "u-1",
				"inbound_type": "direct",
				"outbound_tag": "shared-exit",
			},
			wantSub: "must be empty",
		},
		{
			name: "chain requires chain_uri or outbound_tag",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27003),
				"uuid":         "u-1",
				"inbound_type": "chain",
			},
			wantSub: "chain_uri or outbound_tag is required",
		},
		{
			name: "invalid outbound_tag",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27004),
				"uuid":         "u-1",
				"outbound_tag": "__reserved",
			},
			wantSub: "reserved",
		},
		{
			name: "non-loopback listen rejected",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27005),
				"uuid":         "u-1",
				"outbound_tag": "shared-exit",
				"listen":       "0.0.0.0",
			},
			wantSub: "127.0.0.1",
		},
		{
			name: "non-loopback listen_addr rejected",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27006),
				"uuid":         "u-1",
				"outbound_tag": "shared-exit",
				"listen_addr":  "0.0.0.0",
			},
			wantSub: "127.0.0.1",
		},
		{
			name: "missing outbound returns ErrOutboundNotFound",
			params: map[string]any{
				"protocol":     "vless",
				"port":         uint32(27007),
				"uuid":         "u-1",
				"outbound_tag": "does-not-exist",
			},
			wantErr: contracts.ErrOutboundNotFound,
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.FastAddInbound("bad-"+strings.ReplaceAll(tc.name, " ", "-"), tc.params)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
			}
			port := tc.params["port"].(uint32)
			if allocErr := fm.AllocateSpecificPort(port); allocErr != nil {
				t.Fatalf("port %d leaked on failed FastAddInbound: %v", port, allocErr)
			}
		})
	}

	// Empty inbound_type + valid outbound_tag normalizes to chain and defaults remark from URI fragment.
	if err := c.FastAddInbound("bind-ok", map[string]any{
		"protocol":     "vless",
		"port":         uint32(27010),
		"uuid":         "u-ok",
		"outbound_tag": "shared-exit",
	}); err != nil {
		t.Fatalf("FastAddInbound bind-ok: %v", err)
	}
	inb, err := c.GetInboundConfig("bind-ok")
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	if inb.ListenAddr() != "127.0.0.1" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1", inb.ListenAddr())
	}
	if got := inb.Config().Extensions["outbound_tag"]; got != "shared-exit" {
		t.Fatalf("Extra()[outbound_tag] = %v, want shared-exit", got)
	}
	meta, ok := c.GetInboundMeta("bind-ok")
	if !ok {
		t.Fatal("GetInboundMeta(bind-ok) missing")
	}
	if meta.InboundType != contracts.InboundTypeChain || meta.OutboundTag != "shared-exit" ||
		meta.Remark != "FragExit" || meta.ChainOutboundURI != "socks5://u:p@exit.example.com:1080#FragExit" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	rec, err := c.storeMgr.InboundStore().Get("bind-ok")
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get(bind-ok) = (%+v, %v)", rec, err)
	}
	if rec.OutboundTag != "shared-exit" || rec.ChainOutboundURI != "" || rec.ChainRefJSON != "" {
		t.Fatalf("expected outbound_tag only in inbounds table, got: %+v", rec)
	}

	// BuildListener sets m["proxy"] to __out__:shared-exit.
	listener, err := BuildListener(inb.(*MihomoInbound))
	if err != nil {
		t.Fatalf("BuildListener: %v", err)
	}
	if listener["proxy"] != "__out__:shared-exit" {
		t.Fatalf("listener proxy = %v, want __out__:shared-exit", listener["proxy"])
	}
}

func TestMihomoChainUnification_SharedOutboundUpdateSubAndRemove(t *testing.T) {
	c, um, _ := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	// Outbound initially has empty remark and no URI fragment so inbound remarks stay empty
	// and subscription node name dynamically tracks outbound URI fragment updates.
	origRef := &contracts.ChainRef{ExitNodeID: "node-1", ExitInboundTag: "ex-1", ExitContainer: "mihomo", RelayID: "rel-1"}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      "socks5://u:p@old.example.com:1080",
		ChainRef: origRef,
	}); err != nil {
		t.Fatalf("AddOutbound shared-exit: %v", err)
	}

	for _, tc := range []struct {
		tag  string
		port uint32
	}{
		{"in-a", 15301},
		{"in-b", 15302},
	} {
		if err := c.FastAddInbound(tc.tag, map[string]any{
			"protocol":     "vless",
			"port":         tc.port,
			"uuid":         "u-" + tc.tag,
			"outbound_tag": "shared-exit",
		}); err != nil {
			t.Fatalf("FastAddInbound %s: %v", tc.tag, err)
		}
	}

	// Single proxy emitted, two listeners and two IN-NAME rules pointing at it.
	cfg := srv.latestConfig(t)
	proxies := yamlMapSlice(t, cfg, "proxies")
	if len(proxies) != 1 || proxies[0]["name"] != "__out__:shared-exit" {
		t.Fatalf("expected single shared proxy, got %#v", proxies)
	}
	rules := yamlStringSlice(t, cfg, "rules")
	wantRules := []string{
		"IN-NAME,in-a,__out__:shared-exit",
		"IN-NAME,in-b,__out__:shared-exit",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("rules = %v, want %v", rules, wantRules)
	}

	// Hot-update shared outbound -> config, GetInboundMeta, and subscriptions all reflect new URI/ChainRef/fragment.
	newRef := &contracts.ChainRef{ExitNodeID: "node-2", ExitInboundTag: "ex-2", ExitContainer: "mihomo", RelayID: "rel-2"}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      "socks5://u:newpw@new.example.com:2080#DynamicExit",
		Remark:   "DynamicExit",
		ChainRef: newRef,
	}); err != nil {
		t.Fatalf("UpdateOutbound shared-exit: %v", err)
	}

	cfg = srv.latestConfig(t)
	proxies = yamlMapSlice(t, cfg, "proxies")
	if len(proxies) != 1 || proxies[0]["server"] != "new.example.com" || proxies[0]["port"] != 2080 {
		t.Fatalf("shared proxy not hot-updated: %#v", proxies)
	}

	metaA, ok := c.GetInboundMeta("in-a")
	if !ok {
		t.Fatal("GetInboundMeta(in-a) missing")
	}
	if metaA.ChainOutboundURI != "socks5://u:newpw@new.example.com:2080#DynamicExit" {
		t.Fatalf("dynamic ChainOutboundURI = %q", metaA.ChainOutboundURI)
	}
	if metaA.ChainRef == nil || metaA.ChainRef.ExitNodeID != "node-2" {
		t.Fatalf("dynamic ChainRef = %+v, want ExitNodeID=node-2", metaA.ChainRef)
	}
	// Mutating returned ChainRef must not mutate stored outbound.
	metaA.ChainRef.ExitNodeID = "tampered"
	if metaA2, _ := c.GetInboundMeta("in-a"); metaA2.ChainRef.ExitNodeID != "node-2" {
		t.Fatalf("GetInboundMeta did not clone enriched ChainRef: %+v", metaA2.ChainRef)
	}

	specs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "edge-1",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("expected 2 subscription specs, got %d", len(specs))
	}
	for _, s := range specs {
		if s.NodeName != "DynamicExit" {
			t.Fatalf("spec %s NodeName = %q, want DynamicExit", s.InboundTag, s.NodeName)
		}
		u, parseErr := url.Parse(s.URI)
		if parseErr != nil || u.Fragment != "DynamicExit" {
			t.Fatalf("spec %s URI fragment mismatch: %q (err=%v)", s.InboundTag, s.URI, parseErr)
		}
	}

	// Remove 1st inbound -> outbound and 2nd inbound stay intact.
	if err := c.RemoveInboundConfig("in-a"); err != nil {
		t.Fatalf("RemoveInboundConfig in-a: %v", err)
	}
	if _, ok := c.GetOutbound("shared-exit"); !ok {
		t.Fatal("shared-exit must remain after removing in-a")
	}
	if _, err := c.GetInboundConfig("in-b"); err != nil {
		t.Fatalf("in-b must remain after removing in-a: %v", err)
	}
	cfg = srv.latestConfig(t)
	proxies = yamlMapSlice(t, cfg, "proxies")
	if len(proxies) != 1 || proxies[0]["name"] != "__out__:shared-exit" {
		t.Fatalf("proxies after removing in-a = %#v", proxies)
	}
	rules = yamlStringSlice(t, cfg, "rules")
	wantRules = []string{"IN-NAME,in-b,__out__:shared-exit", "MATCH,DIRECT"}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("rules after removing in-a = %v, want %v", rules, wantRules)
	}
}

func TestMihomoChainUnification_PathBCollisionAndAtomicRollbacks(t *testing.T) {
	c := newTestContainer(t)
	var failPush atomic.Bool
	srv := newCapturingRESTServer(t, func(w http.ResponseWriter, r *http.Request) {
		if failPush.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	// Seed a standalone outbound colliding with chain-edge.
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "chain-edge",
		URI:    "socks5://u:p@existing.example.com:1080",
		Remark: "Existing",
	}); err != nil {
		t.Fatalf("AddOutbound chain-edge: %v", err)
	}

	// Path B push failure rolls back both DB and memory cleanly.
	failPush.Store(true)
	pushesBefore := srv.bodyCount()
	if err := c.FastAddInbound("edge", map[string]any{
		"protocol":  "vless",
		"port":      uint32(15401),
		"uuid":      "u-edge",
		"chain_uri": "socks5://u:p@new.example.com:1080#Edge",
		"chain_ref": &contracts.ChainRef{ExitNodeID: "n-edge"},
	}); err == nil {
		t.Fatal("expected Path B push failure")
	}
	if srv.bodyCount() != pushesBefore+1 {
		t.Fatalf("expected single atomic PUT /configs attempt, got %d -> %d", pushesBefore, srv.bodyCount())
	}
	if _, err := c.GetInboundConfig("edge"); err == nil {
		t.Fatal("edge inbound committed despite push failure")
	}
	if _, ok := c.GetOutbound("chain-edge-2"); ok {
		t.Fatal("chain-edge-2 outbound committed despite push failure")
	}
	if rec, _ := c.storeMgr.InboundStore().Get("edge"); rec != nil {
		t.Fatalf("edge inbound persisted despite push failure: %+v", rec)
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "chain-edge-2"); rec != nil {
		t.Fatalf("chain-edge-2 persisted despite push failure: %+v", rec)
	}

	// Path A push failure must NEVER touch existing chain-edge outbound.
	if err := c.FastAddInbound("bind-fail", map[string]any{
		"protocol":     "vless",
		"port":         uint32(15402),
		"uuid":         "u-bind",
		"outbound_tag": "chain-edge",
	}); err == nil {
		t.Fatal("expected Path A push failure")
	}
	if ob, ok := c.GetOutbound("chain-edge"); !ok || ob.Remark != "Existing" {
		t.Fatalf("Path A rollback touched existing outbound: ok=%v ob=%+v", ok, ob)
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "chain-edge"); rec == nil || rec.Remark != "Existing" {
		t.Fatalf("Path A rollback touched existing outbound in DB: %+v", rec)
	}

	// Path B success resolves collision to chain-edge-2 with managed_by="chain_inbound".
	failPush.Store(false)
	pushesBefore = srv.bodyCount()
	if err := c.FastAddInbound("edge", map[string]any{
		"protocol":  "vless",
		"port":      uint32(15401),
		"uuid":      "u-edge",
		"chain_uri": "socks5://u:p@new.example.com:1080#Edge",
		"chain_ref": &contracts.ChainRef{ExitNodeID: "n-edge", RelayID: "r-edge"},
	}); err != nil {
		t.Fatalf("FastAddInbound edge: %v", err)
	}
	if srv.bodyCount() != pushesBefore+1 {
		t.Fatalf("expected single PUT /configs for Path B create, got %d -> %d", pushesBefore, srv.bodyCount())
	}
	ob2, ok := c.GetOutbound("chain-edge-2")
	if !ok {
		t.Fatal("expected collision-resolved outbound chain-edge-2")
	}
	if ob2.ManagedBy != contracts.OutboundManagedByChainInbound || ob2.ChainRef == nil || ob2.ChainRef.ExitNodeID != "n-edge" {
		t.Fatalf("unexpected chain-edge-2 outbound: %+v", ob2)
	}
	inbRec, err := c.storeMgr.InboundStore().Get("edge")
	if err != nil || inbRec == nil {
		t.Fatalf("InboundStore.Get(edge): rec=%+v err=%v", inbRec, err)
	}
	if inbRec.OutboundTag != "chain-edge-2" || inbRec.ChainOutboundURI != "" || inbRec.ChainRefJSON != "" {
		t.Fatalf("unexpected edge inbound record: %+v", inbRec)
	}

	// Store failure on inbounds table rolls back auto-created Path B outbound and leaves existing outbound untouched.
	if _, err := c.storeMgr.DB().DB().Exec("DROP TABLE inbounds"); err != nil {
		t.Fatalf("DROP TABLE inbounds: %v", err)
	}
	if err := c.FastAddInbound("db-fail-b", map[string]any{
		"protocol":  "vless",
		"port":      uint32(15403),
		"uuid":      "u-dbf",
		"chain_uri": "socks5://u:p@dbf.example.com:1080#DBF",
	}); err == nil {
		t.Fatal("expected Path B store failure")
	}
	if _, ok := c.GetOutbound("chain-db-fail-b"); ok {
		t.Fatal("chain-db-fail-b remained in memory after store failure")
	}
	if rec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "chain-db-fail-b"); rec != nil {
		t.Fatalf("chain-db-fail-b remained in outbounds table after inbound persist failure: %+v", rec)
	}

	if err := c.FastAddInbound("db-fail-a", map[string]any{
		"protocol":     "vless",
		"port":         uint32(15404),
		"uuid":         "u-dbf-a",
		"outbound_tag": "chain-edge",
	}); err == nil {
		t.Fatal("expected Path A store failure")
	}
	if ob, ok := c.GetOutbound("chain-edge"); !ok || ob.Remark != "Existing" {
		t.Fatalf("Path A store failure touched existing outbound: ok=%v ob=%+v", ok, ob)
	}
}

func TestMihomoChainUnification_FailClosedBuildAndRestore(t *testing.T) {
	c := newTestContainer(t)

	// BuildConfigWithOutbounds fails closed on missing outbound_tag.
	inb := NewMihomoInbound("orphan-in", contracts.ProtocolTrojan, 15501, MihomoSharedCred{Password: "pw"})
	inb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "missing-ob",
	})
	_, err := BuildConfigWithOutbounds(c.buildBaseConfig(), []*MihomoInbound{inb}, nil)
	if err == nil || !strings.Contains(err.Error(), "orphan-in") || !strings.Contains(err.Error(), "missing-ob") {
		t.Fatalf("expected fail-closed error mentioning orphan-in and missing-ob, got: %v", err)
	}

	// Restore migrates legacy chain inbound and skips inbound with missing outbound_tag (never leaks to direct).
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	legacyInb := NewMihomoInbound("legacy-c", contracts.ProtocolTrojan, 15502, MihomoSharedCred{Password: "pw-l"})
	legacyNative, err := legacyInb.ToNative()
	if err != nil {
		t.Fatalf("ToNative legacy: %v", err)
	}
	orphanNative, err := inb.ToNative()
	if err != nil {
		t.Fatalf("ToNative orphan: %v", err)
	}
	if err := c.storeMgr.InboundStore().Save(&store.InboundRecord{
		Tag:              "legacy-c",
		ContainerType:    string(contracts.ContainerMihomo),
		NativeJSON:       legacyNative,
		InboundType:      "chain",
		ChainOutboundURI: "socks5://u:p@leg.example.com:1080#Legacy",
		ChainRefJSON:     `{"exit_node_id":"n-leg"}`,
	}); err != nil {
		t.Fatalf("Save legacy-c: %v", err)
	}
	if err := c.storeMgr.InboundStore().Save(&store.InboundRecord{
		Tag:           "orphan-in",
		ContainerType: string(contracts.ContainerMihomo),
		NativeJSON:    orphanNative,
		InboundType:   "chain",
		OutboundTag:   "missing-ob",
	}); err != nil {
		t.Fatalf("Save orphan-in: %v", err)
	}

	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := c.GetInboundConfig("orphan-in"); err == nil {
		t.Fatal("orphan-in with missing outbound_tag must be skipped fail-closed on Restore")
	}
	if _, err := c.GetInboundConfig("legacy-c"); err != nil {
		t.Fatalf("legacy-c must be restored after migration: %v", err)
	}
	legRec, _ := c.storeMgr.InboundStore().Get("legacy-c")
	if legRec == nil || legRec.OutboundTag != "chain-legacy-c" || legRec.ChainOutboundURI != "" || legRec.ChainRefJSON != "" {
		t.Fatalf("legacy-c record not migrated cleanly: %+v", legRec)
	}
	obRec, _ := c.storeMgr.OutboundStore().Get(string(contracts.ContainerMihomo), "chain-legacy-c")
	if obRec == nil || obRec.ManagedBy != contracts.OutboundManagedByChainInbound || obRec.URI != "socks5://u:p@leg.example.com:1080#Legacy" {
		t.Fatalf("chain-legacy-c outbound not created by migration: %+v", obRec)
	}

	cfg := srv.latestConfig(t)
	listeners := yamlMapSlice(t, cfg, "listeners")
	if len(listeners) != 1 || listeners[0]["name"] != "legacy-c" || listeners[0]["proxy"] != "__out__:chain-legacy-c" {
		t.Fatalf("restored listeners = %#v", listeners)
	}
	rules := yamlStringSlice(t, cfg, "rules")
	if !reflect.DeepEqual(rules, []string{"IN-NAME,legacy-c,__out__:chain-legacy-c", "MATCH,DIRECT"}) {
		t.Fatalf("restored rules = %v", rules)
	}
	var raw map[string]any
	_ = yaml.Unmarshal(srv.bodies[len(srv.bodies)-1], &raw)
}

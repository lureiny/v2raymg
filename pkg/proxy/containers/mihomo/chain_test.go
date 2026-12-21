package mihomo

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"gopkg.in/yaml.v3"
)

func TestMihomoContainer_OptionalInterfaceCompliance(t *testing.T) {
	c := newTestContainer(t)

	cc, ok := any(c).(container.ChainCapable)
	if !ok {
		t.Fatal("MihomoContainer must implement container.ChainCapable")
	}
	if !cc.SupportsChainOutbound() {
		t.Fatal("MihomoContainer.SupportsChainOutbound() must return true")
	}

	if _, ok := any(c).(container.InboundGroupUpdater); !ok {
		t.Fatal("MihomoContainer must implement container.InboundGroupUpdater")
	}
	if _, ok := any(c).(container.InboundMetaProvider); !ok {
		t.Fatal("MihomoContainer must implement container.InboundMetaProvider")
	}
}

func TestMihomoContainer_ValidateChainURI(t *testing.T) {
	c := newTestContainer(t)

	validURIs := []string{
		"socks5://user:pass@100.64.1.2:1080#TailscaleHome",
		"hy2://alice:secret@home.ddns.example:28443?sni=bing.com&insecure=1&mport=20000-40000#SH-Home",
		"vless://11111111-1111-4111-8111-111111111111@hk.example.com:443?security=reality&pbk=pub1&sid=ab12&sni=www.microsoft.com&encryption=none#VL-Chain",
		"https://u:p@proxy.example.com:8443?sni=proxy.example.com",
	}
	for _, raw := range validURIs {
		if err := c.ValidateChainURI(raw); err != nil {
			t.Errorf("ValidateChainURI(%q) unexpected error: %v", raw, err)
		}
	}

	invalidCases := []struct {
		name    string
		uri     string
		wantSub string
	}{
		{"empty", "", "empty"},
		{"missing scheme", "1.2.3.4:1080", "scheme"},
		{"vless httpupgrade suggests xray", "vless://uuid@host.com:443?security=tls&type=httpupgrade&path=/up", "xray"},
		{"vless xhttp suggests xray", "vless://uuid@host.com:443?security=tls&type=xhttp&path=/xh", "xray"},
		{"vless mlkem768 suggests xray", "vless://uuid@host.com:443?security=tls&encryption=mlkem768x25519plus.native", "xray"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.ValidateChainURI(tc.uri)
			if err == nil {
				t.Fatalf("ValidateChainURI(%q) expected error", tc.uri)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Errorf("error = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestBuildConfig_ChainRoutingYAML(t *testing.T) {
	c := newTestContainer(t)

	direct := NewMihomoInbound("z-direct", contracts.ProtocolVMess, 10001, MihomoSharedCred{UUID: "u-direct"})
	chainB := NewMihomoInbound("b-chain", contracts.ProtocolTrojan, 10002, MihomoSharedCred{Password: "pw-b"})
	chainB.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "hy2://user:pass@home-b.ddns.example:28443?sni=bing.com&insecure=1&mport=20000-30000#HomeB",
	})
	chainA := NewMihomoInbound("a-chain", contracts.ProtocolShadowsocks, 10003, MihomoSharedCred{Password: "MTIzNDU2Nzg5MDEyMzQ1Ng==", Cipher: "2022-blake3-aes-128-gcm"})
	chainA.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://u:p@100.64.0.5:1080#HomeA",
	})

	// Pass out of tag order; output must be sorted deterministically by tag.
	data, err := BuildConfig(c.buildBaseConfig(), []*MihomoInbound{direct, chainB, chainA})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	if cfg["mode"] != "rule" {
		t.Errorf("mode = %v, want rule", cfg["mode"])
	}
	if cfg["ipv6"] != true {
		t.Errorf("ipv6 = %v, want true", cfg["ipv6"])
	}

	// Verify proxies[]
	rawProxies, ok := cfg["proxies"].([]any)
	if !ok || len(rawProxies) != 2 {
		t.Fatalf("proxies = %#v, want 2 entries", cfg["proxies"])
	}
	p0 := rawProxies[0].(map[string]any)
	p1 := rawProxies[1].(map[string]any)
	if p0["name"] != "__chain_out__:a-chain" || p0["type"] != "socks5" || p0["server"] != "100.64.0.5" {
		t.Errorf("proxies[0] mismatch: %#v", p0)
	}
	if p1["name"] != "__chain_out__:b-chain" || p1["type"] != "hysteria2" || p1["ports"] != "20000-30000" {
		t.Errorf("proxies[1] mismatch: %#v", p1)
	}

	// Verify listeners[].proxy
	rawListeners := cfg["listeners"].([]any)
	byName := map[string]map[string]any{}
	for _, entry := range rawListeners {
		m := entry.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if byName["a-chain"]["proxy"] != "__chain_out__:a-chain" {
		t.Errorf("a-chain listener proxy = %v", byName["a-chain"]["proxy"])
	}
	if byName["b-chain"]["proxy"] != "__chain_out__:b-chain" {
		t.Errorf("b-chain listener proxy = %v", byName["b-chain"]["proxy"])
	}
	if _, hasProxy := byName["z-direct"]["proxy"]; hasProxy {
		t.Errorf("direct listener must not set proxy, got %v", byName["z-direct"]["proxy"])
	}

	// Verify rules[] deterministic order before MATCH,DIRECT
	rawRules, _ := cfg["rules"].([]any)
	wantRules := []any{
		"IN-NAME,a-chain,__chain_out__:a-chain",
		"IN-NAME,b-chain,__chain_out__:b-chain",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rawRules, wantRules) {
		t.Errorf("rules = %#v, want %#v", rawRules, wantRules)
	}
}

func TestBuildListener_ChainRejectsNonLoopback(t *testing.T) {
	inb := NewMihomoInbound("bad-chain", contracts.ProtocolVMess, 10001, MihomoSharedCred{UUID: "u"})
	inb.DefaultInbound.SetListenAddr("0.0.0.0")
	inb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://1.2.3.4:1080",
	})

	if _, err := BuildListener(inb); err == nil {
		t.Fatal("BuildListener must reject non-127.0.0.1 chain inbound")
	}
}

func TestFastAddInbound_ChainValidationAndListenLock(t *testing.T) {
	c := newTestContainer(t)

	// Invalid tags rejected
	for _, badTag := range []string{"", "__chain_out__:x", "bad,tag", "bad tag"} {
		if err := c.FastAddInbound(badTag, map[string]any{
			"protocol": "vmess",
			"port":     10001,
			"uuid":     "u",
		}); err == nil {
			t.Errorf("expected tag %q to be rejected", badTag)
		}
	}

	// Mutual consistency checks
	consistencyCases := []struct {
		name   string
		params map[string]any
	}{
		{
			name: "chain requires chain_uri",
			params: map[string]any{
				"protocol":     "vmess",
				"port":         10001,
				"uuid":         "u",
				"inbound_type": "chain",
			},
		},
		{
			name: "direct forbids chain_uri",
			params: map[string]any{
				"protocol":     "vmess",
				"port":         10001,
				"uuid":         "u",
				"inbound_type": "direct",
				"chain_uri":    "socks5://1.2.3.4:1080",
			},
		},
		{
			name: "invalid inbound_type",
			params: map[string]any{
				"protocol":     "vmess",
				"port":         10001,
				"uuid":         "u",
				"inbound_type": "bogus",
			},
		},
		{
			name: "invalid groups",
			params: map[string]any{
				"protocol": "vmess",
				"port":     10001,
				"uuid":     "u",
				"groups":   []string{"ok", "bad,tag"},
			},
		},
		{
			name: "chain rejects non-loopback listen on ProtocolParams path",
			params: map[string]any{
				"protocol":     "vless",
				"port":         10001,
				"uuid":         "u-vless",
				"inbound_type": "chain",
				"chain_uri":    "socks5://1.2.3.4:1080",
				"listen":       "0.0.0.0",
			},
		},
		{
			name: "chain rejects non-loopback listen_addr on ProtocolParams path",
			params: map[string]any{
				"protocol":     "vless",
				"port":         10001,
				"uuid":         "u-vless",
				"inbound_type": "chain",
				"chain_uri":    "socks5://1.2.3.4:1080",
				"listen_addr":  "0.0.0.0",
			},
		},
		{
			name: "chain rejects unsupported backend transport",
			params: map[string]any{
				"protocol":     "vless",
				"port":         10001,
				"uuid":         "u-vless",
				"inbound_type": "chain",
				"chain_uri":    "vless://uuid@host:443?security=tls&type=httpupgrade&path=/up",
			},
		},
	}
	for _, tc := range consistencyCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := c.FastAddInbound("test-in", tc.params); err == nil {
				t.Fatalf("expected FastAddInbound to fail for %s", tc.name)
			}
		})
	}

	// Happy path: empty inbound_type + non-empty chain_uri normalizes to chain,
	// remark falls back to URI #fragment, groups are normalized/sorted/deduped,
	// and listen defaults to 127.0.0.1.
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	if err := c.FastAddInbound("sh-home", map[string]any{
		"protocol":  "vless",
		"port":      10101,
		"uuid":      "u-vless",
		"chain_uri": "hy2://alice:secret@home.example:28443?sni=bing.com#SH-Home",
		"groups":    []string{" vip ", "home-sh", "vip", ""},
		"listen":    "",
	}); err != nil {
		t.Fatalf("FastAddInbound valid chain: %v", err)
	}

	inb, err := c.GetInboundConfig("sh-home")
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	if inb.ListenAddr() != "127.0.0.1" {
		t.Errorf("ListenAddr = %q, want 127.0.0.1", inb.ListenAddr())
	}

	meta, ok := c.GetInboundMeta("sh-home")
	if !ok {
		t.Fatal("GetInboundMeta returned false")
	}
	if meta.InboundType != contracts.InboundTypeChain {
		t.Errorf("InboundType = %q, want chain", meta.InboundType)
	}
	if meta.Remark != "SH-Home" {
		t.Errorf("Remark = %q, want SH-Home", meta.Remark)
	}
	if !reflect.DeepEqual(meta.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("Groups = %v, want [home-sh vip]", meta.Groups)
	}

	// Verify GetInboundMeta returns a cloned Groups slice.
	meta.Groups[0] = "tampered"
	meta2, _ := c.GetInboundMeta("sh-home")
	if !reflect.DeepEqual(meta2.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("GetInboundMeta did not clone Groups: %v", meta2.Groups)
	}
}

func TestFastAddInbound_ChainPushFailure_RollsBackStoreMapAndPort(t *testing.T) {
	c, fm := newClaimingContainer(t, 26000, 26099)
	srv := newCapturingRESTServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"rejected"}`))
	})
	attachRunningREST(c, srv.URL())

	err := c.FastAddInbound("chain-fail", map[string]any{
		"protocol":     "vless",
		"port":         uint32(26050),
		"uuid":         "u-vless",
		"inbound_type": "chain",
		"chain_uri":    "socks5://1.2.3.4:1080#Fail",
		"groups":       []string{"vip"},
	})
	if err == nil {
		t.Fatal("expected REST push failure")
	}

	if _, getErr := c.GetInboundConfig("chain-fail"); getErr == nil {
		t.Error("failed chain inbound must be rolled back from map")
	}
	recs, loadErr := c.storeMgr.InboundStore().Load()
	if loadErr != nil {
		t.Fatalf("InboundStore.Load: %v", loadErr)
	}
	if len(recs) != 0 {
		t.Errorf("failed chain inbound must be rolled back from store, got %+v", recs)
	}
	if allocErr := fm.AllocateSpecificPort(26050); allocErr != nil {
		t.Errorf("port 26050 must be released back to PortClaimer on rollback: %v", allocErr)
	}
}

func TestPersistAndRestore_ChainMetadataAndEmptyInboundTypeDefault(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "persist.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	cfg := MihomoConfig{
		BinaryPath:         "/unused",
		ConfigFilePath:     "/unused",
		DataDir:            t.TempDir(),
		ExternalController: "127.0.0.1:9090",
		ReleaseTag:         "Prerelease-Alpha",
	}
	c1, err := NewMihomoContainer(cfg, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewMihomoContainer c1: %v", err)
	}

	if err := c1.FastAddInbound("chain-sh", map[string]any{
		"protocol":     "vless",
		"port":         10101,
		"uuid":         "u-1",
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@sh.example.com:1080#SH",
		"groups":       []string{"vip", "home-sh"},
		"remark":       "Shanghai-Home",
	}); err != nil {
		t.Fatalf("FastAddInbound chain-sh: %v", err)
	}

	// Verify InboundStore record unified onto outbound_tag and cleared URI/ChainRef.
	rec, err := sm.InboundStore().Get("chain-sh")
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get(chain-sh) = (%+v, %v)", rec, err)
	}
	if rec.InboundType != "chain" || rec.OutboundTag != "chain-sh" ||
		rec.ChainOutboundURI != "" || rec.ChainRefJSON != "" ||
		rec.Remark != "Shanghai-Home" || !reflect.DeepEqual(rec.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("persisted inbound record mismatch: %+v", rec)
	}
	obRec, err := sm.OutboundStore().Get(string(contracts.ContainerMihomo), "chain-sh")
	if err != nil || obRec == nil {
		t.Fatalf("OutboundStore.Get(chain-sh) = (%+v, %v)", obRec, err)
	}
	if obRec.URI != "socks5://u:p@sh.example.com:1080#SH" ||
		obRec.Remark != "Shanghai-Home" ||
		obRec.ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Errorf("persisted outbound record mismatch: %+v", obRec)
	}

	// Also seed a legacy direct record with empty InboundType directly in DB.
	legacyDirect := NewMihomoInbound("legacy-direct", contracts.ProtocolVMess, 10102, MihomoSharedCred{UUID: "u-legacy"})
	native, _ := legacyDirect.ToNative()
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "legacy-direct",
		ContainerType: string(contracts.ContainerMihomo),
		NativeJSON:    native,
		InboundType:   "", // empty should normalize to direct
	}); err != nil {
		t.Fatalf("Save legacy-direct: %v", err)
	}

	// Seed a corrupt chain record; Restore should skip it without failing healthy records.
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:              "corrupt-chain",
		ContainerType:    string(contracts.ContainerMihomo),
		NativeJSON:       native, // valid native JSON, but bad tag/chain URI
		InboundType:      "chain",
		ChainOutboundURI: "not-a-valid-uri",
	}); err != nil {
		t.Fatalf("Save corrupt-chain: %v", err)
	}

	// Restore into a fresh container instance.
	c2, err := NewMihomoContainer(cfg, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewMihomoContainer c2: %v", err)
	}
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c2, srv.URL())

	if err := c2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if _, ok := c2.GetInboundMeta("corrupt-chain"); ok {
		t.Error("corrupt-chain should have been skipped during restore")
	}

	chainMeta, ok := c2.GetInboundMeta("chain-sh")
	if !ok {
		t.Fatal("chain-sh missing after restore")
	}
	if chainMeta.InboundType != contracts.InboundTypeChain ||
		chainMeta.OutboundTag != "chain-sh" ||
		chainMeta.ChainOutboundURI != "socks5://u:p@sh.example.com:1080#SH" ||
		chainMeta.Remark != "Shanghai-Home" ||
		!reflect.DeepEqual(chainMeta.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("restored chain meta mismatch: %+v", chainMeta)
	}

	directMeta, ok := c2.GetInboundMeta("legacy-direct")
	if !ok {
		t.Fatal("legacy-direct missing after restore")
	}
	if directMeta.InboundType != contracts.InboundTypeDirect {
		t.Errorf("legacy-direct InboundType = %q, want direct", directMeta.InboundType)
	}

	// Verify restored YAML pushed to mihomo has proxies + listener.proxy + IN-NAME rule.
	srv.mu.Lock()
	lastYAML := srv.bodies[len(srv.bodies)-1]
	srv.mu.Unlock()
	var parsed map[string]any
	if err := yaml.Unmarshal(lastYAML, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if parsed["mode"] != "rule" || parsed["ipv6"] != true {
		t.Errorf("mode/ipv6 = %v/%v, want rule/true", parsed["mode"], parsed["ipv6"])
	}
	proxies, _ := parsed["proxies"].([]any)
	if len(proxies) != 1 || proxies[0].(map[string]any)["name"] != "__out__:chain-sh" {
		t.Errorf("restored proxies = %#v", proxies)
	}
	rules, _ := parsed["rules"].([]any)
	wantRules := []any{"IN-NAME,chain-sh,__out__:chain-sh", "MATCH,DIRECT"}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Errorf("restored rules = %#v, want %#v", rules, wantRules)
	}
}

func TestGroupIsolation_UserEventAdd_And_SetInboundGroups(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	// Node default groups include "vip", "basic", "extra".
	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"vip", "basic", "extra"}})

	// One public direct inbound (groups=[] inherits node.groups) and one private chain inbound with groups=["vip"].
	if err := c.FastAddInbound("direct-pub", map[string]any{
		"protocol": "vmess",
		"port":     10201,
		"uuid":     "u-pub",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-pub: %v", err)
	}
	if err := c.FastAddInbound("chain-vip", map[string]any{
		"protocol":     "vless",
		"port":         10202,
		"uuid":         "u-vip",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#HomeVIP",
		"groups":       []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound chain-vip: %v", err)
	}

	// Users (unified user.group governs node default and inbound override):
	// - alice: group="basic" -> allowed on direct-pub (node.groups), denied on chain-vip (groups=["vip"])
	// - bob:   group="other" -> denied on BOTH inbounds
	// - carol: group="vip"   -> allowed on BOTH inbounds
	// - dave:  group="extra" -> allowed on direct-pub (node.groups), initially denied on chain-vip
	for _, req := range []usermanager.AddUserRequest{
		{Username: "alice", Password: "pw", Group: "basic"},
		{Username: "bob", Password: "pw", Group: "other"},
		{Username: "carol", Password: "pw", Group: "vip"},
		{Username: "dave", Password: "pw", Group: "extra"},
	} {
		if err := um.AddUser(req); err != nil {
			t.Fatalf("AddUser(%s): %v", req.Username, err)
		}
		u := um.GetUserIncludingDeleting(req.Username)
		c.handleUserEvent(usermanager.UserEvent{
			Type:     usermanager.UserEventAdd,
			Username: req.Username,
			User:     u.Clone(),
		})
	}

	// Verify initial forward rule isolation from UserEventAdd.
	assertRule := func(tag, user string, want bool) {
		t.Helper()
		rule := fwdMgr.GetRule("mihomo:" + tag + ":" + user)
		if want && rule == nil {
			t.Errorf("expected forward rule for (%s, %s)", tag, user)
		}
		if !want && rule != nil {
			t.Errorf("unexpected forward rule for (%s, %s): %+v", tag, user, rule)
		}
	}

	assertRule("direct-pub", "alice", true)
	assertRule("chain-vip", "alice", false)
	assertRule("direct-pub", "bob", false) // UserEventAdd must NOT allocate for unauthorized user.
	assertRule("chain-vip", "bob", false)
	assertRule("direct-pub", "carol", true)
	assertRule("chain-vip", "carol", true)
	assertRule("direct-pub", "dave", true)
	assertRule("chain-vip", "dave", false)

	// SetInboundGroups must NOT push REST config / reload mihomo.
	restCountBefore := srv.bodyCount()

	// Grant "extra" on chain-vip -> dave immediately gets forward port, alice still denied, carol preserved.
	if err := c.SetInboundGroups("chain-vip", []string{"vip", "extra", "vip"}); err != nil {
		t.Fatalf("SetInboundGroups add extra: %v", err)
	}
	if srv.bodyCount() != restCountBefore {
		t.Errorf("SetInboundGroups must NOT trigger REST PUT /configs (count %d -> %d)", restCountBefore, srv.bodyCount())
	}
	assertRule("chain-vip", "dave", true)
	assertRule("chain-vip", "carol", true)
	assertRule("chain-vip", "alice", false)
	assertRule("chain-vip", "bob", false)

	// Restrict to ["other-only"] -> carol and dave immediately revoked.
	if err := c.SetInboundGroups("chain-vip", []string{"other-only"}); err != nil {
		t.Fatalf("SetInboundGroups restrict: %v", err)
	}
	if srv.bodyCount() != restCountBefore {
		t.Errorf("SetInboundGroups must NOT trigger REST PUT /configs")
	}
	assertRule("chain-vip", "carol", false)
	assertRule("chain-vip", "dave", false)

	// Clear groups -> all users in node.groups (alice, carol, dave) get ports; bob remains denied.
	if err := c.SetInboundGroups("chain-vip", []string{}); err != nil {
		t.Fatalf("SetInboundGroups clear: %v", err)
	}
	assertRule("chain-vip", "alice", true)
	assertRule("chain-vip", "carol", true)
	assertRule("chain-vip", "dave", true)
	assertRule("chain-vip", "bob", false)

	// Verify DB persistence of updated groups.
	rec, err := c.storeMgr.InboundStore().Get("chain-vip")
	if err != nil {
		t.Fatalf("InboundStore.Get: %v", err)
	}
	if len(rec.Groups) != 0 {
		t.Errorf("persisted Groups = %v, want empty", rec.Groups)
	}

	// Verify SetInboundGroups error paths: missing tag, invalid group, store rollback.
	if err := c.SetInboundGroups("missing", []string{"vip"}); err == nil {
		t.Error("expected error for missing inbound tag")
	}
	if err := c.SetInboundGroups("chain-vip", []string{"bad,tag"}); err == nil {
		t.Error("expected error for invalid group")
	}

	// Seed a baseline group, test UserEventUpdate group grant/revoke, then test store rollback.
	if err := c.SetInboundGroups("chain-vip", []string{"vip"}); err != nil {
		t.Fatalf("SetInboundGroups baseline: %v", err)
	}
	assertRule("chain-vip", "alice", false)
	if err := um.SetUserGroup("alice", "vip"); err != nil {
		t.Fatalf("SetUserGroup grant alice: %v", err)
	}
	c.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "alice",
		User:     um.GetUserIncludingDeleting("alice").Clone(),
	})
	assertRule("chain-vip", "alice", true)

	if err := um.SetUserGroup("alice", "basic"); err != nil {
		t.Fatalf("SetUserGroup revoke alice: %v", err)
	}
	c.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "alice",
		User:     um.GetUserIncludingDeleting("alice").Clone(),
	})
	assertRule("chain-vip", "alice", false)

	_ = c.storeMgr.Close()
	if err := c.SetInboundGroups("chain-vip", []string{"rolled-back"}); err == nil {
		t.Error("expected error when store is closed")
	}
	meta, _ := c.GetInboundMeta("chain-vip")
	if !reflect.DeepEqual(meta.Groups, []string{"vip"}) {
		t.Errorf("Groups not rolled back on store failure: got %v, want [vip]", meta.Groups)
	}
}

func TestReconcileUsers_EnforcesInboundGroupsAndRemovesUnauthorized(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"vip", "basic"}})

	if err := c.FastAddInbound("chain-vip", map[string]any{
		"protocol":     "vmess",
		"port":         10301,
		"uuid":         "u-vip",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#VIP",
		"groups":       []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	_ = um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw", Group: "basic"})
	_ = um.AddUser(usermanager.AddUserRequest{Username: "carol", Password: "pw", Group: "vip"})

	// Simulate stale/leaked tracking for alice (in node.groups, but denied by inbound groups=["vip"]).
	inb, _ := c.GetInboundConfig("chain-vip")
	mi := inb.(*MihomoInbound)
	if _, err := mi.AddUser("alice", nil); err != nil {
		t.Fatalf("seed alice: %v", err)
	}

	c.reconcileUsers()

	if mi.hasAddedUser("alice") || fwdMgr.GetRule("mihomo:chain-vip:alice") != nil {
		t.Error("reconcileUsers must remove unauthorized user alice")
	}
	if !mi.hasAddedUser("carol") || fwdMgr.GetRule("mihomo:chain-vip:carol") == nil {
		t.Error("reconcileUsers must add authorized user carol")
	}
}

func TestGetUserSubscriptions_IsolationAndNodeNaming(t *testing.T) {
	c, um, _ := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"vip", "basic"}})

	// 1. Direct without remark (legacy naming preserved)
	if err := c.FastAddInbound("direct-plain", map[string]any{
		"protocol": "trojan",
		"port":     10401,
		"password": "pw1",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-plain: %v", err)
	}
	// 2. Direct with remark
	if err := c.FastAddInbound("direct-remark", map[string]any{
		"protocol": "trojan",
		"port":     10402,
		"password": "pw2",
		"remark":   "DirectVIP",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-remark: %v", err)
	}
	// 3. Chain with remark from URI fragment (plus groups)
	if err := c.FastAddInbound("chain-remark", map[string]any{
		"protocol":     "vless",
		"port":         10403,
		"uuid":         "u-3",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#SH-Home",
		"groups":       []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound chain-remark: %v", err)
	}
	// 4. Chain without remark -> falls back to inbound tag suffix
	if err := c.FastAddInbound("chain-notag-remark", map[string]any{
		"protocol":     "vless",
		"port":         10404,
		"uuid":         "u-4",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.3:1080",
		"groups":       []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound chain-notag-remark: %v", err)
	}

	_ = um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw", Group: "basic"})
	_ = um.AddUser(usermanager.AddUserRequest{Username: "bob", Password: "pw", Group: "other"})
	_ = um.AddUser(usermanager.AddUserRequest{Username: "carol", Password: "pw", Group: "vip"})

	for _, name := range []string{"alice", "bob", "carol"} {
		u := um.GetUserIncludingDeleting(name)
		c.handleUserEvent(usermanager.UserEvent{Type: usermanager.UserEventAdd, Username: name, User: u.Clone()})
	}

	// Pass sparse UserSpec{Username: ...} (like RPC GetSub does) to verify
	// GetUserSubscriptions consults UserManager.CanUserAccessInboundByUsername.
	bobSpecs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "bob"},
		Host:     "edge.example.com",
		NodeName: "hk-01",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(bob): %v", err)
	}
	if len(bobSpecs) != 0 {
		t.Errorf("bob (unauthorized group) must receive 0 specs, got %d", len(bobSpecs))
	}

	aliceSpecs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "alice"},
		Host:     "edge.example.com",
		NodeName: "hk-01",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(alice): %v", err)
	}
	if len(aliceSpecs) != 2 {
		t.Fatalf("alice must receive 2 direct specs only, got %d", len(aliceSpecs))
	}

	carolSpecs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "carol"},
		Host:     "edge.example.com",
		NodeName: "hk-01",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(carol): %v", err)
	}
	if len(carolSpecs) != 4 {
		t.Fatalf("carol must receive 4 specs, got %d", len(carolSpecs))
	}

	gotNames := map[string]string{}
	for _, s := range carolSpecs {
		gotNames[s.InboundTag] = s.NodeName
		u, parseErr := url.Parse(s.URI)
		if parseErr != nil {
			t.Fatalf("parse URI for %s: %v", s.InboundTag, parseErr)
		}
		if u.Fragment != s.NodeName {
			t.Errorf("URI fragment = %q, want %q", u.Fragment, s.NodeName)
		}
	}
	wantNames := map[string]string{
		"direct-plain":       "hk-01",
		"direct-remark":      "hk-01-DirectVIP",
		"chain-remark":       "SH-Home",
		"chain-notag-remark": "chain-notag-remark",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Errorf("NodeNames with prefix = %v, want %v", gotNames, wantNames)
	}

	// Empty req.NodeName case
	carolNoNode, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
		User: contracts.UserSpec{Username: "carol"},
		Host: "edge.example.com",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(carol, empty NodeName): %v", err)
	}
	gotNoNode := map[string]string{}
	for _, s := range carolNoNode {
		gotNoNode[s.InboundTag] = s.NodeName
	}
	wantNoNode := map[string]string{
		"direct-plain":       "direct-plain",
		"direct-remark":      "DirectVIP",
		"chain-remark":       "SH-Home",
		"chain-notag-remark": "chain-notag-remark",
	}
	if !reflect.DeepEqual(gotNoNode, wantNoNode) {
		t.Errorf("NodeNames without prefix = %v, want %v", gotNoNode, wantNoNode)
	}
}

func TestSetInboundGroups_ConcurrentAccessSafe(t *testing.T) {
	c, um, _ := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	if err := c.FastAddInbound("chain-conc", map[string]any{
		"protocol":     "vless",
		"port":         10501,
		"uuid":         "u-conc",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#Conc",
		"groups":       []string{"t1"},
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	_ = um.AddUser(usermanager.AddUserRequest{Username: "u1", Password: "pw", Group: "t1"})
	_ = um.AddUser(usermanager.AddUserRequest{Username: "u2", Password: "pw", Group: "t2"})

	var wg sync.WaitGroup
	tagSets := [][]string{{"t1"}, {"t2"}, {"t1", "t2"}, nil}
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				_ = c.SetInboundGroups("chain-conc", tagSets[(id+i)%len(tagSets)])
				meta, ok := c.GetInboundMeta("chain-conc")
				if !ok || meta.InboundType != contracts.InboundTypeChain {
					t.Errorf("unexpected meta during concurrent read: %+v, ok=%v", meta, ok)
				}
				_ = slices.Clone(meta.Groups)
				_, _ = c.GetUserSubscriptions(contracts.SubscriptionRequest{
					User: contracts.UserSpec{Username: "u1"},
					Host: "edge.example.com",
				})
				c.reconcileUsers()
			}
		}(g)
	}
	wg.Wait()
}

func TestRestore_PreservesAddedUsersForRevocationAndReleasesDropped(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"vip", "basic"}})

	if err := c.FastAddInbound("in-keep", map[string]any{
		"protocol":     "vmess",
		"port":         10601,
		"uuid":         "u-keep",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#Keep",
		"groups":       []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound in-keep: %v", err)
	}
	if err := c.FastAddInbound("in-drop", map[string]any{
		"protocol": "vmess",
		"port":     10602,
		"uuid":     "u-drop",
	}); err != nil {
		t.Fatalf("FastAddInbound in-drop: %v", err)
	}

	for _, req := range []usermanager.AddUserRequest{
		{Username: "alice", Password: "pw", Group: "vip"},
		{Username: "carol", Password: "pw", Group: "vip"},
	} {
		if err := um.AddUser(req); err != nil {
			t.Fatalf("AddUser(%s): %v", req.Username, err)
		}
	}
	c.reconcileUsers()

	if fwdMgr.GetRule("mihomo:in-keep:alice") == nil || fwdMgr.GetRule("mihomo:in-keep:carol") == nil {
		t.Fatal("expected initial rules on in-keep")
	}
	if fwdMgr.GetRule("mihomo:in-drop:alice") == nil || fwdMgr.GetRule("mihomo:in-drop:carol") == nil {
		t.Fatal("expected initial rules on in-drop")
	}

	// Move alice to "basic" without firing handleUserEvent, and remove in-drop from store
	// to simulate restart/reload against updated store state.
	if err := um.SetUserGroup("alice", "basic"); err != nil {
		t.Fatalf("SetUserGroup: %v", err)
	}
	if err := c.storeMgr.InboundStore().Delete("in-drop"); err != nil {
		t.Fatalf("Delete in-drop: %v", err)
	}

	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Dropped inbound's forward rules must be released.
	if fwdMgr.GetRule("mihomo:in-drop:alice") != nil || fwdMgr.GetRule("mihomo:in-drop:carol") != nil {
		t.Fatal("dropped inbound forward rules must be released on Restore")
	}
	// Preserved addedUsers snapshot on in-keep enables reconcileUsers to revoke alice!
	if fwdMgr.GetRule("mihomo:in-keep:alice") != nil {
		t.Fatal("revoked user alice must have forward rule removed after Restore")
	}
	if fwdMgr.GetRule("mihomo:in-keep:carol") == nil {
		t.Fatal("authorized user carol must retain forward rule after Restore")
	}
}

func TestHandleUserEvent_ExpireRevokesRule(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	if err := c.FastAddInbound("exp-in", map[string]any{
		"protocol": "vmess",
		"port":     10610,
		"uuid":     "u-exp",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	c.reconcileUsers()
	if fwdMgr.GetRule("mihomo:exp-in:alice") == nil {
		t.Fatal("expected initial rule")
	}

	c.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventExpire,
		Username: "alice",
	})
	if fwdMgr.GetRule("mihomo:exp-in:alice") != nil {
		t.Fatal("UserEventExpire must immediately revoke forward rule")
	}
}

func TestMihomoInbound_AddUserAfterRemoveDoesNotLeakRule(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	if err := c.FastAddInbound("ephemeral-in", map[string]any{
		"protocol": "vmess",
		"port":     10620,
		"uuid":     "u-eph",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	rawInb, err := c.GetInboundConfig("ephemeral-in")
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	inb := rawInb.(*MihomoInbound)

	if err := c.RemoveInboundConfig("ephemeral-in"); err != nil {
		t.Fatalf("RemoveInboundConfig: %v", err)
	}
	if fwdMgr.GetRule("mihomo:ephemeral-in:alice") != nil {
		t.Fatal("expected rule removed after RemoveInboundConfig")
	}

	// Stale pointer captured before RemoveInboundConfig must not leak an orphan forward rule.
	port, err := inb.AddUser("alice", nil)
	if err != nil {
		t.Fatalf("AddUser on removed inbound returned error: %v", err)
	}
	if port != 0 {
		t.Fatalf("expected port 0 on removed inbound, got %d", port)
	}
	if fwdMgr.GetRule("mihomo:ephemeral-in:alice") != nil {
		t.Fatal("AddUser on removed inbound leaked orphan forward rule")
	}
}

func TestInboundGroupsOverrideNodeGroups(t *testing.T) {
	c, um, fwdMgr := newTestContainerWithUserMgr(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"default"}})

	if err := c.FastAddInbound("direct-def", map[string]any{
		"protocol": "vmess",
		"port":     10701,
		"uuid":     "u-def",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-def: %v", err)
	}
	if err := c.FastAddInbound("chain-spec", map[string]any{
		"protocol":     "vless",
		"port":         10702,
		"uuid":         "u-spec",
		"inbound_type": "chain",
		"chain_uri":    "socks5://100.64.0.2:1080#Special",
		"groups":       []string{"special"},
	}); err != nil {
		t.Fatalf("FastAddInbound chain-spec: %v", err)
	}

	for _, req := range []usermanager.AddUserRequest{
		{Username: "u_def", Password: "pw", Group: "default"},
		{Username: "u_spec", Password: "pw", Group: "special"},
		{Username: "u_other", Password: "pw", Group: "other"},
	} {
		if err := um.AddUser(req); err != nil {
			t.Fatalf("AddUser(%s): %v", req.Username, err)
		}
		u := um.GetUserIncludingDeleting(req.Username)
		c.handleUserEvent(usermanager.UserEvent{
			Type:     usermanager.UserEventAdd,
			Username: req.Username,
			User:     u.Clone(),
		})
	}

	// Add u_spec_reconcile without firing handleUserEvent to verify reconcileUsers uses ListAllUsers().
	if err := um.AddUser(usermanager.AddUserRequest{Username: "u_spec_reconcile", Password: "pw", Group: "special"}); err != nil {
		t.Fatalf("AddUser u_spec_reconcile: %v", err)
	}
	c.reconcileUsers()

	assertRule := func(tag, user string, want bool) {
		t.Helper()
		rule := fwdMgr.GetRule("mihomo:" + tag + ":" + user)
		if want && rule == nil {
			t.Errorf("expected forward rule for (%s, %s)", tag, user)
		}
		if !want && rule != nil {
			t.Errorf("unexpected forward rule for (%s, %s): %+v", tag, user, rule)
		}
	}

	assertRule("direct-def", "u_def", true)
	assertRule("chain-spec", "u_def", false)
	assertRule("direct-def", "u_spec", false)
	assertRule("chain-spec", "u_spec", true)
	assertRule("direct-def", "u_spec_reconcile", false)
	assertRule("chain-spec", "u_spec_reconcile", true)
	assertRule("direct-def", "u_other", false)
	assertRule("chain-spec", "u_other", false)

	// Subscription isolation: u_spec gets ONLY chain-spec; u_def gets ONLY direct-def.
	subTags := func(uname string) []string {
		t.Helper()
		specs, err := c.GetUserSubscriptions(contracts.SubscriptionRequest{
			User:     contracts.UserSpec{Username: uname},
			Host:     "edge.example.com",
			NodeName: "hk-01",
		})
		if err != nil {
			t.Fatalf("GetUserSubscriptions(%s): %v", uname, err)
		}
		tags := make([]string, 0, len(specs))
		for _, s := range specs {
			tags = append(tags, s.InboundTag)
		}
		return tags
	}

	if got := subTags("u_spec"); !reflect.DeepEqual(got, []string{"chain-spec"}) {
		t.Fatalf("u_spec subscription tags = %v, want [chain-spec]", got)
	}
	if got := subTags("u_def"); !reflect.DeepEqual(got, []string{"direct-def"}) {
		t.Fatalf("u_def subscription tags = %v, want [direct-def]", got)
	}
	if got := subTags("u_other"); len(got) != 0 {
		t.Fatalf("u_other subscription tags = %v, want empty", got)
	}

	// Dynamic SetInboundGroups: clear override -> inherits node.groups=["default"].
	if err := c.SetInboundGroups("chain-spec", nil); err != nil {
		t.Fatalf("SetInboundGroups clear: %v", err)
	}
	assertRule("chain-spec", "u_spec", false)
	assertRule("chain-spec", "u_spec_reconcile", false)
	assertRule("chain-spec", "u_def", true)
	if got := subTags("u_spec"); len(got) != 0 {
		t.Fatalf("u_spec subscription tags after clear = %v, want empty", got)
	}

	// Re-apply ["special"] override.
	if err := c.SetInboundGroups("chain-spec", []string{"special"}); err != nil {
		t.Fatalf("SetInboundGroups [special]: %v", err)
	}
	assertRule("chain-spec", "u_spec", true)
	assertRule("chain-spec", "u_def", false)

	// Dynamic SetUserGroup + UserEventUpdate.
	if err := um.SetUserGroup("u_other", "special"); err != nil {
		t.Fatalf("SetUserGroup u_other->special: %v", err)
	}
	c.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_other",
		User:     um.GetUserIncludingDeleting("u_other").Clone(),
	})
	assertRule("direct-def", "u_other", false)
	assertRule("chain-spec", "u_other", true)
	if got := subTags("u_other"); !reflect.DeepEqual(got, []string{"chain-spec"}) {
		t.Fatalf("u_other subscription tags after SetUserGroup = %v, want [chain-spec]", got)
	}

	if err := um.SetUserGroup("u_other", "other"); err != nil {
		t.Fatalf("SetUserGroup u_other->other: %v", err)
	}
	c.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventUpdate,
		Username: "u_other",
		User:     um.GetUserIncludingDeleting("u_other").Clone(),
	})
	assertRule("chain-spec", "u_other", false)

	// Dynamic SetNodeGroups: adding "special" grants direct-def to u_spec.
	if err := um.SetNodeGroups([]string{"default", "special"}); err != nil {
		t.Fatalf("SetNodeGroups add special: %v", err)
	}
	c.reconcileUsers()
	assertRule("direct-def", "u_spec", true)

	// Strict empty node.groups: groups=[] fails closed while groups=["special"] still allows u_spec.
	if err := um.SetNodeGroups([]string{}); err != nil {
		t.Fatalf("SetNodeGroups empty: %v", err)
	}
	c.reconcileUsers()
	assertRule("direct-def", "u_def", false)
	assertRule("direct-def", "u_spec", false)
	assertRule("chain-spec", "u_spec", true)
	assertRule("chain-spec", "u_spec_reconcile", true)
	if got := subTags("u_def"); len(got) != 0 {
		t.Fatalf("u_def subscription tags under empty node.groups = %v, want empty", got)
	}
	if got := subTags("u_spec"); !reflect.DeepEqual(got, []string{"chain-spec"}) {
		t.Fatalf("u_spec subscription tags under empty node.groups = %v, want [chain-spec]", got)
	}
}

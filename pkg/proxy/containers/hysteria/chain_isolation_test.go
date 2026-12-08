package hysteria

import (
	"context"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

type memNodeGroupsStore struct {
	mu     sync.Mutex
	groups []string
}

func (s *memNodeGroupsStore) List() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.groups))
	copy(out, s.groups)
	return out, nil
}

func (s *memNodeGroupsStore) Set(groups []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups = make([]string, len(groups))
	copy(s.groups, groups)
	return nil
}

func newIsolationTestDeps(t *testing.T, groups []string) (*store.StoreManager, *forward.DefaultForwardManager, *usermanager.UserManager) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	fm, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 24000,
		MaxPort: 24999,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })

	um, err := usermanager.NewUserManagerWithStore(fm, sm, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	if len(groups) > 0 {
		um.EnableClusterSync("default", &memNodeGroupsStore{groups: groups})
	}
	return sm, fm, um
}

func waitRuleState(t *testing.T, fm forward.ForwardManager, key string, wantPresent bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		present := fm.GetRule(key) != nil
		if present == wantPresent {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("rule %q presence = %v, want %v", key, !wantPresent, wantPresent)
}

func TestHysteria_ChainCapable(t *testing.T) {
	hc, err := NewHysteriaContainer(HysteriaConfig{Listen: "127.0.0.1", Port: 9443})
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	var c container.Container = hc
	cc, ok := c.(container.ChainCapable)
	if !ok {
		t.Fatal("HysteriaContainer must implement container.ChainCapable")
	}
	if cc.SupportsChainOutbound() {
		t.Fatal("SupportsChainOutbound() = true, want false")
	}
	err = cc.ValidateChainURI("socks5://1.2.3.4:1080")
	if err == nil {
		t.Fatal("ValidateChainURI should return error")
	}
	if !strings.Contains(err.Error(), "Mode A") || !strings.Contains(err.Error(), "mihomo") {
		t.Fatalf("unexpected ValidateChainURI error: %v", err)
	}
}

func TestHysteria_FastAddInbound_RejectsChainAndPersistsMeta(t *testing.T) {
	sm, _, _ := newIsolationTestDeps(t, nil)
	hc, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	// Reject chain requests across tag/param variants.
	for _, tc := range []struct {
		name   string
		tag    string
		params map[string]any
	}{
		{
			name:   "chain inbound_type on default tag",
			tag:    defaultInboundTag,
			params: map[string]any{"inbound_type": "chain", "chain_uri": "socks5://1.2.3.4:1080"},
		},
		{
			name:   "chain inbound_type on custom tag",
			tag:    "custom-chain",
			params: map[string]any{"inbound_type": "chain", "chain_uri": "socks5://1.2.3.4:1080"},
		},
		{
			name:   "direct inbound_type with non-empty chain_uri",
			tag:    defaultInboundTag,
			params: map[string]any{"inbound_type": "direct", "chain_uri": "socks5://1.2.3.4:1080"},
		},
		{
			name:   "empty inbound_type with non-empty chain_uri",
			tag:    defaultInboundTag,
			params: map[string]any{"chain_uri": "hy2://pass@1.2.3.4:443"},
		},
		{
			name:   "invalid inbound_type",
			tag:    defaultInboundTag,
			params: map[string]any{"inbound_type": "unknown"},
		},
		{
			name:   "invalid groups",
			tag:    defaultInboundTag,
			params: map[string]any{"groups": []string{"bad tag!"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := hc.FastAddInbound(tc.tag, tc.params); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Valid direct FastAddInbound with groups and remark.
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"inbound_type": "direct",
		"groups":       []string{" vip ", "home-sh", "vip", ""},
		"remark":       "  HK Hy2  ",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	var mp container.InboundMetaProvider = hc
	meta, ok := mp.GetInboundMeta(defaultInboundTag)
	if !ok {
		t.Fatal("GetInboundMeta returned false")
	}
	if meta.InboundType != contracts.InboundTypeDirect {
		t.Errorf("InboundType = %q, want direct", meta.InboundType)
	}
	if !reflect.DeepEqual(meta.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("Groups = %v, want [home-sh vip]", meta.Groups)
	}
	if meta.Remark != "HK Hy2" {
		t.Errorf("Remark = %q, want HK Hy2", meta.Remark)
	}

	// Mutating returned slice must not affect internal state.
	meta.Groups[0] = "tampered"
	meta2, _ := mp.GetInboundMeta(defaultInboundTag)
	if !reflect.DeepEqual(meta2.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("internal Groups mutated: %v", meta2.Groups)
	}

	// Verify DB persistence.
	rec, err := sm.InboundStore().Get(defaultInboundTag)
	if err != nil {
		t.Fatalf("InboundStore.Get: %v", err)
	}
	if rec == nil {
		t.Fatal("expected persisted record")
	}
	if rec.InboundType != "direct" || rec.Remark != "HK Hy2" || !reflect.DeepEqual(rec.Groups, []string{"home-sh", "vip"}) {
		t.Errorf("unexpected persisted record: %+v", rec)
	}

	// Missing tag returns false.
	if _, ok := mp.GetInboundMeta("other"); ok {
		t.Error("GetInboundMeta(other) should return false")
	}

	// Disabled inbound hides meta and rejects SetInboundGroups.
	if err := hc.RemoveInboundConfig(defaultInboundTag); err != nil {
		t.Fatalf("RemoveInboundConfig: %v", err)
	}
	if _, ok := mp.GetInboundMeta(defaultInboundTag); ok {
		t.Error("GetInboundMeta should return false when disabled")
	}
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"vip"}); err == nil {
		t.Error("SetInboundGroups should fail when disabled")
	}
}

func TestHysteria_UserEventAddAndGroupIsolation(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	sm, fm, um := newIsolationTestDeps(t, []string{"vip", "basic"})

	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"groups": []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	if err := hc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = hc.Stop() }()
	waitPidAlive(t, pidFile, 5*time.Second)

	// 1. Bob: group="other" (neither in node.groups nor inbound groups) -> MUST BE REJECTED on UserEventAdd!
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "bob",
		Password: "pw",
		Group:    "other",
	}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}

	// 2. Alice: group="basic" (in node.groups, denied by inbound groups=["vip"] override) -> MUST BE REJECTED!
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pw",
		Group:    "basic",
	}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}

	// 3. Carol: group="vip" (matches inbound groups=["vip"]) -> MUST BE ALLOCATED on UserEventAdd!
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "carol",
		Password: "pw",
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser carol: %v", err)
	}

	carolKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":carol"
	aliceKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":alice"
	bobKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":bob"

	waitRuleState(t, fm, carolKey, true)
	// Give event loop time to process bob/alice if any leak existed, then verify zero ports.
	time.Sleep(80 * time.Millisecond)
	if fm.GetRule(bobKey) != nil {
		t.Fatalf("bob (unauthorized group) leaked forward rule on UserEventAdd")
	}
	if fm.GetRule(aliceKey) != nil {
		t.Fatalf("alice (denied by inbound groups override) leaked forward rule on UserEventAdd")
	}

	// Dynamic UserEventUpdate: move alice to "vip" -> rule allocated; move carol to "basic" -> rule released.
	if err := um.SetUserGroup("alice", "vip"); err != nil {
		t.Fatalf("SetUserGroup alice: %v", err)
	}
	waitRuleState(t, fm, aliceKey, true)

	if err := um.SetUserGroup("carol", "basic"); err != nil {
		t.Fatalf("SetUserGroup carol: %v", err)
	}
	waitRuleState(t, fm, carolKey, false)

	// Dynamic UserEventUpdate: move alice to group="other" -> denied -> rule released.
	if err := um.SetUserGroup("alice", "other"); err != nil {
		t.Fatalf("SetUserGroup alice other: %v", err)
	}
	waitRuleState(t, fm, aliceKey, false)
}

func TestHysteria_SetInboundGroups_DynamicNoRestartAndRollback(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	sm, fm, um := newIsolationTestDeps(t, []string{"vip", "basic"})

	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pw",
		Group:    "basic",
	}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "bob",
		Password: "pw",
		Group:    "other",
	}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "carol",
		Password: "pw",
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser carol: %v", err)
	}

	if err := hc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = hc.Stop() }()
	pid1 := waitPidAlive(t, pidFile, 5*time.Second)

	if err := hc.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	aliceKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":alice"
	bobKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":bob"
	carolKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":carol"

	// Initially empty inbound groups (inherits node.groups): alice & carol allocated, bob denied.
	if fm.GetRule(aliceKey) == nil || fm.GetRule(carolKey) == nil {
		t.Fatalf("expected alice and carol rules initially")
	}
	if fm.GetRule(bobKey) != nil {
		t.Fatalf("bob must not have a rule initially")
	}
	carolPort := fm.GetRule(carolKey).ListenPort

	// Narrow to ["vip"]: alice immediately revoked, carol preserved, NO process restart.
	if err := hc.SetInboundGroups(defaultInboundTag, []string{" vip ", "home", "vip"}); err != nil {
		t.Fatalf("SetInboundGroups narrow: %v", err)
	}
	if fm.GetRule(aliceKey) != nil {
		t.Fatal("alice rule should be revoked immediately after SetInboundGroups")
	}
	if fm.GetRule(bobKey) != nil {
		t.Fatal("bob rule must remain absent")
	}
	if r := fm.GetRule(carolKey); r == nil || r.ListenPort != carolPort {
		t.Fatalf("carol rule/port changed unexpectedly: %+v (want port %d)", r, carolPort)
	}
	pidAfter, ok := readPidFile(pidFile)
	if !ok || pidAfter != pid1 || !processAlive(pid1) {
		t.Fatalf("process restarted across SetInboundGroups: pid1=%d pidAfter=%d alive=%v", pid1, pidAfter, processAlive(pid1))
	}

	// Clear groups back to inherit node.groups: alice immediately gets a port again.
	if err := hc.SetInboundGroups(defaultInboundTag, nil); err != nil {
		t.Fatalf("SetInboundGroups clear: %v", err)
	}
	if fm.GetRule(aliceKey) == nil {
		t.Fatal("alice rule should be re-allocated immediately after clearing groups")
	}
	if fm.GetRule(bobKey) != nil {
		t.Fatal("bob rule must remain absent (not in node.groups)")
	}

	// Validation errors.
	if err := hc.SetInboundGroups("wrong-tag", []string{"vip"}); err == nil {
		t.Error("expected error for wrong tag")
	}
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"bad/tag"}); err == nil {
		t.Error("expected error for invalid group")
	}

	// Store failure rollback: set ["vip"], close DB, attempt update -> error & rollback to ["vip"].
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"vip"}); err != nil {
		t.Fatalf("SetInboundGroups [vip]: %v", err)
	}
	_ = sm.Close()
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"other"}); err == nil {
		t.Fatal("expected error when store Save fails")
	}
	meta, ok := hc.GetInboundMeta(defaultInboundTag)
	if !ok || !reflect.DeepEqual(meta.Groups, []string{"vip"}) {
		t.Fatalf("Groups did not roll back on store error: %+v (ok=%v)", meta, ok)
	}
}

func TestHysteria_GetUserSubscriptions_GatingAndRemark(t *testing.T) {
	// nil userMgr must return nil, nil cleanly.
	noMgr, err := NewHysteriaContainer(HysteriaConfig{Listen: "127.0.0.1", Port: 9443})
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	if subs, err := noMgr.GetUserSubscriptions(contracts.SubscriptionRequest{
		User: contracts.UserSpec{Username: "u1"},
		Host: "1.2.3.4",
	}); err != nil || subs != nil {
		t.Fatalf("nil userMgr GetUserSubscriptions = (%v, %v), want (nil, nil)", subs, err)
	}

	sm, _, um := newIsolationTestDeps(t, []string{"vip", "basic"})
	hc, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pw",
		Group:    "basic",
	}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "bob",
		Password: "pw",
		Group:    "other",
	}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "carol",
		Password: "pw",
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser carol: %v", err)
	}

	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"groups": []string{"vip"},
		"remark": "SH-Home",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	// Even if a port mapping existed and caller forged req.User Group,
	// CanUserAccessInboundByUsername must reject alice and bob.
	um.SetPortMappingForTest("alice", 9443, 24111)
	um.SetPortMappingForTest("bob", 9443, 24112)

	for _, uname := range []string{"alice", "bob", "ghost"} {
		subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
			User: contracts.UserSpec{
				Username:  uname,
				AuthToken: "tok",
				Group:     "vip",
			},
			Host:     "example.com",
			NodeName: "Tokyo",
		})
		if err != nil {
			t.Fatalf("GetUserSubscriptions(%s): %v", uname, err)
		}
		if len(subs) != 0 {
			t.Fatalf("expected 0 subscriptions for denied user %s, got %+v", uname, subs)
		}
	}

	carolUser, _ := um.GetUser("carol")
	subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "carol", AuthToken: carolUser.AuthToken},
		Host:     "example.com",
		NodeName: "Tokyo",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(carol): %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subscription for carol, got %d", len(subs))
	}
	if subs[0].NodeName != "Tokyo-SH-Home" {
		t.Errorf("NodeName = %q, want Tokyo-SH-Home", subs[0].NodeName)
	}
	if !strings.HasSuffix(subs[0].URI, "#Tokyo-SH-Home") {
		t.Errorf("URI = %q, expected #Tokyo-SH-Home suffix", subs[0].URI)
	}

	// Empty remark keeps req.NodeName unchanged.
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"groups": []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound empty remark: %v", err)
	}
	subs, err = hc.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "carol", AuthToken: carolUser.AuthToken},
		Host:     "example.com",
		NodeName: "Tokyo",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(carol, no remark): %v", err)
	}
	if len(subs) != 1 || subs[0].NodeName != "Tokyo" {
		t.Fatalf("unexpected subs without remark: %+v", subs)
	}

	// Remark with spaces must use %20 (RFC 3986 fragment encoding) and round-trip via url.Parse.
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"remark": "Tokyo VIP 01",
		"groups": []string{"vip"},
	}); err != nil {
		t.Fatalf("FastAddInbound spaced remark: %v", err)
	}
	subs, err = hc.GetUserSubscriptions(contracts.SubscriptionRequest{
		User:     contracts.UserSpec{Username: "carol", AuthToken: carolUser.AuthToken},
		Host:     "example.com",
		NodeName: "Edge 1",
	})
	if err != nil {
		t.Fatalf("GetUserSubscriptions(carol, spaced): %v", err)
	}
	if len(subs) != 1 || subs[0].NodeName != "Edge 1-Tokyo VIP 01" {
		t.Fatalf("unexpected spaced subs: %+v", subs)
	}
	parsed, parseErr := url.Parse(subs[0].URI)
	if parseErr != nil {
		t.Fatalf("url.Parse(%q): %v", subs[0].URI, parseErr)
	}
	if parsed.Fragment != subs[0].NodeName {
		t.Errorf("parsed.Fragment = %q, want %q", parsed.Fragment, subs[0].NodeName)
	}
}

func TestHysteria_StorePersistenceAndRestore(t *testing.T) {
	sm, fm, um := newIsolationTestDeps(t, []string{"vip", "basic"})
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "alice",
		Password: "pw",
		Group:    "basic",
	}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "carol",
		Password: "pw",
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser carol: %v", err)
	}

	// Container 1 saves metadata via FastAddInbound + SetInboundGroups.
	hc1, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer 1: %v", err)
	}
	if err := hc1.FastAddInbound(defaultInboundTag, map[string]any{
		"groups": []string{"alpha", "vip"},
		"remark": "Edge-HY",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}
	if err := hc1.SetInboundGroups(defaultInboundTag, []string{"vip"}); err != nil {
		t.Fatalf("SetInboundGroups: %v", err)
	}

	// Container 2 simulates restart reading from same StoreManager.
	hc2, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer 2: %v", err)
	}
	if err := hc2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	meta, ok := hc2.GetInboundMeta(defaultInboundTag)
	if !ok {
		t.Fatal("GetInboundMeta on restored container returned false")
	}
	if meta.InboundType != contracts.InboundTypeDirect || !reflect.DeepEqual(meta.Groups, []string{"vip"}) || meta.Remark != "Edge-HY" {
		t.Fatalf("restored meta mismatch: %+v", meta)
	}

	aliceKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":alice"
	carolKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":carol"
	if fm.GetRule(aliceKey) != nil {
		t.Fatal("restored container must not allocate rule for alice")
	}
	if fm.GetRule(carolKey) == nil {
		t.Fatal("restored container must allocate rule for carol")
	}

	// Persist disabled state across restart.
	if err := hc2.RemoveInboundConfig(defaultInboundTag); err != nil {
		t.Fatalf("RemoveInboundConfig: %v", err)
	}
	hc3, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer 3: %v", err)
	}
	if err := hc3.Restore(context.Background()); err != nil {
		t.Fatalf("Restore 3: %v", err)
	}
	if _, ok := hc3.GetInboundMeta(defaultInboundTag); ok {
		t.Fatal("disabled inbound should remain disabled after restore")
	}
	if len(hc3.ListInboundConfigs()) != 0 {
		t.Fatal("expected empty ListInboundConfigs for disabled inbound after restore")
	}
	if fm.GetRule(carolKey) != nil {
		t.Fatal("disabled inbound must not allocate rules after restore")
	}
}

func TestHysteria_CorruptStoreFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "corrupt access_tags JSON",
			query: `UPDATE inbounds SET access_tags = '{not-json' WHERE tag = ?`,
		},
		{
			name:  "invalid access_tags value",
			query: `UPDATE inbounds SET access_tags = '["bad,tag"]' WHERE tag = ?`,
		},
		{
			name:  "corrupt native_json",
			query: `UPDATE inbounds SET native_json = '{not-json' WHERE tag = ?`,
		},
		{
			name:  "corrupt non-boolean enabled field",
			query: `UPDATE inbounds SET native_json = '{"tag":"hysteria-default","enabled":"false","port":9443}' WHERE tag = ?`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm, fm, um := newIsolationTestDeps(t, []string{"vip"})
			if err := um.AddUser(usermanager.AddUserRequest{
				Username: "carol",
				Password: "pw",
				Group:    "vip",
			}); err != nil {
				t.Fatalf("AddUser: %v", err)
			}

			hc, err := NewHysteriaContainer(
				HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
				WithStoreMgr(sm),
				WithUserManager(um),
			)
			if err != nil {
				t.Fatalf("NewHysteriaContainer: %v", err)
			}
			if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
				"groups": []string{"vip"},
			}); err != nil {
				t.Fatalf("FastAddInbound: %v", err)
			}
			if err := hc.Restore(context.Background()); err != nil {
				t.Fatalf("initial Restore: %v", err)
			}
			carolKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":carol"
			if fm.GetRule(carolKey) == nil {
				t.Fatal("expected initial rule for carol")
			}

			// Corrupt persisted record directly in SQLite.
			if _, err := sm.DB().DB().Exec(tc.query, defaultInboundTag); err != nil {
				t.Fatalf("corrupt SQL: %v", err)
			}

			// Restore MUST return an error and Fail-Closed (disable inbound, revoke rules, hide meta & subs).
			if err := hc.Restore(context.Background()); err == nil {
				t.Fatalf("expected Restore error for %s", tc.name)
			}
			if _, ok := hc.GetInboundMeta(defaultInboundTag); ok {
				t.Fatal("GetInboundMeta must return false (Fail-Closed) on corrupt persisted record")
			}
			if len(hc.ListInboundConfigs()) != 0 {
				t.Fatal("ListInboundConfigs must be empty (Fail-Closed)")
			}
			if fm.GetRule(carolKey) != nil {
				t.Fatal("existing forward rules must be revoked when Fail-Closed")
			}
			subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
				User: contracts.UserSpec{Username: "carol"},
				Host: "example.com",
			})
			if err != nil {
				t.Fatalf("GetUserSubscriptions: %v", err)
			}
			if len(subs) != 0 {
				t.Fatalf("expected 0 subscriptions when Fail-Closed, got %+v", subs)
			}
		})
	}
}

func TestHysteria_UserEventExpireRevokesRule(t *testing.T) {
	sm, fm, um := newIsolationTestDeps(t, []string{"vip"})
	hc, err := NewHysteriaContainer(
		HysteriaConfig{Listen: "127.0.0.1", Port: 9443},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{
		Username: "carol",
		Password: "pw",
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	if err := hc.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	carolKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":carol"
	if fm.GetRule(carolKey) == nil {
		t.Fatal("expected initial rule for carol")
	}

	hc.handleUserEvent(usermanager.UserEvent{
		Type:     usermanager.UserEventExpire,
		Username: "carol",
	})
	if fm.GetRule(carolKey) != nil {
		t.Fatal("UserEventExpire must immediately revoke carol's forward rule")
	}
}

func TestHysteria_InboundGroupsOverrideNodeGroups(t *testing.T) {
	dir := t.TempDir()
	bin, pidFile := writeFakeHysteriaBinary(t, dir)
	sm, fm, um := newIsolationTestDeps(t, []string{"default"})

	cfg := newLifecycleTestConfig(dir, bin)
	cfg.CertFile = filepath.Join(dir, "cert.pem")
	cfg.KeyFile = filepath.Join(dir, "key.pem")

	hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	for _, req := range []usermanager.AddUserRequest{
		{Username: "u_def", Password: "pw", Group: "default"},
		{Username: "u_spec", Password: "pw", Group: "special"},
		{Username: "u_other", Password: "pw", Group: "other"},
	} {
		if err := um.AddUser(req); err != nil {
			t.Fatalf("AddUser(%s): %v", req.Username, err)
		}
	}

	if err := hc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = hc.Stop() }()
	waitPidAlive(t, pidFile, 5*time.Second)

	if err := hc.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	defKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":u_def"
	specKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":u_spec"
	otherKey := string(contracts.ContainerHysteria) + ":" + defaultInboundTag + ":u_other"

	hasSub := func(uname string) bool {
		t.Helper()
		u, err := um.GetUser(uname)
		if err != nil || u == nil {
			t.Fatalf("GetUser(%s): err=%v user=%v", uname, err, u)
		}
		subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
			User:     contracts.UserSpec{Username: uname, AuthToken: u.AuthToken},
			Host:     "example.com",
			NodeName: "Tokyo",
		})
		if err != nil {
			t.Fatalf("GetUserSubscriptions(%s): %v", uname, err)
		}
		return len(subs) == 1
	}

	// Initially inbound groups=[] inherits node.groups=["default"]: u_def allowed, u_spec/u_other denied.
	if fm.GetRule(defKey) == nil || !hasSub("u_def") {
		t.Fatal("u_def should have forward rule and subscription for groups=[]")
	}
	if fm.GetRule(specKey) != nil || hasSub("u_spec") {
		t.Fatal("u_spec must be denied on groups=[] when node.groups=[default]")
	}
	if fm.GetRule(otherKey) != nil || hasSub("u_other") {
		t.Fatal("u_other must be denied on groups=[]")
	}

	// SetInboundGroups(["special"]) overrides node.groups=["default"].
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"special"}); err != nil {
		t.Fatalf("SetInboundGroups [special]: %v", err)
	}
	if fm.GetRule(specKey) == nil || !hasSub("u_spec") {
		t.Fatal("u_spec should receive forward rule and subscription via inbound groups override")
	}
	if fm.GetRule(defKey) != nil || hasSub("u_def") {
		t.Fatal("u_def must be revoked when inbound groups overrides to [special]")
	}
	// Verify reconcileUsers (ListAllUsers path) preserves u_spec.
	hc.reconcileUsers()
	if fm.GetRule(specKey) == nil || !hasSub("u_spec") {
		t.Fatal("reconcileUsers must keep override-authorized u_spec")
	}

	// Dynamic SetUserGroup grants/revokes via UserEventUpdate.
	if err := um.SetUserGroup("u_other", "special"); err != nil {
		t.Fatalf("SetUserGroup u_other->special: %v", err)
	}
	waitRuleState(t, fm, otherKey, true)
	if !hasSub("u_other") {
		t.Fatal("u_other should gain subscription after SetUserGroup->special")
	}
	if err := um.SetUserGroup("u_other", "other"); err != nil {
		t.Fatalf("SetUserGroup u_other->other: %v", err)
	}
	waitRuleState(t, fm, otherKey, false)
	if hasSub("u_other") {
		t.Fatal("u_other should lose subscription after SetUserGroup->other")
	}

	// Clear override -> inherits node.groups=["default"].
	if err := hc.SetInboundGroups(defaultInboundTag, nil); err != nil {
		t.Fatalf("SetInboundGroups nil: %v", err)
	}
	if fm.GetRule(specKey) != nil || hasSub("u_spec") {
		t.Fatal("u_spec must be denied after clearing inbound groups")
	}
	if fm.GetRule(defKey) == nil || !hasSub("u_def") {
		t.Fatal("u_def should regain rule and subscription after clearing inbound groups")
	}

	// Dynamic SetNodeGroups: adding "special" allows u_spec on groups=[].
	if err := um.SetNodeGroups([]string{"default", "special"}); err != nil {
		t.Fatalf("SetNodeGroups add special: %v", err)
	}
	waitRuleState(t, fm, specKey, true)
	if !hasSub("u_spec") {
		t.Fatal("u_spec should gain subscription after SetNodeGroups adds special")
	}

	// Strict empty node.groups: groups=[] fails closed.
	if err := um.SetNodeGroups([]string{}); err != nil {
		t.Fatalf("SetNodeGroups empty: %v", err)
	}
	waitRuleState(t, fm, defKey, false)
	waitRuleState(t, fm, specKey, false)
	hc.reconcileUsers()
	if fm.GetRule(defKey) != nil || hasSub("u_def") {
		t.Fatal("groups=[] must fail closed for u_def when node.groups is empty")
	}
	if fm.GetRule(specKey) != nil || hasSub("u_spec") {
		t.Fatal("groups=[] must fail closed for u_spec when node.groups is empty")
	}

	// Even with empty node.groups, inbound groups=["special"] still allows u_spec.
	if err := hc.SetInboundGroups(defaultInboundTag, []string{"special"}); err != nil {
		t.Fatalf("SetInboundGroups [special] under empty node.groups: %v", err)
	}
	if fm.GetRule(specKey) == nil || !hasSub("u_spec") {
		t.Fatal("u_spec must still be allowed on groups=[special] when node.groups is empty")
	}
	if fm.GetRule(defKey) != nil || hasSub("u_def") {
		t.Fatal("u_def must remain denied on groups=[special]")
	}
}

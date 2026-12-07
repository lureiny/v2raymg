package usermanager

import (
	"bytes"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	pkglog "github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	usync "github.com/lureiny/v2raymg/pkg/proxy/usermanager/sync"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncLogBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncLogBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *syncLogBuf) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func captureLogsAtLevel(t *testing.T, level pkglog.Level) *syncLogBuf {
	t.Helper()
	buf := &syncLogBuf{}
	prev := pkglog.Default()
	pkglog.SetDefault(pkglog.New(pkglog.WithLevel(level), pkglog.WithOutput(buf)))
	t.Cleanup(func() {
		pkglog.SetDefault(prev)
	})
	return buf
}

func captureLogs(t *testing.T) *syncLogBuf {
	t.Helper()
	return captureLogsAtLevel(t, pkglog.LevelWarn)
}

func TestCanUserAccessInbound_UnifiedGroupAndFailClosedEmptyGroup(t *testing.T) {
	logBuf := captureLogs(t)

	ngs := &memNodeGroupsStore{groups: []string{"vip", "svip"}}
	um := NewUserManager(newMockForwardManager(), "test-node")
	um.EnableClusterSync("default", ngs)

	// Nil / unknown user
	if um.CanUserAccessInbound(nil, nil) {
		t.Error("nil user must not access inbound")
	}
	if um.CanUserAccessInboundByUsername("ghost", nil) {
		t.Error("unknown user must not access inbound")
	}

	// Deleting user
	deletingUser := &contracts.User{
		Username:      "del",
		TargetGroup:   "vip",
		DeletionState: contracts.DeletionStateDeleting,
	}
	if um.CanUserAccessInbound(deletingUser, []string{"vip"}) {
		t.Error("deleting user must not access inbound")
	}

	// Expired user
	expiredUser := &contracts.User{
		Username:    "exp",
		TargetGroup: "vip",
		ExpiryTime:  time.Now().Add(-time.Hour),
	}
	if um.CanUserAccessInbound(expiredUser, []string{"vip"}) {
		t.Error("expired user must not access inbound")
	}

	// L1 nil user fails closed consistently without WARN spam.
	logBuf.Reset()
	if um.IsUserVisible(nil) {
		t.Error("cluster mode must block nil user at L1")
	}
	if logs := logBuf.String(); logs != "" {
		t.Errorf("expected no WARN log for nil user at L1, got: %s", logs)
	}

	// L1 empty TargetGroup fail-closed + WARN log in cluster mode (even when inbound is public).
	logBuf.Reset()
	emptyGroupUser := &contracts.User{Username: "empty-u", TargetGroup: ""}
	if um.IsUserVisible(emptyGroupUser) {
		t.Error("cluster mode must block user with empty TargetGroup at L1")
	}
	if um.CanUserAccessInbound(emptyGroupUser, nil) {
		t.Error("cluster mode must block user with empty TargetGroup even on unrestricted inbound")
	}
	wsGroupUser := &contracts.User{Username: "ws-u", TargetGroup: "   "}
	if um.IsUserVisible(wsGroupUser) {
		t.Error("cluster mode must block user with whitespace TargetGroup at L1")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "empty target group") ||
		!strings.Contains(logs, "empty-u") || !strings.Contains(logs, "ws-u") {
		t.Errorf("expected WARN logs for both empty-u and ws-u at L1, got: %s", logs)
	}

	// Empty cachedNodeGroups still blocks empty TargetGroup at L1, while allowing non-empty TargetGroup.
	umNoNodeGroups := NewUserManager(newMockForwardManager(), "empty-ng-node")
	umNoNodeGroups.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{}})
	logBuf.Reset()
	if umNoNodeGroups.IsUserVisible(emptyGroupUser) {
		t.Error("cluster mode with empty cachedNodeGroups must still block user with empty TargetGroup at L1")
	}
	if !strings.Contains(logBuf.String(), "empty target group") {
		t.Errorf("expected WARN log when cachedNodeGroups is empty too, got: %s", logBuf.String())
	}
	if !umNoNodeGroups.IsUserVisible(&contracts.User{Username: "nonempty-u", TargetGroup: "any"}) {
		t.Error("cluster mode with empty cachedNodeGroups must allow non-empty TargetGroup")
	}

	// Bob: group=basic (NOT in node groups [vip svip]) -> MUST BE DENIED even on inbound with groups=["basic"]
	if err := um.AddUser(AddUserRequest{
		Username:    "bob",
		Password:    "pw",
		TargetGroup: "basic",
	}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}
	if um.CanUserAccessInboundByUsername("bob", nil) {
		t.Error("bob failing Layer 1 must be denied even for unrestricted inbound")
	}
	if um.CanUserAccessInboundByUsername("bob", []string{"basic"}) {
		t.Error("bob failing Layer 1 must be denied even when inbound.groups contains basic")
	}

	// Alice: group=vip (in node groups [vip svip]):
	// - allowed on public inbound (groups=nil/[])
	// - allowed on inbound with groups=["other", "vip"]
	// - denied on inbound with groups=["svip"]
	if err := um.AddUser(AddUserRequest{
		Username:    "alice",
		Password:    "pw",
		TargetGroup: "vip",
	}); err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}
	if !um.CanUserAccessInboundByUsername("alice", nil) {
		t.Error("alice passing Layer 1 should access unrestricted inbound")
	}
	if !um.CanUserAccessInboundByUsername("alice", []string{}) {
		t.Error("alice passing Layer 1 should access empty groups inbound")
	}
	if !um.CanUserAccessInboundByUsername("alice", []string{"other", "vip"}) {
		t.Error("alice should access inbound when group matches both node and inbound")
	}
	if um.CanUserAccessInboundByUsername("alice", []string{"svip"}) {
		t.Error("alice (group=vip) must be denied on inbound with groups=[svip]")
	}

	// Carol: group=svip -> allowed on ["svip"] and public, denied on ["vip"]
	if err := um.AddUser(AddUserRequest{
		Username:    "carol",
		Password:    "pw",
		TargetGroup: "svip",
	}); err != nil {
		t.Fatalf("AddUser carol: %v", err)
	}
	if !um.CanUserAccessInboundByUsername("carol", []string{"svip"}) {
		t.Error("carol should access inbound when group matches")
	}
	if um.CanUserAccessInboundByUsername("carol", []string{"vip"}) {
		t.Error("carol should be denied when group not in inbound.groups")
	}
}

func TestCanUserAccessInbound_SingleNodeEmptyVsNonEmptyInboundGroups(t *testing.T) {
	logBuf := captureLogs(t)
	um := NewUserManager(newMockForwardManager(), "single-node")

	if err := um.AddUser(AddUserRequest{
		Username: "local-empty",
		Password: "pw",
	}); err != nil {
		t.Fatalf("AddUser local-empty: %v", err)
	}
	if err := um.AddUser(AddUserRequest{
		Username:    "local-vip",
		Password:    "pw",
		TargetGroup: "vip",
	}); err != nil {
		t.Fatalf("AddUser local-vip: %v", err)
	}

	if um.IsUserVisible(nil) {
		t.Error("single-node mode must still block nil user at L1")
	}

	// Single-node empty group passes public inbound (groups=[])
	if !um.CanUserAccessInboundByUsername("local-empty", nil) {
		t.Error("single-node empty-group user should pass unrestricted inbound")
	}

	// Single-node empty group is blocked without WARN spam when inbound specifies non-empty groups (Debug log only)
	logBuf.Reset()
	if um.CanUserAccessInboundByUsername("local-empty", []string{"vip"}) {
		t.Error("single-node empty-group user must be denied on group-restricted inbound")
	}
	if warnLogs := logBuf.String(); warnLogs != "" {
		t.Errorf("expected no WARN log spam at L2 in single-node mode, got: %s", warnLogs)
	}
	debugBuf := captureLogsAtLevel(t, pkglog.LevelDebug)
	if um.CanUserAccessInboundByUsername("local-empty", []string{"vip"}) {
		t.Error("single-node empty-group user must be denied on group-restricted inbound")
	}
	if debugLogs := debugBuf.String(); !strings.Contains(debugLogs, "level=DEBUG") ||
		!strings.Contains(debugLogs, "empty target group") ||
		!strings.Contains(debugLogs, "local-empty") {
		t.Errorf("expected DEBUG log at L2 for single-node empty group, got: %s", debugLogs)
	}

	// Matching group passes in single-node mode
	if !um.CanUserAccessInboundByUsername("local-vip", []string{"vip"}) {
		t.Error("single-node matching user.TargetGroup should pass restricted inbound")
	}
	if um.CanUserAccessInboundByUsername("local-vip", []string{"other"}) {
		t.Error("single-node mismatched user.TargetGroup should be denied")
	}
}

func TestAddUserRequest_AtomicRoleAndGroupValidation(t *testing.T) {
	storeMgr := openTestStoreManager(t)
	um, err := NewUserManagerWithStore(nil, storeMgr, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"default", "vip"}})

	sub := um.Subscribe()
	defer um.Unsubscribe(sub)

	// Valid atomic creation with explicit group
	err = um.AddUser(AddUserRequest{
		Username:    "alice",
		Password:    "pw",
		Role:        "admin",
		TargetGroup: " vip ",
	})
	if err != nil {
		t.Fatalf("AddUser alice: %v", err)
	}

	// Expect exactly one UserEventAdd with trimmed TargetGroup
	select {
	case ev := <-sub:
		if ev.Type != UserEventAdd {
			t.Fatalf("expected UserEventAdd, got %v", ev.Type)
		}
		if ev.User.Role != "admin" || ev.User.TargetGroup != "vip" {
			t.Errorf("unexpected event user fields: role=%q group=%q", ev.User.Role, ev.User.TargetGroup)
		}
	default:
		t.Fatal("expected UserEventAdd")
	}
	select {
	case extra := <-sub:
		t.Fatalf("expected only 1 event, got extra %+v", extra)
	default:
	}

	// Omitted TargetGroup inherits defaultGroup
	if err := um.AddUser(AddUserRequest{Username: "def-u", Password: "pw"}); err != nil {
		t.Fatalf("AddUser def-u: %v", err)
	}
	if got, _ := um.GetUser("def-u"); got.TargetGroup != "default" {
		t.Errorf("def-u TargetGroup = %q, want default", got.TargetGroup)
	}

	// Verify persisted to SQLite
	persisted, err := storeMgr.UserStore().Get("alice")
	if err != nil {
		t.Fatalf("UserStore.Get: %v", err)
	}
	if persisted.Role != "admin" || persisted.TargetGroup != "vip" {
		t.Errorf("persisted user mismatch: %+v", persisted)
	}

	// Cluster mode with empty defaultGroup rejects empty TargetGroup and does not insert user
	umNoDefault := NewUserManager(nil, "no-default-node")
	umNoDefault.EnableClusterSync("", &memNodeGroupsStore{groups: []string{"default"}})
	if err := umNoDefault.AddUser(AddUserRequest{Username: "bad", Password: "pw", TargetGroup: "   "}); err == nil {
		t.Fatal("expected error when clusterEnabled and resolved TargetGroup is empty")
	}
	if _, err := umNoDefault.GetUser("bad"); err == nil {
		t.Fatal("rejected AddUser must not insert user into map")
	}

	// Cluster mode with whitespace-only defaultGroup also rejects empty/whitespace TargetGroup
	umWsDefault := NewUserManager(nil, "ws-default-node")
	umWsDefault.EnableClusterSync("   ", &memNodeGroupsStore{groups: []string{"default"}})
	if err := umWsDefault.AddUser(AddUserRequest{Username: "bad-ws", Password: "pw", TargetGroup: ""}); err == nil {
		t.Fatal("expected error when defaultGroup is whitespace-only")
	}
	if _, err := umWsDefault.GetUser("bad-ws"); err == nil {
		t.Fatal("rejected whitespace-defaultGroup AddUser must not insert user into map")
	}

	// Untrimmed defaultGroup is trimmed when assigned
	umTrimDefault := NewUserManager(nil, "trim-default-node")
	umTrimDefault.EnableClusterSync("  default  ", &memNodeGroupsStore{groups: []string{"default"}})
	if err := umTrimDefault.AddUser(AddUserRequest{Username: "trim-u", Password: "pw"}); err != nil {
		t.Fatalf("AddUser trim-u: %v", err)
	}
	if got, _ := umTrimDefault.GetUser("trim-u"); got.TargetGroup != "default" {
		t.Errorf("trim-u TargetGroup = %q, want trimmed default", got.TargetGroup)
	}
}

func TestSetUserGroup_RejectsEmptyAndWhitespace(t *testing.T) {
	storeMgr := openTestStoreManager(t)
	um, err := NewUserManagerWithStore(nil, storeMgr, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"default", "vip"}})

	sub := um.Subscribe()
	defer um.Unsubscribe(sub)

	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw", TargetGroup: "default"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	// Drain initial UserEventAdd.
	select {
	case <-sub:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for UserEventAdd")
	}

	for _, bad := range []string{"", "   ", "\t\n"} {
		if err := um.SetUserGroup("alice", bad); err == nil {
			t.Errorf("SetUserGroup(%q) expected error, got nil", bad)
		}
		select {
		case ev := <-sub:
			t.Fatalf("rejected SetUserGroup(%q) must not emit event, got %+v", bad, ev)
		default:
		}
	}
	got, _ := um.GetUser("alice")
	if got.TargetGroup != "default" {
		t.Fatalf("TargetGroup mutated after rejected SetUserGroup: got %q", got.TargetGroup)
	}

	if err := um.SetUserGroup("alice", " vip "); err != nil {
		t.Fatalf("SetUserGroup valid: %v", err)
	}
	select {
	case ev := <-sub:
		if ev.Type != UserEventUpdate || ev.User == nil || ev.User.TargetGroup != "vip" {
			t.Fatalf("expected UserEventUpdate with TargetGroup=vip, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected UserEventUpdate after valid SetUserGroup")
	}

	got, _ = um.GetUser("alice")
	if got.TargetGroup != "vip" {
		t.Fatalf("TargetGroup = %q, want vip", got.TargetGroup)
	}
	persisted, err := storeMgr.UserStore().Get("alice")
	if err != nil {
		t.Fatalf("UserStore.Get: %v", err)
	}
	if persisted.TargetGroup != "vip" {
		t.Fatalf("persisted TargetGroup = %q, want vip", persisted.TargetGroup)
	}
}

func TestBackfillClusterFields_EmptyTargetGroup(t *testing.T) {
	storeMgr := openTestStoreManager(t)
	futureTs := time.Now().Add(time.Hour).UnixMicro()
	seedUsers := []*contracts.User{
		{
			Username:    "active-empty",
			AuthToken:   "11111111-1111-4111-8111-111111111111",
			TargetGroup: "",
			UpdatedAtUs: 1000,
			OriginNode:  "node-old",
		},
		{
			Username:    "ws-empty",
			AuthToken:   "33333333-3333-4333-8333-333333333333",
			TargetGroup: "   ",
			UpdatedAtUs: 1000,
			OriginNode:  "node-old",
		},
		{
			Username:    "skew-empty",
			AuthToken:   "44444444-4444-4444-8444-444444444444",
			TargetGroup: "",
			UpdatedAtUs: futureTs,
			OriginNode:  "node-ahead",
		},
		{
			Username:      "tombstone-empty",
			AuthToken:     "22222222-2222-4222-8222-222222222222",
			TargetGroup:   "",
			UpdatedAtUs:   1000,
			OriginNode:    "node-old",
			DeletionState: contracts.DeletionStateDeleting,
		},
	}
	for _, u := range seedUsers {
		if err := storeMgr.UserStore().Save(u); err != nil {
			t.Fatalf("Save %s: %v", u.Username, err)
		}
	}

	um, err := NewUserManagerWithStore(nil, storeMgr, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	um.EnableClusterSync("  default  ", &memNodeGroupsStore{groups: []string{"default"}})
	um.BackfillClusterFields()

	for _, name := range []string{"active-empty", "ws-empty"} {
		got := um.GetUserForSync(name)
		if got == nil || got.TargetGroup != "default" {
			t.Fatalf("expected %s backfilled to default, got %+v", name, got)
		}
		if got.OriginNode != "test-node" || got.UpdatedAtUs <= 1000 {
			t.Errorf("expected stamped version on backfilled %s, got %+v", name, got)
		}
		persisted, err := storeMgr.UserStore().Get(name)
		if err != nil || persisted.TargetGroup != "default" || persisted.UpdatedAtUs != got.UpdatedAtUs {
			t.Errorf("SQLite %s mismatch: persisted=%+v err=%v", name, persisted, err)
		}
	}

	gotSkew := um.GetUserForSync("skew-empty")
	if gotSkew == nil || gotSkew.TargetGroup != "default" {
		t.Fatalf("expected skew-empty backfilled to default, got %+v", gotSkew)
	}
	if gotSkew.UpdatedAtUs != futureTs+1 {
		t.Errorf("expected monotonic UpdatedAtUs=%d, got %d", futureTs+1, gotSkew.UpdatedAtUs)
	}
	if wantHash := usync.ComputeHash(gotSkew); gotSkew.Hash != wantHash {
		t.Errorf("expected recomputed hash %q, got %q", wantHash, gotSkew.Hash)
	}
	persistedSkew, err := storeMgr.UserStore().Get("skew-empty")
	if err != nil || persistedSkew.TargetGroup != "default" || persistedSkew.UpdatedAtUs != futureTs+1 || persistedSkew.Hash != gotSkew.Hash {
		t.Errorf("SQLite skew-empty mismatch: persisted=%+v err=%v", persistedSkew, err)
	}

	gotTombstone := um.GetUserForSync("tombstone-empty")
	if gotTombstone == nil || gotTombstone.TargetGroup != "" || gotTombstone.UpdatedAtUs != 1000 {
		t.Fatalf("expected deleting tombstone with UpdatedAtUs!=0 unchanged, got %+v", gotTombstone)
	}

	// Whitespace-only defaultGroup must NOT write whitespace into empty TargetGroup users.
	umWs := NewUserManager(nil, "ws-node")
	umWs.mu.Lock()
	umWs.users["stale-u"] = &contracts.User{Username: "stale-u", TargetGroup: "", UpdatedAtUs: 500}
	umWs.mu.Unlock()
	umWs.EnableClusterSync("   ", &memNodeGroupsStore{groups: []string{"default"}})
	umWs.BackfillClusterFields()
	if got := umWs.GetUserForSync("stale-u"); got.TargetGroup != "" || got.UpdatedAtUs != 500 {
		t.Errorf("whitespace defaultGroup must not mutate empty TargetGroup user, got %+v", got)
	}
}

func TestSyncUpsertUser_SyncsTargetGroup(t *testing.T) {
	um := NewUserManager(newMockForwardManager(), "test-node")

	incoming := &contracts.User{
		Username:    "alice",
		AuthToken:   "11111111-1111-4111-8111-111111111111",
		TargetGroup: "vip",
		UpdatedAtUs: 100,
		OriginNode:  "node-b",
	}
	applied, err := um.SyncUpsertUser(incoming)
	if err != nil || !applied {
		t.Fatalf("SyncUpsertUser new: applied=%v err=%v", applied, err)
	}
	got, _ := um.GetUser("alice")
	if got.TargetGroup != "vip" {
		t.Fatalf("new user TargetGroup = %q, want vip", got.TargetGroup)
	}

	updated := &contracts.User{
		Username:    "alice",
		AuthToken:   "11111111-1111-4111-8111-111111111111",
		TargetGroup: "basic",
		UpdatedAtUs: 200,
		OriginNode:  "node-b",
	}
	applied, err = um.SyncUpsertUser(updated)
	if err != nil || !applied {
		t.Fatalf("SyncUpsertUser update: applied=%v err=%v", applied, err)
	}
	got, _ = um.GetUser("alice")
	if got.TargetGroup != "basic" {
		t.Fatalf("updated user TargetGroup = %q, want basic", got.TargetGroup)
	}
}

func TestSetNodeGroups_EmitsUpdateForActiveUsers(t *testing.T) {
	ngs := &memNodeGroupsStore{groups: []string{"asia"}}
	um := NewUserManager(newMockForwardManager(), "test-node")
	um.EnableClusterSync("default", ngs)

	if err := um.AddUser(AddUserRequest{Username: "active-u", Password: "pw", TargetGroup: "us"}); err != nil {
		t.Fatalf("AddUser active: %v", err)
	}
	if err := um.AddUser(AddUserRequest{Username: "del-u", Password: "pw", TargetGroup: "us"}); err != nil {
		t.Fatalf("AddUser del: %v", err)
	}
	if err := um.RemoveUser(RemoveUserRequest{Username: "del-u"}); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}

	sub := um.Subscribe()
	defer um.Unsubscribe(sub)

	if err := um.SetNodeGroups([]string{"asia", "us"}); err != nil {
		t.Fatalf("SetNodeGroups: %v", err)
	}

	var events []UserEvent
	for {
		select {
		case ev := <-sub:
			events = append(events, ev)
		default:
			goto done
		}
	}
done:
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 UserEventUpdate for active user, got %d: %+v", len(events), events)
	}
	if events[0].Type != UserEventUpdate || events[0].Username != "active-u" || events[0].User == nil {
		t.Errorf("unexpected event: %+v", events[0])
	}
}

func TestReleaseInboundPorts_CleansBindPortsAndPortMappingsAndPersists(t *testing.T) {
	storeMgr := openTestStoreManager(t)
	fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 22000,
		MaxPort: 22999,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fwdMgr.Close() })

	um, err := NewUserManagerWithStore(fwdMgr, storeMgr, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	portA, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    10001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "in-a",
	})
	if err != nil {
		t.Fatalf("GetBindPort in-a: %v", err)
	}
	portB, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    10002,
		ContainerType: contracts.ContainerMihomo,
		InboundTag:    "in-b",
	})
	if err != nil {
		t.Fatalf("GetBindPort in-b: %v", err)
	}

	if err := um.ReleaseInboundPorts("in-a"); err != nil {
		t.Fatalf("ReleaseInboundPorts: %v", err)
	}

	// Forward rule for in-a gone, in-b preserved
	if fwdMgr.GetRule("xray:in-a:alice") != nil {
		t.Error("expected in-a forward rule to be removed")
	}
	if fwdMgr.GetRule("mihomo:in-b:alice") == nil {
		t.Error("expected in-b forward rule to remain")
	}

	// PortMappings and BindPorts cleaned for in-a only
	if _, ok := um.GetUserPortByDst("alice", 10001); ok {
		t.Error("expected PortMappings[10001] to be removed after ReleaseInboundPorts")
	}
	if gotB, ok := um.GetUserPortByDst("alice", 10002); !ok || gotB != portB {
		t.Errorf("expected PortMappings[10002]=%d to remain, got (%d, %v)", portB, gotB, ok)
	}

	alice, _ := um.GetUser("alice")
	for _, p := range alice.BindPorts {
		if p == portA {
			t.Errorf("BindPorts still contains released port %d: %v", portA, alice.BindPorts)
		}
	}
	if !reflect.DeepEqual(alice.BindPorts, []uint32{portB}) {
		t.Errorf("BindPorts = %v, want [%d]", alice.BindPorts, portB)
	}

	// Persisted to store
	persisted, err := storeMgr.UserStore().Get("alice")
	if err != nil {
		t.Fatalf("UserStore.Get: %v", err)
	}
	if _, ok := persisted.PortMappings[10001]; ok {
		t.Errorf("persisted PortMappings still has 10001: %+v", persisted.PortMappings)
	}
	if persisted.PortMappings[10002] != portB {
		t.Errorf("persisted PortMappings[10002] = %d, want %d", persisted.PortMappings[10002], portB)
	}
}

func TestRotateUserPortForInbound_PreservesNetworkListenStackUDPIdle(t *testing.T) {
	um, fwdMgr := newTestManagerWithForward(t)
	if err := um.AddUser(AddUserRequest{Username: "udpuser", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	created, err := fwdMgr.AddRule(forward.ForwardRule{
		Username:          "udpuser",
		ContainerType:     contracts.ContainerMihomo,
		InboundTag:        "hy2-chain",
		Protocol:          contracts.ProtocolHysteria2,
		ListenStack:       forward.ListenStackIPv4,
		TargetAddr:        "127.0.0.1:10005",
		Network:           string(forward.NetworkUDP),
		UDPSessionIdleSec: 120,
	})
	if err != nil {
		t.Fatalf("AddRule udp: %v", err)
	}
	um.SetPortMappingForTest("udpuser", 10005, created.ListenPort)

	newPort, err := um.RotateUserPortForInbound("udpuser", contracts.ContainerMihomo, "hy2-chain", 0)
	if err != nil {
		t.Fatalf("RotateUserPortForInbound: %v", err)
	}
	if newPort == created.ListenPort {
		t.Errorf("expected port change from %d", created.ListenPort)
	}

	rotated := fwdMgr.GetRule("mihomo:hy2-chain:udpuser")
	if rotated == nil {
		t.Fatal("expected rotated rule to exist")
	}
	if rotated.Network != string(forward.NetworkUDP) {
		t.Errorf("Network = %q, want %q", rotated.Network, forward.NetworkUDP)
	}
	if rotated.ListenStack != forward.ListenStackIPv4 {
		t.Errorf("ListenStack = %q, want %q", rotated.ListenStack, forward.ListenStackIPv4)
	}
	if rotated.UDPSessionIdleSec != 120 {
		t.Errorf("UDPSessionIdleSec = %d, want 120", rotated.UDPSessionIdleSec)
	}
}

func TestReleaseInboundPorts_ClearsPersistedPortMappingsWithoutActiveRule(t *testing.T) {
	storeMgr := openTestStoreManager(t)
	fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 23000,
		MaxPort: 23999,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fwdMgr.Close() })

	um, err := NewUserManagerWithStore(fwdMgr, storeMgr, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	portA, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    11001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "in-stale",
	})
	if err != nil {
		t.Fatalf("GetBindPort in-stale: %v", err)
	}
	portB, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    11002,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "in-keep",
	})
	if err != nil {
		t.Fatalf("GetBindPort in-keep: %v", err)
	}

	// Simulate active forward rule gone (e.g. after process restart before reconcile),
	// while persisted PortMappings[11001] and BindPorts still hold portA.
	if err := fwdMgr.RemoveRulesByInbound("in-stale"); err != nil {
		t.Fatalf("RemoveRulesByInbound: %v", err)
	}
	if fwdMgr.GetRule("xray:in-stale:alice") != nil {
		t.Fatal("expected no active forward rule for in-stale")
	}

	// Passing explicit dstPort cleans persisted PortMappings[11001] & BindPorts[portA]
	// even with zero active forward rules.
	if err := um.ReleaseInboundPorts("in-stale", 11001); err != nil {
		t.Fatalf("ReleaseInboundPorts: %v", err)
	}

	if _, ok := um.GetUserPortByDst("alice", 11001); ok {
		t.Error("expected PortMappings[11001] cleared despite absent active forward rule")
	}
	if gotB, ok := um.GetUserPortByDst("alice", 11002); !ok || gotB != portB {
		t.Errorf("expected PortMappings[11002]=%d preserved, got (%d, %v)", portB, gotB, ok)
	}
	alice, _ := um.GetUser("alice")
	for _, p := range alice.BindPorts {
		if p == portA {
			t.Errorf("BindPorts still contains stale port %d: %v", portA, alice.BindPorts)
		}
	}

	persisted, err := storeMgr.UserStore().Get("alice")
	if err != nil {
		t.Fatalf("UserStore.Get: %v", err)
	}
	if _, ok := persisted.PortMappings[11001]; ok {
		t.Errorf("persisted PortMappings still contains 11001: %+v", persisted.PortMappings)
	}
	if persisted.PortMappings[11002] != portB {
		t.Errorf("persisted PortMappings[11002] = %d, want %d", persisted.PortMappings[11002], portB)
	}
}

func TestSyncUpsertUser_TombstoneSyncsTargetGroup(t *testing.T) {
	um := NewUserManager(nil, "node-b")
	if err := um.AddUser(AddUserRequest{
		Username:    "alice",
		Password:    "pw",
		TargetGroup: "vip",
	}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	u, _ := um.GetUser("alice")

	tombstone := u.Clone()
	tombstone.MarkDeleting()
	tombstone.TargetGroup = "basic"
	tombstone.UpdatedAtUs = u.UpdatedAtUs + 1000
	tombstone.OriginNode = "node-a"
	tombstone.Hash = "remote-hash"

	applied, err := um.SyncUpsertUser(tombstone)
	if err != nil || !applied {
		t.Fatalf("SyncUpsertUser tombstone: applied=%v err=%v", applied, err)
	}

	got := um.GetUserIncludingDeleting("alice")
	if got == nil {
		t.Fatal("GetUserIncludingDeleting(alice) returned nil")
	}
	if !got.IsDeleting() {
		t.Fatal("expected user marked deleting")
	}
	if got.TargetGroup != "basic" {
		t.Errorf("tombstone TargetGroup = %q, want basic", got.TargetGroup)
	}

	// Also verify inserting a brand-new tombstone preserves TargetGroup.
	newTombstone := u.Clone()
	newTombstone.Username = "bob"
	newTombstone.MarkDeleting()
	newTombstone.TargetGroup = "svip"
	newTombstone.UpdatedAtUs = u.UpdatedAtUs + 2000
	newTombstone.OriginNode = "node-a"
	newTombstone.Hash = "remote-hash-bob"

	applied, err = um.SyncUpsertUser(newTombstone)
	if err != nil || !applied {
		t.Fatalf("SyncUpsertUser new tombstone: applied=%v err=%v", applied, err)
	}
	gotBob := um.GetUserIncludingDeleting("bob")
	if gotBob == nil || !gotBob.IsDeleting() {
		t.Fatalf("expected bob tombstone stored, got %+v", gotBob)
	}
	if gotBob.TargetGroup != "svip" {
		t.Errorf("bob tombstone TargetGroup = %q, want svip", gotBob.TargetGroup)
	}
}

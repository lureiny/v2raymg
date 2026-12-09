package usermanager

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/http/auth"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	usync "github.com/lureiny/v2raymg/pkg/proxy/usermanager/sync"
)

// --- D2-4: StartTrafficStats interval normalization and dynamic update ---

func TestStartTrafficStats_IntervalNormalizationAndFastUpdate(t *testing.T) {
	sm := openTestStoreManager(t)
	umDefault := NewUserManager(nil, "test-node")
	if umDefault.statsCollector.interval != time.Minute {
		t.Fatalf("NewUserManager statsCollector.interval = %v, want 1m", umDefault.statsCollector.interval)
	}
	umStore, err := NewUserManagerWithStore(nil, sm, "test-node")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	if umStore.statsCollector.interval != time.Minute {
		t.Fatalf("NewUserManagerWithStore statsCollector.interval = %v, want 1m", umStore.statsCollector.interval)
	}

	// StartTrafficStats(0) must normalize to time.Minute rather than staying 1s.
	umDefault.StartTrafficStats(0)
	umDefault.statsCollector.mu.RLock()
	gotInterval := umDefault.statsCollector.interval
	umDefault.statsCollector.mu.RUnlock()
	umDefault.StopTrafficStats()
	if gotInterval != time.Minute {
		t.Fatalf("StartTrafficStats(0) interval = %v, want 1m", gotInterval)
	}

	// Negative interval must also normalize to time.Minute.
	umDefault.StartTrafficStats(-5 * time.Second)
	umDefault.statsCollector.mu.RLock()
	gotNeg := umDefault.statsCollector.interval
	umDefault.statsCollector.mu.RUnlock()
	umDefault.StopTrafficStats()
	if gotNeg != time.Minute {
		t.Fatalf("StartTrafficStats(-5s) interval = %v, want 1m", gotNeg)
	}

	// Explicit fast interval (e.g. 25ms) must take effect even if previously started with 1h.
	mockFM := &mockStatsForwardManager{
		records: []forward.ForwardTrafficRecord{
			{RuleKey: "xray:in1:alice", Username: "alice", ContainerType: contracts.ContainerXray, InboundTag: "in1"},
		},
	}
	umFast := NewUserManager(mockFM, "test-node")
	if err := umFast.AddUserForTest("alice", nil); err != nil {
		t.Fatalf("AddUserForTest: %v", err)
	}
	umFast.StartTrafficStats(time.Hour)
	defer umFast.StopTrafficStats()

	// Reconfigure running collector down to 25ms and verify periodic collection fires quickly.
	umFast.StartTrafficStats(25 * time.Millisecond)
	mockFM.setRecordTraffic(0, 123, 456)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st, ok := umFast.GetUserTrafficStats("alice"); ok && st.TotalUplink == 123 && st.TotalDownlink == 456 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, ok := umFast.GetUserTrafficStats("alice")
	t.Fatalf("fast periodic stats collection did not fire within 1s: ok=%v stats=%+v", ok, st)
}

// --- D2-5: Tombstone deleting guards ---

func TestDeletingUserGuards_MutateGetBindPortAndRotate(t *testing.T) {
	um, fwdMgr := newTestManagerWithForward(t)
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	port, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    16001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "vless-in",
		Protocol:      contracts.ProtocolVLess,
	})
	if err != nil {
		t.Fatalf("GetBindPort: %v", err)
	}

	if err := um.RemoveUser(RemoveUserRequest{Username: "alice"}); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	// Idempotent second RemoveUser must succeed.
	if err := um.RemoveUser(RemoveUserRequest{Username: "alice"}); err != nil {
		t.Fatalf("second RemoveUser should be idempotent, got: %v", err)
	}

	assertNotFound := func(name string, err error) {
		t.Helper()
		if err == nil || !errors.HasCode(err, errors.ErrUserNotFound) {
			t.Fatalf("%s on deleting user: got err=%v, want ErrUserNotFound", name, err)
		}
	}

	assertNotFound("UpdateUser", um.UpdateUser("alice", "newpw", time.Now().Add(time.Hour).Unix()))
	assertNotFound("UpdateUserPassword", um.UpdateUserPassword(UpdateUserPasswordRequest{Username: "alice", NewPassword: "newpw"}))
	assertNotFound("SetUserRole", um.SetUserRole("alice", "admin"))
	assertNotFound("SetUserGroup", um.SetUserGroup("alice", "vip"))
	_, tokErr := um.ResetAuthToken("alice", "")
	assertNotFound("ResetAuthToken", tokErr)
	assertNotFound("SetUserBandwidthLimit", um.SetUserBandwidthLimit("alice", forward.BandwidthUpload, 2048))
	assertNotFound("SetUserClientLimit", um.SetUserClientLimit("alice", 3, 60, 2))

	_, bindErr := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    16002,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "vmess-in",
		Protocol:      contracts.ProtocolVMess,
	})
	assertNotFound("GetBindPort", bindErr)

	_, rotErr := um.RotateUserPortForInbound("alice", contracts.ContainerXray, "vless-in", 0)
	assertNotFound("RotateUserPortForInbound", rotErr)

	// Existing rule must remain untouched on rejected rotate, and no new rule added.
	if rule := fwdMgr.GetRule("xray:vless-in:alice"); rule == nil || rule.ListenPort != port {
		t.Fatalf("expected original rule preserved on port %d, got %+v", port, rule)
	}
	if fwdMgr.GetRule("xray:vmess-in:alice") != nil {
		t.Fatal("GetBindPort must not create forward rule for deleting user")
	}
}

func TestRotateUserPortForInbound_Step5ConcurrentDeleteCleansUpRule(t *testing.T) {
	baseFM, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 23400,
		MaxPort: 23499,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = baseFM.Close() })

	hookFM := &hookForwardMgr{DefaultForwardManager: baseFM}
	um := NewUserManager(hookFM, "test-node")
	if err := um.AddUser(AddUserRequest{Username: "bob", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	if _, err := um.GetBindPort(GetBindPortRequest{
		Username:      "bob",
		TargetPort:    16101,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "xray-in",
		Protocol:      contracts.ProtocolVLess,
	}); err != nil {
		t.Fatalf("GetBindPort: %v", err)
	}

	var once sync.Once
	hookFM.onAddRule = func(rule forward.ForwardRule, _ *forward.ForwardRule) {
		// Trigger RemoveUser right when Step 4 adds the canonical final rule (before Step 5).
		if rule.InboundTag == "xray-in" {
			once.Do(func() {
				_ = um.RemoveUser(RemoveUserRequest{Username: "bob"})
			})
		}
	}

	_, err = um.RotateUserPortForInbound("bob", contracts.ContainerXray, "xray-in", 0)
	if err == nil || !errors.HasCode(err, errors.ErrUserNotFound) {
		t.Fatalf("expected ErrUserNotFound when user deleted mid-rotate, got %v", err)
	}
	if rules := baseFM.GetAllRules(); len(rules) != 0 {
		t.Fatalf("expected 0 orphan rules after mid-rotate deletion, got %+v", rules)
	}
}

// --- D2-6: AddUser bcrypt outside lock, Role/Hash invariant, BackfillClusterFields, SyncUpsertUser tie-break ---

func TestAddUser_BcryptOutsideLock(t *testing.T) {
	um := NewUserManager(nil, "test-node")
	if err := um.AddUser(AddUserRequest{Username: "existing", Password: "pw"}); err != nil {
		t.Fatalf("AddUser existing: %v", err)
	}

	hashStarted := make(chan struct{})
	releaseHash := make(chan struct{})
	um.SetLoginPasswordHasher(func(pw string) (string, error) {
		close(hashStarted)
		<-releaseHash
		return "hashed:" + pw, nil
	})

	addDone := make(chan error, 1)
	go func() {
		addDone <- um.AddUser(AddUserRequest{Username: "slowuser", Password: "pw"})
	}()

	<-hashStarted

	// While AddUser is blocked in bcrypt, GetUser/ListUsers must NOT block on m.mu.
	readDone := make(chan struct{})
	go func() {
		if _, err := um.GetUser("existing"); err != nil {
			t.Errorf("GetUser during AddUser bcrypt: %v", err)
		}
		if len(um.ListUsers()) != 1 {
			t.Errorf("ListUsers during AddUser bcrypt returned %d users", len(um.ListUsers()))
		}
		close(readDone)
	}()

	select {
	case <-readDone:
	case <-time.After(time.Second):
		close(releaseHash)
		t.Fatal("GetUser/ListUsers blocked while AddUser was executing bcrypt")
	}

	close(releaseHash)
	if err := <-addDone; err != nil {
		t.Fatalf("AddUser slowuser: %v", err)
	}
	got, err := um.GetUser("slowuser")
	if err != nil {
		t.Fatalf("GetUser slowuser: %v", err)
	}
	if got.LoginPassword != "hashed:pw" {
		t.Fatalf("LoginPassword = %q, want hashed:pw", got.LoginPassword)
	}
}

func TestAddUser_RoleAndHashInvariantAcrossReload(t *testing.T) {
	sm := openTestStoreManager(t)
	um, err := NewUserManagerWithStore(nil, sm, "node-a")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	um.SetLoginPasswordHasher(auth.HashLoginPassword)

	if err := um.AddUser(AddUserRequest{
		Username: "alice",
		Password: "secret",
		TTL:      time.Hour,
		Group:    "vip",
	}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	u, err := um.GetUser("alice")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if u.Role != "normal" {
		t.Fatalf("Role = %q, want normal", u.Role)
	}
	if u.LoginPassword == "" {
		t.Fatal("expected LoginPassword populated")
	}
	if want := usync.ComputeHash(u); u.Hash != want {
		t.Fatalf("immediate Hash mismatch: got %q, want %q", u.Hash, want)
	}

	// Reload from SQLite and verify Hash invariant still holds.
	umReloaded, err := NewUserManagerWithStore(nil, sm, "node-a")
	if err != nil {
		t.Fatalf("reload NewUserManagerWithStore: %v", err)
	}
	reloaded, err := umReloaded.GetUser("alice")
	if err != nil {
		t.Fatalf("reloaded GetUser: %v", err)
	}
	if reloaded.Hash != usync.ComputeHash(reloaded) {
		t.Fatalf("reloaded Hash mismatch: got %q, computed %q", reloaded.Hash, usync.ComputeHash(reloaded))
	}
	if reloaded.Hash != u.Hash {
		t.Fatalf("Hash drifted across reload: before=%q after=%q", u.Hash, reloaded.Hash)
	}

	// SetUserRole("") normalizes to "normal" and keeps Hash consistent.
	if err := um.SetUserRole("alice", "admin"); err != nil {
		t.Fatalf("SetUserRole admin: %v", err)
	}
	if err := um.SetUserRole("alice", " "); err != nil {
		t.Fatalf("SetUserRole empty: %v", err)
	}
	u2, _ := um.GetUser("alice")
	if u2.Role != "normal" || u2.Hash != usync.ComputeHash(u2) {
		t.Fatalf("SetUserRole empty did not preserve Role/Hash invariant: role=%q hash=%q want=%q", u2.Role, u2.Hash, usync.ComputeHash(u2))
	}
}

func TestBackfillClusterFields_HealsLoginPasswordHashMismatch(t *testing.T) {
	sm := openTestStoreManager(t)
	seed := &contracts.User{
		Username:    "legacy-pw",
		AuthToken:   "11111111-1111-4111-8111-111111111111",
		Role:        "normal",
		Group:       "default",
		UpdatedAtUs: 5000,
		OriginNode:  "node-a",
	}
	seed.Hash = usync.ComputeHash(seed)
	if err := sm.UserStore().Save(seed); err != nil {
		t.Fatalf("UserStore.Save: %v", err)
	}

	// InitLoginPasswords populates login_password directly in SQLite without updating hash.
	if err := sm.InitLoginPasswords(auth.HashLoginPassword); err != nil {
		t.Fatalf("InitLoginPasswords: %v", err)
	}

	um, err := NewUserManagerWithStore(nil, sm, "node-a")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	um.EnableClusterSync("default", &memNodeGroupsStore{groups: []string{"default"}})
	um.BackfillClusterFields()

	got := um.GetUserForSync("legacy-pw")
	if got == nil || got.LoginPassword == "" {
		t.Fatalf("expected LoginPassword populated, got %+v", got)
	}
	if got.UpdatedAtUs <= 5000 {
		t.Fatalf("expected UpdatedAtUs advanced past 5000, got %d", got.UpdatedAtUs)
	}
	if want := usync.ComputeHash(got); got.Hash != want {
		t.Fatalf("expected Hash healed to %q, got %q", want, got.Hash)
	}
}

func TestSyncUpsertUser_DeterministicTieBreakConvergence(t *testing.T) {
	t.Run("active vs active converges on higher hash without ping-pong", func(t *testing.T) {
		umA := NewUserManager(nil, "node-a")
		umB := NewUserManager(nil, "node-b")

		uLow := &contracts.User{
			Username:    "alice",
			AuthToken:   "11111111-1111-4111-8111-111111111111",
			Role:        "normal",
			Group:       "g1",
			UpdatedAtUs: 1000,
			OriginNode:  "origin-1",
		}
		uLow.Hash = usync.ComputeHash(uLow)

		uHigh := &contracts.User{
			Username:    "alice",
			AuthToken:   "11111111-1111-4111-8111-111111111111",
			Role:        "normal",
			Group:       "g2",
			UpdatedAtUs: 1000,
			OriginNode:  "origin-1",
		}
		uHigh.Hash = usync.ComputeHash(uHigh)

		if uLow.Hash == uHigh.Hash {
			t.Fatal("test setup error: hashes must differ")
		}
		if uLow.Hash > uHigh.Hash {
			uLow, uHigh = uHigh, uLow
		}

		if applied, err := umA.SyncUpsertUser(uLow); err != nil || !applied {
			t.Fatalf("seed umA: applied=%v err=%v", applied, err)
		}
		if applied, err := umB.SyncUpsertUser(uHigh); err != nil || !applied {
			t.Fatalf("seed umB: applied=%v err=%v", applied, err)
		}

		// Sending lower hash to B must be rejected cleanly.
		if applied, err := umB.SyncUpsertUser(umA.GetUserForSync("alice")); err != nil || applied {
			t.Fatalf("expected lower hash rejected on B: applied=%v err=%v", applied, err)
		}
		// Sending higher hash to A must be accepted.
		if applied, err := umA.SyncUpsertUser(umB.GetUserForSync("alice")); err != nil || !applied {
			t.Fatalf("expected higher hash accepted on A: applied=%v err=%v", applied, err)
		}

		// Both nodes now converge to uHigh and CompareDigests needs 0 full syncs.
		aFinal := umA.GetUserForSync("alice")
		bFinal := umB.GetUserForSync("alice")
		if aFinal.Hash != uHigh.Hash || bFinal.Hash != uHigh.Hash || aFinal.Group != uHigh.Group {
			t.Fatalf("nodes did not converge: A=%+v B=%+v wantHash=%q", aFinal, bFinal, uHigh.Hash)
		}
		needA, err := usync.CompareDigests(func(u string) (*contracts.User, error) { return umA.GetUserForSync(u), nil }, umB.ListDigests())
		if err != nil || len(needA) != 0 {
			t.Fatalf("expected 0 syncs needed after convergence, got needA=%v err=%v", needA, err)
		}
		needB, err := usync.CompareDigests(func(u string) (*contracts.User, error) { return umB.GetUserForSync(u), nil }, umA.ListDigests())
		if err != nil || len(needB) != 0 {
			t.Fatalf("expected 0 syncs needed after convergence, got needB=%v err=%v", needB, err)
		}
	})

	t.Run("tombstone beats active on exact version tie and drops forward state", func(t *testing.T) {
		umActive, fmActive := newSyncRuntimeTestManager(t)
		umDel := NewUserManager(nil, "node-b")

		active := &contracts.User{
			Username:           "bob",
			AuthToken:          "22222222-2222-4222-8222-222222222222",
			Role:               "normal",
			Group:              "default",
			BandwidthUploadBps: 4096,
			UpdatedAtUs:        2000,
			OriginNode:         "origin-1",
		}
		active.Hash = usync.ComputeHash(active)

		tombstone := active.Clone()
		tombstone.MarkDeleting()
		tombstone.Hash = usync.ComputeHash(tombstone)

		if _, err := umActive.SyncUpsertUser(active); err != nil {
			t.Fatalf("seed umActive: %v", err)
		}
		if _, err := umDel.SyncUpsertUser(tombstone); err != nil {
			t.Fatalf("seed umDel: %v", err)
		}

		// Active must NOT overwrite tombstone on exact version tie.
		if applied, err := umDel.SyncUpsertUser(umActive.GetUserForSync("bob")); err != nil || applied {
			t.Fatalf("active must not resurrect tombstone on version tie: applied=%v err=%v", applied, err)
		}
		// Tombstone MUST win over active and trigger DropUser.
		if applied, err := umActive.SyncUpsertUser(umDel.GetUserForSync("bob")); err != nil || !applied {
			t.Fatalf("tombstone must win on version tie: applied=%v err=%v", applied, err)
		}
		if got := umActive.GetUserForSync("bob"); got == nil || !got.IsDeleting() {
			t.Fatalf("expected bob deleting after tie-break, got %+v", got)
		}
		if _, ok := fmActive.GetUserBandwidthLimit("bob", forward.BandwidthUpload); ok {
			t.Fatal("expected DropUser to clear bandwidth limit when tombstone won tie-break")
		}
	})

	t.Run("LoginPassword backfill under non-newer version updates Hash", func(t *testing.T) {
		um := NewUserManager(nil, "node-a")
		existing := &contracts.User{
			Username:    "carol",
			AuthToken:   "33333333-3333-4333-8333-333333333333",
			Role:        "normal",
			Group:       "default",
			UpdatedAtUs: 5000,
			OriginNode:  "node-a",
		}
		existing.Hash = usync.ComputeHash(existing)
		if _, err := um.SyncUpsertUser(existing); err != nil {
			t.Fatalf("seed carol: %v", err)
		}

		olderWithLP := &contracts.User{
			Username:      "carol",
			AuthToken:     "33333333-3333-4333-8333-333333333333",
			Role:          "normal",
			Group:         "default",
			LoginPassword: "$2a$10$examplehashedvalue",
			UpdatedAtUs:   4000,
			OriginNode:    "node-b",
		}
		olderWithLP.Hash = usync.ComputeHash(olderWithLP)

		if applied, err := um.SyncUpsertUser(olderWithLP); err != nil || applied {
			t.Fatalf("expected applied=false for older LoginPassword backfill, got applied=%v err=%v", applied, err)
		}
		got := um.GetUserForSync("carol")
		if got.LoginPassword != "$2a$10$examplehashedvalue" {
			t.Fatalf("expected LoginPassword adopted, got %q", got.LoginPassword)
		}
		if got.UpdatedAtUs <= 5000 {
			t.Fatalf("expected UpdatedAtUs bumped past 5000, got %d", got.UpdatedAtUs)
		}
		if want := usync.ComputeHash(got); got.Hash != want {
			t.Fatalf("expected Hash recomputed to %q, got %q", want, got.Hash)
		}
	})
}

// --- D2-7: Getters return User.Clone() & UserEventRemove clones BindPorts ---

func TestUserGetters_ReturnDeepClones(t *testing.T) {
	um := NewUserManager(nil, "test-node")
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw", Group: "vip"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	um.mu.Lock()
	um.users["alice"].BindPorts = []uint32{20001}
	um.users["alice"].PortMappings = map[uint32]uint32{443: 20001}
	token := um.users["alice"].AuthToken
	um.mu.Unlock()

	checkMutate := func(label string, u *contracts.User) {
		t.Helper()
		if u == nil {
			t.Fatalf("%s returned nil", label)
		}
		u.Group = "mutated"
		u.Role = "mutated"
		u.BindPorts[0] = 99999
		u.PortMappings[443] = 99999
		u.PortMappings[8443] = 88888

		um.mu.RLock()
		live := um.users["alice"]
		defer um.mu.RUnlock()
		if live.Group != "vip" || live.Role != "normal" {
			t.Fatalf("%s mutated live scalar fields: group=%q role=%q", label, live.Group, live.Role)
		}
		if !slices.Equal(live.BindPorts, []uint32{20001}) {
			t.Fatalf("%s mutated live BindPorts: %v", label, live.BindPorts)
		}
		if len(live.PortMappings) != 1 || live.PortMappings[443] != 20001 {
			t.Fatalf("%s mutated live PortMappings: %v", label, live.PortMappings)
		}
	}

	uGet, err := um.GetUser("alice")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	checkMutate("GetUser", uGet)
	checkMutate("FindUserByToken", um.FindUserByToken(token))
	checkMutate("GetUserIncludingDeleting", um.GetUserIncludingDeleting("alice"))
	checkMutate("ListUsers", um.ListUsers()[0])
	checkMutate("ListAllUsers", um.ListAllUsers()[0])
	checkMutate("GetUserForSync", um.GetUserForSync("alice"))
}

func TestUserEventRemove_ClonesBindPorts(t *testing.T) {
	um := NewUserManager(nil, "test-node")
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	um.mu.Lock()
	um.users["alice"].BindPorts = []uint32{21001, 21002}
	ts := um.users["alice"].UpdatedAtUs
	um.mu.Unlock()

	sub := um.Subscribe()
	defer um.Unsubscribe(sub)

	if err := um.RemoveUser(RemoveUserRequest{Username: "alice"}); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	ev := <-sub
	if ev.Type != UserEventRemove || !slices.Equal(ev.Ports, []uint32{21001, 21002}) {
		t.Fatalf("unexpected remove event: %+v", ev)
	}
	ev.Ports[0] = 55555

	stored := um.GetUserIncludingDeleting("alice")
	if stored.BindPorts[0] != 21001 {
		t.Fatalf("mutating UserEventRemove.Ports mutated stored BindPorts: %v", stored.BindPorts)
	}

	// Also verify SyncUpsertUser tombstone remove event clones BindPorts.
	if err := um.AddUser(AddUserRequest{Username: "bob", Password: "pw"}); err != nil {
		t.Fatalf("AddUser bob: %v", err)
	}
	<-sub // consume Add
	um.mu.Lock()
	um.users["bob"].BindPorts = []uint32{22001}
	tsBob := um.users["bob"].UpdatedAtUs
	um.mu.Unlock()

	tombstone := &contracts.User{
		Username:    "bob",
		UpdatedAtUs: tsBob + ts + 1000,
		OriginNode:  "node-b",
		Hash:        "tomb-hash",
	}
	tombstone.MarkDeleting()
	if _, err := um.SyncUpsertUser(tombstone); err != nil {
		t.Fatalf("SyncUpsertUser tombstone: %v", err)
	}
	ev2 := <-sub
	if ev2.Type != UserEventRemove || !slices.Equal(ev2.Ports, []uint32{22001}) {
		t.Fatalf("unexpected sync remove event: %+v", ev2)
	}
	ev2.Ports[0] = 66666
	if um.GetUserIncludingDeleting("bob").BindPorts[0] != 22001 {
		t.Fatal("mutating SyncUpsertUser remove event Ports mutated stored BindPorts")
	}
}

func TestUserGetters_ConcurrentReadAndMutate(t *testing.T) {
	um, _ := newTestManagerWithForward(t)
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw", Group: "g1"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	u0, err := um.GetUser("alice")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	token := u0.AuthToken

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = um.SetUserBandwidthLimit("alice", forward.BandwidthUpload, int64(1000+i))
			_ = um.SetUserGroup("alice", "g2")
			port, err := um.GetBindPort(GetBindPortRequest{
				Username:      "alice",
				TargetPort:    19001,
				ContainerType: contracts.ContainerXray,
				InboundTag:    "in1",
				Protocol:      contracts.ProtocolVLess,
			})
			if err == nil && i%5 == 0 {
				_ = um.ReleaseBindPort(ReleaseBindPortRequest{Username: "alice", BindPort: port})
			}
			um.statsCollector.collect()
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if u, err := um.GetUser("alice"); err == nil {
				_ = u.Group
				_ = len(u.BindPorts)
				_ = len(u.PortMappings)
			}
			if u := um.FindUserByToken(token); u != nil {
				_ = u.BandwidthUploadBps
			}
			for _, u := range um.ListUsers() {
				_ = u.Username
			}
			for _, u := range um.ListAllUsers() {
				_ = u.BindPorts
			}
			if u := um.GetUserForSync("alice"); u != nil {
				_ = u.Hash
			}
		}
	}()

	wg.Wait()
}

// --- D2-8: SuspendContainerForwards skips __relay: rules ---

func TestSuspendContainerForwards_SkipsChainRelayRules(t *testing.T) {
	fwdMgr, err := forward.NewDefaultForwardManager(forward.PortAllocatorConfig{
		MinPort: 23500,
		MaxPort: 23599,
	})
	if err != nil {
		t.Fatalf("NewDefaultForwardManager: %v", err)
	}
	t.Cleanup(func() { _ = fwdMgr.Close() })

	um := NewUserManager(fwdMgr, "test-node")
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	userPort, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    17001,
		ContainerType: contracts.ContainerXray,
		InboundTag:    "vless-in",
		Protocol:      contracts.ProtocolVLess,
	})
	if err != nil {
		t.Fatalf("GetBindPort: %v", err)
	}

	relayRule, err := fwdMgr.AddRule(forward.ForwardRule{
		Username:      "__relay:relay-1",
		ContainerType: contracts.ContainerXray,
		InboundTag:    "vless-in",
		Protocol:      contracts.ProtocolVLess,
		Network:       string(forward.NetworkTCP),
		TargetAddr:    "127.0.0.1:17001",
		ListenPort:    0,
	})
	if err != nil {
		t.Fatalf("AddRule relay: %v", err)
	}

	if err := um.SuspendContainerForwards(contracts.ContainerXray); err != nil {
		t.Fatalf("SuspendContainerForwards: %v", err)
	}

	if fwdMgr.GetRule("xray:vless-in:alice") != nil {
		t.Fatal("expected normal user forward rule to be removed")
	}
	if err := fwdMgr.AllocateSpecificPort(userPort); err != nil {
		t.Fatalf("expected user port %d released, got %v", userPort, err)
	}
	fwdMgr.ReleasePort(userPort)

	if gotRelay := fwdMgr.GetRule(relayRule.RuleKey()); gotRelay == nil || gotRelay.ListenPort != relayRule.ListenPort {
		t.Fatalf("expected __relay rule preserved on port %d, got %+v", relayRule.ListenPort, gotRelay)
	}
	if err := fwdMgr.AllocateSpecificPort(relayRule.ListenPort); err == nil {
		t.Fatalf("expected __relay port %d to stay claimed while relay rule active", relayRule.ListenPort)
	}
}

// --- D2-10: GetUserStats / drainUserDelta multi-inbound aggregation ---

func TestUserTrafficStats_MultiInboundAggregation(t *testing.T) {
	mockFM := &mockStatsForwardManager{
		records: []forward.ForwardTrafficRecord{
			{
				RuleKey:       "xray:in1:alice",
				Username:      "alice",
				ContainerType: contracts.ContainerXray,
				InboundTag:    "in1",
				Protocol:      contracts.ProtocolVLess,
				UplinkBytes:   100,
				DownlinkBytes: 200,
			},
			{
				RuleKey:       "xray:in2:alice",
				Username:      "alice",
				ContainerType: contracts.ContainerXray,
				InboundTag:    "in2",
				Protocol:      contracts.ProtocolVMess,
				UplinkBytes:   300,
				DownlinkBytes: 400,
			},
			{
				RuleKey:       "xray:in1:bob",
				Username:      "bob",
				ContainerType: contracts.ContainerXray,
				InboundTag:    "in1",
				Protocol:      contracts.ProtocolVLess,
				UplinkBytes:   999,
				DownlinkBytes: 888,
			},
		},
	}
	um := NewUserManager(mockFM, "test-node")
	um.statsCollector.collect()

	st, ok := um.GetUserTrafficStats("alice")
	if !ok {
		t.Fatal("expected alice stats")
	}
	if st.DeltaUplink != 400 || st.DeltaDownlink != 600 || st.TotalUplink != 400 || st.TotalDownlink != 600 {
		t.Fatalf("GetUserTrafficStats aggregated mismatch: %+v", st)
	}
	if st.ContainerType != contracts.ContainerXray {
		t.Fatalf("expected unanimous ContainerType=xray, got %q", st.ContainerType)
	}
	if st.InboundTag != "" || st.Protocol != "" {
		t.Fatalf("expected mixed InboundTag/Protocol cleared, got inbound=%q proto=%q", st.InboundTag, st.Protocol)
	}

	drained, ok := um.GetUserDeltaTraffic("alice", true /* reset */)
	if !ok {
		t.Fatal("expected alice delta stats")
	}
	if drained.DeltaUplink != 400 || drained.DeltaDownlink != 600 || drained.TotalUplink != 400 || drained.TotalDownlink != 600 {
		t.Fatalf("GetUserDeltaTraffic aggregated mismatch: %+v", drained)
	}

	// Second read must return 0 delta across all inbounds (none left over).
	drained2, ok := um.GetUserDeltaTraffic("alice", true)
	if !ok {
		t.Fatal("expected alice entry to remain on second read")
	}
	if drained2.DeltaUplink != 0 || drained2.DeltaDownlink != 0 || drained2.TotalUplink != 400 || drained2.TotalDownlink != 600 {
		t.Fatalf("second GetUserDeltaTraffic expected 0 delta and preserved totals, got %+v", drained2)
	}

	// Bob's delta must remain untouched.
	bobStats, ok := um.GetUserTrafficStats("bob")
	if !ok || bobStats.DeltaUplink != 999 || bobStats.DeltaDownlink != 888 {
		t.Fatalf("expected bob stats untouched, got ok=%v stats=%+v", ok, bobStats)
	}
}

// --- D2-11: RotateUserPortForInbound container normalization ---

func TestRotateUserPortForInbound_NormalizesContainerAliases(t *testing.T) {
	um, fwdMgr := newTestManagerWithForward(t)
	if err := um.AddUser(AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	sbOld, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    18001,
		ContainerType: contracts.ContainerSingbox,
		InboundTag:    "sb-in",
		Protocol:      contracts.ProtocolVMess,
	})
	if err != nil {
		t.Fatalf("GetBindPort singbox: %v", err)
	}
	hyOld, err := um.GetBindPort(GetBindPortRequest{
		Username:      "alice",
		TargetPort:    18002,
		ContainerType: contracts.ContainerHysteria,
		InboundTag:    "hy-in",
		Protocol:      contracts.ProtocolHysteria2,
		Network:       string(forward.NetworkUDP),
	})
	if err != nil {
		t.Fatalf("GetBindPort hysteria: %v", err)
	}

	sbNew, err := um.RotateUserPortForInbound("alice", "sing-box", "sb-in", 0)
	if err != nil {
		t.Fatalf("RotateUserPortForInbound(sing-box): %v", err)
	}
	if sbNew == 0 || sbNew == sbOld {
		t.Fatalf("expected rotated singbox port != %d, got %d", sbOld, sbNew)
	}
	if r := fwdMgr.GetRule("singbox:sb-in:alice"); r == nil || r.ListenPort != sbNew {
		t.Fatalf("expected canonical singbox rule with port %d, got %+v", sbNew, r)
	}

	hyNew, err := um.RotateUserPortForInbound("alice", " HYSTERIA2 ", "hy-in", 0)
	if err != nil {
		t.Fatalf("RotateUserPortForInbound(hysteria2): %v", err)
	}
	if hyNew == 0 || hyNew == hyOld {
		t.Fatalf("expected rotated hysteria port != %d, got %d", hyOld, hyNew)
	}
	if r := fwdMgr.GetRule("hysteria:hy-in:alice"); r == nil || r.ListenPort != hyNew {
		t.Fatalf("expected canonical hysteria rule with port %d, got %+v", hyNew, r)
	}
}

// --- D2-16: DrainStats preserves non-zero final window traffic for deleted/expired users ---

func TestBandwidthStatsCollector_DrainStats_DeletedAndExpiredUsers(t *testing.T) {
	t.Run("deleted and expired users keep final-window non-zero deltas alongside active users", func(t *testing.T) {
		mockFM := &mockStatsForwardManager{
			records: []forward.ForwardTrafficRecord{
				{RuleKey: "xray:in1:alice-del", Username: "alice-del", ContainerType: contracts.ContainerXray, InboundTag: "in1", Protocol: contracts.ProtocolVLess, UplinkBytes: 111, DownlinkBytes: 222},
				{RuleKey: "xray:in1:bob-exp", Username: "bob-exp", ContainerType: contracts.ContainerXray, InboundTag: "in1", Protocol: contracts.ProtocolVLess, UplinkBytes: 333, DownlinkBytes: 444},
				{RuleKey: "xray:in1:carol-keep", Username: "carol-keep", ContainerType: contracts.ContainerXray, InboundTag: "in1", Protocol: contracts.ProtocolVLess, UplinkBytes: 50, DownlinkBytes: 60},
			},
		}
		um := NewUserManager(mockFM, "test-node")
		_ = um.AddUser(AddUserRequest{Username: "alice-del", Password: "pw"})
		_ = um.AddUser(AddUserRequest{Username: "bob-exp", Password: "pw", TTL: 20 * time.Millisecond})
		_ = um.AddUser(AddUserRequest{Username: "carol-keep", Password: "pw"})

		um.statsCollector.collect()
		if err := um.RemoveUser(RemoveUserRequest{Username: "alice-del"}); err != nil {
			t.Fatalf("RemoveUser alice-del: %v", err)
		}
		time.Sleep(30 * time.Millisecond) // expire bob-exp

		col := NewBandwidthStatsCollector(um)
		drained := col.DrainStats()

		got := make(map[string][2]int64)
		for _, st := range drained {
			got[st.Name] = [2]int64{st.Uplink, st.Downlink}
		}
		if got["alice-del"] != [2]int64{111, 222} {
			t.Fatalf("alice-del missing or wrong traffic: %+v", got)
		}
		if got["bob-exp"] != [2]int64{333, 444} {
			t.Fatalf("bob-exp missing or wrong traffic: %+v", got)
		}
		if got["carol-keep"] != [2]int64{50, 60} {
			t.Fatalf("carol-keep wrong traffic: %+v", got)
		}

		// Second drain with no new traffic must NOT re-emit deleted/expired users.
		drained2 := col.DrainStats()
		for _, st := range drained2 {
			if st.Name == "alice-del" || st.Name == "bob-exp" {
				t.Fatalf("deleted/expired user %s should not emit zero-delta row on subsequent scrape: %+v", st.Name, st)
			}
		}
	})

	t.Run("last remaining user deleted still drains non-zero delta", func(t *testing.T) {
		mockFM := &mockStatsForwardManager{
			records: []forward.ForwardTrafficRecord{
				{RuleKey: "xray:in1:solo", Username: "solo", ContainerType: contracts.ContainerXray, InboundTag: "in1", Protocol: contracts.ProtocolVLess, UplinkBytes: 700, DownlinkBytes: 900},
			},
		}
		um := NewUserManager(mockFM, "test-node")
		_ = um.AddUser(AddUserRequest{Username: "solo", Password: "pw"})
		um.statsCollector.collect()
		_ = um.RemoveUser(RemoveUserRequest{Username: "solo"})

		if len(um.ListAllUsers()) != 0 {
			t.Fatalf("precondition: expected 0 active users, got %d", len(um.ListAllUsers()))
		}

		col := NewBandwidthStatsCollector(um)
		drained := col.DrainStats()
		if len(drained) != 1 || drained[0].Name != "solo" || drained[0].Uplink != 700 || drained[0].Downlink != 900 {
			t.Fatalf("expected solo final-window stats 700/900, got %+v", drained)
		}
		if drainedAgain := col.DrainStats(); len(drainedAgain) != 0 {
			t.Fatalf("expected empty stats after reset when 0 active users remain, got %+v", drainedAgain)
		}
	})
}

package cmd

import (
	"path/filepath"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
)

// openTestDB opens a migrated in-memory (temp file) SQLite DB for tests.
func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := store.Migrate(db, migrations.All); err != nil {
		db.Close()
		t.Fatalf("store.Migrate: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestStartupWiring_ClusterDisabled: when cluster_user.enabled=false,
// UserManager should not have cluster enabled.
func TestStartupWiring_ClusterDisabled(t *testing.T) {
	mgr := usermanager.NewUserManager(nil, "node-test")
	if mgr.IsClusterEnabled() {
		t.Fatal("cluster should be disabled by default")
	}
}

// TestStartupWiring_ClusterEnabled: when cluster_user.enabled=true,
// UserManager gets EnableClusterSync called and is cluster-enabled.
func TestStartupWiring_ClusterEnabled(t *testing.T) {
	db := openTestDB(t)
	ngStore := store.NewSQLiteNodeGroupsStore(db)

	mgr := usermanager.NewUserManager(nil, "node-test")
	mgr.EnableClusterSync("default", ngStore)

	if !mgr.IsClusterEnabled() {
		t.Fatal("cluster should be enabled after EnableClusterSync")
	}
	if mgr.LocalNodeName() != "node-test" {
		t.Errorf("expected node-test, got %q", mgr.LocalNodeName())
	}
}

// TestStartupWiring_NodeGroupsSeed: empty store gets seeded with default group.
func TestStartupWiring_NodeGroupsSeed(t *testing.T) {
	db := openTestDB(t)
	ngStore := store.NewSQLiteNodeGroupsStore(db)

	// Seed if empty (mirrors server.go logic)
	groups, err := ngStore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) == 0 {
		if err := ngStore.Set([]string{"default"}); err != nil {
			t.Fatal(err)
		}
	}

	groups, err = ngStore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0] != "default" {
		t.Errorf("expected [default], got %v", groups)
	}
}

// TestStartupWiring_BackfillClusterFields: users with UpdatedAtUs==0 get backfilled.
func TestStartupWiring_BackfillClusterFields(t *testing.T) {
	mgr := usermanager.NewUserManager(nil, "node-test")
	mgr.EnableClusterSync("default", nil)

	// Add a user (UpdatedAtUs is always set now, regardless of cluster mode)
	_ = mgr.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"})
	u := mgr.GetUserForSync("alice")
	if u == nil {
		t.Fatal("alice not found")
	}
	if u.UpdatedAtUs == 0 {
		t.Error("expected UpdatedAtUs to be set by AddUser")
	}
}

// TestInitClusterSync_SeedsDefaultGroupBeforeEnableClusterSync guards against
// leaving local_node_groups unseeded on first boot, which would otherwise keep
// cachedNodeGroups empty (failing closed for node default visibility) until restart.
func TestInitClusterSync_SeedsDefaultGroupBeforeEnableClusterSync(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	mgr, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	cfg := &appconfig.AppConfig{
		ClusterUser: appconfig.ClusterUserConfig{
			Enabled:      true,
			DefaultGroup: "default",
		},
	}
	initClusterSync(cfg, sm, mgr)

	vipUser := &contracts.User{Username: "vip-only", Group: "vip"}
	defaultUser := &contracts.User{Username: "def-user", Group: "default"}
	emptyUser := &contracts.User{Username: "empty-user", Group: ""}
	if mgr.IsUserVisible(vipUser) {
		t.Fatal("cross-group user must NOT be visible on first boot when local_node_groups was seeded to default")
	}
	if mgr.IsUserVisible(emptyUser) {
		t.Fatal("empty-group user must NOT be visible in cluster mode")
	}
	if !mgr.IsUserVisible(defaultUser) {
		t.Fatal("default-group user should be visible after initClusterSync")
	}
}

func TestInitClusterSync_BackfillsEmptyGroupEvenWhenUpdatedAtSet(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	// Seed an active user with UpdatedAtUs != 0 but empty Group.
	if err := sm.UserStore().Save(&contracts.User{
		Username:    "legacy-empty-group",
		AuthToken:   "11111111-1111-4111-8111-111111111111",
		Group:       "",
		UpdatedAtUs: 12345,
		OriginNode:  "node-old",
	}); err != nil {
		t.Fatalf("Save user: %v", err)
	}

	mgr, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	cfg := &appconfig.AppConfig{
		ClusterUser: appconfig.ClusterUserConfig{
			Enabled:      true,
			DefaultGroup: "default",
		},
	}
	initClusterSync(cfg, sm, mgr)

	got := mgr.GetUserForSync("legacy-empty-group")
	if got == nil {
		t.Fatal("legacy-empty-group missing")
	}
	if got.Group != "default" {
		t.Fatalf("Group = %q, want default after backfill", got.Group)
	}
	if !mgr.IsUserVisible(got) {
		t.Fatal("backfilled user should be visible on default node")
	}
}

func TestInitClusterSync_EmptyNodeGroupsFailClosed(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	mgr, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}

	cfg := &appconfig.AppConfig{
		ClusterUser: appconfig.ClusterUserConfig{
			Enabled:      true,
			DefaultGroup: "",
		},
	}
	initClusterSync(cfg, sm, mgr)

	ngStore := store.NewSQLiteNodeGroupsStore(sm.DB())
	groups, err := ngStore.List()
	if err != nil {
		t.Fatalf("ngStore.List: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("expected empty node_groups (must not seed [\"\"]), got %v", groups)
	}

	vipUser := &contracts.User{Username: "vip-u", Group: "vip"}
	if mgr.IsUserVisible(vipUser) {
		t.Fatal("empty node groups must fail closed for IsUserVisible in cluster mode")
	}
	if mgr.CanUserAccessInbound(vipUser, nil) {
		t.Fatal("empty node groups must fail closed for inbound with empty groups")
	}
	if !mgr.CanUserAccessInbound(vipUser, []string{"vip"}) {
		t.Fatal("explicit inbound groups must still override empty node groups")
	}
}

func TestInitClusterSync_OneTimeSeedPreservesExplicitEmptyGroups(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	cfg := &appconfig.AppConfig{
		ClusterUser: appconfig.ClusterUserConfig{
			Enabled:      true,
			DefaultGroup: "default",
		},
	}

	// First boot: fresh DB gets seeded once with ["default"].
	mgr1, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore (boot 1): %v", err)
	}
	initClusterSync(cfg, sm, mgr1)

	ngStore := store.NewSQLiteNodeGroupsStore(sm.DB())
	groups, err := ngStore.List()
	if err != nil {
		t.Fatalf("ngStore.List (boot 1): %v", err)
	}
	if len(groups) != 1 || groups[0] != "default" {
		t.Fatalf("expected [default] on first boot, got %v", groups)
	}

	// Operator explicitly sets node.groups = [] (Fail-Closed).
	if err := ngStore.Set([]string{}); err != nil {
		t.Fatalf("ngStore.Set([]): %v", err)
	}

	// Second boot: node_groups_initialized already exists, so [] must NOT be overwritten.
	mgr2, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore (boot 2): %v", err)
	}
	initClusterSync(cfg, sm, mgr2)

	groups, err = ngStore.List()
	if err != nil {
		t.Fatalf("ngStore.List (boot 2): %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("expected [] preserved across restart, got %v", groups)
	}
	if mgr2.IsUserVisible(&contracts.User{Username: "def-user", Group: "default"}) {
		t.Fatal("explicit empty node_groups must remain fail-closed across restart")
	}
}

func TestInitClusterSync_ExistingNonEmptyGroupsUpgradeDoesNotReseedLater(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sm, err := store.NewStoreManager(dsn, migrations.All)
	if err != nil {
		t.Fatalf("NewStoreManager: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })

	// Simulate an upgraded DB that already has ["vip"] before node_groups_initialized existed.
	ngStore := store.NewSQLiteNodeGroupsStore(sm.DB())
	if err := ngStore.Set([]string{"vip"}); err != nil {
		t.Fatalf("ngStore.Set([vip]): %v", err)
	}

	cfg := &appconfig.AppConfig{
		ClusterUser: appconfig.ClusterUserConfig{
			Enabled:      true,
			DefaultGroup: "default",
		},
	}

	mgr1, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore: %v", err)
	}
	initClusterSync(cfg, sm, mgr1)

	groups, err := ngStore.List()
	if err != nil {
		t.Fatalf("ngStore.List: %v", err)
	}
	if len(groups) != 1 || groups[0] != "vip" {
		t.Fatalf("expected existing [vip] preserved, got %v", groups)
	}

	// Operator clears node.groups = [], restarts -> must remain [].
	if err := ngStore.Set([]string{}); err != nil {
		t.Fatalf("ngStore.Set([]): %v", err)
	}
	mgr2, err := usermanager.NewUserManagerWithStore(nil, sm, "node-test")
	if err != nil {
		t.Fatalf("NewUserManagerWithStore (boot 2): %v", err)
	}
	initClusterSync(cfg, sm, mgr2)

	groups, err = ngStore.List()
	if err != nil {
		t.Fatalf("ngStore.List (boot 2): %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("expected [] preserved after upgrade+clear, got %v", groups)
	}
}

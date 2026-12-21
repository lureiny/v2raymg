package singbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
)

func readSingboxConfigMap(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return root
}

func singboxOutboundSlice(t *testing.T, root map[string]any) []map[string]any {
	t.Helper()
	raw, _ := root["outbounds"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("outbound entry is not map[string]any: %T", item)
		}
		out = append(out, m)
	}
	return out
}

func singboxOutboundTags(t *testing.T, root map[string]any) []string {
	t.Helper()
	obs := singboxOutboundSlice(t, root)
	tags := make([]string, 0, len(obs))
	for _, ob := range obs {
		tags = append(tags, ob["tag"].(string))
	}
	return tags
}

func newFakeSingboxTestContainer(t *testing.T, minPort, maxPort uint32) (*SingboxContainer, *store.StoreManager) {
	t.Helper()
	dir := t.TempDir()
	fakeBin := writeFakeSingboxScript(t, dir)
	sm, fm, um := newContainerTestDeps(t, minPort, maxPort)

	var sc SingboxConfig
	if err := sc.Decode(map[string]any{
		"binary_path":      fakeBin,
		"config_file_path": filepath.Join(dir, "sing-box.json"),
		"data_dir":         dir,
		"auto_download":    false,
	}); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, err := NewSingboxContainer(sc, WithStoreMgr(sm), WithPortClaimer(fm), WithUserManager(um))
	if err != nil {
		t.Fatalf("NewSingboxContainer: %v", err)
	}
	t.Cleanup(c.Close)
	return c, sm
}

func shadowTLSURI(host, port, stlsHost, stlsPwd string) string {
	ui := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:ss-pass"))
	plugin := url.QueryEscape("shadow-tls;host=" + stlsHost + ";passwd=" + stlsPwd + ";version=3")
	return "ss://" + ui + "@" + host + ":" + port + "?plugin=" + plugin
}

func TestSingboxContainer_ImplementsOutboundManager(t *testing.T) {
	c, _ := newFakeSingboxTestContainer(t, 43000, 43050)
	if _, ok := any(c).(container.OutboundManager); !ok {
		t.Fatal("SingboxContainer must implement container.OutboundManager")
	}
}

func TestSingboxBuildConfigWithOutbounds_DeterministicShadowTLSAndChainCoexistence(t *testing.T) {
	sc := SingboxConfig{LogLevel: "warn"}
	chainInb, err := fastAddBuildInbound("in-chain", map[string]any{
		"protocol": "vmess",
		"port":     uint32(43100),
		"listen":   "127.0.0.1",
		"uuid":     "11111111-1111-1111-1111-111111111111",
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound: %v", err)
	}
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://u:p@100.64.0.11:1080#ChainIn",
	})

	baseNoOb, err := BuildConfig(sc, []*SingboxInbound{chainInb})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	withNil, err := BuildConfigWithOutbounds(sc, []*SingboxInbound{chainInb}, nil)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds(nil): %v", err)
	}
	if !bytes.Equal(baseNoOb, withNil) {
		t.Fatalf("BuildConfig wrapper mismatch:\n%s\nvs\n%s", baseNoOb, withNil)
	}

	obsA := []contracts.OutboundSpec{
		{Tag: "zebra", URI: shadowTLSURI("z.example.com", "443", "www.bing.com", "stls-pw")},
		{Tag: "alpha", URI: "snell://psk-v4@a.example.com:4004?version=4"},
	}
	obsB := []contracts.OutboundSpec{obsA[1], obsA[0]}

	dataA, err := BuildConfigWithOutbounds(sc, []*SingboxInbound{chainInb}, obsA)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds A: %v", err)
	}
	dataB, err := BuildConfigWithOutbounds(sc, []*SingboxInbound{chainInb}, obsB)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds B: %v", err)
	}
	if !bytes.Equal(dataA, dataB) {
		t.Fatalf("output not deterministic:\n%s\nvs\n%s", dataA, dataB)
	}

	var root map[string]any
	if err := json.Unmarshal(dataA, &root); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	gotTags := singboxOutboundTags(t, root)
	wantTags := []string{
		"direct",
		"__chain_out__:in-chain",
		"__out__:alpha",
		"__out__:zebra:shadowtls",
		"__out__:zebra",
	}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("outbound tags = %v, want %v", gotTags, wantTags)
	}

	obs := singboxOutboundSlice(t, root)
	if obs[4]["detour"] != "__out__:zebra:shadowtls" {
		t.Fatalf("zebra detour = %v, want __out__:zebra:shadowtls", obs[4]["detour"])
	}

	route := root["route"].(map[string]any)
	rules := route["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("expected exactly 1 chain route rule, got %v", rules)
	}
	r0 := rules[0].(map[string]any)
	if r0["outbound"] != "__chain_out__:in-chain" {
		t.Fatalf("chain route rule outbound = %v, want __chain_out__:in-chain", r0["outbound"])
	}

	// snell v3 is rejected by sing-box renderer.
	if _, err := BuildConfigWithOutbounds(sc, nil, []contracts.OutboundSpec{
		{Tag: "snell-bad", URI: "snell://psk@s.example.com:4003?version=3"},
	}); err == nil {
		t.Fatal("expected snell v3 validation error")
	}
}

func TestSingboxOutbound_CRUD_Sort_Clone_PreserveFields(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 43200, 43250)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	if err := c.FastAddInbound("chain-in", map[string]any{
		"protocol":     "hysteria2",
		"port":         uint32(43201),
		"password":     "pw-chain",
		"cert_file":    certFile,
		"key_file":     keyFile,
		"inbound_type": "chain",
		"chain_uri":    "socks5://u:p@100.64.0.21:1080#ChainIn",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	ctx := context.Background()
	refZ := &contracts.ChainRef{ExitNodeID: "n-1", ExitInboundTag: "in-1", ExitContainer: "singbox", RelayID: "r-1"}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:       "zebra",
		URI:       shadowTLSURI("z.example.com", "443", "www.bing.com", "stls-secret"),
		Remark:    "Z node",
		ChainRef:  refZ,
		ManagedBy: "chain_inbound",
	}); err != nil {
		t.Fatalf("AddOutbound zebra: %v", err)
	}
	refZ.ExitNodeID = "mutated"

	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "alpha",
		URI:    "snell://psk-v4@a.example.com:4004?version=4",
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

	// Config file permissions stay 0600 and contain all expected tags.
	if info, err := os.Stat(c.ConfigFile()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config mode = %v err = %v, want 0600", info.Mode().Perm(), err)
	}
	gotTags := singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags := []string{"direct", "__out__:alpha", "__out__:chain-in", "__out__:zebra:shadowtls", "__out__:zebra"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags = %v, want %v", gotTags, wantTags)
	}

	// Deep-clone and JSON omission check.
	gotZ, ok := c.GetOutbound("zebra")
	if !ok {
		t.Fatal("GetOutbound zebra not found")
	}
	if gotZ.ContainerType != contracts.ContainerSingbox || gotZ.ChainRef == nil || gotZ.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("unexpected GetOutbound zebra: %+v", gotZ)
	}
	gotZ.ChainRef.ExitNodeID = "mutated-get"
	gotZ2, _ := c.GetOutbound("zebra")
	if gotZ2.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("ChainRef not cloned on GetOutbound: %+v", gotZ2.ChainRef)
	}
	jb, err := json.Marshal(gotZ2)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(jb), "stls-secret") {
		t.Fatalf("JSON marshaled OutboundSpec leaked URI: %s", jb)
	}

	list := c.ListOutbounds()
	if len(list) != 3 || list[0].Tag != "alpha" || list[1].Tag != "chain-in" || list[2].Tag != "zebra" {
		t.Fatalf("ListOutbounds = %+v, want [alpha, chain-in, zebra]", list)
	}
	if list[1].ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Fatalf("chain-in ManagedBy = %q, want %q", list[1].ManagedBy, contracts.OutboundManagedByChainInbound)
	}
	list[2].ChainRef.ExitNodeID = "mutated-list"
	if gotZ3, _ := c.GetOutbound("zebra"); gotZ3.ChainRef.ExitNodeID != "n-1" {
		t.Fatalf("ChainRef not cloned on ListOutbounds: %+v", gotZ3.ChainRef)
	}

	// Update preserves CreatedAt & ManagedBy and updates config on disk.
	origCreated := gotZ2.CreatedAt
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:       "zebra",
		URI:       "socks5://u:p@z2.example.com:2080",
		Remark:    "Z updated",
		ManagedBy: "overwrite-attempt",
		CreatedAt: 42,
	}); err != nil {
		t.Fatalf("UpdateOutbound zebra: %v", err)
	}
	updated, _ := c.GetOutbound("zebra")
	if updated.CreatedAt != origCreated || updated.ManagedBy != "chain_inbound" {
		t.Fatalf("UpdateOutbound did not preserve CreatedAt/ManagedBy: %+v (origCreated=%d)", updated, origCreated)
	}
	rec, err := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "zebra")
	if err != nil || rec == nil || rec.ManagedBy != "chain_inbound" || rec.CreatedAt != origCreated {
		t.Fatalf("store record after update unexpected: rec=%+v err=%v", rec, err)
	}

	gotTags = singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags = []string{"direct", "__out__:alpha", "__out__:chain-in", "__out__:zebra"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags after update = %v, want %v", gotTags, wantTags)
	}

	// Reload preserves standalone outbounds (exercises process.go applyConfigLocked).
	if err := c.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	gotTags = singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags after Reload = %v, want %v", gotTags, wantTags)
	}

	// Missing update / remove return ErrOutboundNotFound.
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "missing", URI: "socks5://u:p@m.example.com:1080"}); !errors.Is(err, contracts.ErrOutboundNotFound) {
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
	if rec, err := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "zebra"); err != nil || rec != nil {
		t.Fatalf("zebra still in store: rec=%+v err=%v", rec, err)
	}
	gotTags = singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags = []string{"direct", "__out__:alpha", "__out__:chain-in"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags after remove = %v, want %v", gotTags, wantTags)
	}

	// RemoveInboundConfig leaves the auto-created chain-in outbound alive.
	if err := c.RemoveInboundConfig("chain-in"); err != nil {
		t.Fatalf("RemoveInboundConfig chain-in: %v", err)
	}
	if _, ok := c.GetOutbound("chain-in"); !ok {
		t.Fatal("RemoveInboundConfig must keep chain-in outbound alive")
	}
}

func TestSingboxOutbound_ValidationAndClosed(t *testing.T) {
	c, _ := newFakeSingboxTestContainer(t, 43300, 43350)
	ctx := context.Background()

	for _, tag := range []string{"", "direct", "DIRECT", "block", "reject", "api", "proxy", "pass", "compatible", "global", "__bad", "bad/tag"} {
		if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: tag, URI: "socks5://u:p@a.example.com:1080"}); err == nil {
			t.Errorf("AddOutbound(%q) expected tag error", tag)
		}
	}

	for _, rawURI := range []string{
		"",
		"host:1080",
		"snell://psk@s.example.com:4003?version=3",
	} {
		if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "valid", URI: rawURI}); err == nil {
			t.Errorf("AddOutbound(%q) expected URI validation error", rawURI)
		}
	}

	// snell v4 succeeds when stopped.
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "snell4", URI: "snell://psk@s.example.com:4004?version=4"}); err != nil {
		t.Fatalf("AddOutbound snell v4 while stopped: %v", err)
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "snell4", URI: "snell://psk@s.example.com:4003?version=3"}); err == nil {
		t.Fatal("UpdateOutbound snell v3 expected error")
	}

	c.Close()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "after-close", URI: "socks5://u:p@a.example.com:1080"}); err == nil {
		t.Fatal("AddOutbound on closed container expected error")
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "snell4", URI: "socks5://u:p@a.example.com:1080"}); err == nil {
		t.Fatal("UpdateOutbound on closed container expected error")
	}
	if err := c.RemoveOutbound(ctx, "snell4"); err == nil {
		t.Fatal("RemoveOutbound on closed container expected error")
	}
}

func TestSingboxOutbound_RollbackOnCheckAndRunFailure(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 43400, 43450)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	ctx := context.Background()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@base.example.com:1080",
		Remark: "base",
	}); err != nil {
		t.Fatalf("AddOutbound base: %v", err)
	}

	origPID := c.runner.PID()
	origCfg, err := os.ReadFile(c.ConfigFile())
	if err != nil {
		t.Fatalf("read config: %v", err)
	}

	// Case 1: check fails -> PID, disk config, memory, DB untouched.
	err = c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "bad-check",
		URI: "socks5://u:FAIL_CHECK_MARKER@bad.example.com:1080",
	})
	if err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected check error, got %v", err)
	}
	if c.runner.PID() != origPID {
		t.Fatalf("PID changed after check failure: got %d, want %d", c.runner.PID(), origPID)
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("disk config changed despite check failure")
	}
	if _, ok := c.GetOutbound("bad-check"); ok {
		t.Fatal("bad-check remained in memory")
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "bad-check"); rec != nil {
		t.Fatal("bad-check persisted in DB")
	}

	// Case 2: run crashes -> previous config restored and restarted; memory & DB unchanged.
	err = c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "bad-run",
		URI: "socks5://u:FAIL_RUN_MARKER@bad.example.com:1080",
	})
	if err == nil || !strings.Contains(err.Error(), "readiness") {
		t.Fatalf("expected readiness rollback error, got %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected process restarted after run failure rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatalf("disk config not rolled back:\ngot:\n%s\nwant:\n%s", after, origCfg)
	}
	if _, ok := c.GetOutbound("bad-run"); ok {
		t.Fatal("bad-run remained in memory")
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "bad-run"); rec != nil {
		t.Fatal("bad-run persisted in DB")
	}

	// Case 3: update fails check -> base preserved in disk, memory, DB.
	err = c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:FAIL_CHECK_MARKER@bad.example.com:1080",
		Remark: "broken",
	})
	if err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected update check error, got %v", err)
	}
	if got, _ := c.GetOutbound("base"); got.Remark != "base" {
		t.Fatalf("base mutated in memory after failed update: %+v", got)
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("disk config changed despite failed update check")
	}
}

func TestSingboxOutbound_RollbackOnDBFailure(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 43500, 43550)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	ctx := context.Background()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@base.example.com:1080",
		Remark: "base-remark",
	}); err != nil {
		t.Fatalf("AddOutbound base: %v", err)
	}
	origCfg, err := os.ReadFile(c.ConfigFile())
	if err != nil {
		t.Fatalf("read config: %v", err)
	}

	if _, err := sm.DB().DB().Exec("DROP TABLE outbounds"); err != nil {
		t.Fatalf("DROP TABLE outbounds: %v", err)
	}

	// Add DB failure -> config rolled back and process stays running.
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "fail-add",
		URI: "socks5://u:p@fail.example.com:1080",
	}); err == nil {
		t.Fatal("expected AddOutbound DB error")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Add DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatalf("config not rolled back after Add DB failure:\ngot:\n%s\nwant:\n%s", after, origCfg)
	}
	if _, ok := c.GetOutbound("fail-add"); ok {
		t.Fatal("fail-add committed in memory")
	}

	// Update DB failure -> config rolled back.
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:    "base",
		URI:    "socks5://u:p@changed.example.com:2080",
		Remark: "changed",
	}); err == nil {
		t.Fatal("expected UpdateOutbound DB error")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Update DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatalf("config not rolled back after Update DB failure:\ngot:\n%s\nwant:\n%s", after, origCfg)
	}
	if got, _ := c.GetOutbound("base"); got.Remark != "base-remark" {
		t.Fatalf("memory updated despite DB failure: %+v", got)
	}

	// Remove DB failure -> config rolled back.
	if err := c.RemoveOutbound(ctx, "base"); err == nil {
		t.Fatal("expected RemoveOutbound DB error")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Remove DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatalf("config not rolled back after Remove DB failure:\ngot:\n%s\nwant:\n%s", after, origCfg)
	}
	if _, ok := c.GetOutbound("base"); !ok {
		t.Fatal("base deleted from memory despite DB failure")
	}
}

func TestSingboxOutbound_StartAndRestoreLoadingCorruptSkipAndUnchangedSkip(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 43600, 43650)

	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	// Persist a chain inbound (UDP hysteria2 since fake-sing-box.sh does not bind TCP sockets).
	chainInb, err := fastAddBuildInbound("in-chain", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(43601),
		"listen":    "127.0.0.1",
		"password":  "pw-chain",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound: %v", err)
	}
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "socks5://u:p@100.64.0.31:1080#ChainIn",
	})
	if err := c.persistInbound(chainInb); err != nil {
		t.Fatalf("persistInbound: %v", err)
	}

	obStore := sm.OutboundStore()
	seed := []*store.OutboundRecord{
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "good-a",
			URI:           "socks5://u:p@good-a.example.com:1080",
			Remark:        "good a",
			ChainRefJSON:  "{bad-json",
		},
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "good-b",
			URI:           "snell://psk-b@good-b.example.com:4004?version=4",
			Remark:        "good b",
			ChainRefJSON:  `{"exit_node_id":"n-b","exit_inbound_tag":"in-b","exit_container":"singbox","relay_id":"r-b"}`,
		},
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "__bad-tag",
			URI:           "socks5://u:p@bad.example.com:1080",
		},
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "bad-snell-v3",
			URI:           "snell://super-secret-psk@bad.example.com:4003?version=3",
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "mihomo-only",
			URI:           "socks5://u:p@mh.example.com:1080",
		},
	}
	for _, rec := range seed {
		if err := obStore.Save(rec); err != nil {
			t.Fatalf("Save(%s/%s): %v", rec.ContainerType, rec.Tag, err)
		}
	}

	// Start loads persisted inbounds + outbounds and skips corrupt/other-container records.
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	list := c.ListOutbounds()
	if len(list) != 3 || list[0].Tag != "chain-in-chain" || list[1].Tag != "good-a" || list[2].Tag != "good-b" {
		t.Fatalf("ListOutbounds after Start = %+v, want [chain-in-chain, good-a, good-b]", list)
	}
	if list[0].ManagedBy != contracts.OutboundManagedByChainInbound {
		t.Fatalf("migrated outbound ManagedBy = %q, want %q", list[0].ManagedBy, contracts.OutboundManagedByChainInbound)
	}
	if list[1].ChainRef != nil {
		t.Fatalf("expected corrupt chain_ref_json ignored, got %+v", list[1].ChainRef)
	}
	if list[2].ChainRef == nil || list[2].ChainRef.ExitNodeID != "n-b" {
		t.Fatalf("expected valid chain_ref preserved, got %+v", list[2].ChainRef)
	}

	gotTags := singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags := []string{"direct", "__out__:chain-in-chain", "__out__:good-a", "__out__:good-b"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags after Start = %v, want %v", gotTags, wantTags)
	}

	// Restore with unchanged DB skips restart (PID stays identical).
	pidBefore := c.runner.PID()
	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore (unchanged): %v", err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("Restore restarted process despite unchanged config: pid %d -> %d", pidBefore, c.runner.PID())
	}

	// Restore after DB change updates config on disk and restarts process.
	if err := obStore.Save(&store.OutboundRecord{
		ContainerType: string(contracts.ContainerSingbox),
		Tag:           "good-c",
		URI:           "socks5://u:p@good-c.example.com:1080",
	}); err != nil {
		t.Fatalf("Save good-c: %v", err)
	}
	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore (changed): %v", err)
	}
	if c.runner.PID() == pidBefore {
		t.Fatal("Restore did not restart process after outbound change")
	}
	gotTags = singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags = []string{"direct", "__out__:chain-in-chain", "__out__:good-a", "__out__:good-b", "__out__:good-c"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("disk outbound tags after Restore = %v, want %v", gotTags, wantTags)
	}
}

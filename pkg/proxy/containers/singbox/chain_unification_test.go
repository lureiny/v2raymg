package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
)

func TestSingboxChainUnification_PathAValidation(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 44000, 44099)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	if err := c.AddOutbound(context.Background(), contracts.OutboundSpec{
		Tag: "shared-exit",
		URI: "socks5://u:p@exit.example.com:1080#FragExit",
	}); err != nil {
		t.Fatalf("AddOutbound shared-exit: %v", err)
	}

	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	errCases := []struct {
		name    string
		params  map[string]any
		wantErr error
		wantSub string
	}{
		{
			name: "mutual exclusion",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44001),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"chain_uri":    "socks5://1.2.3.4:1080",
				"outbound_tag": "shared-exit",
			},
			wantSub: "mutually exclusive",
		},
		{
			name: "direct rejects outbound_tag",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44002),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "direct",
				"outbound_tag": "shared-exit",
			},
			wantSub: "must be empty",
		},
		{
			name: "chain requires chain_uri or outbound_tag",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44003),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"inbound_type": "chain",
			},
			wantSub: "chain_uri or outbound_tag is required",
		},
		{
			name: "invalid outbound_tag",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44004),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"outbound_tag": "__reserved",
			},
			wantSub: "reserved",
		},
		{
			name: "non-loopback listen rejected",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44005),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"outbound_tag": "shared-exit",
				"listen":       "0.0.0.0",
			},
			wantSub: "127.0.0.1",
		},
		{
			name: "non-loopback listen_addr rejected",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44006),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
				"outbound_tag": "shared-exit",
				"listen_addr":  "0.0.0.0",
			},
			wantSub: "127.0.0.1",
		},
		{
			name: "missing outbound returns ErrOutboundNotFound",
			params: map[string]any{
				"protocol":     "hysteria2",
				"port":         uint32(44007),
				"password":     "pw",
				"cert_file":    certFile,
				"key_file":     keyFile,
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
			if allocErr := c.portClaimer.AllocateSpecificPort(port); allocErr != nil {
				t.Fatalf("port %d leaked on failed FastAddInbound: %v", port, allocErr)
			}
		})
	}

	if err := c.FastAddInbound("bind-ok", map[string]any{
		"protocol":     "hysteria2",
		"port":         uint32(44010),
		"password":     "pw",
		"cert_file":    certFile,
		"key_file":     keyFile,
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
	rec, err := sm.InboundStore().Get("bind-ok")
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get(bind-ok) = (%+v, %v)", rec, err)
	}
	if rec.OutboundTag != "shared-exit" || rec.ChainOutboundURI != "" || rec.ChainRefJSON != "" {
		t.Fatalf("expected outbound_tag only in inbounds table, got: %+v", rec)
	}
}

func TestSingboxChainUnification_SharedOutboundUpdateSubAndRemove(t *testing.T) {
	c, _ := newFakeSingboxTestContainer(t, 44100, 44199)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	if err := c.userMgr.AddUser(usermanager.AddUserRequest{Username: "alice", Password: "pw"}); err != nil {
		t.Fatalf("AddUser: %v", err)
	}

	ctx := context.Background()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      shadowTLSURI("z.example.com", "443", "www.bing.com", "stls-secret"),
		ChainRef: &contracts.ChainRef{ExitNodeID: "node-1", ExitInboundTag: "ex-1", ExitContainer: "singbox", RelayID: "rel-1"},
	}); err != nil {
		t.Fatalf("AddOutbound shared-exit: %v", err)
	}

	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	// Two UDP hysteria2 chain inbounds share shared-exit (fake-sing-box.sh does not bind TCP).
	for _, tc := range []struct {
		tag  string
		port uint32
	}{
		{"in-a", 44101},
		{"in-b", 44102},
	} {
		if err := c.FastAddInbound(tc.tag, map[string]any{
			"protocol":     "hysteria2",
			"port":         tc.port,
			"password":     "pw-" + tc.tag,
			"cert_file":    certFile,
			"key_file":     keyFile,
			"outbound_tag": "shared-exit",
		}); err != nil {
			t.Fatalf("FastAddInbound %s: %v", tc.tag, err)
		}
	}

	// Verify no duplicate outbound tags and both rules target __out__:shared-exit.
	root := readSingboxConfigMap(t, c.ConfigFile())
	gotTags := singboxOutboundTags(t, root)
	wantTags := []string{"direct", "__out__:shared-exit:shadowtls", "__out__:shared-exit"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("outbound tags = %v, want %v", gotTags, wantTags)
	}
	route := root["route"].(map[string]any)
	rawRules := route["rules"].([]any)
	if len(rawRules) != 2 {
		t.Fatalf("expected 2 route rules, got %v", rawRules)
	}
	r0 := rawRules[0].(map[string]any)
	r1 := rawRules[1].(map[string]any)
	if r0["outbound"] != "__out__:shared-exit" || r1["outbound"] != "__out__:shared-exit" {
		t.Fatalf("unexpected route outbounds: r0=%v r1=%v", r0, r1)
	}

	// Hot-update shared outbound -> config, GetInboundMeta, and subscriptions dynamically reflect new URI/ChainRef/fragment.
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag:      "shared-exit",
		URI:      "socks5://u:newpw@new.example.com:2080#DynamicExit",
		Remark:   "DynamicExit",
		ChainRef: &contracts.ChainRef{ExitNodeID: "node-2", ExitInboundTag: "ex-2", ExitContainer: "singbox", RelayID: "rel-2"},
	}); err != nil {
		t.Fatalf("UpdateOutbound shared-exit: %v", err)
	}

	gotTags = singboxOutboundTags(t, readSingboxConfigMap(t, c.ConfigFile()))
	wantTags = []string{"direct", "__out__:shared-exit"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("outbound tags after update = %v, want %v", gotTags, wantTags)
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
		t.Fatalf("expected 2 subscription specs, got %d (%+v)", len(specs), specs)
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

	// Remove 1st inbound -> outbound and 2nd inbound remain alive.
	if err := c.RemoveInboundConfig("in-a"); err != nil {
		t.Fatalf("RemoveInboundConfig in-a: %v", err)
	}
	if _, ok := c.GetOutbound("shared-exit"); !ok {
		t.Fatal("shared-exit must remain after removing in-a")
	}
	if _, err := c.GetInboundConfig("in-b"); err != nil {
		t.Fatalf("in-b must remain after removing in-a: %v", err)
	}
	root = readSingboxConfigMap(t, c.ConfigFile())
	rawRules = root["route"].(map[string]any)["rules"].([]any)
	if len(rawRules) != 1 || rawRules[0].(map[string]any)["outbound"] != "__out__:shared-exit" {
		t.Fatalf("rules after removing in-a = %#v", rawRules)
	}
}

func TestSingboxChainUnification_ShadowTLSDetourAndSharedOutbound(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)
	sc := SingboxConfig{LogLevel: "warn", DataDir: dir}

	stlsInb, err := fastAddBuildInbound("stls-in", map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(44150),
		"cipher":          "2022-blake3-aes-128-gcm",
		"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":          "shadow-tls",
		"plugin_host":     "cdn.example.com:443",
		"plugin_version":  "3",
		"plugin_password": "stls-in-password",
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound stls-in: %v", err)
	}
	stlsInb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "shared-stls",
	})

	hy2Inb, err := fastAddBuildInbound("hy2-in", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44151),
		"password":  "pw-hy2",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound hy2-in: %v", err)
	}
	hy2Inb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "shared-stls",
	})

	shared := []contracts.OutboundSpec{
		{Tag: "shared-stls", URI: shadowTLSURI("z.example.com", "443", "www.bing.com", "stls-secret")},
	}
	data, err := BuildConfigWithOutbounds(sc, []*SingboxInbound{stlsInb, hy2Inb}, shared)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds: %v", err)
	}

	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	gotTags := singboxOutboundTags(t, root)
	wantTags := []string{"direct", "__out__:shared-stls:shadowtls", "__out__:shared-stls"}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("outbound tags = %v, want %v", gotTags, wantTags)
	}
	rawRules := root["route"].(map[string]any)["rules"].([]any)
	if len(rawRules) != 2 {
		t.Fatalf("expected 2 route rules, got %#v", rawRules)
	}
	r0 := rawRules[0].(map[string]any)
	r1 := rawRules[1].(map[string]any)
	if r0["outbound"] != "__out__:shared-stls" || r1["outbound"] != "__out__:shared-stls" {
		t.Fatalf("unexpected route outbounds: r0=%v r1=%v", r0, r1)
	}
	r1Inbs := r1["inbound"].([]any)
	if !reflect.DeepEqual(r1Inbs, []any{"stls-in", "stls-in__ss"}) {
		t.Fatalf("shadow-tls chain rule inbound tags = %v, want [stls-in stls-in__ss]", r1Inbs)
	}

	binPath := findSingboxBinary(t)
	assertSingboxCheckPasses(t, binPath, dir, data)
}

func TestSingboxChainUnification_PathBCollisionAndAtomicRollbacks(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 44200, 44299)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	ctx := context.Background()
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag:    "chain-edge",
		URI:    "socks5://u:p@existing.example.com:1080",
		Remark: "Existing",
	}); err != nil {
		t.Fatalf("AddOutbound chain-edge: %v", err)
	}
	origCfg, err := os.ReadFile(c.ConfigFile())
	if err != nil {
		t.Fatalf("read config: %v", err)
	}

	// Path B check failure rolls back cleanly.
	if err := c.FastAddInbound("edge-check", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44201),
		"password":  "pw",
		"cert_file": certFile,
		"key_file":  keyFile,
		"chain_uri": "socks5://u:FAIL_CHECK_MARKER@bad.example.com:1080#Edge",
	}); err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected Path B check failure, got %v", err)
	}
	if _, err := c.GetInboundConfig("edge-check"); err == nil {
		t.Fatal("edge-check committed despite check failure")
	}
	if _, ok := c.GetOutbound("chain-edge-check"); ok {
		t.Fatal("chain-edge-check committed despite check failure")
	}
	if rec, _ := sm.InboundStore().Get("edge-check"); rec != nil {
		t.Fatalf("edge-check persisted despite check failure: %+v", rec)
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "chain-edge-check"); rec != nil {
		t.Fatalf("chain-edge-check persisted despite check failure: %+v", rec)
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config changed after Path B check failure")
	}

	// Path B run failure restores previous config and rolls back DB + memory.
	if err := c.FastAddInbound("edge-run", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44202),
		"password":  "pw",
		"cert_file": certFile,
		"key_file":  keyFile,
		"chain_uri": "socks5://u:FAIL_RUN_MARKER@bad.example.com:1080#Edge",
	}); err == nil || !strings.Contains(err.Error(), "readiness") {
		t.Fatalf("expected Path B run rollback error, got %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected process restarted after Path B run rollback")
	}
	if _, err := c.GetInboundConfig("edge-run"); err == nil {
		t.Fatal("edge-run committed despite run failure")
	}
	if _, ok := c.GetOutbound("chain-edge-run"); ok {
		t.Fatal("chain-edge-run committed despite run failure")
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "chain-edge-run"); rec != nil {
		t.Fatalf("chain-edge-run persisted despite run failure: %+v", rec)
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config not restored after Path B run failure")
	}

	// Path A check failure must NEVER touch existing outbound, DB, memory, or config.
	if err := c.FastAddInbound("bind-fail", map[string]any{
		"protocol":     "hysteria2",
		"port":         uint32(44203),
		"password":     "FAIL_CHECK_MARKER",
		"cert_file":    certFile,
		"key_file":     keyFile,
		"outbound_tag": "chain-edge",
	}); err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected Path A check failure, got %v", err)
	}
	if _, err := c.GetInboundConfig("bind-fail"); err == nil {
		t.Fatal("bind-fail committed despite check failure")
	}
	if rec, _ := sm.InboundStore().Get("bind-fail"); rec != nil {
		t.Fatalf("bind-fail persisted despite check failure: %+v", rec)
	}
	if ob, ok := c.GetOutbound("chain-edge"); !ok || ob.Remark != "Existing" {
		t.Fatalf("Path A check failure touched existing outbound: ok=%v ob=%+v", ok, ob)
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "chain-edge"); rec == nil || rec.Remark != "Existing" {
		t.Fatalf("Path A check failure touched existing outbound in DB: %+v", rec)
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config changed after Path A check failure")
	}

	// Path B success resolves collision to chain-edge-2 with managed_by="chain_inbound".
	if err := c.FastAddInbound("edge", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44204),
		"password":  "pw",
		"cert_file": certFile,
		"key_file":  keyFile,
		"chain_uri": "socks5://u:p@new.example.com:1080#Edge",
		"chain_ref": &contracts.ChainRef{ExitNodeID: "n-edge", RelayID: "r-edge"},
	}); err != nil {
		t.Fatalf("FastAddInbound edge: %v", err)
	}
	ob2, ok := c.GetOutbound("chain-edge-2")
	if !ok {
		t.Fatal("expected collision-resolved outbound chain-edge-2")
	}
	if ob2.ManagedBy != contracts.OutboundManagedByChainInbound || ob2.ChainRef == nil || ob2.ChainRef.ExitNodeID != "n-edge" {
		t.Fatalf("unexpected chain-edge-2: %+v", ob2)
	}
	inbRec, err := sm.InboundStore().Get("edge")
	if err != nil || inbRec == nil || inbRec.OutboundTag != "chain-edge-2" || inbRec.ChainOutboundURI != "" || inbRec.ChainRefJSON != "" {
		t.Fatalf("unexpected edge inbound record: rec=%+v err=%v", inbRec, err)
	}

	// DROP TABLE inbounds to test DB failure rollback for both Path B and Path A.
	if _, err := sm.DB().DB().Exec("DROP TABLE inbounds"); err != nil {
		t.Fatalf("DROP TABLE inbounds: %v", err)
	}
	if err := c.FastAddInbound("db-fail-b", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44205),
		"password":  "pw",
		"cert_file": certFile,
		"key_file":  keyFile,
		"chain_uri": "socks5://u:p@dbf.example.com:1080#DBF",
	}); err == nil {
		t.Fatal("expected Path B store failure")
	}
	if _, ok := c.GetOutbound("chain-db-fail-b"); ok {
		t.Fatal("chain-db-fail-b remained in memory after store failure")
	}
	if rec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "chain-db-fail-b"); rec != nil {
		t.Fatalf("chain-db-fail-b remained in DB after inbound store failure: %+v", rec)
	}

	if err := c.FastAddInbound("db-fail-a", map[string]any{
		"protocol":     "hysteria2",
		"port":         uint32(44206),
		"password":     "pw",
		"cert_file":    certFile,
		"key_file":     keyFile,
		"outbound_tag": "chain-edge",
	}); err == nil {
		t.Fatal("expected Path A store failure")
	}
	if ob, ok := c.GetOutbound("chain-edge"); !ok || ob.Remark != "Existing" {
		t.Fatalf("Path A store failure touched existing outbound: ok=%v ob=%+v", ok, ob)
	}
}

func TestSingboxChainUnification_FailClosedBuildAndRestore(t *testing.T) {
	c, sm := newFakeSingboxTestContainer(t, 44300, 44399)
	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)

	inb, err := fastAddBuildInbound("orphan-in", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44301),
		"password":  "pw",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound orphan: %v", err)
	}
	inb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "missing-ob",
	})
	if _, err := BuildConfigWithOutbounds(c.cfg, []*SingboxInbound{inb}, nil); err == nil ||
		!strings.Contains(err.Error(), "orphan-in") || !strings.Contains(err.Error(), "missing-ob") {
		t.Fatalf("expected fail-closed error mentioning orphan-in and missing-ob, got: %v", err)
	}

	legacyInb, err := fastAddBuildInbound("legacy-c", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44302),
		"password":  "pw-l",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound legacy: %v", err)
	}
	legacyNative, _ := legacyInb.ToNative()
	orphanNative, _ := inb.ToNative()

	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:              "legacy-c",
		ContainerType:    string(contracts.ContainerSingbox),
		NativeJSON:       legacyNative,
		InboundType:      "chain",
		ChainOutboundURI: "socks5://u:p@leg.example.com:1080#Legacy",
		ChainRefJSON:     `{"exit_node_id":"n-leg"}`,
	}); err != nil {
		t.Fatalf("Save legacy-c: %v", err)
	}
	if err := sm.InboundStore().Save(&store.InboundRecord{
		Tag:           "orphan-in",
		ContainerType: string(contracts.ContainerSingbox),
		NativeJSON:    orphanNative,
		InboundType:   "chain",
		OutboundTag:   "missing-ob",
	}); err != nil {
		t.Fatalf("Save orphan-in: %v", err)
	}

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	if _, err := c.GetInboundConfig("orphan-in"); err == nil {
		t.Fatal("orphan-in with missing outbound_tag must be skipped fail-closed on Restore/Start")
	}
	if _, err := c.GetInboundConfig("legacy-c"); err != nil {
		t.Fatalf("legacy-c must be restored after migration: %v", err)
	}
	legRec, _ := sm.InboundStore().Get("legacy-c")
	if legRec == nil || legRec.OutboundTag != "chain-legacy-c" || legRec.ChainOutboundURI != "" || legRec.ChainRefJSON != "" {
		t.Fatalf("legacy-c record not migrated cleanly: %+v", legRec)
	}
	obRec, _ := sm.OutboundStore().Get(string(contracts.ContainerSingbox), "chain-legacy-c")
	if obRec == nil || obRec.ManagedBy != contracts.OutboundManagedByChainInbound || obRec.URI != "socks5://u:p@leg.example.com:1080#Legacy" {
		t.Fatalf("chain-legacy-c outbound not created by migration: %+v", obRec)
	}

	root := readSingboxConfigMap(t, c.ConfigFile())
	rawRules := root["route"].(map[string]any)["rules"].([]any)
	if len(rawRules) != 1 || rawRules[0].(map[string]any)["outbound"] != "__out__:chain-legacy-c" {
		t.Fatalf("restored rules = %#v", rawRules)
	}
	gotTags := singboxOutboundTags(t, root)
	if !reflect.DeepEqual(gotTags, []string{"direct", "__out__:chain-legacy-c"}) {
		t.Fatalf("restored outbound tags = %v", gotTags)
	}

	// Ensure config JSON stays valid.
	var check map[string]any
	data, _ := os.ReadFile(c.ConfigFile())
	if err := json.Unmarshal(data, &check); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
}

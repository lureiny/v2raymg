package mihomo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/store"
	"gopkg.in/yaml.v3"
)

func findMihomoBinary(t *testing.T) string {
	t.Helper()
	candidates := []string{
		os.Getenv("MIHOMO_BIN"),
		"/workspace/ai-assistant-mcp/deployments/rfc-hk/mihomo/mihomo",
	}
	for _, p := range candidates {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	t.Skip("mihomo binary not found via MIHOMO_BIN or default path")
	return ""
}

func assertMihomoConfigValid(t *testing.T, binPath, dir string, data []byte) {
	t.Helper()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, data, 0600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	out, err := exec.Command(binPath, "-d", dir, "-f", cfgPath, "-t").CombinedOutput()
	if err != nil {
		t.Fatalf("mihomo -t failed: %v\noutput:\n%s\nconfig:\n%s", err, string(out), string(data))
	}
}

func disableSSRFGuardForTest(t *testing.T) {
	t.Helper()
	restore := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restore)
}

func TestMihomoContainer_ImplementsRoutingRuleManager(t *testing.T) {
	c := newTestContainer(t)
	if _, ok := any(c).(container.RoutingRuleManager); !ok {
		t.Fatal("MihomoContainer must implement container.RoutingRuleManager")
	}
}

func TestMihomoBuildConfigFull_WrapperPinningSnifferAndBinaryCheck(t *testing.T) {
	c := newTestContainer(t)

	directInb := NewMihomoInbound("in-direct", contracts.ProtocolTrojan, 16100, MihomoSharedCred{Password: "pw-direct"})
	directInb2 := NewMihomoInbound("in-direct-2", contracts.ProtocolVMess, 16101, MihomoSharedCred{UUID: "11111111-1111-4111-8111-111111111111"})
	chainInb := NewMihomoInbound("in-chain", contracts.ProtocolTrojan, 16102, MihomoSharedCred{Password: "pw-chain"})
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "hk-exit",
	})
	obs := []contracts.OutboundSpec{
		{Tag: "hk-exit", URI: "socks5://u:p@100.64.0.10:1080#HK"},
	}

	base := c.buildBaseConfig()
	fromBuild, err := BuildConfig(base, []*MihomoInbound{directInb})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	fromFullNil, err := BuildConfigFull(base, []*MihomoInbound{directInb}, nil, nil)
	if err != nil {
		t.Fatalf("BuildConfigFull(nil, nil): %v", err)
	}
	if string(fromBuild) != string(fromFullNil) {
		t.Fatalf("BuildConfig wrapper mismatch:\n%s\nvs\n%s", fromBuild, fromFullNil)
	}
	fromWithOb, err := BuildConfigWithOutbounds(base, []*MihomoInbound{directInb, chainInb}, obs)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds: %v", err)
	}
	fromFullObNil, err := BuildConfigFull(base, []*MihomoInbound{directInb, chainInb}, obs, nil)
	if err != nil {
		t.Fatalf("BuildConfigFull(obs, nil): %v", err)
	}
	if string(fromWithOb) != string(fromFullObNil) {
		t.Fatalf("BuildConfigWithOutbounds wrapper mismatch:\n%s\nvs\n%s", fromWithOb, fromFullObNil)
	}

	// IP-only rule must NOT emit sniffer.
	ipOnlyRules := []routing.ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "ip-only",
				Priority:    10,
				Enabled:     true,
				OutboundTag: "block",
			},
			IPCIDR: []string{"1.1.1.1/32", "2001:db8::/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "disabled-domain",
				Priority:    5,
				Enabled:     false,
				OutboundTag: "hk-exit",
			},
			DomainSuffix: []string{"disabled.example.com"},
		},
	}
	ipData, err := BuildConfigFull(base, []*MihomoInbound{directInb, chainInb}, obs, ipOnlyRules)
	if err != nil {
		t.Fatalf("BuildConfigFull(ipOnly): %v", err)
	}
	var ipCfg map[string]any
	if err := yaml.Unmarshal(ipData, &ipCfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if _, hasSniffer := ipCfg["sniffer"]; hasSniffer {
		t.Fatalf("sniffer must be omitted when no enabled rule has domain matchers: %#v", ipCfg["sniffer"])
	}
	ipRules := yamlStringSlice(t, ipCfg, "rules")
	wantIPRules := []string{
		"IN-NAME,in-chain,__out__:hk-exit",
		"IP-CIDR,1.1.1.1/32,REJECT,no-resolve",
		"IP-CIDR6,2001:db8::/32,REJECT,no-resolve",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(ipRules, wantIPRules) {
		t.Fatalf("ipOnly rules = %v, want %v", ipRules, wantIPRules)
	}

	// Enabled domain rule MUST emit sniffer with override-destination: false and keep chain pinned at index 0.
	fullRules := []routing.ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "combo-domain",
				Priority:    10,
				Enabled:     true,
				OutboundTag: "hk-exit",
				Inbounds:    []string{"in-direct", "in-direct-2"},
				Ports:       []string{"80", "443"},
				Network:     "tcp",
			},
			Domain:        []string{"full.example.com"},
			DomainSuffix:  []string{"example.org"},
			DomainKeyword: []string{"openai"},
			IPCIDR:        []string{"1.1.1.1/32", "2001:db8::/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "direct-ip",
				Priority:    20,
				Enabled:     true,
				OutboundTag: "direct",
			},
			IPCIDR: []string{"10.0.0.0/8"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "block-ads",
				Priority:    30,
				Enabled:     true,
				OutboundTag: "block",
			},
			DomainSuffix: []string{"ads.example"},
		},
	}
	fullData, err := BuildConfigFull(base, []*MihomoInbound{directInb, directInb2, chainInb}, obs, fullRules)
	if err != nil {
		t.Fatalf("BuildConfigFull(full): %v", err)
	}
	var fullCfg map[string]any
	if err := yaml.Unmarshal(fullData, &fullCfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	sniffer, ok := fullCfg["sniffer"].(map[string]any)
	if !ok || sniffer["enable"] != true || sniffer["override-destination"] != false {
		t.Fatalf("expected sniffer with enable=true and override-destination=false, got %#v", fullCfg["sniffer"])
	}
	rules := yamlStringSlice(t, fullCfg, "rules")
	wantRules := []string{
		"IN-NAME,in-chain,__out__:hk-exit",
		"AND,((OR,((IN-NAME,in-direct),(IN-NAME,in-direct-2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN,full.example.com)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in-direct),(IN-NAME,in-direct-2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN-SUFFIX,example.org)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in-direct),(IN-NAME,in-direct-2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN-KEYWORD,openai)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in-direct),(IN-NAME,in-direct-2))),(NETWORK,tcp),(DST-PORT,80/443),(IP-CIDR,1.1.1.1/32,no-resolve)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in-direct),(IN-NAME,in-direct-2))),(NETWORK,tcp),(DST-PORT,80/443),(IP-CIDR6,2001:db8::/32,no-resolve)),__out__:hk-exit",
		"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
		"DOMAIN-SUFFIX,ads.example,REJECT",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("full rules mismatch:\ngot:  %v\nwant: %v", rules, wantRules)
	}

	// Enabled rule targeting missing outbound fails closed.
	if _, err := BuildConfigFull(base, []*MihomoInbound{directInb}, nil, []routing.ResolvedRule{
		{
			Spec:   contracts.RoutingRuleSpec{Tag: "missing-ob", Enabled: true, OutboundTag: "nonexistent"},
			IPCIDR: []string{"1.1.1.1/32"},
		},
	}); err == nil {
		t.Fatal("expected error for routing rule targeting missing outbound")
	}

	// Validate generated configs against real mihomo binary when available.
	binPath := findMihomoBinary(t)
	tmpDir := t.TempDir()
	assertMihomoConfigValid(t, binPath, tmpDir, ipData)
	assertMihomoConfigValid(t, binPath, tmpDir, fullData)
}

func TestMihomoRoutingRules_CRUD_Validation_Sort_Clone(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	// Seed direct inbound, chain inbound, and standalone outbound.
	if err := c.FastAddInbound("direct-in", map[string]any{
		"protocol": "trojan",
		"port":     uint32(16200),
		"password": "pw-d",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-in: %v", err)
	}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "hk-exit",
		URI: "socks5://u:p@100.64.0.20:1080#HK",
	}); err != nil {
		t.Fatalf("AddOutbound hk-exit: %v", err)
	}
	if err := c.FastAddInbound("chain-in", map[string]any{
		"protocol":     "trojan",
		"port":         uint32(16201),
		"password":     "pw-c",
		"inbound_type": "chain",
		"outbound_tag": "hk-exit",
	}); err != nil {
		t.Fatalf("FastAddInbound chain-in: %v", err)
	}

	// Validation errors.
	badSpecs := []struct {
		name string
		spec contracts.RoutingRuleSpec
		want error
	}{
		{
			name: "reserved tag",
			spec: contracts.RoutingRuleSpec{Tag: "__reserved", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"}},
		},
		{
			name: "no condition",
			spec: contracts.RoutingRuleSpec{Tag: "empty", Enabled: true, OutboundTag: "direct"},
		},
		{
			name: "missing outbound",
			spec: contracts.RoutingRuleSpec{Tag: "no-ob", Enabled: true, OutboundTag: "missing-ob", IPCIDR: []string{"1.1.1.1/32"}},
			want: contracts.ErrOutboundNotFound,
		},
		{
			name: "chain inbound rejected",
			spec: contracts.RoutingRuleSpec{Tag: "bad-chain", Enabled: true, OutboundTag: "direct", Inbounds: []string{"chain-in"}, IPCIDR: []string{"1.1.1.1/32"}},
		},
		{
			name: "missing inbound rejected",
			spec: contracts.RoutingRuleSpec{Tag: "missing-in", Enabled: true, OutboundTag: "direct", Inbounds: []string{"ghost-in"}, IPCIDR: []string{"1.1.1.1/32"}},
		},
	}
	for _, tc := range badSpecs {
		_, err := c.AddRoutingRule(ctx, tc.spec)
		if err == nil {
			t.Errorf("%s: expected error", tc.name)
			continue
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// Add rules out of priority order.
	rB, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:          "rule-b",
		Priority:     20,
		Enabled:      true,
		OutboundTag:  "hk-exit",
		Inbounds:     []string{"direct-in"},
		DomainSuffix: []string{".Example.com"},
		Remark:       "domain rule",
	})
	if err != nil {
		t.Fatalf("AddRoutingRule rule-b: %v", err)
	}
	if rB.ContainerType != contracts.ContainerMihomo || rB.CreatedAt == 0 || rB.UpdatedAt == 0 {
		t.Fatalf("unexpected rule-b metadata: %+v", rB)
	}
	if !reflect.DeepEqual(rB.DomainSuffix, []string{"example.com"}) {
		t.Fatalf("domain_suffix not normalized: %v", rB.DomainSuffix)
	}

	rA, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "rule-a",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "block",
		IPCIDR:      []string{"8.8.8.8"},
	})
	if err != nil {
		t.Fatalf("AddRoutingRule rule-a: %v", err)
	}
	if !reflect.DeepEqual(rA.IPCIDR, []string{"8.8.8.8/32"}) {
		t.Fatalf("ip_cidr not normalized: %v", rA.IPCIDR)
	}

	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "rule-c",
		Priority:    10,
		Enabled:     false,
		OutboundTag: "direct",
		Network:     "udp",
	}); err != nil {
		t.Fatalf("AddRoutingRule rule-c: %v", err)
	}

	// Duplicate returns ErrRoutingRuleExists.
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "rule-a",
		Enabled:     true,
		OutboundTag: "direct",
		IPCIDR:      []string{"1.1.1.1/32"},
	}); !errors.Is(err, contracts.ErrRoutingRuleExists) {
		t.Fatalf("duplicate err = %v, want ErrRoutingRuleExists", err)
	}

	// ListRoutingRules sorted by Priority ASC, Tag ASC and deep-cloned.
	list := c.ListRoutingRules()
	if len(list) != 3 || list[0].Tag != "rule-a" || list[1].Tag != "rule-c" || list[2].Tag != "rule-b" {
		t.Fatalf("ListRoutingRules order = %+v, want [rule-a, rule-c, rule-b]", list)
	}
	list[2].DomainSuffix[0] = "mutated.com"
	gotB, ok := c.GetRoutingRule("rule-b")
	if !ok || gotB.DomainSuffix[0] != "example.com" {
		t.Fatalf("ListRoutingRules did not deep-clone: %+v", gotB)
	}
	gotB.DomainSuffix[0] = "mutated2.com"
	gotB2, _ := c.GetRoutingRule("rule-b")
	if gotB2.DomainSuffix[0] != "example.com" {
		t.Fatalf("GetRoutingRule did not deep-clone: %+v", gotB2)
	}

	// Live config has chain pinned at index 0, rule-a (priority 10), rule-b (priority 20), rule-c omitted (disabled), sniffer ON.
	cfg := srv.latestConfig(t)
	if sniffer, ok := cfg["sniffer"].(map[string]any); !ok || sniffer["override-destination"] != false {
		t.Fatalf("expected sniffer enabled with override-destination=false: %#v", cfg["sniffer"])
	}
	rules := yamlStringSlice(t, cfg, "rules")
	wantRules := []string{
		"IN-NAME,chain-in,__out__:hk-exit",
		"IP-CIDR,8.8.8.8/32,REJECT,no-resolve",
		"AND,((IN-NAME,direct-in),(DOMAIN-SUFFIX,example.com)),__out__:hk-exit",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("live rules = %v, want %v", rules, wantRules)
	}

	// Toggle rule-b disabled -> preserves CreatedAt and removes sniffer!
	origCreated := rB.CreatedAt
	updatedB, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:          "rule-b",
		Priority:     5,
		Enabled:      false,
		OutboundTag:  "hk-exit",
		Inbounds:     []string{"direct-in"},
		DomainSuffix: []string{"example.com"},
		CreatedAt:    999,
	})
	if err != nil {
		t.Fatalf("UpdateRoutingRule rule-b disable: %v", err)
	}
	if updatedB.CreatedAt != origCreated {
		t.Fatalf("CreatedAt changed: got %d, want %d", updatedB.CreatedAt, origCreated)
	}
	cfg = srv.latestConfig(t)
	if _, hasSniffer := cfg["sniffer"]; hasSniffer {
		t.Fatalf("sniffer must be omitted after disabling only domain rule: %#v", cfg["sniffer"])
	}

	// Inbound and outbound mutations MUST preserve active routing rules.
	if err := c.FastAddInbound("direct-in-2", map[string]any{
		"protocol": "trojan",
		"port":     uint32(16202),
		"password": "pw-d2",
	}); err != nil {
		t.Fatalf("FastAddInbound direct-in-2: %v", err)
	}
	if err := c.RemoveInboundConfig("direct-in-2"); err != nil {
		t.Fatalf("RemoveInboundConfig direct-in-2: %v", err)
	}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "jp-exit",
		URI: "socks5://u:p@100.64.0.21:1080#JP",
	}); err != nil {
		t.Fatalf("AddOutbound jp-exit: %v", err)
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{
		Tag: "jp-exit",
		URI: "socks5://u:p@100.64.0.22:1080#JP2",
	}); err != nil {
		t.Fatalf("UpdateOutbound jp-exit: %v", err)
	}
	if err := c.RemoveOutbound(ctx, "jp-exit"); err != nil {
		t.Fatalf("RemoveOutbound jp-exit: %v", err)
	}
	if err := c.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	rules = yamlStringSlice(t, srv.latestConfig(t), "rules")
	wantAfterMutations := []string{
		"IN-NAME,chain-in,__out__:hk-exit",
		"IP-CIDR,8.8.8.8/32,REJECT,no-resolve",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rules, wantAfterMutations) {
		t.Fatalf("routing rules dropped after inbound/outbound mutations: got %v, want %v", rules, wantAfterMutations)
	}

	// Missing update / remove return ErrRoutingRuleNotFound.
	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "missing", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"},
	}); !errors.Is(err, contracts.ErrRoutingRuleNotFound) {
		t.Fatalf("UpdateRoutingRule missing err = %v, want ErrRoutingRuleNotFound", err)
	}
	if err := c.RemoveRoutingRule(ctx, "missing"); !errors.Is(err, contracts.ErrRoutingRuleNotFound) {
		t.Fatalf("RemoveRoutingRule missing err = %v, want ErrRoutingRuleNotFound", err)
	}

	// Remove rule-a and verify live config + store.
	if err := c.RemoveRoutingRule(ctx, "rule-a"); err != nil {
		t.Fatalf("RemoveRoutingRule rule-a: %v", err)
	}
	if _, ok := c.GetRoutingRule("rule-a"); ok {
		t.Fatal("rule-a still in memory after RemoveRoutingRule")
	}
	if rec, err := c.storeMgr.RoutingRuleStore().Get(string(contracts.ContainerMihomo), "rule-a"); err != nil || rec != nil {
		t.Fatalf("rule-a still in store: rec=%v err=%v", rec, err)
	}
	rules = yamlStringSlice(t, srv.latestConfig(t), "rules")
	if !reflect.DeepEqual(rules, []string{"IN-NAME,chain-in,__out__:hk-exit", "MATCH,DIRECT"}) {
		t.Fatalf("rules after removing rule-a = %v", rules)
	}

	// Closed container rejects mutations.
	c.Close()
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{Tag: "x", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"}}); err == nil {
		t.Fatal("expected error adding routing rule on closed container")
	}
	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{Tag: "rule-b", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"}}); err == nil {
		t.Fatal("expected error updating routing rule on closed container")
	}
	if err := c.RemoveRoutingRule(ctx, "rule-b"); err == nil {
		t.Fatal("expected error removing routing rule on closed container")
	}
	if _, err := c.RefreshRemoteRoutingRules(ctx, ""); err == nil {
		t.Fatal("expected error refreshing routing rules on closed container")
	}
}

func TestMihomoRoutingRules_RollbackOnPushAndDBFailure(t *testing.T) {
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

	// Add PUT failure -> neither memory nor DB committed.
	failNext.Store(true)
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "r1", Enabled: true, OutboundTag: "block", DomainSuffix: []string{"a.com"},
	}); err == nil {
		t.Fatal("expected AddRoutingRule PUT failure")
	}
	if _, ok := c.GetRoutingRule("r1"); ok {
		t.Fatal("r1 committed in memory despite PUT failure")
	}
	if rec, _ := c.storeMgr.RoutingRuleStore().Get(string(contracts.ContainerMihomo), "r1"); rec != nil {
		t.Fatal("r1 committed in DB despite PUT failure")
	}

	// Succeed Add.
	failNext.Store(false)
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "r1", Enabled: true, OutboundTag: "block", DomainSuffix: []string{"orig.com"}, Remark: "orig",
	}); err != nil {
		t.Fatalf("AddRoutingRule r1: %v", err)
	}

	// Update PUT failure -> unchanged.
	failNext.Store(true)
	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "r1", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"}, Remark: "new",
	}); err == nil {
		t.Fatal("expected UpdateRoutingRule PUT failure")
	}
	if got, _ := c.GetRoutingRule("r1"); got.Remark != "orig" {
		t.Fatalf("memory updated despite PUT failure: %+v", got)
	}

	// Remove PUT failure -> unchanged.
	if err := c.RemoveRoutingRule(ctx, "r1"); err == nil {
		t.Fatal("expected RemoveRoutingRule PUT failure")
	}
	if _, ok := c.GetRoutingRule("r1"); !ok {
		t.Fatal("r1 deleted from memory despite PUT failure")
	}

	// DB failure rollback checks.
	failNext.Store(false)
	if _, err := c.storeMgr.DB().DB().Exec("DROP TABLE routing_rules"); err != nil {
		t.Fatalf("DROP TABLE routing_rules: %v", err)
	}

	// Add DB failure -> forward + rollback (+2) restoring r1 & sniffer.
	before := srv.bodyCount()
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "r2", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"2.2.2.2/32"},
	}); err == nil {
		t.Fatal("expected AddRoutingRule DB failure")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected +2 PUTs on Add DB rollback, got %d -> %d", before, srv.bodyCount())
	}
	if _, ok := c.GetRoutingRule("r2"); ok {
		t.Fatal("r2 remained in memory after DB failure")
	}
	rules := yamlStringSlice(t, srv.latestConfig(t), "rules")
	if !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,orig.com,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("rollback config mismatch after Add DB fail: %v", rules)
	}

	// Update DB failure -> rolled back to domain rule with sniffer still enabled.
	before = srv.bodyCount()
	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "r1", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"3.3.3.3/32"}, Remark: "bad",
	}); err == nil {
		t.Fatal("expected UpdateRoutingRule DB failure")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected +2 PUTs on Update DB rollback, got %d -> %d", before, srv.bodyCount())
	}
	cfg := srv.latestConfig(t)
	if _, hasSniffer := cfg["sniffer"]; !hasSniffer {
		t.Fatal("sniffer missing after Update DB rollback")
	}
	rules = yamlStringSlice(t, cfg, "rules")
	if !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,orig.com,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("rollback config mismatch after Update DB fail: %v", rules)
	}

	// Remove DB failure -> rolled back.
	before = srv.bodyCount()
	if err := c.RemoveRoutingRule(ctx, "r1"); err == nil {
		t.Fatal("expected RemoveRoutingRule DB failure")
	}
	if srv.bodyCount() != before+2 {
		t.Fatalf("expected +2 PUTs on Remove DB rollback, got %d -> %d", before, srv.bodyCount())
	}
	if _, ok := c.GetRoutingRule("r1"); !ok {
		t.Fatal("r1 removed from memory despite DB failure")
	}
	rules = yamlStringSlice(t, srv.latestConfig(t), "rules")
	if !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,orig.com,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("rollback config mismatch after Remove DB fail: %v", rules)
	}
}

func TestMihomoRoutingRules_RemoteLifecycle_CacheFallback_AndRefresh(t *testing.T) {
	disableSSRFGuardForTest(t)

	var mu sync.Mutex
	body := "payload:\n  - DOMAIN-SUFFIX,alpha.example\n"
	status := http.StatusOK
	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b := body
		st := status
		mu.Unlock()
		w.WriteHeader(st)
		_, _ = w.Write([]byte(b))
	}))
	remoteURL := remoteSrv.URL + "/rules.yaml"

	var disabledMu sync.Mutex
	disabledBody := "payload:\n  - 198.51.100.1/32\n"
	disabledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		disabledMu.Lock()
		b := disabledBody
		disabledMu.Unlock()
		_, _ = w.Write([]byte(b))
	}))
	t.Cleanup(disabledSrv.Close)
	disabledURL := disabledSrv.URL + "/disabled.yaml"

	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	added, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "remote-en",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "block",
		RemoteURL:   remoteURL,
	})
	if err != nil {
		t.Fatalf("AddRoutingRule remote-en: %v", err)
	}
	if added.RemoteHash == "" || added.RemoteEntryCount != 1 || added.RemoteUpdatedAt == 0 || added.RemoteLastError != "" {
		t.Fatalf("unexpected remote status: %+v", added)
	}
	cfg := srv.latestConfig(t)
	if _, hasSniffer := cfg["sniffer"]; !hasSniffer {
		t.Fatal("sniffer must be auto-enabled when remote rule contains domain matchers")
	}
	if rules := yamlStringSlice(t, cfg, "rules"); !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,alpha.example,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("live rules = %v", rules)
	}

	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "remote-dis",
		Priority:    20,
		Enabled:     false,
		OutboundTag: "direct",
		RemoteURL:   disabledURL,
	}); err != nil {
		t.Fatalf("AddRoutingRule remote-dis: %v", err)
	}

	// Refresh missing tag returns ErrRoutingRuleNotFound.
	if _, err := c.RefreshRemoteRoutingRules(ctx, "missing"); !errors.Is(err, contracts.ErrRoutingRuleNotFound) {
		t.Fatalf("RefreshRemoteRoutingRules missing err = %v, want ErrRoutingRuleNotFound", err)
	}

	// Refresh unchanged -> changed=false, no PUT.
	before := srv.bodyCount()
	changed, err := c.RefreshRemoteRoutingRules(ctx, "remote-en")
	if err != nil || changed {
		t.Fatalf("RefreshRemoteRoutingRules unchanged: changed=%v err=%v", changed, err)
	}
	if srv.bodyCount() != before {
		t.Fatalf("unchanged refresh pushed config: %d -> %d", before, srv.bodyCount())
	}

	// Refresh disabled rule with changed hash -> changed=true, updates metadata, NO PUT.
	disabledMu.Lock()
	disabledBody = "payload:\n  - 198.51.100.2/32\n  - 198.51.100.3/32\n"
	disabledMu.Unlock()
	before = srv.bodyCount()
	changed, err = c.RefreshRemoteRoutingRules(ctx, "remote-dis")
	if err != nil || !changed {
		t.Fatalf("RefreshRemoteRoutingRules disabled changed: changed=%v err=%v", changed, err)
	}
	if srv.bodyCount() != before {
		t.Fatalf("disabled rule refresh must not push config: %d -> %d", before, srv.bodyCount())
	}
	if dis, _ := c.GetRoutingRule("remote-dis"); dis.RemoteEntryCount != 2 {
		t.Fatalf("disabled rule metadata not updated: %+v", dis)
	}

	// Refresh enabled rule with changed hash -> changed=true, pushes updated config.
	mu.Lock()
	body = "payload:\n  - DOMAIN-SUFFIX,beta.example\n"
	mu.Unlock()
	before = srv.bodyCount()
	changed, err = c.RefreshRemoteRoutingRules(ctx, "")
	if err != nil || !changed {
		t.Fatalf("RefreshRemoteRoutingRules all changed: changed=%v err=%v", changed, err)
	}
	if srv.bodyCount() != before+1 {
		t.Fatalf("expected exactly 1 push on enabled hash change, got %d -> %d", before, srv.bodyCount())
	}
	if rules := yamlStringSlice(t, srv.latestConfig(t), "rules"); !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,beta.example,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("live rules after refresh = %v", rules)
	}

	// Stop remote server -> Restore falls back to disk cache with RemoteLastError populated.
	remoteSrv.Close()

	// Updating non-URL field (e.g., remark) while server is stopped must succeed without re-fetching.
	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "remote-en",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "block",
		RemoteURL:   remoteURL,
		Remark:      "kept-while-offline",
	}); err != nil {
		t.Fatalf("UpdateRoutingRule offline remark change failed: %v", err)
	}

	if err := c.Restore(ctx); err != nil {
		t.Fatalf("Restore with stopped remote server (cached): %v", err)
	}
	got, ok := c.GetRoutingRule("remote-en")
	if !ok {
		t.Fatal("remote-en should be kept from cache on Restore")
	}
	if got.RemoteLastError == "" || got.RemoteEntryCount != 1 {
		t.Fatalf("expected cached rule with RemoteLastError set, got %+v", got)
	}
	if rules := yamlStringSlice(t, srv.latestConfig(t), "rules"); !reflect.DeepEqual(rules, []string{"DOMAIN-SUFFIX,beta.example,REJECT", "MATCH,DIRECT"}) {
		t.Fatalf("cached rule not rendered on Restore: %v", rules)
	}

	// Clear disk cache -> Restore skips remote-en WITHOUT deleting it from SQLite.
	if err := os.RemoveAll(c.storeMgr.RoutingCacheDir()); err != nil {
		t.Fatalf("RemoveAll cache dir: %v", err)
	}
	if err := c.Restore(ctx); err != nil {
		t.Fatalf("Restore without cache: %v", err)
	}
	if _, ok := c.GetRoutingRule("remote-en"); ok {
		t.Fatal("remote-en should be skipped when both fetch and cache fail")
	}
	rec, err := c.storeMgr.RoutingRuleStore().Get(string(contracts.ContainerMihomo), "remote-en")
	if err != nil || rec == nil {
		t.Fatalf("remote-en must NOT be deleted from SQLite on fetch+cache failure: rec=%v err=%v", rec, err)
	}
	// Disabled remote-dis still fetched cleanly from live disabledSrv.
	if _, ok := c.GetRoutingRule("remote-dis"); !ok {
		t.Fatal("remote-dis should still be loaded on Restore")
	}
}

func TestMihomoRoutingRules_RestoreSkipsCorruptAndMissingRefs(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())

	rrStore := c.storeMgr.RoutingRuleStore()
	seed := []*store.RoutingRuleRecord{
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "valid",
			Priority:      10,
			Enabled:       true,
			OutboundTag:   "direct",
			IPCIDR:        []string{"10.0.0.0/8"},
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "__bad",
			Priority:      1,
			Enabled:       true,
			OutboundTag:   "direct",
			IPCIDR:        []string{"1.1.1.1/32"},
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "missing-ob",
			Priority:      2,
			Enabled:       true,
			OutboundTag:   "does-not-exist",
			IPCIDR:        []string{"2.2.2.2/32"},
		},
		{
			ContainerType: string(contracts.ContainerMihomo),
			Tag:           "missing-inb",
			Priority:      3,
			Enabled:       true,
			OutboundTag:   "direct",
			Inbounds:      []string{"ghost"},
			IPCIDR:        []string{"3.3.3.3/32"},
		},
		{
			ContainerType: string(contracts.ContainerSingbox),
			Tag:           "other-ct",
			Priority:      4,
			Enabled:       true,
			OutboundTag:   "direct",
			IPCIDR:        []string{"4.4.4.4/32"},
		},
	}
	for _, rec := range seed {
		if err := rrStore.Save(rec); err != nil {
			t.Fatalf("Save(%s): %v", rec.Tag, err)
		}
	}

	if err := c.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	list := c.ListRoutingRules()
	if len(list) != 1 || list[0].Tag != "valid" {
		t.Fatalf("ListRoutingRules = %+v, want [valid]", list)
	}
	if rules := yamlStringSlice(t, srv.latestConfig(t), "rules"); !reflect.DeepEqual(rules, []string{"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve", "MATCH,DIRECT"}) {
		t.Fatalf("restored rules = %v", rules)
	}
}

func TestMihomoRoutingRules_RestoreFiltersDeletedDirectInbounds(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	if err := c.FastAddInbound("d1", map[string]any{"protocol": "trojan", "port": uint32(16300), "password": "pw-1"}); err != nil {
		t.Fatalf("FastAddInbound d1: %v", err)
	}
	if err := c.FastAddInbound("d2", map[string]any{"protocol": "trojan", "port": uint32(16301), "password": "pw-2"}); err != nil {
		t.Fatalf("FastAddInbound d2: %v", err)
	}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "hk-exit", URI: "socks5://u:p@100.64.0.30:1080#HK"}); err != nil {
		t.Fatalf("AddOutbound hk-exit: %v", err)
	}
	if err := c.FastAddInbound("chain-in", map[string]any{
		"protocol": "trojan", "port": uint32(16302), "password": "pw-c",
		"inbound_type": "chain", "outbound_tag": "hk-exit",
	}); err != nil {
		t.Fatalf("FastAddInbound chain-in: %v", err)
	}

	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "multi-rule", Priority: 10, Enabled: true, OutboundTag: "block",
		Inbounds: []string{"d1", "d2"}, IPCIDR: []string{"1.1.1.1/32"},
	}); err != nil {
		t.Fatalf("AddRoutingRule multi-rule: %v", err)
	}
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "solo-rule", Priority: 20, Enabled: true, OutboundTag: "block",
		Inbounds: []string{"d1"}, IPCIDR: []string{"2.2.2.2/32"},
	}); err != nil {
		t.Fatalf("AddRoutingRule solo-rule: %v", err)
	}
	// Persist a rule mixing a valid direct inbound and a chain inbound -> must still be skipped whole.
	if err := c.storeMgr.RoutingRuleStore().Save(&store.RoutingRuleRecord{
		ContainerType: string(contracts.ContainerMihomo),
		Tag:           "bad-chain-mix",
		Priority:      30,
		Enabled:       true,
		OutboundTag:   "block",
		Inbounds:      []string{"d1", "d2", "chain-in"},
		IPCIDR:        []string{"3.3.3.3/32"},
	}); err != nil {
		t.Fatalf("Save bad-chain-mix: %v", err)
	}

	// Delete d1 (still referenced by multi-rule and solo-rule).
	if err := c.RemoveInboundConfig("d1"); err != nil {
		t.Fatalf("RemoveInboundConfig d1: %v", err)
	}
	if err := c.Restore(ctx); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// multi-rule survives protecting d2; solo-rule and bad-chain-mix are skipped.
	gotMulti, ok := c.GetRoutingRule("multi-rule")
	if !ok {
		t.Fatal("multi-rule must survive deleting d1 and keep protecting d2")
	}
	if !reflect.DeepEqual(gotMulti.Inbounds, []string{"d2"}) {
		t.Fatalf("multi-rule.Inbounds = %v, want [d2]", gotMulti.Inbounds)
	}
	if _, ok := c.GetRoutingRule("solo-rule"); ok {
		t.Fatal("solo-rule must be skipped when its sole inbound d1 was deleted")
	}
	if _, ok := c.GetRoutingRule("bad-chain-mix"); ok {
		t.Fatal("bad-chain-mix must be skipped because remaining inbound chain-in is InboundTypeChain")
	}

	// DB records remain untouched (not silently deleted on restore).
	if rec, err := c.storeMgr.RoutingRuleStore().Get(string(contracts.ContainerMihomo), "solo-rule"); err != nil || rec == nil {
		t.Fatalf("solo-rule record must remain in DB: rec=%v err=%v", rec, err)
	}

	rules := yamlStringSlice(t, srv.latestConfig(t), "rules")
	want := []string{
		"IN-NAME,chain-in,__out__:hk-exit",
		"AND,((IN-NAME,d2),(IP-CIDR,1.1.1.1/32,no-resolve)),REJECT",
		"MATCH,DIRECT",
	}
	if !reflect.DeepEqual(rules, want) {
		t.Fatalf("rules after Restore = %v, want %v", rules, want)
	}
}

func TestMihomoRoutingRules_ConcurrentRaceSafety(t *testing.T) {
	c := newTestContainer(t)
	srv := newCapturingRESTServer(t, nil)
	attachRunningREST(c, srv.URL())
	ctx := context.Background()

	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "base", Priority: 1, Enabled: true, OutboundTag: "direct", IPCIDR: []string{"10.0.0.0/8"},
	}); err != nil {
		t.Fatalf("AddRoutingRule base: %v", err)
	}

	const rounds = 20
	errCh := make(chan error, rounds*4)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := c.Restore(ctx); err != nil {
				errCh <- fmt.Errorf("Restore[%d]: %w", i, err)
			}
			_ = c.ListRoutingRules()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			tag := fmt.Sprintf("rr-%02d", i)
			if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
				Tag:         tag,
				Priority:    int32(10 + i),
				Enabled:     true,
				OutboundTag: "block",
				IPCIDR:      []string{fmt.Sprintf("198.51.100.%d/32", i+1)},
			}); err != nil {
				errCh <- fmt.Errorf("Add(%s): %w", tag, err)
				continue
			}
			if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
				Tag:          tag,
				Priority:     int32(10 + i),
				Enabled:      true,
				OutboundTag:  "block",
				DomainSuffix: []string{fmt.Sprintf("r%02d.example", i)},
			}); err != nil {
				errCh <- fmt.Errorf("Update(%s): %w", tag, err)
			}
			if i%2 == 0 {
				if err := c.RemoveRoutingRule(ctx, tag); err != nil {
					errCh <- fmt.Errorf("Remove(%s): %w", tag, err)
				}
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	wantTags := []string{"base"}
	for i := 1; i < rounds; i += 2 {
		wantTags = append(wantTags, fmt.Sprintf("rr-%02d", i))
	}
	memList := c.ListRoutingRules()
	gotTags := make([]string, 0, len(memList))
	for _, r := range memList {
		gotTags = append(gotTags, r.Tag)
	}
	if !reflect.DeepEqual(gotTags, wantTags) {
		t.Fatalf("memory tags = %v, want %v", gotTags, wantTags)
	}
	dbList, err := c.storeMgr.RoutingRuleStore().ListByContainer(string(contracts.ContainerMihomo))
	if err != nil {
		t.Fatalf("ListByContainer: %v", err)
	}
	dbTags := make([]string, 0, len(dbList))
	for _, rec := range dbList {
		dbTags = append(dbTags, rec.Tag)
	}
	if !reflect.DeepEqual(dbTags, wantTags) {
		t.Fatalf("db tags = %v, want %v", dbTags, wantTags)
	}
}

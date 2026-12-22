package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/store"
)

func findSingboxBinaryForRouting(t *testing.T) string {
	t.Helper()
	candidates := []string{
		os.Getenv("SINGBOX_BIN"),
		"/workspace/v2raymg/tmp/singbox-bin/sing-box",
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
	t.Skip("sing-box binary not found via SINGBOX_BIN or default path")
	return ""
}

func writeRoutingFakeSingboxScript(t *testing.T, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "fake-sing-box-routing.sh")
	script := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  version)
    echo "sing-box version 1.14.8-mock"
    exit 0
    ;;
  check)
    cfg=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-c" ]; then
        cfg="$2"
        shift 2
        continue
      fi
      shift
    done
    if [ -n "$cfg" ] && grep -qi "fail_check_marker" "$cfg"; then
      echo "mock check rejected config" >&2
      exit 1
    fi
    exit 0
    ;;
  run)
    cfg=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-c" ]; then
        cfg="$2"
        shift 2
        continue
      fi
      shift
    done
    if [ -n "$cfg" ] && grep -qi "fail_run_marker" "$cfg"; then
      echo "mock crash during startup" >&2
      exit 1
    fi
    exec sleep 30
    ;;
esac
exit 1
`
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake sing-box script: %v", err)
	}
	return binPath
}

func newFakeSingboxRoutingContainer(t *testing.T, minPort, maxPort uint32) (*SingboxContainer, *store.StoreManager) {
	t.Helper()
	dir := t.TempDir()
	fakeBin := writeRoutingFakeSingboxScript(t, dir)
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

func disableSSRFGuardForTest(t *testing.T) {
	t.Helper()
	restore := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restore)
}

func singboxRouteRules(t *testing.T, root map[string]any) []map[string]any {
	t.Helper()
	route, ok := root["route"].(map[string]any)
	if !ok {
		t.Fatalf("route missing or invalid: %T", root["route"])
	}
	raw, _ := route["rules"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("route rule entry not map[string]any: %T", item)
		}
		out = append(out, m)
	}
	return out
}

func TestSingboxContainer_ImplementsRoutingRuleManager(t *testing.T) {
	c, _ := newFakeSingboxRoutingContainer(t, 44000, 44050)
	if _, ok := any(c).(container.RoutingRuleManager); !ok {
		t.Fatal("SingboxContainer must implement container.RoutingRuleManager")
	}
}

func TestSingboxBuildConfigFull_WrapperPinningSniffRejectShadowTLSAndBinaryCheck(t *testing.T) {
	sc := SingboxConfig{LogLevel: "warn"}
	dir := t.TempDir()
	certFile, keyFile := generateTestCertFiles(t, dir)

	stlsInb, err := fastAddBuildInbound("stls-in", map[string]any{
		"protocol":        "shadowsocks",
		"port":            uint32(44100),
		"cipher":          "2022-blake3-aes-128-gcm",
		"password":        "MTIzNDU2Nzg5MDEyMzQ1Ng==",
		"plugin":          "shadow-tls",
		"plugin_host":     "www.apple.com:443",
		"plugin_version":  "3",
		"plugin_password": "stls-password",
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound stls-in: %v", err)
	}

	hy2Inb, err := fastAddBuildInbound("hy2-in", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44101),
		"password":  "pw-hy2",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound hy2-in: %v", err)
	}

	chainInb, err := fastAddBuildInbound("chain-in", map[string]any{
		"protocol":  "vmess",
		"port":      uint32(44102),
		"listen":    "127.0.0.1",
		"uuid":      "11111111-1111-4111-8111-111111111111",
		"cert_file": certFile,
		"key_file":  keyFile,
	})
	if err != nil {
		t.Fatalf("fastAddBuildInbound chain-in: %v", err)
	}
	chainInb.SetMeta(contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "hk-exit",
	})

	obs := []contracts.OutboundSpec{
		{Tag: "hk-exit", URI: "socks5://u:p@100.64.0.11:1080#HK"},
	}

	// Wrapper parity.
	fromBuild, err := BuildConfig(sc, []*SingboxInbound{stlsInb})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	fromFullNil, err := BuildConfigFull(sc, []*SingboxInbound{stlsInb}, nil, nil)
	if err != nil {
		t.Fatalf("BuildConfigFull(nil, nil): %v", err)
	}
	if !bytes.Equal(fromBuild, fromFullNil) {
		t.Fatalf("BuildConfig wrapper mismatch:\n%s\nvs\n%s", fromBuild, fromFullNil)
	}
	fromWithOb, err := BuildConfigWithOutbounds(sc, []*SingboxInbound{stlsInb, chainInb}, obs)
	if err != nil {
		t.Fatalf("BuildConfigWithOutbounds: %v", err)
	}
	fromFullObNil, err := BuildConfigFull(sc, []*SingboxInbound{stlsInb, chainInb}, obs, nil)
	if err != nil {
		t.Fatalf("BuildConfigFull(obs, nil): %v", err)
	}
	if !bytes.Equal(fromWithOb, fromFullObNil) {
		t.Fatalf("BuildConfigWithOutbounds wrapper mismatch:\n%s\nvs\n%s", fromWithOb, fromFullObNil)
	}

	// IP-only rule + disabled domain rule must NOT emit action:"sniff".
	ipOnlyRules := []routing.ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "ip-block",
				Priority:    10,
				Enabled:     true,
				OutboundTag: "block",
				Inbounds:    []string{"stls-in", "hy2-in"},
				Ports:       []string{"443", "8000-8080"},
				Network:     "tcp",
			},
			IPCIDR: []string{"1.1.1.1/32"},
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
	ipData, err := BuildConfigFull(sc, []*SingboxInbound{stlsInb, hy2Inb, chainInb}, obs, ipOnlyRules)
	if err != nil {
		t.Fatalf("BuildConfigFull(ipOnly): %v", err)
	}
	var ipRoot map[string]any
	if err := json.Unmarshal(ipData, &ipRoot); err != nil {
		t.Fatalf("json.Unmarshal ipData: %v", err)
	}
	ipRouteRules := singboxRouteRules(t, ipRoot)
	if len(ipRouteRules) != 2 {
		t.Fatalf("expected 2 ipOnly rules (chain + block), got %#v", ipRouteRules)
	}
	if ipRouteRules[0]["outbound"] != "__out__:hk-exit" {
		t.Fatalf("chain rule must stay at index 0: %#v", ipRouteRules[0])
	}
	if ipRouteRules[1]["action"] != "reject" {
		t.Fatalf("block rule must use action=reject: %#v", ipRouteRules[1])
	}
	if _, hasOB := ipRouteRules[1]["outbound"]; hasOB {
		t.Fatalf("reject rule must not contain outbound: %#v", ipRouteRules[1])
	}
	if !reflect.DeepEqual(ipRouteRules[1]["inbound"], []any{"stls-in", "stls-in__ss", "hy2-in"}) {
		t.Fatalf("shadow-tls inbound expansion failed: %#v", ipRouteRules[1]["inbound"])
	}
	if !reflect.DeepEqual(ipRouteRules[1]["port_range"], []any{"443:443", "8000:8080"}) {
		t.Fatalf("port_range mismatch: %#v", ipRouteRules[1]["port_range"])
	}

	// Enabled domain rule MUST insert action:"sniff" strictly after chain rules and before custom rules.
	fullRules := []routing.ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "domain-route",
				Priority:    10,
				Enabled:     true,
				OutboundTag: "hk-exit",
				Inbounds:    []string{"stls-in"},
				Ports:       []string{"443", "8000-8080"},
				Network:     "tcp",
			},
			Domain:        []string{"full.example.com"},
			DomainSuffix:  []string{"example.org"},
			DomainKeyword: []string{"openai"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag:         "direct-ip",
				Priority:    20,
				Enabled:     true,
				OutboundTag: "direct",
			},
			IPCIDR: []string{"10.0.0.0/8", "2001:db8::/32"},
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
	fullData, err := BuildConfigFull(sc, []*SingboxInbound{stlsInb, hy2Inb, chainInb}, obs, fullRules)
	if err != nil {
		t.Fatalf("BuildConfigFull(full): %v", err)
	}
	var fullRoot map[string]any
	if err := json.Unmarshal(fullData, &fullRoot); err != nil {
		t.Fatalf("json.Unmarshal fullData: %v", err)
	}
	fullRouteRules := singboxRouteRules(t, fullRoot)
	if len(fullRouteRules) != 7 {
		t.Fatalf("expected 7 route rules, got %d: %#v", len(fullRouteRules), fullRouteRules)
	}
	if fullRouteRules[0]["outbound"] != "__out__:hk-exit" {
		t.Fatalf("chain rule must stay at index 0: %#v", fullRouteRules[0])
	}
	if fullRouteRules[1]["action"] != "sniff" || !reflect.DeepEqual(fullRouteRules[1]["sniffer"], []any{"http", "tls", "quic"}) {
		t.Fatalf("sniff rule must be index 1: %#v", fullRouteRules[1])
	}
	if fullRouteRules[6]["action"] != "reject" {
		t.Fatalf("block rule must use action=reject: %#v", fullRouteRules[6])
	}
	if _, hasOB := fullRouteRules[6]["outbound"]; hasOB {
		t.Fatalf("reject rule must not set outbound: %#v", fullRouteRules[6])
	}

	// Missing outbound fails closed.
	if _, err := BuildConfigFull(sc, []*SingboxInbound{stlsInb}, nil, []routing.ResolvedRule{
		{
			Spec:   contracts.RoutingRuleSpec{Tag: "missing-ob", Enabled: true, OutboundTag: "nonexistent"},
			IPCIDR: []string{"1.1.1.1/32"},
		},
	}); err == nil {
		t.Fatal("expected error for routing rule targeting missing outbound")
	}

	// Real sing-box binary schema check.
	binPath := findSingboxBinaryForRouting(t)
	assertSingboxCheckPasses(t, binPath, dir, ipData)
	assertSingboxCheckPasses(t, binPath, dir, fullData)
}

func TestSingboxRoutingRules_CRUD_Validation_Sort_Clone_AndPreservation(t *testing.T) {
	c, sm := newFakeSingboxRoutingContainer(t, 44200, 44250)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	ctx := context.Background()
	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)

	if err := c.FastAddInbound("direct-in", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44201),
		"password":  "pw-d",
		"cert_file": certFile,
		"key_file":  keyFile,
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
		"protocol":     "hysteria2",
		"port":         uint32(44202),
		"password":     "pw-c",
		"cert_file":    certFile,
		"key_file":     keyFile,
		"inbound_type": "chain",
		"outbound_tag": "hk-exit",
	}); err != nil {
		t.Fatalf("FastAddInbound chain-in: %v", err)
	}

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
			spec: contracts.RoutingRuleSpec{Tag: "missing-in", Enabled: true, OutboundTag: "direct", Inbounds: []string{"ghost"}, IPCIDR: []string{"1.1.1.1/32"}},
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
	if rB.ContainerType != contracts.ContainerSingbox || rB.CreatedAt == 0 || rB.UpdatedAt == 0 {
		t.Fatalf("unexpected rule-b metadata: %+v", rB)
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
	// Adding a disabled rule must not restart sing-box.
	pidBeforeDisabled := c.runner.PID()
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "rule-c",
		Priority:    10,
		Enabled:     false,
		OutboundTag: "direct",
		Network:     "udp",
	}); err != nil {
		t.Fatalf("AddRoutingRule rule-c: %v", err)
	}
	if c.runner.PID() != pidBeforeDisabled {
		t.Fatalf("adding disabled rule restarted sing-box unnecessarily: %d -> %d", pidBeforeDisabled, c.runner.PID())
	}

	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "rule-a", Enabled: true, OutboundTag: "direct", IPCIDR: []string{"1.1.1.1/32"},
	}); !errors.Is(err, contracts.ErrRoutingRuleExists) {
		t.Fatalf("duplicate err = %v, want ErrRoutingRuleExists", err)
	}

	list := c.ListRoutingRules()
	if len(list) != 3 || list[0].Tag != "rule-a" || list[1].Tag != "rule-c" || list[2].Tag != "rule-b" {
		t.Fatalf("ListRoutingRules order = %+v, want [rule-a, rule-c, rule-b]", list)
	}
	list[2].DomainSuffix[0] = "mutated.com"
	if gotB, ok := c.GetRoutingRule("rule-b"); !ok || gotB.DomainSuffix[0] != "example.com" {
		t.Fatalf("ListRoutingRules did not deep-clone: %+v", gotB)
	}

	// Disk config has chain at index 0, sniff at index 1, rule-a reject at index 2, rule-b at index 3.
	if info, err := os.Stat(c.ConfigFile()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config mode = %v err = %v, want 0600", info.Mode().Perm(), err)
	}
	routeRules := singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if len(routeRules) != 4 ||
		routeRules[0]["outbound"] != "__out__:hk-exit" ||
		routeRules[1]["action"] != "sniff" ||
		routeRules[2]["action"] != "reject" ||
		routeRules[3]["outbound"] != "__out__:hk-exit" {
		t.Fatalf("unexpected disk route rules: %#v", routeRules)
	}

	// Toggle rule-b disabled -> preserves CreatedAt and drops action:"sniff".
	origCreated := rB.CreatedAt
	updatedB, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:          "rule-b",
		Priority:     5,
		Enabled:      false,
		OutboundTag:  "hk-exit",
		Inbounds:     []string{"direct-in"},
		DomainSuffix: []string{"example.com"},
		CreatedAt:    123,
	})
	if err != nil {
		t.Fatalf("UpdateRoutingRule rule-b disable: %v", err)
	}
	if updatedB.CreatedAt != origCreated {
		t.Fatalf("CreatedAt changed: got %d, want %d", updatedB.CreatedAt, origCreated)
	}
	routeRules = singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if len(routeRules) != 2 || routeRules[0]["outbound"] != "__out__:hk-exit" || routeRules[1]["action"] != "reject" {
		t.Fatalf("sniff must be removed when domain rule disabled: %#v", routeRules)
	}

	// Inbound/outbound mutations and Reload MUST preserve active routing rules.
	if err := c.FastAddInbound("direct-in-2", map[string]any{
		"protocol":  "hysteria2",
		"port":      uint32(44203),
		"password":  "pw-d2",
		"cert_file": certFile,
		"key_file":  keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound direct-in-2: %v", err)
	}
	if err := c.RemoveInboundConfig("direct-in-2"); err != nil {
		t.Fatalf("RemoveInboundConfig direct-in-2: %v", err)
	}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "jp-exit", URI: "socks5://u:p@100.64.0.21:1080#JP"}); err != nil {
		t.Fatalf("AddOutbound jp-exit: %v", err)
	}
	if err := c.UpdateOutbound(ctx, contracts.OutboundSpec{Tag: "jp-exit", URI: "socks5://u:p@100.64.0.22:1080#JP2"}); err != nil {
		t.Fatalf("UpdateOutbound jp-exit: %v", err)
	}
	if err := c.RemoveOutbound(ctx, "jp-exit"); err != nil {
		t.Fatalf("RemoveOutbound jp-exit: %v", err)
	}
	if err := c.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	routeRules = singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if len(routeRules) != 2 || routeRules[0]["outbound"] != "__out__:hk-exit" || routeRules[1]["action"] != "reject" {
		t.Fatalf("routing rules dropped after inbound/outbound/reload mutations: %#v", routeRules)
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

	// Remove rule-a.
	if err := c.RemoveRoutingRule(ctx, "rule-a"); err != nil {
		t.Fatalf("RemoveRoutingRule rule-a: %v", err)
	}
	if _, ok := c.GetRoutingRule("rule-a"); ok {
		t.Fatal("rule-a still in memory")
	}
	if rec, err := sm.RoutingRuleStore().Get(string(contracts.ContainerSingbox), "rule-a"); err != nil || rec != nil {
		t.Fatalf("rule-a still in store: rec=%v err=%v", rec, err)
	}
	routeRules = singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if len(routeRules) != 1 || routeRules[0]["outbound"] != "__out__:hk-exit" {
		t.Fatalf("unexpected rules after removing rule-a: %#v", routeRules)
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

func TestSingboxRoutingRules_RollbackOnCheckRunAndDBFailure(t *testing.T) {
	c, sm := newFakeSingboxRoutingContainer(t, 44300, 44350)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	ctx := context.Background()
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "base", Priority: 1, Enabled: true, OutboundTag: "block", DomainSuffix: []string{"orig.example"}, Remark: "orig",
	}); err != nil {
		t.Fatalf("AddRoutingRule base: %v", err)
	}
	origPID := c.runner.PID()
	origCfg, err := os.ReadFile(c.ConfigFile())
	if err != nil {
		t.Fatalf("read config: %v", err)
	}

	// Case 1: sing-box check rejects -> PID, disk, memory, DB untouched.
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "bad-check", Priority: 2, Enabled: true, OutboundTag: "direct", DomainSuffix: []string{"fail_check_marker.example"},
	}); err == nil || !strings.Contains(err.Error(), "check failed") {
		t.Fatalf("expected check failed error, got %v", err)
	}
	if c.runner.PID() != origPID {
		t.Fatalf("PID changed after check failure: %d -> %d", origPID, c.runner.PID())
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config changed after check failure")
	}
	if _, ok := c.GetRoutingRule("bad-check"); ok {
		t.Fatal("bad-check committed in memory")
	}
	if rec, _ := sm.RoutingRuleStore().Get(string(contracts.ContainerSingbox), "bad-check"); rec != nil {
		t.Fatal("bad-check committed in DB")
	}

	// Case 2: run crashes -> rolled back and previous process restarted.
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "bad-run", Priority: 3, Enabled: true, OutboundTag: "direct", DomainSuffix: []string{"fail_run_marker.example"},
	}); err == nil || !strings.Contains(err.Error(), "readiness") {
		t.Fatalf("expected readiness rollback error, got %v", err)
	}
	if !c.IsRunning() {
		t.Fatal("expected process restarted after run failure rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatalf("config not rolled back after run failure:\n%s\nvs\n%s", after, origCfg)
	}
	if _, ok := c.GetRoutingRule("bad-run"); ok {
		t.Fatal("bad-run committed in memory")
	}

	// Case 3: DB failure on Add/Update/Remove -> config rolled back and process stays running.
	if _, err := sm.DB().DB().Exec("DROP TABLE routing_rules"); err != nil {
		t.Fatalf("DROP TABLE routing_rules: %v", err)
	}
	if _, err := c.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "db-fail", Priority: 4, Enabled: true, OutboundTag: "direct", IPCIDR: []string{"2.2.2.2/32"},
	}); err == nil {
		t.Fatal("expected AddRoutingRule DB failure")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Add DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config not rolled back after Add DB failure")
	}
	if _, ok := c.GetRoutingRule("db-fail"); ok {
		t.Fatal("db-fail committed in memory")
	}

	if _, err := c.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag: "base", Priority: 1, Enabled: true, OutboundTag: "direct", IPCIDR: []string{"3.3.3.3/32"}, Remark: "changed",
	}); err == nil {
		t.Fatal("expected UpdateRoutingRule DB failure")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Update DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config not rolled back after Update DB failure")
	}
	if got, _ := c.GetRoutingRule("base"); got.Remark != "orig" {
		t.Fatalf("memory updated despite DB failure: %+v", got)
	}

	if err := c.RemoveRoutingRule(ctx, "base"); err == nil {
		t.Fatal("expected RemoveRoutingRule DB failure")
	}
	if !c.IsRunning() {
		t.Fatal("expected process running after Remove DB rollback")
	}
	if after, _ := os.ReadFile(c.ConfigFile()); !bytes.Equal(origCfg, after) {
		t.Fatal("config not rolled back after Remove DB failure")
	}
	if _, ok := c.GetRoutingRule("base"); !ok {
		t.Fatal("base deleted from memory despite DB failure")
	}
}

func TestSingboxRoutingRules_RemoteLifecycle_StartRestoreCacheFallback_AndRefresh(t *testing.T) {
	disableSSRFGuardForTest(t)

	var mu sync.Mutex
	body := "payload:\n  - DOMAIN-SUFFIX,alpha.example\n"
	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b := body
		mu.Unlock()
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

	c, sm := newFakeSingboxRoutingContainer(t, 44400, 44450)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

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
	routeRules := singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if len(routeRules) != 2 || routeRules[0]["action"] != "sniff" || routeRules[1]["action"] != "reject" {
		t.Fatalf("expected sniff + reject rules from remote domain rule: %#v", routeRules)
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

	// Missing tag returns ErrRoutingRuleNotFound.
	if _, err := c.RefreshRemoteRoutingRules(ctx, "missing"); !errors.Is(err, contracts.ErrRoutingRuleNotFound) {
		t.Fatalf("RefreshRemoteRoutingRules missing err = %v, want ErrRoutingRuleNotFound", err)
	}

	// Unchanged refresh -> changed=false, PID unchanged.
	pidBefore := c.runner.PID()
	changed, err := c.RefreshRemoteRoutingRules(ctx, "remote-en")
	if err != nil || changed {
		t.Fatalf("RefreshRemoteRoutingRules unchanged: changed=%v err=%v", changed, err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("unchanged refresh restarted sing-box: %d -> %d", pidBefore, c.runner.PID())
	}

	// Disabled rule hash change -> changed=true, metadata updated, NO restart.
	disabledMu.Lock()
	disabledBody = "payload:\n  - 198.51.100.2/32\n  - 198.51.100.3/32\n"
	disabledMu.Unlock()
	changed, err = c.RefreshRemoteRoutingRules(ctx, "remote-dis")
	if err != nil || !changed {
		t.Fatalf("RefreshRemoteRoutingRules disabled changed: changed=%v err=%v", changed, err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("disabled rule refresh must not restart sing-box: %d -> %d", pidBefore, c.runner.PID())
	}
	if dis, _ := c.GetRoutingRule("remote-dis"); dis.RemoteEntryCount != 2 {
		t.Fatalf("disabled rule metadata not updated: %+v", dis)
	}

	// Enabled rule hash change -> changed=true, restarted, config updated.
	mu.Lock()
	body = "payload:\n  - DOMAIN-SUFFIX,beta.example\n"
	mu.Unlock()
	changed, err = c.RefreshRemoteRoutingRules(ctx, "")
	if err != nil || !changed {
		t.Fatalf("RefreshRemoteRoutingRules all changed: changed=%v err=%v", changed, err)
	}
	if c.runner.PID() == pidBefore {
		t.Fatal("enabled rule hash change must restart sing-box")
	}
	routeRules = singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
	if !reflect.DeepEqual(routeRules[1]["domain_suffix"], []any{"beta.example"}) {
		t.Fatalf("remote rule not updated on disk: %#v", routeRules)
	}

	// Stop remote server -> Restore falls back to cache with RemoteLastError populated and NO restart (unchanged config).
	remoteSrv.Close()
	pidBefore = c.runner.PID()
	if err := c.Restore(ctx); err != nil {
		t.Fatalf("Restore with stopped remote server (cached): %v", err)
	}
	if c.runner.PID() != pidBefore {
		t.Fatalf("Restore with unchanged cached config restarted sing-box: %d -> %d", pidBefore, c.runner.PID())
	}
	got, ok := c.GetRoutingRule("remote-en")
	if !ok || got.RemoteLastError == "" || got.RemoteEntryCount != 1 {
		t.Fatalf("expected cached rule with RemoteLastError, got ok=%v spec=%+v", ok, got)
	}

	// Stop, clear cache, Start -> skips remote-en WITHOUT deleting from SQLite.
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := os.RemoveAll(sm.RoutingCacheDir()); err != nil {
		t.Fatalf("RemoveAll cache dir: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start without cache: %v", err)
	}
	if _, ok := c.GetRoutingRule("remote-en"); ok {
		t.Fatal("remote-en should be skipped when both fetch and cache fail")
	}
	rec, err := sm.RoutingRuleStore().Get(string(contracts.ContainerSingbox), "remote-en")
	if err != nil || rec == nil {
		t.Fatalf("remote-en must NOT be deleted from SQLite: rec=%v err=%v", rec, err)
	}
	if _, ok := c.GetRoutingRule("remote-dis"); !ok {
		t.Fatal("remote-dis should still be loaded on Start")
	}
}

func TestSingboxRoutingRules_RestoreAndStartFilterDeletedDirectInbounds(t *testing.T) {
	c, sm := newFakeSingboxRoutingContainer(t, 44600, 44650)
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	ctx := context.Background()
	certFile, keyFile := generateTestCertFiles(t, c.cfg.DataDir)
	if err := c.FastAddInbound("d1", map[string]any{
		"protocol": "hysteria2", "port": uint32(44601), "password": "pw-1", "cert_file": certFile, "key_file": keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound d1: %v", err)
	}
	if err := c.FastAddInbound("d2", map[string]any{
		"protocol": "hysteria2", "port": uint32(44602), "password": "pw-2", "cert_file": certFile, "key_file": keyFile,
	}); err != nil {
		t.Fatalf("FastAddInbound d2: %v", err)
	}
	if err := c.AddOutbound(ctx, contracts.OutboundSpec{Tag: "hk-exit", URI: "socks5://u:p@100.64.0.31:1080#HK"}); err != nil {
		t.Fatalf("AddOutbound hk-exit: %v", err)
	}
	if err := c.FastAddInbound("chain-in", map[string]any{
		"protocol": "hysteria2", "port": uint32(44603), "password": "pw-c", "cert_file": certFile, "key_file": keyFile,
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
	if err := sm.RoutingRuleStore().Save(&store.RoutingRuleRecord{
		ContainerType: string(contracts.ContainerSingbox),
		Tag:           "bad-chain-mix",
		Priority:      30,
		Enabled:       true,
		OutboundTag:   "block",
		Inbounds:      []string{"d1", "d2", "chain-in"},
		IPCIDR:        []string{"3.3.3.3/32"},
	}); err != nil {
		t.Fatalf("Save bad-chain-mix: %v", err)
	}

	// Delete d1 and verify both Restore and Stop+Start keep multi-rule covering d2.
	if err := c.RemoveInboundConfig("d1"); err != nil {
		t.Fatalf("RemoveInboundConfig d1: %v", err)
	}

	verify := func(phase string) {
		t.Helper()
		gotMulti, ok := c.GetRoutingRule("multi-rule")
		if !ok {
			t.Fatalf("%s: multi-rule must survive deleting d1 and keep protecting d2", phase)
		}
		if !reflect.DeepEqual(gotMulti.Inbounds, []string{"d2"}) {
			t.Fatalf("%s: multi-rule.Inbounds = %v, want [d2]", phase, gotMulti.Inbounds)
		}
		if _, ok := c.GetRoutingRule("solo-rule"); ok {
			t.Fatalf("%s: solo-rule must be skipped when its sole inbound d1 was deleted", phase)
		}
		if _, ok := c.GetRoutingRule("bad-chain-mix"); ok {
			t.Fatalf("%s: bad-chain-mix must be skipped because remaining inbound chain-in is InboundTypeChain", phase)
		}
		if rec, err := sm.RoutingRuleStore().Get(string(contracts.ContainerSingbox), "solo-rule"); err != nil || rec == nil {
			t.Fatalf("%s: solo-rule record must remain in DB: rec=%v err=%v", phase, rec, err)
		}
		rules := singboxRouteRules(t, readSingboxConfigMap(t, c.ConfigFile()))
		if len(rules) != 2 ||
			rules[0]["outbound"] != "__out__:hk-exit" ||
			rules[1]["action"] != "reject" ||
			!reflect.DeepEqual(rules[1]["inbound"], []any{"d2"}) {
			t.Fatalf("%s: unexpected route rules = %#v", phase, rules)
		}
	}

	if err := c.Restore(ctx); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	verify("Restore")

	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	verify("Start")
}

func TestSingboxRoutingRules_ConcurrentRaceSafety(t *testing.T) {
	c, sm := newFakeSingboxRoutingContainer(t, 44500, 44550)
	ctx := context.Background()

	// Exercise concurrent operations while stopped (fast, no 30x sleep restarts).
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
	dbList, err := sm.RoutingRuleStore().ListByContainer(string(contracts.ContainerSingbox))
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

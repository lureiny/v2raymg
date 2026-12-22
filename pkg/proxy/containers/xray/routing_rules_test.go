package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type routingTestHarness struct {
	*chainTestHarness

	mu            sync.Mutex
	replaceCalls  [][]map[string]any
	orderedEvents []string
	liveRules     []map[string]any
	liveOutbounds map[string]json.RawMessage
	failCLI       func(subcmd string, args []string, stdin []byte) error
}

func newRoutingTestHarness(t *testing.T) *routingTestHarness {
	t.Helper()
	ch := newChainTestHarness(t, false)
	return &routingTestHarness{
		chainTestHarness: ch,
		liveOutbounds:    make(map[string]json.RawMessage),
	}
}

func (rh *routingTestHarness) cliRunner() cliRunner {
	return func(ctx context.Context, binaryPath string, args []string, stdin []byte) ([]byte, error) {
		if len(args) < 2 || args[0] != "api" {
			return nil, fmt.Errorf("unexpected cli args: %v", args)
		}
		subcmd := args[1]

		rh.mu.Lock()
		failFn := rh.failCLI
		rh.mu.Unlock()
		if failFn != nil {
			if err := failFn(subcmd, args, stdin); err != nil {
				return []byte(err.Error()), err
			}
		}

		rh.mu.Lock()
		defer rh.mu.Unlock()

		switch subcmd {
		case "ado":
			var payload struct {
				Outbounds []json.RawMessage `json:"outbounds"`
			}
			if err := json.Unmarshal(stdin, &payload); err != nil || len(payload.Outbounds) != 1 {
				return nil, fmt.Errorf("invalid ado stdin: %v", err)
			}
			var meta struct {
				Tag string `json:"tag"`
			}
			if err := json.Unmarshal(payload.Outbounds[0], &meta); err != nil {
				return nil, err
			}
			if _, exists := rh.liveOutbounds[meta.Tag]; exists {
				return []byte("existing tag found: " + meta.Tag), fmt.Errorf("existing tag found: %s", meta.Tag)
			}
			rh.liveOutbounds[meta.Tag] = slices.Clone(payload.Outbounds[0])
			rh.orderedEvents = append(rh.orderedEvents, "cli:ado:"+meta.Tag)
		case "rmo":
			outTag := args[len(args)-1]
			delete(rh.liveOutbounds, outTag)
			rh.orderedEvents = append(rh.orderedEvents, "cli:rmo:"+outTag)
		case "rmrules":
			rTag := args[len(args)-1]
			rh.orderedEvents = append(rh.orderedEvents, "cli:rmrules:"+rTag)
			kept := rh.liveRules[:0]
			for _, r := range rh.liveRules {
				if rt, _ := r["ruleTag"].(string); rt != rTag {
					kept = append(kept, r)
				}
			}
			rh.liveRules = kept
		case "adrules":
			isAppend := slices.Contains(args, "-append")
			var payload struct {
				Routing struct {
					Rules []map[string]any `json:"rules"`
				} `json:"routing"`
			}
			if err := json.Unmarshal(stdin, &payload); err != nil {
				return nil, fmt.Errorf("invalid adrules stdin: %v", err)
			}
			if isAppend {
				rh.liveRules = append(rh.liveRules, payload.Routing.Rules...)
				tags := make([]string, 0, len(payload.Routing.Rules))
				for _, r := range payload.Routing.Rules {
					if rt, _ := r["ruleTag"].(string); rt != "" {
						tags = append(tags, rt)
					}
				}
				rh.orderedEvents = append(rh.orderedEvents, "cli:adrules-append:"+strings.Join(tags, ","))
			} else {
				snapshot := cloneRuleMaps(payload.Routing.Rules)
				rh.liveRules = cloneRuleMaps(payload.Routing.Rules)
				rh.replaceCalls = append(rh.replaceCalls, snapshot)
				tags := make([]string, 0, len(snapshot))
				for _, r := range snapshot {
					if rt, _ := r["ruleTag"].(string); rt != "" {
						tags = append(tags, rt)
					}
				}
				rh.orderedEvents = append(rh.orderedEvents, "cli:adrules-replace:"+strings.Join(tags, ","))
			}
		default:
			return nil, fmt.Errorf("unsupported subcmd %s", subcmd)
		}
		return []byte("ok"), nil
	}
}

func cloneRuleMaps(in []map[string]any) []map[string]any {
	data, _ := json.Marshal(in)
	var out []map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

func (rh *routingTestHarness) newRunningExecutor(t *testing.T) *Executor {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "fake-xray")
	script := "#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile true; do sleep 1; done\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0755))
	cfgPath := filepath.Join(binDir, "config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService","RoutingService"]},"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), 0644))

	exec := rh.chainTestHarness.newExecutor(t, binPath, cfgPath)
	exec.routingRunner = rh.cliRunner()
	require.NoError(t, exec.Runner.Start())
	t.Cleanup(func() {
		_ = exec.Runner.Stop()
	})
	require.True(t, exec.IsRunning())
	return exec
}

func (rh *routingTestHarness) lastRuleTags() []string {
	rh.mu.Lock()
	defer rh.mu.Unlock()
	if len(rh.liveRules) == 0 {
		return nil
	}
	out := make([]string, 0, len(rh.liveRules))
	for _, r := range rh.liveRules {
		rt, _ := r["ruleTag"].(string)
		out = append(out, rt)
	}
	return out
}

func (rh *routingTestHarness) snapshotEvents() []string {
	rh.mu.Lock()
	defer rh.mu.Unlock()
	return slices.Clone(rh.orderedEvents)
}

func (rh *routingTestHarness) clearEvents() {
	rh.mu.Lock()
	defer rh.mu.Unlock()
	rh.orderedEvents = nil
}

func (rh *routingTestHarness) getInboundSniffing(t *testing.T, tag string) *proxyman.SniffingConfig {
	t.Helper()
	rh.chainTestHarness.mu.Lock()
	cfg, ok := rh.chainTestHarness.grpcInbounds[tag]
	rh.chainTestHarness.mu.Unlock()
	require.True(t, ok, "expected gRPC inbound %q to exist", tag)
	var rc proxyman.ReceiverConfig
	require.NoError(t, proto.Unmarshal(cfg.GetReceiverSettings().GetValue(), &rc))
	return rc.GetSniffingSettings()
}

func (rh *routingTestHarness) addDirectInbound(t *testing.T, exec *Executor, tag string, extra map[string]any) {
	t.Helper()
	params := map[string]any{
		"protocol": "vless",
		"security": "none",
		"listen":   "127.0.0.1",
		"uuid":     "11111111-1111-4111-8111-111111111111",
	}
	for k, v := range extra {
		params[k] = v
	}
	require.NoError(t, exec.FastAddInbound(tag, params))
}

func TestExecutor_RoutingRuleManager_InterfaceAndValidation(t *testing.T) {
	var rm container.RoutingRuleManager = (*Executor)(nil)
	assert.Nil(t, rm)

	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "hk-exit",
		URI: testOutboundVLESSURI1,
	}))
	rh.addDirectInbound(t, exec, "direct-in", nil)
	require.NoError(t, exec.FastAddInbound("chain-in", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"outbound_tag": "hk-exit",
		"uuid":         "22222222-2222-4222-8222-222222222222",
	}))

	invalidCases := []struct {
		name    string
		spec    contracts.RoutingRuleSpec
		wantErr error
	}{
		{
			name: "reserved prefix tag",
			spec: contracts.RoutingRuleSpec{Tag: "__internal", Enabled: true, OutboundTag: "direct", DomainSuffix: []string{"example.com"}},
		},
		{
			name: "invalid target",
			spec: contracts.RoutingRuleSpec{Tag: "r-bad-target", Enabled: true, OutboundTag: "reject", DomainSuffix: []string{"example.com"}},
		},
		{
			name:    "missing outbound",
			spec:    contracts.RoutingRuleSpec{Tag: "r-missing-ob", Enabled: true, OutboundTag: "no-such-ob", DomainSuffix: []string{"example.com"}},
			wantErr: contracts.ErrOutboundNotFound,
		},
		{
			name: "chain inbound rejected",
			spec: contracts.RoutingRuleSpec{Tag: "r-chain-in", Enabled: true, OutboundTag: "direct", Inbounds: []string{"chain-in"}, DomainSuffix: []string{"example.com"}},
		},
		{
			name: "missing inbound rejected",
			spec: contracts.RoutingRuleSpec{Tag: "r-missing-in", Enabled: true, OutboundTag: "direct", Inbounds: []string{"no-such-in"}, DomainSuffix: []string{"example.com"}},
		},
		{
			name: "no condition rejected",
			spec: contracts.RoutingRuleSpec{Tag: "r-empty", Enabled: true, OutboundTag: "direct"},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := exec.AddRoutingRule(ctx, tc.spec)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}

	// Add valid rules with unsorted priorities to test ordering and cloning.
	addedB, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:          "b-rule",
		Priority:     200,
		Enabled:      true,
		OutboundTag:  "hk-exit",
		Inbounds:     []string{"direct-in"},
		DomainSuffix: []string{".Example.com"},
		IPCIDR:       []string{"1.1.1.1"},
	})
	require.NoError(t, err)
	assert.Equal(t, contracts.ContainerXray, addedB.ContainerType)
	assert.Equal(t, []string{"example.com"}, addedB.DomainSuffix)
	assert.Equal(t, []string{"1.1.1.1/32"}, addedB.IPCIDR)

	_, err = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "a-rule",
		Priority:    100,
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"443"},
	})
	require.NoError(t, err)

	_, err = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "c-disabled",
		Priority:    50,
		Enabled:     false,
		OutboundTag: "block",
		Network:     "udp",
	})
	require.NoError(t, err)

	// Duplicate add -> ErrRoutingRuleExists
	_, err = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "a-rule",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"80"},
	})
	assert.ErrorIs(t, err, contracts.ErrRoutingRuleExists)

	// Missing update/remove -> ErrRoutingRuleNotFound
	_, err = exec.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "missing",
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"80"},
	})
	assert.ErrorIs(t, err, contracts.ErrRoutingRuleNotFound)
	assert.ErrorIs(t, exec.RemoveRoutingRule(ctx, "missing"), contracts.ErrRoutingRuleNotFound)

	// List order: (Priority ASC, Tag ASC)
	list := exec.ListRoutingRules()
	require.Len(t, list, 3)
	assert.Equal(t, []string{"c-disabled", "a-rule", "b-rule"}, []string{list[0].Tag, list[1].Tag, list[2].Tag})

	// Enabled toggle & deep clone protection
	list[0].Domain = []string{"mutated.example"}
	gotC, ok := exec.GetRoutingRule("c-disabled")
	require.True(t, ok)
	assert.Empty(t, gotC.Domain)

	// Disabled block rule must NOT have created block outbound yet.
	rh.mu.Lock()
	_, hasBlockBefore := rh.liveOutbounds["block"]
	rh.mu.Unlock()
	assert.False(t, hasBlockBefore)

	// Verify ReplaceRules ordering: __api__ -> __chain_rule__:chain-in -> __route__:a-rule -> __route__:b-rule:{domain,ip}
	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:chain-in",
		"__route__:a-rule",
		"__route__:b-rule:domain",
		"__route__:b-rule:ip",
	}, rh.lastRuleTags())

	// Enable c-disabled (targets "block") -> lazily adds block blackhole outbound!
	gotC.Enabled = true
	updatedC, err := exec.UpdateRoutingRule(ctx, gotC)
	require.NoError(t, err)
	assert.True(t, updatedC.Enabled)
	assert.Equal(t, gotC.CreatedAt, updatedC.CreatedAt)

	rh.mu.Lock()
	blockJSON, hasBlockAfter := rh.liveOutbounds["block"]
	rh.mu.Unlock()
	require.True(t, hasBlockAfter)
	var blockMap map[string]any
	require.NoError(t, json.Unmarshal(blockJSON, &blockMap))
	assert.Equal(t, "block", blockMap["tag"])
	assert.Equal(t, "blackhole", blockMap["protocol"])

	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:chain-in",
		"__route__:c-disabled",
		"__route__:a-rule",
		"__route__:b-rule:domain",
		"__route__:b-rule:ip",
	}, rh.lastRuleTags())

	// Remove a-rule
	require.NoError(t, exec.RemoveRoutingRule(ctx, "a-rule"))
	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:chain-in",
		"__route__:c-disabled",
		"__route__:b-rule:domain",
		"__route__:b-rule:ip",
	}, rh.lastRuleTags())
}

func TestExecutor_RoutingRules_DBRollbackOnSaveAndDeleteFailure(t *testing.T) {
	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	// Add initial rule successfully.
	_, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "keep-rule",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"443"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"__api__", "__route__:keep-rule"}, rh.lastRuleTags())

	// Inject SQLite trigger failing INSERT on routing_rules.
	_, err = rh.storeMgr.DB().DB().Exec(`
		CREATE TRIGGER fail_rr_insert BEFORE INSERT ON routing_rules
		BEGIN
			SELECT RAISE(ABORT, 'inject insert failure');
		END;
	`)
	require.NoError(t, err)

	_, err = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "bad-insert",
		Priority:    20,
		Enabled:     true,
		OutboundTag: "block",
		Ports:       []string{"80"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inject insert failure")
	_, exists := exec.GetRoutingRule("bad-insert")
	assert.False(t, exists)
	assert.Equal(t, []string{"__api__", "__route__:keep-rule"}, rh.lastRuleTags())

	_, err = rh.storeMgr.DB().DB().Exec(`DROP TRIGGER fail_rr_insert`)
	require.NoError(t, err)

	// Inject SQLite trigger failing UPDATE on routing_rules.
	_, err = rh.storeMgr.DB().DB().Exec(`
		CREATE TRIGGER fail_rr_update BEFORE UPDATE ON routing_rules
		BEGIN
			SELECT RAISE(ABORT, 'inject update failure');
		END;
	`)
	require.NoError(t, err)

	_, err = exec.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "keep-rule",
		Priority:    99,
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"8443"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inject update failure")
	got, ok := exec.GetRoutingRule("keep-rule")
	require.True(t, ok)
	assert.Equal(t, int32(10), got.Priority)
	assert.Equal(t, []string{"443"}, got.Ports)
	assert.Equal(t, []string{"__api__", "__route__:keep-rule"}, rh.lastRuleTags())

	_, err = rh.storeMgr.DB().DB().Exec(`DROP TRIGGER fail_rr_update`)
	require.NoError(t, err)

	// Inject SQLite trigger failing DELETE on routing_rules.
	_, err = rh.storeMgr.DB().DB().Exec(`
		CREATE TRIGGER fail_rr_delete BEFORE DELETE ON routing_rules
		BEGIN
			SELECT RAISE(ABORT, 'inject delete failure');
		END;
	`)
	require.NoError(t, err)

	err = exec.RemoveRoutingRule(ctx, "keep-rule")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inject delete failure")
	_, ok = exec.GetRoutingRule("keep-rule")
	assert.True(t, ok)
	assert.Equal(t, []string{"__api__", "__route__:keep-rule"}, rh.lastRuleTags())
}

func TestExecutor_RoutingRules_ChainInboundPinnedAboveCustomRules(t *testing.T) {
	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	// Custom routing rule added FIRST.
	_, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "custom-block",
		Priority:    1,
		Enabled:     true,
		OutboundTag: "block",
		IPCIDR:      []string{"1.1.1.1/32"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"__api__", "__route__:custom-block"}, rh.lastRuleTags())

	rh.chainTestHarness.mu.Lock()
	rh.chainTestHarness.events = nil
	rh.chainTestHarness.mu.Unlock()
	rh.clearEvents()

	var eventsOrder []string
	var orderMu sync.Mutex
	origRunner := rh.cliRunner()
	exec.routingRunner = func(ctx context.Context, binaryPath string, args []string, stdin []byte) ([]byte, error) {
		out, err := origRunner(ctx, binaryPath, args, stdin)
		if err == nil && len(args) >= 2 && args[1] == "adrules" && !slices.Contains(args, "-append") {
			orderMu.Lock()
			eventsOrder = append(eventsOrder, "replace:"+strings.Join(rh.lastRuleTags(), ","))
			orderMu.Unlock()
		}
		return out, err
	}
	// Wrap AddInbound observation via checking live rule tags at gRPC AddInbound time.
	require.NoError(t, exec.FastAddInbound("late-chain", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"uuid":         "33333333-3333-4333-8333-333333333333",
	}))

	// Verify chain rule is pinned strictly ABOVE __route__:custom-block.
	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:late-chain",
		"__route__:custom-block",
	}, rh.lastRuleTags())
	orderMu.Lock()
	require.NotEmpty(t, eventsOrder)
	assert.Equal(t, "replace:__api__,__chain_rule__:late-chain,__route__:custom-block", eventsOrder[0])
	orderMu.Unlock()

	// Verify ReplaceRules ran BEFORE grpc:AddInbound by testing FastAddInbound Path A too,
	// checking with a hook that fails AddInbound and verifies rules roll back cleanly!
	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "exit-a",
		URI: testOutboundVLESSURI1,
	}))
	rh.chainTestHarness.mu.Lock()
	rh.chainTestHarness.failAddInbErr = errors.New("boom add inbound")
	rh.chainTestHarness.mu.Unlock()

	err = exec.FastAddInbound("fail-chain", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"outbound_tag": "exit-a",
		"uuid":         "44444444-4444-4444-8444-444444444444",
	})
	require.Error(t, err)
	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:late-chain",
		"__route__:custom-block",
	}, rh.lastRuleTags())

	rh.chainTestHarness.mu.Lock()
	rh.chainTestHarness.failAddInbErr = nil
	rh.chainTestHarness.mu.Unlock()
}

func TestExecutor_RoutingRules_AutoRouteOnlySniffing(t *testing.T) {
	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	// d-tls uses self-signed TLS (creates tempCertFiles).
	rh.addDirectInbound(t, exec, "d-tls", map[string]any{
		"security":    "tls",
		"self_signed": true,
		"server_name": "sniff.example.com",
	})
	// d-user already has sniffing enabled explicitly.
	rh.addDirectInbound(t, exec, "d-user", map[string]any{
		"sniffing_enabled":       true,
		"sniffing_dest_override": []string{"tls"},
		"sniffing_route_only":    false,
	})
	// chain-in must never be touched by auto-sniffing.
	require.NoError(t, exec.FastAddInbound("chain-in", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"uuid":         "55555555-5555-4555-8555-555555555555",
	}))

	dTLSInb := mustXrayInbound(t, exec, "d-tls")
	require.Len(t, dTLSInb.tempCertFiles, 2)
	origCerts := slices.Clone(dTLSInb.tempCertFiles)
	origTLSRec, err := rh.storeMgr.InboundStore().Get("d-tls")
	require.NoError(t, err)
	require.NotNil(t, origTLSRec)
	origTLSDBJSON := string(origTLSRec.NativeJSON)

	// Initially no sniffing on d-tls; user sniffing on d-user.
	sn := rh.getInboundSniffing(t, "d-tls")
	assert.False(t, sn.GetEnabled())
	userSn := rh.getInboundSniffing(t, "d-user")
	assert.True(t, userSn.GetEnabled())
	assert.False(t, userSn.GetRouteOnly())

	// Enable domain routing rule -> autoSniffActive false -> true.
	_, err = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:          "dom-1",
		Priority:     10,
		Enabled:      true,
		OutboundTag:  "direct",
		DomainSuffix: []string{"example.com"},
	})
	require.NoError(t, err)
	assert.True(t, exec.autoSniffActive)

	// d-tls gets route-only sniffing while tempCertFiles stay intact and exist on disk.
	sn = rh.getInboundSniffing(t, "d-tls")
	assert.True(t, sn.GetEnabled())
	assert.True(t, sn.GetRouteOnly())
	assert.Equal(t, []string{"http", "tls", "quic"}, sn.GetDestinationOverride())
	assert.Equal(t, origCerts, dTLSInb.tempCertFiles)
	for _, f := range origCerts {
		_, statErr := os.Stat(f)
		assert.NoError(t, statErr, "temp cert file %s must still exist", f)
	}
	assert.True(t, dTLSInb.autoSniffInjected.Load())

	// Persisted DB native_json MUST NOT be mutated!
	afterTLSRec, err := rh.storeMgr.InboundStore().Get("d-tls")
	require.NoError(t, err)
	assert.Equal(t, origTLSDBJSON, string(afterTLSRec.NativeJSON))

	// d-user keeps its original user-configured sniffing untouched.
	userSn = rh.getInboundSniffing(t, "d-user")
	assert.True(t, userSn.GetEnabled())
	assert.False(t, userSn.GetRouteOnly())
	assert.Equal(t, []string{"tls"}, userSn.GetDestinationOverride())
	assert.False(t, mustXrayInbound(t, exec, "d-user").autoSniffInjected.Load())

	// chain-in untouched.
	chainSn := rh.getInboundSniffing(t, "chain-in")
	assert.False(t, chainSn.GetEnabled())

	// Adding a new direct inbound while autoSniffActive == true injects sniffing in runtime only.
	rh.addDirectInbound(t, exec, "d-new", nil)
	newSn := rh.getInboundSniffing(t, "d-new")
	assert.True(t, newSn.GetEnabled())
	assert.True(t, newSn.GetRouteOnly())
	newRec, err := rh.storeMgr.InboundStore().Get("d-new")
	require.NoError(t, err)
	var newDBMap map[string]any
	require.NoError(t, json.Unmarshal(newRec.NativeJSON, &newDBMap))
	_, hasDBSniff := newDBMap["sniffing"]
	assert.False(t, hasDBSniff, "persisted native_json of d-new must not contain auto-injected sniffing")

	// Disable/remove domain routing rule -> autoSniffActive true -> false.
	require.NoError(t, exec.RemoveRoutingRule(ctx, "dom-1"))
	assert.False(t, exec.autoSniffActive)

	assert.False(t, rh.getInboundSniffing(t, "d-tls").GetEnabled())
	assert.False(t, dTLSInb.autoSniffInjected.Load())
	assert.False(t, rh.getInboundSniffing(t, "d-new").GetEnabled())
	assert.False(t, mustXrayInbound(t, exec, "d-new").autoSniffInjected.Load())
	// d-user sniffing remains untouched!
	userSn = rh.getInboundSniffing(t, "d-user")
	assert.True(t, userSn.GetEnabled())
	assert.False(t, userSn.GetRouteOnly())
	assert.Equal(t, []string{"tls"}, userSn.GetDestinationOverride())
	// tempCertFiles still intact on disk!
	for _, f := range origCerts {
		_, statErr := os.Stat(f)
		assert.NoError(t, statErr)
	}
}

func TestExecutor_RoutingRules_RemoteURLCacheRestoreAndRefresh(t *testing.T) {
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restoreSSRF)

	var body atomic.Value
	body.Store("DOMAIN-SUFFIX,alpha.example\nIP-CIDR,203.0.113.0/24\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body.Load().(string))
	}))
	defer srv.Close()

	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	rh.addDirectInbound(t, exec, "d-remote", nil)
	require.NoError(t, exec.FastAddInbound("ch-remote", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"chain_uri":    testChainVLESSURI,
		"uuid":         "66666666-6666-4666-8666-666666666666",
	}))

	// Add remote rule (fetch & cache).
	added, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "remote-r",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "direct",
		RemoteURL:   srv.URL + "/rules.list",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, added.RemoteHash)
	assert.Equal(t, 2, added.RemoteEntryCount)
	assert.Empty(t, added.RemoteLastError)
	assert.True(t, exec.autoSniffActive)

	// Refresh unchanged -> (false, nil).
	changed, err := exec.RefreshRemoteRoutingRules(ctx, "remote-r")
	require.NoError(t, err)
	assert.False(t, changed)

	// Update remote content -> Refresh returns (true, nil) and updates hash & entry count.
	body.Store("DOMAIN-SUFFIX,alpha.example\nDOMAIN-SUFFIX,beta.example\nIP-CIDR,203.0.113.0/24\n")
	changed, err = exec.RefreshRemoteRoutingRules(ctx, "remote-r")
	require.NoError(t, err)
	assert.True(t, changed)
	refreshed, ok := exec.GetRoutingRule("remote-r")
	require.True(t, ok)
	assert.NotEqual(t, added.RemoteHash, refreshed.RemoteHash)
	assert.Equal(t, 3, refreshed.RemoteEntryCount)
	assert.Empty(t, refreshed.RemoteLastError)

	// Stop remote server -> fresh Executor Restore falls back to local cache with WARN & RemoteLastError.
	srv.Close()
	exec2 := rh.newRunningExecutor(t)
	// Simulate fresh Xray restart by clearing mock gRPC inbounds before Restore.
	rh.chainTestHarness.mu.Lock()
	rh.chainTestHarness.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	rh.chainTestHarness.mu.Unlock()

	require.NoError(t, exec2.Restore(ctx))
	got2, ok := exec2.GetRoutingRule("remote-r")
	require.True(t, ok)
	assert.Equal(t, refreshed.RemoteHash, got2.RemoteHash)
	assert.Equal(t, 3, got2.RemoteEntryCount)
	assert.NotEmpty(t, got2.RemoteLastError)
	assert.True(t, exec2.autoSniffActive)
	assert.Equal(t, []string{
		"__api__",
		"__chain_rule__:ch-remote",
		"__route__:remote-r:domain",
		"__route__:remote-r:ip",
	}, rh.lastRuleTags())
	// Freshly restored direct inbound gets sniffing without mutating DB native_json.
	assert.True(t, rh.getInboundSniffing(t, "d-remote").GetRouteOnly())
	dRec, err := rh.storeMgr.InboundStore().Get("d-remote")
	require.NoError(t, err)
	var dMap map[string]any
	require.NoError(t, json.Unmarshal(dRec.NativeJSON, &dMap))
	_, hasDBSniff := dMap["sniffing"]
	assert.False(t, hasDBSniff)

	// Clear cache dir -> Restore skips rule in memory without deleting DB record.
	require.NoError(t, os.RemoveAll(rh.storeMgr.RoutingCacheDir()))
	exec3 := rh.newRunningExecutor(t)
	err = exec3.Restore(ctx)
	require.Error(t, err)
	_, ok = exec3.GetRoutingRule("remote-r")
	assert.False(t, ok)
	recStillInDB, getErr := rh.storeMgr.RoutingRuleStore().Get(string(contracts.ContainerXray), "remote-r")
	require.NoError(t, getErr)
	require.NotNil(t, recStillInDB, "failed remote restore must not delete rule from DB")
	_ = store.RoutingRuleRecord{}
}

func TestExecutor_RoutingRules_ConcurrentRace(t *testing.T) {
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restoreSSRF)

	var version atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := version.Load()
		_, _ = fmt.Fprintf(w, "DOMAIN-SUFFIX,v%d.example\n", v)
	}))
	defer srv.Close()

	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	_, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "shared-remote",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "direct",
		RemoteURL:   srv.URL + "/list.txt",
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tag := fmt.Sprintf("r-%d", id)
			for j := 0; j < 10; j++ {
				_, _ = exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag:         tag,
					Priority:    int32(100 + id),
					Enabled:     j%2 == 0,
					OutboundTag: "direct",
					Ports:       []string{fmt.Sprintf("%d", 1000+j)},
				})
				_, _ = exec.UpdateRoutingRule(ctx, contracts.RoutingRuleSpec{
					Tag:         tag,
					Priority:    int32(200 + id),
					Enabled:     j%2 == 1,
					OutboundTag: "block",
					Ports:       []string{fmt.Sprintf("%d", 2000+j)},
				})
				_, _ = exec.GetRoutingRule(tag)
				_ = exec.ListRoutingRules()
				_ = exec.RemoveRoutingRule(ctx, tag)
			}
		}(i)
	}
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				version.Add(1)
				_, _ = exec.RefreshRemoteRoutingRules(ctx, "")
				_ = exec.ListRoutingRules()
			}
		}(i)
	}
	wg.Wait()

	got, ok := exec.GetRoutingRule("shared-remote")
	require.True(t, ok)
	assert.Equal(t, "shared-remote", got.Tag)
}

func TestExecutor_RoutingRules_RestoreFailClosedOnSyncFailure(t *testing.T) {
	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	require.NoError(t, exec.AddOutbound(ctx, contracts.OutboundSpec{
		Tag: "hk-exit",
		URI: testOutboundVLESSURI1,
	}))
	rh.addDirectInbound(t, exec, "direct-in", nil)
	require.NoError(t, exec.FastAddInbound("bound-chain", map[string]any{
		"protocol":     "vless",
		"security":     "none",
		"inbound_type": "chain",
		"outbound_tag": "hk-exit",
		"uuid":         "77777777-7777-4777-8777-777777777777",
	}))
	_, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "custom-r",
		Priority:    10,
		Enabled:     true,
		OutboundTag: "direct",
		Ports:       []string{"443"},
	})
	require.NoError(t, err)

	// Simulate fresh Xray restart with failing ReplaceRules (adrules without -append).
	exec2 := rh.newRunningExecutor(t)
	rh.chainTestHarness.mu.Lock()
	rh.chainTestHarness.grpcInbounds = make(map[string]*proxyman.InboundHandlerConfig)
	rh.chainTestHarness.mu.Unlock()
	rh.mu.Lock()
	rh.failCLI = func(subcmd string, args []string, stdin []byte) error {
		if subcmd == "adrules" && !slices.Contains(args, "-append") {
			return errors.New("boom replace rules")
		}
		return nil
	}
	rh.mu.Unlock()

	err = exec2.Restore(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "routing rules not synced (fail-closed)")

	// Bound chain inbound MUST NOT be added live when routing rule sync failed.
	rh.chainTestHarness.mu.Lock()
	_, chainLive := rh.chainTestHarness.grpcInbounds["bound-chain"]
	_, directLive := rh.chainTestHarness.grpcInbounds["direct-in"]
	rh.chainTestHarness.mu.Unlock()
	assert.False(t, chainLive, "bound chain inbound must stay offline when ReplaceRules fails")
	assert.True(t, directLive, "direct inbound should still restore")
	assertNoInbound(t, exec2, "bound-chain")
}

func TestExecutor_RoutingRules_RefreshDisabledRuleSkipsReload(t *testing.T) {
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	t.Cleanup(restoreSSRF)

	var body atomic.Value
	body.Store("DOMAIN-SUFFIX,old.example\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body.Load().(string))
	}))
	defer srv.Close()

	rh := newRoutingTestHarness(t)
	exec := rh.newRunningExecutor(t)
	ctx := context.Background()

	added, err := exec.AddRoutingRule(ctx, contracts.RoutingRuleSpec{
		Tag:         "disabled-remote",
		Priority:    10,
		Enabled:     false,
		OutboundTag: "direct",
		RemoteURL:   srv.URL + "/list.txt",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, added.RemoteHash)

	rh.mu.Lock()
	replaceBefore := len(rh.replaceCalls)
	rh.mu.Unlock()

	body.Store("DOMAIN-SUFFIX,new.example\nDOMAIN-SUFFIX,extra.example\n")
	changed, err := exec.RefreshRemoteRoutingRules(ctx, "disabled-remote")
	require.NoError(t, err)
	assert.True(t, changed, "hash change on disabled rule must still report changed=true")

	updated, ok := exec.GetRoutingRule("disabled-remote")
	require.True(t, ok)
	assert.NotEqual(t, added.RemoteHash, updated.RemoteHash)
	assert.Equal(t, 2, updated.RemoteEntryCount)

	rh.mu.Lock()
	replaceAfter := len(rh.replaceCalls)
	rh.mu.Unlock()
	assert.Equal(t, replaceBefore, replaceAfter, "refreshing only a disabled rule must not reload Xray rules")
}

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/go-prompt"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func TestCLI_ChainAndIsolationCommands(t *testing.T) {
	var capturedBody map[string]any
	var capturedMethod, capturedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedBody = nil
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	prevCfg := *globalConfig
	globalConfig.Host = srv.URL
	globalConfig.Token = "cli-token"
	globalConfig.Username = ""
	globalConfig.Password = ""
	t.Cleanup(func() { *globalConfig = prevCfg })

	// 1. parseCSVStrings
	if got := parseCSVStrings(" vip , hk, "); !reflect.DeepEqual(got, []string{"vip", "hk"}) {
		t.Fatalf("parseCSVStrings=%v, want [vip hk]", got)
	}
	if got := parseCSVStrings("  "); got != nil {
		t.Fatalf("parseCSVStrings blank=%v, want nil", got)
	}

	// 2. setInboundGroups clears with empty string and parses CSV groups
	if err := setInboundGroups("node-a", "mihomo", "hy2", ""); err != nil {
		t.Fatalf("setInboundGroups clear: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedPath != "/api/inbounds/groups" || !reflect.DeepEqual(capturedBody["groups"], []any{}) {
		t.Fatalf("unexpected setInboundGroups clear request: %s %s %+v", capturedMethod, capturedPath, capturedBody)
	}
	if err := setInboundGroups("node-a", "mihomo", "hy2", "vip,hk"); err != nil {
		t.Fatalf("setInboundGroups non-empty: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedPath != "/api/inbounds/groups" || !reflect.DeepEqual(capturedBody["groups"], []any{"vip", "hk"}) {
		t.Fatalf("unexpected setInboundGroups non-empty request: %s %s %+v", capturedMethod, capturedPath, capturedBody)
	}

	// 3. updateUser group handling (and no inbound_tags field)
	if err := updateUser("", "alice", "", 0, 0, "", 0, 0, 0, 0, 0, ""); err != nil {
		t.Fatalf("updateUser unchanged: %v", err)
	}
	if capturedBody["group"] != "" {
		t.Fatalf("expected empty group string when omitted, got %+v", capturedBody)
	}
	if _, hasLegacy := capturedBody["inbound_tags"]; hasLegacy {
		t.Fatalf("unexpected legacy inbound_tags in updateUser payload: %+v", capturedBody)
	}

	if err := updateUser("", "alice", "", 0, 0, "", 0, 0, 0, 0, 0, "vip"); err != nil {
		t.Fatalf("updateUser set group: %v", err)
	}
	if capturedBody["group"] != "vip" {
		t.Fatalf("expected group=vip, got %+v", capturedBody)
	}
	if _, hasLegacy := capturedBody["inbound_tags"]; hasLegacy {
		t.Fatalf("unexpected legacy inbound_tags in updateUser payload: %+v", capturedBody)
	}
}

func TestCLI_ChainRelayCommandsAndSuggests(t *testing.T) {
	var reqCount int
	var capturedMethod, capturedPath string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/node":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
			return
		case "/api/user", "/api/inbounds":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
		}
		reqCount++
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedBody = nil
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	prevCfg := *globalConfig
	globalConfig.Host = srv.URL
	globalConfig.Token = "cli-token"
	globalConfig.Username = ""
	globalConfig.Password = ""
	t.Cleanup(func() { *globalConfig = prevCfg })

	// 1. fastAddInbound with -chain_node/-chain_container/-chain_inbound/-chain_host_override
	// leaves tag empty (server assigns chain-<proto>-<6hex>) and sends chain_target.
	if err := fastAddInbound(
		"entry-a", "", "vless", "tcp", "", "xray", "reality",
		"", "", "", false, 14443,
		false, false, false,
		"", "", "", "", "", "", false,
		"", "", "", "", "", false,
		"", "", false, "", false,
		"", 0, 0, 0,
		"", "", "", "vip", "via exit-b",
		"exit-b", "snell", "snell-direct", "relay.example.com",
		"", "", "",
	); err != nil {
		t.Fatalf("fastAddInbound with chain_target: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedPath != "/api/inbound/fast" {
		t.Fatalf("unexpected request: %s %s", capturedMethod, capturedPath)
	}
	if capturedBody["tag"] != "" {
		t.Fatalf("expected empty tag when chain_target is used without explicit -tag, got %v", capturedBody["tag"])
	}
	wantTarget := map[string]any{
		"node":          "exit-b",
		"container":     "snell",
		"inbound":       "snell-direct",
		"host_override": "relay.example.com",
	}
	if !reflect.DeepEqual(capturedBody["chain_target"], wantTarget) {
		t.Fatalf("unexpected chain_target: %+v, want %+v", capturedBody["chain_target"], wantTarget)
	}

	// 1b. fastAddInbound with -outbound_tag sends outbound_tag and leaves tag empty (server assigns).
	if err := fastAddInbound(
		"entry-a", "", "vless", "tcp", "", "xray", "reality",
		"", "", "", false, 14444,
		false, false, false,
		"", "", "", "", "", "", false,
		"", "", "", "", "", false,
		"", "", false, "", false,
		"", 0, 0, 0,
		"", "", "hk-shared", "vip", "via shared",
		"", "", "", "",
		"", "", "",
	); err != nil {
		t.Fatalf("fastAddInbound with outbound_tag: %v", err)
	}
	if capturedBody["outbound_tag"] != "hk-shared" || capturedBody["tag"] != "" {
		t.Fatalf("unexpected outbound_tag request body: %+v", capturedBody)
	}

	// 2. Reject mixing -chain_uri / -outbound_tag / -chain_node before making any HTTP call.
	beforeCount := reqCount
	err := fastAddInbound(
		"entry-a", "", "vless", "tcp", "", "xray", "reality",
		"", "", "", false, 14443,
		false, false, false,
		"", "", "", "", "", "", false,
		"", "", "", "", "", false,
		"", "", false, "", false,
		"", 0, 0, 0,
		"chain", "socks5://1.2.3.4:1080", "", "", "",
		"exit-b", "snell", "snell-direct", "",
		"", "", "",
	)
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error when mixing chain_uri and chain_target flags, got %v", err)
	}
	err = fastAddInbound(
		"entry-a", "", "vless", "tcp", "", "xray", "reality",
		"", "", "", false, 14443,
		false, false, false,
		"", "", "", "", "", "", false,
		"", "", "", "", "", false,
		"", "", false, "", false,
		"", 0, 0, 0,
		"chain", "socks5://1.2.3.4:1080", "hk-shared", "", "",
		"", "", "", "",
		"", "", "",
	)
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error when mixing chain_uri and outbound_tag flags, got %v", err)
	}
	err = fastAddInbound(
		"entry-a", "", "vless", "tcp", "", "xray", "reality",
		"", "", "", false, 14443,
		false, false, false,
		"", "", "", "", "", "", false,
		"", "", "", "", "", false,
		"", "", false, "", false,
		"", 0, 0, 0,
		"", "", "hk-shared", "", "",
		"exit-b", "snell", "snell-direct", "",
		"", "", "",
	)
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error when mixing outbound_tag and chain_target flags, got %v", err)
	}
	if reqCount != beforeCount {
		t.Fatalf("expected client-side rejection without HTTP request, got reqCount %d -> %d", beforeCount, reqCount)
	}

	// 3. InitPromptAndRegister validates suggest-to-param arity for FastAddInbound & DeleteInboundByName,
	// and DeleteInboundByName -force=true -delete_outbound=true sends both flags.
	// Use a temp cwd so go-prompt does not leave .prompt.history in the repository.
	t.Chdir(t.TempDir())
	p := InitPromptAndRegister()
	_ = p

	var callbackErr error
	delH := prompt.NewHandlerInfo("DeleteInboundByName", deleteInboundByName,
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			containerSuggest,
			tagSuggest,
			forceSuggest,
			deleteOutboundSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
		prompt.WithCallback(func(res []reflect.Value) {
			if len(res) > 0 && !res[0].IsNil() {
				callbackErr = res[0].Interface().(error)
			} else {
				callbackErr = nil
			}
		}),
	)
	if err := delH.CheckAndInitHandler(); err != nil {
		t.Fatalf("DeleteInboundByName CheckAndInitHandler: %v", err)
	}
	if err := delH.Run("DeleteInboundByName -target exit-b -container snell -tag snell-direct -force=true -delete_outbound=true"); err != nil {
		t.Fatalf("DeleteInboundByName Run failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("unexpected DeleteInboundByName callback err: %v", callbackErr)
	}
	if capturedMethod != http.MethodDelete || capturedPath != "/api/inbounds" || capturedBody["force"] != true || capturedBody["delete_outbound"] != true || capturedBody["name"] != "snell-direct" {
		t.Fatalf("unexpected DeleteInboundByName -force=true -delete_outbound=true request: %s %s %+v", capturedMethod, capturedPath, capturedBody)
	}

	// 4. GetSuggest autocomplete for -chain_node, -chain_container, and -chain_inbound.
	nodeMutex.Lock()
	prevNodes := localNodeList
	localNodeList = map[string]*cluster.Node{
		"exit-node": {Node: &proto.Node{Name: "exit-node"}},
		"other":     {Node: &proto.Node{Name: "other"}},
	}
	nodeMutex.Unlock()
	t.Cleanup(func() {
		nodeMutex.Lock()
		localNodeList = prevNodes
		nodeMutex.Unlock()
	})

	inboundMutex.Lock()
	prevInbounds := localInboundList
	localInboundList = map[string][]*proto.InboundInfo{
		"exit-node": {
			{Name: "hysteria-default", Container: "hysteria"},
			{Name: "vless-reality", Container: "xray"},
		},
	}
	inboundMutex.Unlock()
	t.Cleanup(func() {
		inboundMutex.Lock()
		localInboundList = prevInbounds
		inboundMutex.Unlock()
	})

	fastH := prompt.NewHandlerInfo("FastAddInbound", fastAddInbound,
		prompt.WithSuggests(fastAddInboundSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)
	if err := fastH.CheckAndInitHandler(); err != nil {
		t.Fatalf("FastAddInbound CheckAndInitHandler: %v", err)
	}
	if sugs, err := GetSuggest(fastH, "FastAddInbound -chain_node ex"); err != nil || len(sugs) != 1 || sugs[0].Text != "exit-node" {
		t.Fatalf("expected exit-node suggestion for -chain_node, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(fastH, "FastAddInbound -chain_container hy"); err != nil || len(sugs) != 1 || sugs[0].Text != "hysteria" {
		t.Fatalf("expected hysteria suggestion for -chain_container, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(fastH, "FastAddInbound -chain_container sin"); err != nil || len(sugs) != 1 || sugs[0].Text != "singbox" {
		t.Fatalf("expected singbox suggestion for -chain_container, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(fastH, "FastAddInbound -container sin"); err != nil || len(sugs) != 1 || sugs[0].Text != "singbox" {
		t.Fatalf("expected singbox suggestion for -container, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(fastH, "FastAddInbound -chain_node exit-node -chain_container hysteria -chain_inbound hy"); err != nil || len(sugs) != 1 || sugs[0].Text != "hysteria-default" {
		t.Fatalf("expected hysteria-default suggestion for -chain_inbound, got %+v, err=%v", sugs, err)
	}
}

package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/go-prompt"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func TestCLI_ListRoutingRules(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values
	respBody := `{"nodes":{"node1":[{"tag":"r1","container":"xray","priority":100,"enabled":true,"outbound_tag":"ob-hk","inbounds":["in-1"],"network":"tcp","remote_url":"https://example.com/list.txt","remote_entry_count":10,"remark":"hk"}]},"failed":{"node2":"timeout"}}`

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	})

	if err := listRoutingRules("", ""); err != nil {
		t.Fatalf("listRoutingRules default: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/routing/rules" {
		t.Fatalf("unexpected request: %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Has("container") {
		t.Fatalf("unexpected default query params: %v", capturedQuery)
	}

	if err := listRoutingRules("node1", "xray"); err != nil {
		t.Fatalf("listRoutingRules filtered: %v", err)
	}
	if capturedQuery.Get("target") != "node1" || capturedQuery.Get("container") != "xray" {
		t.Fatalf("unexpected filtered query params: %v", capturedQuery)
	}

	respBody = `raw-fallback`
	if err := listRoutingRules("all", ""); err != nil {
		t.Fatalf("listRoutingRules raw fallback: %v", err)
	}

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("no available node"))
	})
	if err := listRoutingRules("all", ""); err == nil || !strings.Contains(err.Error(), "HTTP 502: no available node") {
		t.Fatalf("expected HTTP 502 error, got %v", err)
	}
}

func TestCLI_AddUpdateDeleteRefreshRoutingRules(t *testing.T) {
	var hits int
	var capturedMethod, capturedEscapedPath string
	var capturedBody map[string]any

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		capturedMethod = r.Method
		capturedEscapedPath = r.URL.EscapedPath()
		capturedBody = nil
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	})

	// Client-side validation rejects invalid inputs without making HTTP calls.
	if err := addRoutingRule("node1", "", "r1", "direct", 100, "", "", "a.com", "", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("missing container: %v", err)
	}
	if err := addRoutingRule("node1", "xray", " ", "direct", 100, "", "", "a.com", "", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("missing tag: %v", err)
	}
	if err := addRoutingRule("node1", "xray", "r1", "", 100, "", "", "a.com", "", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "outbound_tag is required") {
		t.Fatalf("missing outbound_tag: %v", err)
	}
	if err := addRoutingRule("node1", "xray", "r1", "direct", 100, "maybe", "", "a.com", "", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "invalid enabled value") {
		t.Fatalf("bad enabled: %v", err)
	}
	if err := deleteRoutingRule("node1", "", "r1"); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("delete missing container: %v", err)
	}
	if err := deleteRoutingRule("node1", "xray", ""); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("delete missing tag: %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on invalid inputs, got %d", hits)
	}

	// AddRoutingRule with default enabled=true and priority=0 preserved.
	if err := addRoutingRule("node1", "xray", "r1", "ob-hk", 0, "", "in-1", "a.com", "b.com", "kw", "1.2.3.0/24", "443,8000-8080", "tcp", "https://example.com/list.txt", "memo"); err != nil {
		t.Fatalf("addRoutingRule: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/routing/rules" {
		t.Fatalf("unexpected AddRoutingRule request: %s %s", capturedMethod, capturedEscapedPath)
	}
	wantAdd := map[string]any{
		"target":         "node1",
		"container":      "xray",
		"tag":            "r1",
		"outbound_tag":   "ob-hk",
		"priority":       float64(0),
		"enabled":        true,
		"inbounds":       []any{"in-1"},
		"domain":         []any{"a.com"},
		"domain_suffix":  []any{"b.com"},
		"domain_keyword": []any{"kw"},
		"ip_cidr":        []any{"1.2.3.0/24"},
		"ports":          []any{"443", "8000-8080"},
		"network":        "tcp",
		"remote_url":     "https://example.com/list.txt",
		"remark":         "memo",
	}
	if !reflect.DeepEqual(capturedBody, wantAdd) {
		t.Fatalf("unexpected AddRoutingRule body: %+v, want %+v", capturedBody, wantAdd)
	}

	// UpdateRoutingRule with enabled=false and escaped path tag.
	if err := updateRoutingRule("node1", "mihomo", "r/1 2", "block", 50, "false", "", "x.com", "", "", "", "", "", "", ""); err != nil {
		t.Fatalf("updateRoutingRule: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/routing/rules/r%2F1%202" {
		t.Fatalf("unexpected UpdateRoutingRule request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedBody["enabled"] != false || capturedBody["priority"] != float64(50) || capturedBody["outbound_tag"] != "block" {
		t.Fatalf("unexpected UpdateRoutingRule body: %+v", capturedBody)
	}

	// DeleteRoutingRule escapes path tag.
	if err := deleteRoutingRule("node1", "xray", "r/1 2"); err != nil {
		t.Fatalf("deleteRoutingRule: %v", err)
	}
	if capturedMethod != http.MethodDelete || capturedEscapedPath != "/api/routing/rules/r%2F1%202" {
		t.Fatalf("unexpected DeleteRoutingRule request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"target": "node1", "container": "xray"}) {
		t.Fatalf("unexpected DeleteRoutingRule body: %+v", capturedBody)
	}

	// RefreshRoutingRules sends optional target/container/tag.
	if err := refreshRoutingRules("node1", "xray", "r1"); err != nil {
		t.Fatalf("refreshRoutingRules: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/routing/rules/refresh" {
		t.Fatalf("unexpected RefreshRoutingRules request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"target": "node1", "container": "xray", "tag": "r1"}) {
		t.Fatalf("unexpected RefreshRoutingRules body: %+v", capturedBody)
	}
}

func TestCLI_InitPromptAndRegister_RoutingCommandsAndSuggests(t *testing.T) {
	t.Chdir(t.TempDir())

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		switch r.URL.Path {
		case "/api/node":
			_, _ = w.Write([]byte(`[{"name":"node-a"}]`))
		case "/api/user", "/api/inbounds":
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
		}
	})

	p := InitPromptAndRegister()
	if p == nil {
		t.Fatal("InitPromptAndRegister returned nil")
	}
	handlersVal := reflect.ValueOf(p.PromptModel).Elem().FieldByName("handlerInfos")
	if !handlersVal.IsValid() {
		t.Fatal("missing handlerInfos field")
	}

	upsertFlags := []string{
		"target", "container", "tag", "outbound_tag", "priority", "enabled",
		"inbounds", "domain", "domain_suffix", "domain_keyword", "ip_cidr",
		"ports", "network", "remote_url", "remark",
	}
	for name, tc := range map[string]struct {
		fn    any
		flags []string
	}{
		"ListRoutingRules":    {listRoutingRules, []string{"target", "container"}},
		"AddRoutingRule":      {addRoutingRule, upsertFlags},
		"UpdateRoutingRule":   {updateRoutingRule, upsertFlags},
		"DeleteRoutingRule":   {deleteRoutingRule, []string{"target", "container", "tag"}},
		"RefreshRoutingRules": {refreshRoutingRules, []string{"target", "container", "tag"}},
	} {
		hv := handlersVal.MapIndex(reflect.ValueOf(name))
		if !hv.IsValid() {
			t.Fatalf("handler %q not registered", name)
		}
		if gotFn := hv.Elem().FieldByName("Handler"); !gotFn.IsValid() || gotFn.Elem().Pointer() != reflect.ValueOf(tc.fn).Pointer() {
			t.Fatalf("handler %q bound to unexpected function", name)
		}
		sugs := hv.Elem().FieldByName("Suggests")
		if sugs.Len() != len(tc.flags) {
			t.Fatalf("handler %q suggests len=%d, want %d", name, sugs.Len(), len(tc.flags))
		}
		for i, want := range tc.flags {
			if got := sugs.Index(i).FieldByName("Text").String(); got != want {
				t.Fatalf("handler %q suggest[%d]=%q, want %q", name, i, got, want)
			}
		}
	}

	// Verify -tag autocomplete excludes inbound tags on routing rule commands,
	// while -enabled suggests true/false.
	nodeMutex.Lock()
	prevNodes := localNodeList
	localNodeList = map[string]*cluster.Node{"node-a": {Node: &proto.Node{Name: "node-a"}}}
	nodeMutex.Unlock()
	t.Cleanup(func() {
		nodeMutex.Lock()
		localNodeList = prevNodes
		nodeMutex.Unlock()
	})
	inboundMutex.Lock()
	prevInbounds := localInboundList
	localInboundList = map[string][]*proto.InboundInfo{"node-a": {{Name: "vless-in", Container: "xray"}}}
	inboundMutex.Unlock()
	t.Cleanup(func() {
		inboundMutex.Lock()
		localInboundList = prevInbounds
		inboundMutex.Unlock()
	})

	addH := prompt.NewHandlerInfo("AddRoutingRule", addRoutingRule,
		prompt.WithSuggests(routingRuleUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
	)
	if err := addH.CheckAndInitHandler(); err != nil {
		t.Fatalf("AddRoutingRule CheckAndInitHandler: %v", err)
	}
	if sugs, err := GetSuggest(addH, "AddRoutingRule -tag vl"); err != nil || len(sugs) != 0 {
		t.Fatalf("expected no inbound tag suggestions for AddRoutingRule -tag, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddRoutingRule -enabled f"); err != nil || len(sugs) != 1 || sugs[0].Text != "false" {
		t.Fatalf("expected false suggestion for AddRoutingRule -enabled, got %+v, err=%v", sugs, err)
	}
	if isInputInboundName("-tag", "-", "RefreshRoutingRules") {
		t.Fatalf("RefreshRoutingRules -tag must not suggest inbound names")
	}
}

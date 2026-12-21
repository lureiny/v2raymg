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

func TestCLI_ListOutbounds(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values
	respBody := `{"nodes":{"node1":[{"tag":"ob-ext","container":"mihomo","protocol":"socks5","target":"1.2.3.4:1080","remark":"office","created_at":100,"updated_at":200},{"tag":"ob-relay","container":"xray","protocol":"vless","target":"exit.example.com:443","managed_by":"","chain_ref":{"exit_node_id":"id-2","exit_node_name":"exit-2","exit_container":"snell","exit_inbound_tag":"snell-default","relay_id":"relay-1"}}]},"failed":{"node2":"timeout"}}`

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	})

	if err := listOutbounds("", ""); err != nil {
		t.Fatalf("listOutbounds default: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/outbounds" {
		t.Fatalf("unexpected request: %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Has("container") {
		t.Fatalf("unexpected default query params: %v", capturedQuery)
	}

	if err := listOutbounds("node1", "mihomo"); err != nil {
		t.Fatalf("listOutbounds filtered: %v", err)
	}
	if capturedQuery.Get("target") != "node1" || capturedQuery.Get("container") != "mihomo" {
		t.Fatalf("unexpected filtered query params: %v", capturedQuery)
	}

	// ChainRef without ExitNodeName falls back to ExitNodeID cleanly.
	respBody = `{"nodes":{"node1":[{"tag":"ob-id","container":"singbox","protocol":"trojan","target":"2.3.4.5:443","managed_by":"chain_inbound","chain_ref":{"exit_node_id":"id-9","exit_container":"xray","exit_inbound_tag":"in-1","relay_id":"r-9"}}]},"failed":{}}`
	if err := listOutbounds("node1", "singbox"); err != nil {
		t.Fatalf("listOutbounds exit_node_id fallback: %v", err)
	}

	// Non-JSON / empty payload falls back cleanly.
	respBody = `raw-fallback`
	if err := listOutbounds("all", ""); err != nil {
		t.Fatalf("listOutbounds raw fallback: %v", err)
	}

	// HTTP error propagates cleanly.
	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("no available node"))
	})
	if err := listOutbounds("all", ""); err == nil || !strings.Contains(err.Error(), "HTTP 502: no available node") {
		t.Fatalf("expected HTTP 502 error, got %v", err)
	}
}

func TestCLI_AddUpdateDeleteOutbound(t *testing.T) {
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

	// 1. Validation failures reject client-side without any HTTP call.
	if err := addOutbound("node1", "", "ob1", "socks5://1.2.3.4:1080", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("addOutbound missing container: %v", err)
	}
	if err := addOutbound("node1", "xray", " ", "socks5://1.2.3.4:1080", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("addOutbound missing tag: %v", err)
	}
	if err := addOutbound("node1", "xray", "ob1", "socks5://user:secret@1.2.3.4:1080", "", "exit-b", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "mutually exclusive") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("addOutbound mutual exclusion (must not leak secret): %v", err)
	}
	if err := addOutbound("node1", "xray", "ob1", "", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "either uri or chain_target") {
		t.Fatalf("addOutbound missing uri and chain_target: %v", err)
	}
	if err := updateOutbound("node1", "mihomo", "ob1", "socks5://1.2.3.4:1080", "", "", "node-id-2", "", "", ""); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("updateOutbound mutual exclusion with chain_node_id: %v", err)
	}
	if err := deleteOutbound("node1", "", "ob1"); err == nil || !strings.Contains(err.Error(), "container is required") {
		t.Fatalf("deleteOutbound missing container: %v", err)
	}
	if err := deleteOutbound("node1", "xray", ""); err == nil || !strings.Contains(err.Error(), "tag is required") {
		t.Fatalf("deleteOutbound missing tag: %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on invalid inputs, got %d", hits)
	}

	// 2. AddOutbound with external URI.
	if err := addOutbound("node1", "mihomo", "ob-ext", "socks5://1.2.3.4:1080", "office", "", "", "", "", ""); err != nil {
		t.Fatalf("addOutbound uri: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/outbounds" {
		t.Fatalf("unexpected AddOutbound request: %s %s", capturedMethod, capturedEscapedPath)
	}
	wantAdd := map[string]any{
		"target":    "node1",
		"container": "mihomo",
		"tag":       "ob-ext",
		"uri":       "socks5://1.2.3.4:1080",
		"remark":    "office",
	}
	if !reflect.DeepEqual(capturedBody, wantAdd) {
		t.Fatalf("unexpected AddOutbound body: %+v, want %+v", capturedBody, wantAdd)
	}

	// 3. AddOutbound with chain_target (including chain_node_id and host_override).
	if err := addOutbound("entry1", "singbox", "ob-chain", "", "via-exit", "exit-a", "uuid-2", "snell", "snell-default", "relay.example.com"); err != nil {
		t.Fatalf("addOutbound chain_target: %v", err)
	}
	if capturedMethod != http.MethodPost || capturedEscapedPath != "/api/outbounds" {
		t.Fatalf("unexpected AddOutbound chain_target request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if _, hasURI := capturedBody["uri"]; hasURI {
		t.Fatalf("expected uri omitted when chain_target is set, got %+v", capturedBody)
	}
	wantChain := map[string]any{
		"node":          "exit-a",
		"node_id":       "uuid-2",
		"container":     "snell",
		"inbound":       "snell-default",
		"host_override": "relay.example.com",
	}
	if !reflect.DeepEqual(capturedBody["chain_target"], wantChain) {
		t.Fatalf("unexpected chain_target: %+v, want %+v", capturedBody["chain_target"], wantChain)
	}

	// 4. UpdateOutbound escapes :tag in path and sends chain_target or uri.
	if err := updateOutbound("node1", "xray", "ob/special 1", "socks5://5.6.7.8:1080", "updated", "", "", "", "", ""); err != nil {
		t.Fatalf("updateOutbound: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedEscapedPath != "/api/outbounds/ob%2Fspecial%201" {
		t.Fatalf("unexpected UpdateOutbound request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if capturedBody["container"] != "xray" || capturedBody["uri"] != "socks5://5.6.7.8:1080" || capturedBody["remark"] != "updated" {
		t.Fatalf("unexpected UpdateOutbound body: %+v", capturedBody)
	}

	// 5. DeleteOutbound escapes :tag in path and sends container/target.
	if err := deleteOutbound("node1", "xray", "ob/special 1"); err != nil {
		t.Fatalf("deleteOutbound: %v", err)
	}
	if capturedMethod != http.MethodDelete || capturedEscapedPath != "/api/outbounds/ob%2Fspecial%201" {
		t.Fatalf("unexpected DeleteOutbound request: %s %s", capturedMethod, capturedEscapedPath)
	}
	if !reflect.DeepEqual(capturedBody, map[string]any{"target": "node1", "container": "xray"}) {
		t.Fatalf("unexpected DeleteOutbound body: %+v", capturedBody)
	}

	// 6. Server HTTP error (409/404/400) propagates cleanly.
	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":409,"msg":"outbound already exists"}`))
	})
	if err := addOutbound("node1", "xray", "dup", "socks5://1.2.3.4:1080", "", "", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "HTTP 409") {
		t.Fatalf("expected HTTP 409 error, got %v", err)
	}
}

func TestCLI_InitPromptAndRegister_OutboundCommandsAndSuggests(t *testing.T) {
	t.Chdir(t.TempDir())

	var lastMethod, lastPath string
	var lastQuery url.Values
	var lastBody map[string]any

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.EscapedPath()
		lastQuery = r.URL.Query()
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.WriteHeader(http.StatusOK)
		switch r.URL.Path {
		case "/api/node":
			_, _ = w.Write([]byte(`[{"name":"exit-node"}]`))
		case "/api/user", "/api/inbounds":
			_, _ = w.Write([]byte(`{}`))
		case "/api/outbounds":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"nodes":{"exit-node":[]},"failed":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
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
		t.Fatal("missing handlerInfos field on PromptModel")
	}

	assertRegistered := func(name string, wantFn any, wantSuggests []string) {
		t.Helper()
		hv := handlersVal.MapIndex(reflect.ValueOf(name))
		if !hv.IsValid() {
			t.Fatalf("handler %q is not registered", name)
		}
		if gotFn := hv.Elem().FieldByName("Handler"); !gotFn.IsValid() || gotFn.Elem().Pointer() != reflect.ValueOf(wantFn).Pointer() {
			t.Fatalf("handler %q bound to unexpected function", name)
		}
		if gm := hv.Elem().FieldByName("GetSuggestMethod"); !gm.IsValid() || gm.IsNil() {
			t.Fatalf("handler %q missing GetSuggestMethod", name)
		}
		suggestsVal := hv.Elem().FieldByName("Suggests")
		if suggestsVal.Len() != len(wantSuggests) {
			t.Fatalf("handler %q suggests len=%d, want %d", name, suggestsVal.Len(), len(wantSuggests))
		}
		for i, wantText := range wantSuggests {
			if gotText := suggestsVal.Index(i).FieldByName("Text").String(); gotText != wantText {
				t.Fatalf("handler %q suggest[%d]=%q, want %q", name, i, gotText, wantText)
			}
		}
	}

	upsertFlags := []string{
		"target", "container", "tag", "uri", "remark",
		"chain_node", "chain_node_id", "chain_container", "chain_inbound", "chain_host_override",
	}
	assertRegistered("ListOutbounds", listOutbounds, []string{"target", "container"})
	assertRegistered("AddOutbound", addOutbound, upsertFlags)
	assertRegistered("UpdateOutbound", updateOutbound, upsertFlags)
	assertRegistered("DeleteOutbound", deleteOutbound, []string{"target", "container", "tag"})

	// Exercise go-prompt FlagSet parsing for all 4 commands.
	var callbackErr error
	cb := prompt.WithCallback(func(res []reflect.Value) {
		if len(res) > 0 && !res[0].IsNil() {
			callbackErr = res[0].Interface().(error)
		} else {
			callbackErr = nil
		}
	})

	listH := prompt.NewHandlerInfo("ListOutbounds", listOutbounds,
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
			getSuggestWithTemplate(containerSuggest, WihtDefault("")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
		cb,
	)
	if err := listH.CheckAndInitHandler(); err != nil {
		t.Fatalf("ListOutbounds CheckAndInitHandler: %v", err)
	}
	if err := listH.Run("ListOutbounds -target exit-node -container xray"); err != nil || callbackErr != nil {
		t.Fatalf("ListOutbounds Run failed: err=%v callbackErr=%v", err, callbackErr)
	}
	if lastMethod != http.MethodGet || lastPath != "/api/outbounds" || lastQuery.Get("target") != "exit-node" || lastQuery.Get("container") != "xray" {
		t.Fatalf("unexpected ListOutbounds request: %s %s %v", lastMethod, lastPath, lastQuery)
	}

	addH := prompt.NewHandlerInfo("AddOutbound", addOutbound,
		prompt.WithSuggests(outboundUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
		cb,
	)
	if err := addH.CheckAndInitHandler(); err != nil {
		t.Fatalf("AddOutbound CheckAndInitHandler: %v", err)
	}
	if err := addH.Run("AddOutbound -target entry -container mihomo -tag ob1 -uri socks5://1.2.3.4:1080 -remark home"); err != nil || callbackErr != nil {
		t.Fatalf("AddOutbound Run failed: err=%v callbackErr=%v", err, callbackErr)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/outbounds" || lastBody["tag"] != "ob1" || lastBody["container"] != "mihomo" {
		t.Fatalf("unexpected AddOutbound request: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	updH := prompt.NewHandlerInfo("UpdateOutbound", updateOutbound,
		prompt.WithSuggests(outboundUpsertSuggests),
		prompt.WithGetSuggestMethod(GetSuggest),
		cb,
	)
	if err := updH.CheckAndInitHandler(); err != nil {
		t.Fatalf("UpdateOutbound CheckAndInitHandler: %v", err)
	}
	if err := updH.Run("UpdateOutbound -target entry -container singbox -tag ob1 -chain_node exit-node -chain_node_id nid-1 -chain_container xray -chain_inbound vless-in -chain_host_override exit.example.com"); err != nil || callbackErr != nil {
		t.Fatalf("UpdateOutbound Run failed: err=%v callbackErr=%v", err, callbackErr)
	}
	if lastMethod != http.MethodPut || lastPath != "/api/outbounds/ob1" || lastBody["container"] != "singbox" {
		t.Fatalf("unexpected UpdateOutbound request: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	delH := prompt.NewHandlerInfo("DeleteOutbound", deleteOutbound,
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(containerSuggest, WihtDefault("")),
			getSuggestWithTemplate(tagSuggest, WihtDefault("")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
		cb,
	)
	if err := delH.CheckAndInitHandler(); err != nil {
		t.Fatalf("DeleteOutbound CheckAndInitHandler: %v", err)
	}
	if err := delH.Run("DeleteOutbound -target entry -container xray -tag ob1"); err != nil || callbackErr != nil {
		t.Fatalf("DeleteOutbound Run failed: err=%v callbackErr=%v", err, callbackErr)
	}
	if lastMethod != http.MethodDelete || lastPath != "/api/outbounds/ob1" || lastBody["container"] != "xray" {
		t.Fatalf("unexpected DeleteOutbound request: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	// Verify autocomplete: -tag on outbound commands must NOT suggest inbound tags,
	// while -chain_node / -chain_node_id / -chain_container / -chain_inbound DO autocomplete properly.
	nodeMutex.Lock()
	prevNodes := localNodeList
	localNodeList = map[string]*cluster.Node{
		"exit-node":  {Node: &proto.Node{Name: "exit-node", NodeId: "nid-exit"}},
		"other-node": {Node: &proto.Node{Name: "other-node", NodeId: "nid-other"}},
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
			{Name: "vless-in", Container: "xray"},
		},
		"other-node": {
			{Name: "vless-other", Container: "xray"},
		},
	}
	inboundMutex.Unlock()
	t.Cleanup(func() {
		inboundMutex.Lock()
		localInboundList = prevInbounds
		inboundMutex.Unlock()
	})

	if sugs, err := GetSuggest(addH, "AddOutbound -tag vl"); err != nil || len(sugs) != 0 {
		t.Fatalf("expected no inbound tag suggestions for AddOutbound -tag, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(delH, "DeleteOutbound -tag vl"); err != nil || len(sugs) != 0 {
		t.Fatalf("expected no inbound tag suggestions for DeleteOutbound -tag, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_node ex"); err != nil || len(sugs) != 1 || sugs[0].Text != "exit-node" {
		t.Fatalf("expected exit-node suggestion for AddOutbound -chain_node, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_container sin"); err != nil || len(sugs) != 1 || sugs[0].Text != "singbox" {
		t.Fatalf("expected singbox suggestion for AddOutbound -chain_container, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_node exit-node -chain_container xray -chain_inbound vl"); err != nil || len(sugs) != 1 || sugs[0].Text != "vless-in" {
		t.Fatalf("expected vless-in suggestion for AddOutbound -chain_inbound, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_node_id nid-exit -chain_container xray -chain_inbound vl"); err != nil || len(sugs) != 1 || sugs[0].Text != "vless-in" {
		t.Fatalf("expected vless-in suggestion for AddOutbound -chain_node_id, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_node other-node -chain_node_id nid-exit -chain_container xray -chain_inbound vl"); err != nil || len(sugs) != 1 || sugs[0].Text != "vless-in" {
		t.Fatalf("expected -chain_node_id to take precedence over -chain_node, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(addH, "AddOutbound -chain_node other-node -chain_node_id nid-missing -chain_container xray -chain_inbound vl"); err != nil || len(sugs) != 1 || sugs[0].Text != "vless-other" {
		t.Fatalf("expected fallback to -chain_node when -chain_node_id is unknown, got %+v, err=%v", sugs, err)
	}
}

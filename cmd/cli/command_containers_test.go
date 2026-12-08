package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/go-prompt"
)

func setupTestCLIHost(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	prevCfg := *globalConfig
	globalConfig.Host = srv.URL
	globalConfig.Token = "cli-test-token"
	globalConfig.Username = ""
	globalConfig.Password = ""
	t.Cleanup(func() { *globalConfig = prevCfg })

	ClearJWTCache()
	t.Cleanup(ClearJWTCache)
	return srv
}

func TestCLI_GetInbound(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"node1":"[]"}`))
	})

	if err := getInbound("node-1", "vless-1", ""); err != nil {
		t.Fatalf("getInbound without container: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/inbound" {
		t.Fatalf("unexpected request %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "node-1" || capturedQuery.Get("src_tag") != "vless-1" {
		t.Fatalf("unexpected query: %v", capturedQuery)
	}
	if capturedQuery.Has("container") {
		t.Fatalf("expected container omitted when empty, got %v", capturedQuery)
	}

	if err := getInbound("all", "", "mihomo"); err != nil {
		t.Fatalf("getInbound with container: %v", err)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Get("src_tag") != "" || capturedQuery.Get("container") != "mihomo" {
		t.Fatalf("unexpected query with container: %v", capturedQuery)
	}

	// Non-2xx returns error.
	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("failed"))
	})
	if err := getInbound("node-1", "tag", "xray"); err == nil || !strings.Contains(err.Error(), "HTTP 500: failed") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
}

func TestCLI_ListContainers(t *testing.T) {
	var capturedMethod, capturedPath string
	var capturedQuery url.Values
	respBody := `{"nodes":{"node1":["xray"]},"details":{"node1":[{"type":"xray","supports_chain":true,"enabled":true,"state":"running","version":"26.2.6","source":"config"}]},"failed":{"node2":"timeout"}}`

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	})

	if err := listContainers("", false); err != nil {
		t.Fatalf("listContainers default: %v", err)
	}
	if capturedMethod != http.MethodGet || capturedPath != "/api/containers" {
		t.Fatalf("unexpected request %s %s", capturedMethod, capturedPath)
	}
	if capturedQuery.Get("target") != "all" || capturedQuery.Get("include_disabled") != "false" {
		t.Fatalf("unexpected query params: %v", capturedQuery)
	}

	if err := listContainers("node1", true); err != nil {
		t.Fatalf("listContainers includeDisabled=true: %v", err)
	}
	if capturedQuery.Get("target") != "node1" || capturedQuery.Get("include_disabled") != "true" {
		t.Fatalf("unexpected query params: %v", capturedQuery)
	}

	// Legacy / minimal JSON without details falls back cleanly.
	respBody = `{"nodes":{"node1":["xray","snell"]},"failed":{}}`
	if err := listContainers("all", false); err != nil {
		t.Fatalf("listContainers nodes-only fallback: %v", err)
	}

	// Non-JSON / empty payload falls back cleanly.
	respBody = `raw-fallback`
	if err := listContainers("all", false); err != nil {
		t.Fatalf("listContainers raw fallback: %v", err)
	}

	// HTTP error returns error.
	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("no available node"))
	})
	if err := listContainers("all", false); err == nil || !strings.Contains(err.Error(), "HTTP 502: no available node") {
		t.Fatalf("expected HTTP 502 error, got %v", err)
	}
}

func TestCLI_SetContainerEnabled(t *testing.T) {
	var hits int
	var capturedMethod, capturedPath string
	var capturedBody map[string]any

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		capturedMethod = r.Method
		capturedPath = r.URL.EscapedPath()
		capturedBody = nil
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"nodes":{"node1":{"type":"mihomo","enabled":true}},"failed":{}}`))
	})

	// 1. Validation failures before making HTTP request.
	invalidCases := []struct {
		name      string
		container string
		enabled   string
		cfgJSON   string
		wantErr   string
	}{
		{name: "empty container", container: "", enabled: "true", wantErr: "container type is required"},
		{name: "blank container", container: "   ", enabled: "false", wantErr: "container type is required"},
		{name: "empty enabled", container: "xray", enabled: "", wantErr: "enabled is required"},
		{name: "blank enabled", container: "xray", enabled: "   ", wantErr: "enabled is required"},
		{name: "invalid bool", container: "xray", enabled: "maybe", wantErr: "invalid enabled value"},
		{name: "invalid json", container: "xray", enabled: "true", cfgJSON: "{bad", wantErr: "invalid config JSON"},
		{name: "json array", container: "xray", enabled: "true", cfgJSON: `[1,2]`, wantErr: "invalid config JSON"},
		{name: "json string", container: "xray", enabled: "true", cfgJSON: `"str"`, wantErr: "invalid config JSON"},
		{name: "json number", container: "xray", enabled: "true", cfgJSON: `123`, wantErr: "invalid config JSON"},
		{name: "json bool", container: "xray", enabled: "true", cfgJSON: `true`, wantErr: "invalid config JSON"},
		{name: "json null", container: "xray", enabled: "true", cfgJSON: `null`, wantErr: "JSON object"},
		{name: "config when disabled", container: "xray", enabled: "false", cfgJSON: `{"port":10001}`, wantErr: "only supported when enabled is true"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := setContainerEnabled("node1", tc.container, tc.enabled, tc.cfgJSON)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on invalid inputs, got %d", hits)
	}

	// 2. Bool parsing variants and valid JSON payloads.
	if err := setContainerEnabled("node-a", "mihomo", "TRUE", `{"log_level":"debug"}`); err != nil {
		t.Fatalf("setContainerEnabled TRUE with config: %v", err)
	}
	if capturedMethod != http.MethodPut || capturedPath != "/api/containers/mihomo" {
		t.Fatalf("unexpected request: %s %s", capturedMethod, capturedPath)
	}
	if capturedBody["target"] != "node-a" || capturedBody["enabled"] != true {
		t.Fatalf("unexpected body: %+v", capturedBody)
	}
	if !reflect.DeepEqual(capturedBody["config"], map[string]any{"log_level": "debug"}) {
		t.Fatalf("unexpected config: %+v", capturedBody["config"])
	}

	// 3. Disabled with empty "{}" JSON is allowed and omits "config".
	if err := setContainerEnabled("", "xray", "False", "{}"); err != nil {
		t.Fatalf("setContainerEnabled False with empty {}: %v", err)
	}
	if capturedPath != "/api/containers/xray" || capturedBody["enabled"] != false {
		t.Fatalf("unexpected disable request: %s %+v", capturedPath, capturedBody)
	}
	if _, ok := capturedBody["config"]; ok {
		t.Fatalf("expected empty {} config omitted, got %+v", capturedBody)
	}
	if _, ok := capturedBody["target"]; ok {
		t.Fatalf("expected empty target omitted, got %+v", capturedBody)
	}
}

func TestCLI_InitPromptAndRegister_ContainerCommands(t *testing.T) {
	t.Chdir(t.TempDir())

	var lastMethod, lastPath string
	var lastQuery url.Values
	var lastBody map[string]any

	setupTestCLIHost(t, func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.Query()
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.WriteHeader(http.StatusOK)
		switch r.URL.Path {
		case "/api/node":
			_, _ = w.Write([]byte(`[{"name":"node1"}]`))
		case "/api/user":
			_, _ = w.Write([]byte(`{}`))
		case "/api/inbounds":
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{"nodes":{"node1":["xray"]},"failed":{}}`))
		}
	})

	p := InitPromptAndRegister()
	if p == nil {
		t.Fatal("InitPromptAndRegister returned nil")
	}

	// Verify registered handlers and suggest definitions on PromptModel via reflect.
	handlersVal := reflect.ValueOf(p.PromptModel).Elem().FieldByName("handlerInfos")
	if !handlersVal.IsValid() {
		t.Fatal("missing handlerInfos field on PromptModel")
	}

	assertRegistered := func(name string, wantFn any, wantSuggests []string, wantDefaults []any) {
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
			sv := suggestsVal.Index(i)
			gotText := sv.FieldByName("Text").String()
			if gotText != wantText {
				t.Fatalf("handler %q suggest[%d]=%q, want %q", name, i, gotText, wantText)
			}
			gotDefault := sv.FieldByName("Default")
			switch want := wantDefaults[i].(type) {
			case string:
				if gotDefault.Elem().String() != want {
					t.Fatalf("handler %q suggest[%d] default=%q, want %q", name, i, gotDefault.Elem().String(), want)
				}
			case bool:
				if gotDefault.Elem().Bool() != want {
					t.Fatalf("handler %q suggest[%d] default=%v, want %v", name, i, gotDefault.Elem().Bool(), want)
				}
			}
		}
	}

	assertRegistered("GetInbound", getInbound, []string{"target", "src_tag", "container"}, []any{"", "", ""})
	assertRegistered("ListContainers", listContainers, []string{"target", "include_disabled"}, []any{"all", false})
	assertRegistered("SetContainerEnabled", setContainerEnabled, []string{"target", "container", "enabled", "config"}, []any{"", "", "", ""})

	// Test go-prompt FlagSet parsing and GetSuggest behavior for each command.
	getInbH := prompt.NewHandlerInfo("GetInbound", getInbound,
		prompt.WithSuggests([]prompt.Suggest{
			targetSuggest,
			srcTagSuggest,
			getSuggestWithTemplate(containerSuggest, WihtDefault("")),
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)
	if err := getInbH.CheckAndInitHandler(); err != nil {
		t.Fatalf("GetInbound CheckAndInitHandler: %v", err)
	}
	if err := getInbH.Run("GetInbound -target node1"); err != nil {
		t.Fatalf("GetInbound legacy flags failed: %v", err)
	}
	if lastMethod != http.MethodGet || lastPath != "/api/inbound" || lastQuery.Get("target") != "node1" || lastQuery.Has("container") {
		t.Fatalf("unexpected GetInbound without -container: %s %s %v", lastMethod, lastPath, lastQuery)
	}
	if err := getInbH.Run("GetInbound -target node1 -src_tag hy2 -container hysteria"); err != nil {
		t.Fatalf("GetInbound with -container failed: %v", err)
	}
	if lastQuery.Get("container") != "hysteria" || lastQuery.Get("src_tag") != "hy2" {
		t.Fatalf("unexpected GetInbound with -container: %v", lastQuery)
	}
	if sugs, err := GetSuggest(getInbH, "GetInbound -container mi"); err != nil || len(sugs) != 1 || sugs[0].Text != "mihomo" {
		t.Fatalf("unexpected GetSuggest for GetInbound -container: %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(getInbH, "GetInbound -container sin"); err != nil || len(sugs) != 1 || sugs[0].Text != "singbox" {
		t.Fatalf("unexpected singbox GetSuggest for GetInbound -container: %+v, err=%v", sugs, err)
	}

	listH := prompt.NewHandlerInfo("ListContainers", listContainers,
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("all")),
			includeDisabledSuggest,
		}),
		prompt.WithGetSuggestMethod(GetSuggest),
	)
	if err := listH.CheckAndInitHandler(); err != nil {
		t.Fatalf("ListContainers CheckAndInitHandler: %v", err)
	}
	if err := listH.Run("ListContainers -include_disabled=true"); err != nil {
		t.Fatalf("ListContainers Run failed: %v", err)
	}
	if lastMethod != http.MethodGet || lastPath != "/api/containers" || lastQuery.Get("target") != "all" || lastQuery.Get("include_disabled") != "true" {
		t.Fatalf("unexpected ListContainers request: %s %s %v", lastMethod, lastPath, lastQuery)
	}
	if err := listH.Run("ListContainers -target node1 -include_disabled=false"); err != nil {
		t.Fatalf("ListContainers Run false failed: %v", err)
	}
	if lastQuery.Get("target") != "node1" || lastQuery.Get("include_disabled") != "false" {
		t.Fatalf("unexpected ListContainers false query: %v", lastQuery)
	}

	var callbackErr error
	setH := prompt.NewHandlerInfo("SetContainerEnabled", setContainerEnabled,
		prompt.WithSuggests([]prompt.Suggest{
			getSuggestWithTemplate(targetSuggest, WihtDefault("")),
			getSuggestWithTemplate(containerSuggest, WihtDefault("")),
			enabledSuggest,
			configJSONSuggest,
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
	if err := setH.CheckAndInitHandler(); err != nil {
		t.Fatalf("SetContainerEnabled CheckAndInitHandler: %v", err)
	}

	// Space-separated -enabled false works cleanly with Option A string flag.
	if err := setH.Run("SetContainerEnabled -container mihomo -enabled false"); err != nil {
		t.Fatalf("SetContainerEnabled Run false failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("unexpected handler callback err: %v", callbackErr)
	}
	if lastMethod != http.MethodPut || lastPath != "/api/containers/mihomo" || lastBody["enabled"] != false {
		t.Fatalf("unexpected SetContainerEnabled disable call: %s %s %+v", lastMethod, lastPath, lastBody)
	}

	// =true with config JSON works cleanly.
	if err := setH.Run(`SetContainerEnabled -target node1 -container xray -enabled=true -config {"port":10080}`); err != nil {
		t.Fatalf("SetContainerEnabled Run true+config failed: %v", err)
	}
	if callbackErr != nil {
		t.Fatalf("unexpected handler callback err: %v", callbackErr)
	}
	if lastMethod != http.MethodPut || lastPath != "/api/containers/xray" || lastBody["enabled"] != true || lastBody["target"] != "node1" {
		t.Fatalf("unexpected SetContainerEnabled enable call: %s %s %+v", lastMethod, lastPath, lastBody)
	}
	if cfg, ok := lastBody["config"].(map[string]any); !ok || cfg["port"] != float64(10080) {
		t.Fatalf("unexpected config body: %+v", lastBody["config"])
	}

	// Omitted -enabled returns error instead of silently disabling.
	if err := setH.Run("SetContainerEnabled -container xray"); err != nil {
		t.Fatalf("SetContainerEnabled Run returned flag error: %v", err)
	}
	if callbackErr == nil || !strings.Contains(callbackErr.Error(), "enabled is required") {
		t.Fatalf("expected enabled-required callback error, got %v", callbackErr)
	}

	// Autocomplete suggestions for -enabled and -container.
	if sugs, err := GetSuggest(setH, "SetContainerEnabled -enabled "); err != nil || len(sugs) != 2 {
		t.Fatalf("expected 2 enabled suggestions (true/false), got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(setH, "SetContainerEnabled -container hy"); err != nil || len(sugs) != 1 || sugs[0].Text != "hysteria" {
		t.Fatalf("expected hysteria suggestion, got %+v, err=%v", sugs, err)
	}
	if sugs, err := GetSuggest(setH, "SetContainerEnabled -container sin"); err != nil || len(sugs) != 1 || sugs[0].Text != "singbox" {
		t.Fatalf("expected singbox suggestion, got %+v, err=%v", sugs, err)
	}
}

package converter

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"gopkg.in/yaml.v3"
)

func TestFetchDirectClashTemplateWithContext_RawNoNoiseStrippingAndPrunesUnsafeKeys(t *testing.T) {
	origHTTP := httpGetTemplateFn
	defer func() { httpGetTemplateFn = origHTTP }()

	const templateURL = "https://example.com/clash.yaml?fmt=%s"
	var gotURL string
	httpGetTemplateFn = func(_ context.Context, reqURL string) ([]byte, error) {
		gotURL = reqURL
		return []byte(`dns:
  enable: true
proxy-providers:
  ext:
    type: http
proxy-groups:
  - name: Auto
    type: url-test
    include-all: true
    filter: HK|SG
    tolerance: 50
rules:
  - DOMAIN-SUFFIX,example.com,Auto
  - MATCH,,DIRECT,dns-failed
  - DOMAIN-SUFFIX,keepsFakeSub.example,DIRECT
`), nil
	}

	nm, err := fetchDirectClashTemplateWithContext(context.Background(), "  "+templateURL+"  ")
	if err != nil {
		t.Fatalf("fetchDirectClashTemplateWithContext error: %v", err)
	}
	if gotURL != templateURL {
		t.Fatalf("gotURL = %q, want verbatim %q (no %%s substitution or FakeSub)", gotURL, templateURL)
	}
	if _, ok := nm["dns"]; ok {
		t.Error("expected dns key to be pruned")
	}
	if _, ok := nm["proxy-providers"]; ok {
		t.Error("expected proxy-providers key to be pruned")
	}
	out, err := yaml.Marshal(nm)
	if err != nil {
		t.Fatalf("marshal nodeMap: %v", err)
	}
	yamlStr := string(out)
	if !strings.Contains(yamlStr, "MATCH,,DIRECT,dns-failed") {
		t.Errorf("direct fetch must not run clearClashTemplateNoise, got:\n%s", yamlStr)
	}
	if !strings.Contains(yamlStr, "keepsFakeSub.example") {
		t.Errorf("direct fetch must not strip FakeSub lines, got:\n%s", yamlStr)
	}

	// Missing top-level proxies key must still succeed in injectProxiesToTemplate.
	if err := injectProxiesToTemplate(nm, []*ClashProxy{{Name: "HK-1", Type: "ss"}}); err != nil {
		t.Fatalf("injectProxiesToTemplate should allow omitted proxies key: %v", err)
	}
	if _, ok := nm[clashProxiesKey]; !ok {
		t.Fatal("expected proxies key to be inserted")
	}
}

func TestConvertWithOptions_DirectTemplateURLWithAndWithoutProxiesKey(t *testing.T) {
	origHTTP := httpGetTemplateFn
	origFetch := fetchClashTemplateFn
	defer func() {
		httpGetTemplateFn = origHTTP
		fetchClashTemplateFn = origFetch
	}()

	fetchClashTemplateFn = func() (NodeMap, error) {
		t.Fatal("fetchClashTemplateFn must not be called when TemplateURL is set")
		return nil, nil
	}

	specs := []contracts.SubscriptionSpec{{
		Protocol:   contracts.ProtocolTrojan,
		Host:       "hk.example.com",
		Port:       443,
		Password:   "pw",
		NodeName:   "HK-01",
		InboundTag: "tr-hk",
	}}

	cases := []struct {
		name string
		body string
	}{
		{
			name: "with empty proxies key",
			body: "proxies: []\nproxy-groups:\n  - name: Manual\n    type: select\n    proxies: []\nrules:\n  - MATCH,Manual\n",
		},
		{
			name: "without proxies key",
			body: "proxy-groups:\n  - name: Auto\n    type: url-test\n    include-all: true\n    tolerance: 50\nrules:\n  - MATCH,Auto\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetTemplateFn = func(_ context.Context, _ string) ([]byte, error) {
				return []byte(tc.body), nil
			}
			out, err := (&ClashConverter{}).ConvertWithOptionsContext(context.Background(), specs, &ConvertOptions{
				TemplateURL: "https://example.com/template.yaml",
			})
			if err != nil {
				t.Fatalf("ConvertWithOptionsContext error: %v", err)
			}
			var parsed map[string]interface{}
			if err := yaml.Unmarshal([]byte(out), &parsed); err != nil {
				t.Fatalf("invalid YAML output: %v\n%s", err, out)
			}
			proxies := toInterfaceSlice(parsed[clashProxiesKey])
			if len(proxies) != 1 {
				t.Fatalf("expected 1 proxy injected, got %#v", proxies)
			}
		})
	}
}

func TestConvertWithOptions_DirectTemplateURLFailFast(t *testing.T) {
	origHTTP := httpGetTemplateFn
	origFetch := fetchClashTemplateFn
	origURLs := clashTemplateURLsSnapshot()
	defer func() {
		httpGetTemplateFn = origHTTP
		fetchClashTemplateFn = origFetch
		SetClashTemplateURLs(origURLs)
	}()

	SetClashTemplateURLs([]string{"https://fallback.example/sub?url=%s"})
	fetchClashTemplateFn = func() (NodeMap, error) {
		t.Fatal("must not fall back to clash_template_urls when explicit TemplateURL fails")
		return nil, nil
	}

	cases := []struct {
		name string
		data []byte
		err  error
	}{
		{name: "http error", err: errors.New("status 502")},
		{name: "invalid yaml", data: []byte(":\n  - [broken")},
		{name: "empty yaml", data: []byte("  # just a comment\n")},
		{name: "non-clash yaml", data: []byte("foo: bar\nhello: world\n")},
		{name: "scalar yaml", data: []byte("hello\n")},
		{name: "list yaml", data: []byte("- a\n- b\n")},
		{name: "only unsafe keys", data: []byte("dns:\n  enable: true\nproxy-providers:\n  p: {}\n")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetTemplateFn = func(_ context.Context, _ string) ([]byte, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return tc.data, nil
			}
			out, err := (&ClashConverter{}).ConvertWithOptionsContext(context.Background(), nil, &ConvertOptions{
				TemplateURL: "https://example.com/bad.yaml",
			})
			if err == nil {
				t.Fatalf("expected fail-fast error for %s, got output:\n%s", tc.name, out)
			}
			if !strings.Contains(err.Error(), "fetch clash template_url failed") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestEnsureTemplateGroups_PreservesMihomoDynamicGroupsAndExtraFields(t *testing.T) {
	nodeMap := NodeMap{}
	err := yaml.Unmarshal([]byte(`proxies: []
proxy-groups:
  - name: Proxy
    type: select
    proxies: [Auto, DIRECT]
    icon: https://example.com/proxy.svg
    lazy: true
  - name: Auto
    type: url-test
    include-all: true
    filter: HK|SG
    exclude-filter: EXP
    tolerance: 50
    strategy: round-robin
    lazy: true
    icon: https://example.com/auto.svg
  - name: AllProxies
    type: url-test
    include-all-proxies: true
    filter: US
  - name: AllProviders
    type: select
    include-all-providers: true
  - name: UseProvider
    type: select
    use: [my-provider]
  - name: StaticEmpty
    type: url-test
    proxies: []
    tolerance: 80
    lazy: true
`), &nodeMap)
	if err != nil {
		t.Fatalf("unmarshal template: %v", err)
	}

	ensureTemplateGroups(nodeMap, []*ClashProxy{{Name: "HK-1"}, {Name: "US-1"}})

	data, err := yaml.Marshal(nodeMap)
	if err != nil {
		t.Fatalf("marshal nodeMap: %v", err)
	}
	var parsed map[string]interface{}
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	byName := make(map[string]map[string]interface{})
	for _, item := range toInterfaceSlice(parsed[clashProxyGroupsKey]) {
		m := item.(map[string]interface{})
		byName[m["name"].(string)] = m
	}

	// Manual should be generated and added only to non-dynamic groups.
	manual := byName["Manual"]
	if manual == nil {
		t.Fatal("expected Manual group to be created")
	}
	if got := toInterfaceSlice(manual["proxies"]); !reflect.DeepEqual(got, []interface{}{"HK-1", "US-1", "DIRECT"}) {
		t.Fatalf("Manual proxies = %#v", got)
	}

	// Static non-empty Proxy gets Manual AND retains icon/lazy.
	proxy := byName["Proxy"]
	if got := toInterfaceSlice(proxy["proxies"]); !reflect.DeepEqual(got, []interface{}{"Auto", "DIRECT", "Manual"}) {
		t.Fatalf("Proxy proxies = %#v", got)
	}
	if proxy["icon"] != "https://example.com/proxy.svg" || proxy["lazy"] != true {
		t.Fatalf("Proxy lost extra mihomo fields: %#v", proxy)
	}

	// Dynamic groups must stay completely untouched (no backfill, no Manual, all extra fields kept).
	auto := byName["Auto"]
	if _, hasProxies := auto["proxies"]; hasProxies {
		t.Fatalf("dynamic Auto group must not gain proxies: %#v", auto)
	}
	if auto["include-all"] != true || auto["filter"] != "HK|SG" || auto["exclude-filter"] != "EXP" ||
		auto["tolerance"] != 50 || auto["strategy"] != "round-robin" || auto["lazy"] != true ||
		auto["icon"] != "https://example.com/auto.svg" {
		t.Fatalf("Auto lost mihomo fields: %#v", auto)
	}
	for _, dynName := range []string{"AllProxies", "AllProviders", "UseProvider"} {
		dyn := byName[dynName]
		if _, hasProxies := dyn["proxies"]; hasProxies {
			t.Fatalf("dynamic group %s must not gain proxies or Manual: %#v", dynName, dyn)
		}
	}

	// Static empty group gets backfilled + Manual while retaining tolerance/lazy.
	staticEmpty := byName["StaticEmpty"]
	if got := toInterfaceSlice(staticEmpty["proxies"]); !reflect.DeepEqual(got, []interface{}{"HK-1", "US-1", "Manual"}) {
		t.Fatalf("StaticEmpty proxies = %#v", got)
	}
	if staticEmpty["tolerance"] != 80 || staticEmpty["lazy"] != true {
		t.Fatalf("StaticEmpty lost extra mihomo fields: %#v", staticEmpty)
	}
}

func TestBuildCustomProxyGroup_MihomoNativeOutput(t *testing.T) {
	defined := map[string]bool{"Auto": true, "HK": true}

	t.Run("regex filters emit include-all and joined deduplicated filter", func(t *testing.T) {
		g := buildCustomProxyGroup(ProxyGroupConfig{
			Name:    "Asia",
			Type:    "select",
			Proxies: []string{"HK|TW", " SG ", "HK|TW", ""},
		}, defined)
		if g["include-all"] != true {
			t.Fatalf("want include-all=true, got %#v", g)
		}
		if g["filter"] != "HK|TW|SG" {
			t.Fatalf("want filter HK|TW|SG, got %#v", g)
		}
		if _, ok := g["proxies"]; ok {
			t.Fatalf("did not expect proxies key, got %#v", g)
		}
		if _, ok := g["url"]; ok {
			t.Fatalf("select group must omit empty url, got %#v", g)
		}
		if _, ok := g["interval"]; ok {
			t.Fatalf("select group must omit zero interval, got %#v", g)
		}
	})

	t.Run("all token emits include-all without filter and subsumes regex", func(t *testing.T) {
		g := buildCustomProxyGroup(ProxyGroupConfig{
			Name:     "Fast",
			Type:     "url-test",
			Proxies:  []string{"HK|TW", "all", "DIRECT"},
			URL:      "https://cp.cloudflare.com/generate_204",
			Interval: 300,
		}, defined)
		if g["include-all"] != true {
			t.Fatalf("want include-all=true, got %#v", g)
		}
		if _, hasFilter := g["filter"]; hasFilter {
			t.Fatalf("all must subsume regex filter, got %#v", g)
		}
		if got := toInterfaceSlice(g["proxies"]); !reflect.DeepEqual(got, []interface{}{"DIRECT"}) {
			t.Fatalf("want proxies=[DIRECT], got %#v", got)
		}
		if g["url"] != "https://cp.cloudflare.com/generate_204" || g["interval"] != 300 {
			t.Fatalf("expected url and interval on url-test, got %#v", g)
		}
	})

	t.Run("empty or whitespace tokens emit include-all without filter", func(t *testing.T) {
		for _, raw := range [][]string{nil, {}, {""}, {"   "}} {
			g := buildCustomProxyGroup(ProxyGroupConfig{Name: "Manual", Type: "select", Proxies: raw}, defined)
			if g["include-all"] != true {
				t.Fatalf("raw=%#v: want include-all=true, got %#v", raw, g)
			}
			if _, ok := g["filter"]; ok {
				t.Fatalf("raw=%#v: unexpected filter in %#v", raw, g)
			}
			if _, ok := g["proxies"]; ok {
				t.Fatalf("raw=%#v: unexpected proxies in %#v", raw, g)
			}
		}
	})

	t.Run("pure group and builtin policy refs emit proxies only", func(t *testing.T) {
		g := buildCustomProxyGroup(ProxyGroupConfig{
			Name:    "Proxy",
			Type:    "select",
			Proxies: []string{"Auto", "HK", "DIRECT", "Auto"},
		}, defined)
		if got := toInterfaceSlice(g["proxies"]); !reflect.DeepEqual(got, []interface{}{"Auto", "HK", "DIRECT"}) {
			t.Fatalf("want proxies=[Auto HK DIRECT], got %#v", got)
		}
		if _, ok := g["include-all"]; ok {
			t.Fatalf("did not expect include-all, got %#v", g)
		}
		if _, ok := g["filter"]; ok {
			t.Fatalf("did not expect filter, got %#v", g)
		}
	})

	t.Run("mixed refs and regex emit proxies plus include-all and filter", func(t *testing.T) {
		g := buildCustomProxyGroup(ProxyGroupConfig{
			Name:    "Mixed",
			Type:    "select",
			Proxies: []string{"DIRECT", "Auto", "JP|KR"},
		}, defined)
		if got := toInterfaceSlice(g["proxies"]); !reflect.DeepEqual(got, []interface{}{"DIRECT", "Auto"}) {
			t.Fatalf("want proxies=[DIRECT Auto], got %#v", got)
		}
		if g["include-all"] != true || g["filter"] != "JP|KR" {
			t.Fatalf("want include-all=true and filter=JP|KR, got %#v", g)
		}
	})

	t.Run("token matching group own name is treated as regex filter not self-reference", func(t *testing.T) {
		selfDefined := map[string]bool{"HK": true, "Auto": true}
		g := buildCustomProxyGroup(ProxyGroupConfig{
			Name:     "HK",
			Type:     "url-test",
			Proxies:  []string{"HK", "TW", "DIRECT"},
			URL:      "https://cp.cloudflare.com/generate_204",
			Interval: 300,
		}, selfDefined)
		if got := toInterfaceSlice(g["proxies"]); !reflect.DeepEqual(got, []interface{}{"DIRECT"}) {
			t.Fatalf("want proxies=[DIRECT] without self-reference, got %#v", got)
		}
		if g["include-all"] != true || g["filter"] != "HK|TW" {
			t.Fatalf("want include-all=true and filter=HK|TW, got %#v", g)
		}
	})
}

func TestConvertWithOptions_DirectTemplateURLCustomSelfNamedGroupAndRules(t *testing.T) {
	origHTTP := httpGetTemplateFn
	defer func() { httpGetTemplateFn = origHTTP }()

	httpGetTemplateFn = func(_ context.Context, _ string) ([]byte, error) {
		return []byte(`proxy-groups:
  - name: Proxy
    type: select
    proxies: [DIRECT]
rules:
  - MATCH,Proxy
`), nil
	}

	out, err := (&ClashConverter{}).ConvertWithOptionsContext(context.Background(), []contracts.SubscriptionSpec{{
		Protocol:   contracts.ProtocolTrojan,
		Host:       "hk.example.com",
		Port:       443,
		Password:   "pw",
		NodeName:   "HK-01",
		InboundTag: "tr-hk",
	}}, &ConvertOptions{
		TemplateURL: "https://example.com/direct.yaml",
		ProxyGroups: []ProxyGroupConfig{{
			Name:     "HK",
			Type:     "url-test",
			Proxies:  []string{"HK", "TW", "DIRECT"},
			URL:      "https://cp.cloudflare.com/generate_204",
			Interval: 300,
		}},
		Rules: []RuleConfig{
			{Type: "DOMAIN-SUFFIX", Value: "hk.example", Policy: "HK"},
			{Type: "DOMAIN-SUFFIX", Value: "proxy.example", Policy: "Proxy"},
		},
	})
	if err != nil {
		t.Fatalf("ConvertWithOptionsContext error: %v", err)
	}

	var parsed map[string]interface{}
	if err := yaml.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("invalid YAML output: %v\n%s", err, out)
	}

	byName := make(map[string]map[string]interface{})
	for _, item := range toInterfaceSlice(parsed[clashProxyGroupsKey]) {
		m := item.(map[string]interface{})
		byName[m["name"].(string)] = m
	}
	hk := byName["HK"]
	if got := toInterfaceSlice(hk["proxies"]); !reflect.DeepEqual(got, []interface{}{"DIRECT"}) {
		t.Fatalf("HK proxies = %#v, want [DIRECT] (no self cycle)", got)
	}
	if hk["include-all"] != true || hk["filter"] != "HK|TW" {
		t.Fatalf("HK group = %#v, want include-all=true filter=HK|TW", hk)
	}
	rules := toInterfaceSlice(parsed["rules"])
	if len(rules) != 3 || rules[0] != "DOMAIN-SUFFIX,hk.example,HK" || rules[1] != "DOMAIN-SUFFIX,proxy.example,Proxy" || rules[2] != "MATCH,Proxy" {
		t.Fatalf("unexpected rules: %#v", rules)
	}
}

func TestConvertWithOptions_ACL4SSRStyleEmojiChineseTemplateAndZeroMatchFilter(t *testing.T) {
	origHTTP := httpGetTemplateFn
	defer func() { httpGetTemplateFn = origHTTP }()

	specs := []contracts.SubscriptionSpec{
		{Protocol: contracts.ProtocolTrojan, Host: "hk.example.com", Port: 443, Password: "pw", NodeName: "香港-01", InboundTag: "tr-hk"},
		{Protocol: contracts.ProtocolTrojan, Host: "us.example.com", Port: 443, Password: "pw", NodeName: "US-01", InboundTag: "tr-us"},
	}

	cases := []struct {
		name       string
		hasManual  bool
		manualYAML string
	}{
		{
			name:       "with Manual present",
			hasManual:  true,
			manualYAML: "  - name: Manual\n    type: select\n    proxies: []\n",
		},
		{
			name:       "without Manual present",
			hasManual:  false,
			manualYAML: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetTemplateFn = func(_ context.Context, _ string) ([]byte, error) {
				return []byte(`proxy-groups:
  - name: 🚀 节点选择
    type: select
    proxies: [🇭🇰 香港节点, 🇯🇵 日本节点, 🎯 全球直连]
  - name: 🇭🇰 香港节点
    type: url-test
    proxies: []
    tolerance: 50
  - name: 🇯🇵 日本节点
    type: url-test
    include-all: true
    filter: "(?i)JP|日本"
  - name: 🎯 全球直连
    type: select
    proxies: [DIRECT]
  - name: 🛑 全球拦截
    type: select
    proxies: [REJECT, DIRECT]
` + tc.manualYAML + `rules:
  - MATCH,🚀 节点选择
`), nil
			}

			hkCfg, err := ParseProxyGroupParam("🇭🇰 香港节点:url-test:(?i)HK|香港")
			if err != nil {
				t.Fatalf("ParseProxyGroupParam HK: %v", err)
			}
			jpCfg, err := ParseProxyGroupParam("🇯🇵 日本节点:url-test:(?i)JP|日本")
			if err != nil {
				t.Fatalf("ParseProxyGroupParam JP: %v", err)
			}

			out, err := (&ClashConverter{}).ConvertWithOptionsContext(context.Background(), specs, &ConvertOptions{
				TemplateURL: "https://example.com/acl4ssr.yaml",
				ProxyGroups: []ProxyGroupConfig{*hkCfg, *jpCfg},
			})
			if err != nil {
				t.Fatalf("ConvertWithOptionsContext error: %v", err)
			}

			var parsed map[string]interface{}
			if err := yaml.Unmarshal([]byte(out), &parsed); err != nil {
				t.Fatalf("invalid YAML output: %v\n%s", err, out)
			}
			byName := make(map[string]map[string]interface{})
			for _, item := range toInterfaceSlice(parsed[clashProxyGroupsKey]) {
				m := item.(map[string]interface{})
				byName[m["name"].(string)] = m
			}

			// Overriding 🇭🇰 香港节点 without inject_into preserves 🚀 节点选择 refs verbatim
			// (plus Manual only when template omitted Manual).
			wantMain := []interface{}{"🇭🇰 香港节点", "🇯🇵 日本节点", "🎯 全球直连"}
			if !tc.hasManual {
				wantMain = append(wantMain, "Manual")
			}
			if got := toInterfaceSlice(byName["🚀 节点选择"]["proxies"]); !reflect.DeepEqual(got, wantMain) {
				t.Fatalf("🚀 节点选择 proxies = %#v, want %#v", got, wantMain)
			}

			// Direct and Reject groups must not receive overridden 🇭🇰 香港节点 / 🇯🇵 日本节点.
			wantDirect := []interface{}{"DIRECT"}
			wantReject := []interface{}{"REJECT", "DIRECT"}
			if !tc.hasManual {
				wantDirect = append(wantDirect, "Manual")
				wantReject = append(wantReject, "Manual")
			}
			if got := toInterfaceSlice(byName["🎯 全球直连"]["proxies"]); !reflect.DeepEqual(got, wantDirect) {
				t.Fatalf("🎯 全球直连 proxies = %#v, want %#v", got, wantDirect)
			}
			if got := toInterfaceSlice(byName["🛑 全球拦截"]["proxies"]); !reflect.DeepEqual(got, wantReject) {
				t.Fatalf("🛑 全球拦截 proxies = %#v, want %#v", got, wantReject)
			}

			// Zero-match filter (?i)JP|日本 emits clean include-all: true + filter with no proxies list.
			jp := byName["🇯🇵 日本节点"]
			if jp["include-all"] != true || jp["filter"] != "(?i)JP|日本" {
				t.Fatalf("🇯🇵 日本节点 = %#v, want include-all=true filter=(?i)JP|日本", jp)
			}
			if _, hasProxies := jp["proxies"]; hasProxies {
				t.Fatalf("zero-match 🇯🇵 日本节点 must not emit proxies key: %#v", jp)
			}

			hk := byName["🇭🇰 香港节点"]
			if hk["include-all"] != true || hk["filter"] != "(?i)HK|香港" {
				t.Fatalf("🇭🇰 香港节点 = %#v, want include-all=true filter=(?i)HK|香港", hk)
			}
		})
	}
}

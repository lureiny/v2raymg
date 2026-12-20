package converter

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestApplyCustomGroupMembership_TargetSpecificGroup(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Manual", "type": "select", "proxies": []interface{}{"DIRECT"}},
	}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{{
		Name:        "Manual",
		Type:        "select",
		Proxies:     []string{"all"},
		InjectInto:  "Proxy",
		InjectIntos: []string{"Proxy"},
	}}, nil)

	proxy := updated[0].(map[string]interface{})
	streaming := updated[1].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[1] != "Manual" {
		t.Fatalf("Proxy group proxies = %#v, want appended Manual", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 1 {
		t.Fatalf("Streaming group should remain unchanged, got %#v", got)
	}
}

func TestApplyCustomGroupMembership_MultiTargetGroups(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Backup", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Manual", "type": "select", "proxies": []interface{}{"DIRECT"}},
	}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{{
		Name:        "Manual",
		Type:        "select",
		Proxies:     []string{"all"},
		InjectInto:  "Proxy,Streaming",
		InjectIntos: []string{"Proxy", "Streaming"},
	}}, nil)

	proxy := updated[0].(map[string]interface{})
	streaming := updated[1].(map[string]interface{})
	backup := updated[2].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[1] != "Manual" {
		t.Fatalf("Proxy group proxies = %#v, want appended Manual", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 2 || got[1] != "Manual" {
		t.Fatalf("Streaming group proxies = %#v, want appended Manual", got)
	}
	if got := toInterfaceSlice(backup["proxies"]); len(got) != 1 {
		t.Fatalf("Backup group should remain unchanged, got %#v", got)
	}
}

func TestApplyCustomGroupMembership_CleansExistingReferencesBeforeReinject(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT", "Manual"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "proxies": []interface{}{"DIRECT", "Manual"}},
		map[string]interface{}{"name": "Manual", "type": "select", "proxies": []interface{}{"node-a", "DIRECT"}},
	}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{{
		Name:        "Manual",
		Type:        "select",
		Proxies:     []string{"all"},
		InjectInto:  "Streaming",
		InjectIntos: []string{"Streaming"},
	}}, nil)

	proxy := updated[0].(map[string]interface{})
	streaming := updated[1].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 1 {
		t.Fatalf("Proxy group should have stale Manual removed, got %#v", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 2 || got[1] != "Manual" {
		t.Fatalf("Streaming group proxies = %#v, want re-injected Manual only here", got)
	}
}

func TestApplyCustomGroupMembership_FallbackToAllNonCustomGroups(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Manual", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Backup", "type": "select", "proxies": []interface{}{"DIRECT"}},
	}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{
		{Name: "Manual", Type: "select", Proxies: []string{"all"}},
		{Name: "Backup", Type: "select", Proxies: []string{"all"}},
	}, nil)

	proxy := updated[0].(map[string]interface{})
	streaming := updated[1].(map[string]interface{})
	manual := updated[2].(map[string]interface{})
	backup := updated[3].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 3 {
		t.Fatalf("Proxy group proxies = %#v, want DIRECT+Manual+Backup", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 3 {
		t.Fatalf("Streaming group proxies = %#v, want DIRECT+Manual+Backup", got)
	}
	if got := toInterfaceSlice(manual["proxies"]); len(got) != 1 {
		t.Fatalf("Manual group should not receive Backup to avoid cycles, got %#v", got)
	}
	if got := toInterfaceSlice(backup["proxies"]); len(got) != 1 {
		t.Fatalf("Backup group should not receive Manual to avoid cycles, got %#v", got)
	}
}

func TestPatchTemplateWithOptions_InjectsCustomGroupIntoTargetGroup(t *testing.T) {
	conv := &ClashConverter{}
	nodeMap := NodeMap{}
	if err := yaml.Unmarshal([]byte(`proxies: []
proxy-groups:
  - name: Proxy
    type: select
    proxies: [DIRECT]
  - name: Streaming
    type: select
    proxies: [DIRECT]
rules:
  - MATCH,DIRECT
`), &nodeMap); err != nil {
		t.Fatalf("unmarshal template: %v", err)
	}

	result, err := conv.patchTemplateWithOptions(nodeMap, []string{"node-a"}, &ConvertOptions{
		ProxyGroups: []ProxyGroupConfig{{Name: "Manual", Type: "select", Proxies: []string{"all"}, InjectInto: "Proxy"}},
	})
	if err != nil {
		t.Fatalf("patchTemplateWithOptions error: %v", err)
	}

	var parsed map[string]interface{}
	if err := yaml.Unmarshal([]byte(result), &parsed); err != nil {
		t.Fatalf("yaml unmarshal result: %v", err)
	}
	groups := toInterfaceSlice(parsed[clashProxyGroupsKey])
	proxy := groups[0].(map[string]interface{})
	streaming := groups[1].(map[string]interface{})
	manual := groups[2].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[1] != "Manual" {
		t.Fatalf("Proxy group proxies = %#v, want appended Manual", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 1 {
		t.Fatalf("Streaming group should remain unchanged, got %#v", got)
	}
	if name := manual["name"]; name != "Manual" {
		t.Fatalf("missing Manual group, got %v", name)
	}
}

func TestApplyCustomGroupMembership_OverrideExistingWithoutInjectPreservesTopology(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"Streaming", "DIRECT"}},
		map[string]interface{}{"name": "Unrelated", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "include-all": true, "filter": "HK|TW"},
	}
	existing := map[string]bool{"Proxy": true, "Unrelated": true, "Streaming": true}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{
		{Name: "Streaming", Type: "select", Proxies: []string{"HK|TW"}},
	}, existing)

	proxy := updated[0].(map[string]interface{})
	unrelated := updated[1].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[0] != "Streaming" || got[1] != "DIRECT" {
		t.Fatalf("Proxy group references should be preserved verbatim, got %#v", got)
	}
	if got := toInterfaceSlice(unrelated["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("Unrelated group must not receive overridden Streaming group, got %#v", got)
	}
}

func TestApplyCustomGroupMembership_OverrideExistingWithExplicitInjectReplacesRefs(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"Streaming", "DIRECT"}},
		map[string]interface{}{"name": "Media", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Unrelated", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "include-all": true, "filter": "HK"},
	}
	existing := map[string]bool{"Proxy": true, "Media": true, "Unrelated": true, "Streaming": true}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{
		{Name: "Streaming", Type: "select", Proxies: []string{"HK"}, InjectInto: "Media", InjectIntos: []string{"Media"}},
	}, existing)

	proxy := updated[0].(map[string]interface{})
	media := updated[1].(map[string]interface{})
	unrelated := updated[2].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("Proxy group should have stale Streaming removed, got %#v", got)
	}
	if got := toInterfaceSlice(media["proxies"]); len(got) != 2 || got[1] != "Streaming" {
		t.Fatalf("Media group should receive Streaming, got %#v", got)
	}
	if got := toInterfaceSlice(unrelated["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("Unrelated group should remain untouched, got %#v", got)
	}
}

func TestApplyCustomGroupMembership_NewGroupWithoutInjectInjectsIntoAllNonCustom(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "Streaming", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "HK", "type": "select", "include-all": true, "filter": "HK"},
	}
	existing := map[string]bool{"Proxy": true, "Streaming": true}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{
		{Name: "HK", Type: "select", Proxies: []string{"HK"}},
	}, existing)

	proxy := updated[0].(map[string]interface{})
	streaming := updated[1].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[1] != "HK" {
		t.Fatalf("Proxy group should receive new HK group, got %#v", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 2 || got[1] != "HK" {
		t.Fatalf("Streaming group should receive new HK group, got %#v", got)
	}
}

func TestPatchTemplateWithOptions_OverrideExistingGroupPreservesTopology(t *testing.T) {
	conv := &ClashConverter{}
	nodeMap := NodeMap{}
	if err := yaml.Unmarshal([]byte(`proxies: []
proxy-groups:
  - name: Proxy
    type: select
    proxies: [Auto, DIRECT]
  - name: Streaming
    type: select
    proxies: [DIRECT]
  - name: Auto
    type: url-test
    include-all: true
    tolerance: 50
rules:
  - MATCH,Proxy
`), &nodeMap); err != nil {
		t.Fatalf("unmarshal template: %v", err)
	}

	result, err := conv.patchTemplateWithOptions(nodeMap, []string{"HK-1", "US-1"}, &ConvertOptions{
		ProxyGroups: []ProxyGroupConfig{
			{Name: "Auto", Type: "url-test", Proxies: []string{"HK"}, URL: "https://cp.cloudflare.com/generate_204", Interval: 300},
		},
	})
	if err != nil {
		t.Fatalf("patchTemplateWithOptions error: %v", err)
	}

	var parsed map[string]interface{}
	if err := yaml.Unmarshal([]byte(result), &parsed); err != nil {
		t.Fatalf("yaml unmarshal result: %v", err)
	}
	groups := toInterfaceSlice(parsed[clashProxyGroupsKey])
	proxy := groups[0].(map[string]interface{})
	streaming := groups[1].(map[string]interface{})
	auto := groups[2].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[0] != "Auto" || got[1] != "DIRECT" {
		t.Fatalf("Proxy refs should be preserved verbatim, got %#v", got)
	}
	if got := toInterfaceSlice(streaming["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("Streaming must not have overridden Auto injected, got %#v", got)
	}
	if auto["include-all"] != true || auto["filter"] != "HK" {
		t.Fatalf("overridden Auto should emit mihomo include-all+filter, got %#v", auto)
	}
}

func TestApplyCustomGroupMembership_NewGroupSkipsDynamicGroupsWithoutProxies(t *testing.T) {
	groups := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "AutoAll", "type": "url-test", "include-all": true, "filter": "HK"},
		map[string]interface{}{"name": "AutoProxies", "type": "url-test", "include-all-proxies": true},
		map[string]interface{}{"name": "AutoProviders", "type": "select", "include-all-providers": true},
		map[string]interface{}{"name": "UseProv", "type": "select", "use": []interface{}{"p1"}},
		map[string]interface{}{"name": "HK", "type": "select", "include-all": true, "filter": "HK"},
	}
	existing := map[string]bool{
		"Proxy": true, "AutoAll": true, "AutoProxies": true, "AutoProviders": true, "UseProv": true,
	}

	updated := applyCustomGroupMembership(groups, []ProxyGroupConfig{
		{Name: "HK", Type: "select", Proxies: []string{"HK"}},
	}, existing)

	proxy := updated[0].(map[string]interface{})
	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 2 || got[1] != "HK" {
		t.Fatalf("Proxy group should receive new HK group, got %#v", got)
	}
	for _, idx := range []int{1, 2, 3, 4} {
		dyn := updated[idx].(map[string]interface{})
		if _, hasProxies := dyn["proxies"]; hasProxies {
			t.Fatalf("dynamic group %v must not gain proxies key, got %#v", dyn["name"], dyn)
		}
	}

	// Explicit inject_into targeting a dynamic group should still work when requested.
	groupsExplicit := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"DIRECT"}},
		map[string]interface{}{"name": "DynTarget", "type": "select", "include-all": true},
		map[string]interface{}{"name": "HK", "type": "select", "include-all": true, "filter": "HK"},
	}
	updatedExplicit := applyCustomGroupMembership(groupsExplicit, []ProxyGroupConfig{
		{Name: "HK", Type: "select", Proxies: []string{"HK"}, InjectInto: "DynTarget", InjectIntos: []string{"DynTarget"}},
	}, map[string]bool{"Proxy": true, "DynTarget": true})
	dynTarget := updatedExplicit[1].(map[string]interface{})
	if got := toInterfaceSlice(dynTarget["proxies"]); len(got) != 1 || got[0] != "HK" {
		t.Fatalf("explicitly targeted DynTarget should receive HK, got %#v", got)
	}
}

func TestRemoveGroupNameFromAllGroups_SkipsGroupsWithoutProxiesKey(t *testing.T) {
	items := []interface{}{
		map[string]interface{}{"name": "Proxy", "type": "select", "proxies": []interface{}{"HK", "DIRECT"}},
		map[string]interface{}{"name": "DynNoProxies", "type": "url-test", "include-all": true, "filter": "HK|US"},
		map[string]interface{}{"name": "DynWithProxies", "type": "select", "include-all": true, "proxies": []interface{}{"HK", "DIRECT"}},
		map[string]interface{}{"name": "HK", "type": "select", "include-all": true, "filter": "HK"},
	}

	updated := removeGroupNameFromAllGroups(items, "HK")

	proxy := updated[0].(map[string]interface{})
	dynNoProxies := updated[1].(map[string]interface{})
	dynWithProxies := updated[2].(map[string]interface{})

	if got := toInterfaceSlice(proxy["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("Proxy should have HK removed, got %#v", got)
	}
	if _, hasProxies := dynNoProxies["proxies"]; hasProxies {
		t.Fatalf("DynNoProxies must remain without proxies key, got %#v", dynNoProxies)
	}
	if got := toInterfaceSlice(dynWithProxies["proxies"]); len(got) != 1 || got[0] != "DIRECT" {
		t.Fatalf("DynWithProxies should have stale HK removed, got %#v", got)
	}
}

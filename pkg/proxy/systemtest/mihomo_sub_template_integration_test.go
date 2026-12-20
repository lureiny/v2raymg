//go:build integration

package systemtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter"
)

func TestMihomoClashTemplateAndFilterConfigValidation(t *testing.T) {
	tmpDir := t.TempDir()
	mihomoBin := ensureMihomoBin(t, tmpDir)

	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	defer restoreSSRF()

	tmplSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`port: 7890
socks-port: 7891
mode: rule
log-level: info
dns:
  enable: true
proxy-providers:
  removed:
    type: http
proxy-groups:
  - name: 🚀 节点选择
    type: select
    proxies: [🇭🇰 香港节点, 🇯🇵 日本节点, Auto, HK, 🤖 OpenAI, 🎯 全球直连]
  - name: 🇭🇰 香港节点
    type: url-test
    proxies: []
    tolerance: 50
  - name: 🇯🇵 日本节点
    type: url-test
    proxies: []
  - name: Auto
    type: url-test
    include-all: true
    filter: "(?i)HK|US"
    exclude-filter: "EXP"
    tolerance: 50
  - name: 🎯 全球直连
    type: select
    proxies: [DIRECT]
  - name: 🛑 全球拦截
    type: select
    proxies: [REJECT, DIRECT]
rules:
  - MATCH,🚀 节点选择
`))
	}))
	defer tmplSrv.Close()

	specs := []contracts.SubscriptionSpec{
		{
			Protocol:   contracts.ProtocolTrojan,
			Host:       "hk.example.com",
			Port:       443,
			Password:   "hk-password",
			NodeName:   "香港-01",
			InboundTag: "tr-hk",
			Extensions: map[string]any{"server_name": "hk.example.com"},
		},
		{
			Protocol:   contracts.ProtocolShadowsocks,
			Host:       "us.example.com",
			Port:       8388,
			Password:   "us-password",
			NodeName:   "US-OpenAI-01",
			InboundTag: "ss-us",
			Extensions: map[string]any{"method": "aes-256-gcm"},
		},
	}

	rawGroups := []string{
		"🇭🇰 香港节点:url-test:(?i)HK|香港",
		"🇯🇵 日本节点:url-test:(?i)JP|日本",
		"🤖 OpenAI:select:DIRECT,OpenAI|ChatGPT",
		"HK:url-test:HK,TW,DIRECT",
		"🆕 新分组:select:HK|US",
	}
	proxyGroups := make([]converter.ProxyGroupConfig, 0, len(rawGroups))
	for _, raw := range rawGroups {
		cfg, err := converter.ParseProxyGroupParam(raw)
		if err != nil {
			t.Fatalf("ParseProxyGroupParam(%q): %v", raw, err)
		}
		proxyGroups = append(proxyGroups, *cfg)
	}

	rawRules := []string{
		"DOMAIN-SUFFIX,openai.com,🤖 OpenAI",
		"DOMAIN-SUFFIX,hk.example,🇭🇰 香港节点",
		"DOMAIN-SUFFIX,jp.example,🇯🇵 日本节点",
		"DOMAIN-SUFFIX,new.example,🆕 新分组",
	}
	rules := make([]converter.RuleConfig, 0, len(rawRules))
	for _, raw := range rawRules {
		cfg, err := converter.ParseRuleParam(raw)
		if err != nil {
			t.Fatalf("ParseRuleParam(%q): %v", raw, err)
		}
		rules = append(rules, *cfg)
	}

	out, err := (&converter.ClashConverter{}).ConvertWithOptionsContext(context.Background(), specs, &converter.ConvertOptions{
		TemplateURL: tmplSrv.URL + "/acl4ssr.yaml",
		ProxyGroups: proxyGroups,
		Rules:       rules,
	})
	if err != nil {
		t.Fatalf("ConvertWithOptionsContext: %v", err)
	}

	cfgPath := filepath.Join(tmpDir, "clash.yaml")
	if err := os.WriteFile(cfgPath, []byte(out), 0o600); err != nil {
		t.Fatalf("write clash.yaml: %v", err)
	}

	cmd := exec.Command(mihomoBin, "-t", "-d", tmpDir, "-f", cfgPath)
	combined, err := cmd.CombinedOutput()
	t.Logf("mihomo -t output:\n%s", string(combined))
	if err != nil {
		t.Fatalf("mihomo -t failed (err=%v)\ngenerated config:\n%s", err, out)
	}
}

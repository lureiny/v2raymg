package routing

import (
	"reflect"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestMergeSpecAndRemote_AndHelpers(t *testing.T) {
	spec := contracts.RoutingRuleSpec{
		Tag:           "r1",
		Priority:      10,
		Enabled:       true,
		OutboundTag:   "hk",
		Domain:        []string{"b.com", "a.com"},
		DomainSuffix:  []string{"x.com"},
		DomainKeyword: []string{"kw1"},
		IPCIDR:        []string{"1.1.1.0/24"},
	}
	remote := &ParsedRuleSet{
		Domain:        []string{"a.com", "c.com"},
		DomainSuffix:  []string{"y.com", "x.com"},
		DomainKeyword: []string{"kw2"},
		IPCIDR:        []string{"2.2.2.0/24", "1.1.1.0/24"},
	}
	resolved := MergeSpecAndRemote(spec, remote)
	if !reflect.DeepEqual(resolved.Domain, []string{"a.com", "b.com", "c.com"}) {
		t.Errorf("Domain = %v", resolved.Domain)
	}
	if !reflect.DeepEqual(resolved.DomainSuffix, []string{"x.com", "y.com"}) {
		t.Errorf("DomainSuffix = %v", resolved.DomainSuffix)
	}
	if !reflect.DeepEqual(resolved.DomainKeyword, []string{"kw1", "kw2"}) {
		t.Errorf("DomainKeyword = %v", resolved.DomainKeyword)
	}
	if !reflect.DeepEqual(resolved.IPCIDR, []string{"1.1.1.0/24", "2.2.2.0/24"}) {
		t.Errorf("IPCIDR = %v", resolved.IPCIDR)
	}
	if !resolved.HasDomainMatchers() {
		t.Error("expected HasDomainMatchers == true")
	}

	disabled := ResolvedRule{Spec: contracts.RoutingRuleSpec{Tag: "d", Enabled: false}, Domain: []string{"a.com"}}
	if AnyEnabledHasDomainMatchers([]ResolvedRule{disabled}) {
		t.Error("disabled rule must not trigger AnyEnabledHasDomainMatchers")
	}
	if !AnyEnabledHasDomainMatchers([]ResolvedRule{disabled, resolved}) {
		t.Error("enabled domain rule must trigger AnyEnabledHasDomainMatchers")
	}
}

func TestRenderXrayRoutingRules(t *testing.T) {
	chainRules := []XrayChainRule{
		{RuleTag: "__chain__:z", InboundTag: "z", OutboundTag: "__chain_out__:z"},
		{RuleTag: "__chain__:a", InboundTag: "a", OutboundTag: "__chain_out__:a"},
	}
	rules := []ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "disabled", Priority: 1, Enabled: false, OutboundTag: "block", IPCIDR: []string{"9.9.9.9/32"},
			},
			IPCIDR: []string{"9.9.9.9/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "both", Priority: 20, Enabled: true, OutboundTag: "hk-exit",
				Inbounds: []string{"in1"}, Ports: []string{"80", "443", "8000-8080"}, Network: "tcp",
			},
			Domain:        []string{"full.example.com"},
			DomainSuffix:  []string{"example.com"},
			DomainKeyword: []string{"openai"},
			IPCIDR:        []string{"1.1.1.1/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "scope-only", Priority: 10, Enabled: true, OutboundTag: "block",
				Ports: []string{"53"}, Network: "udp",
			},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "direct-ip", Priority: 10, Enabled: true, OutboundTag: "direct",
			},
			IPCIDR: []string{"10.0.0.0/8"},
		},
	}

	got := RenderXrayRoutingRules(chainRules, rules)
	if len(got) != 7 {
		t.Fatalf("len(got) = %d, want 7: %#v", len(got), got)
	}
	if got[0]["ruleTag"] != "__api__" || got[0]["outboundTag"] != "api" {
		t.Fatalf("index 0 must be __api__: %#v", got[0])
	}
	if got[1]["ruleTag"] != "__chain__:a" || got[2]["ruleTag"] != "__chain__:z" {
		t.Fatalf("chain rules not sorted/pinned: %#v, %#v", got[1], got[2])
	}
	if got[3]["ruleTag"] != "__route__:direct-ip" || got[3]["outboundTag"] != "direct" {
		t.Fatalf("unexpected rule[3]: %#v", got[3])
	}
	if got[4]["ruleTag"] != "__route__:scope-only" || got[4]["outboundTag"] != "block" || got[4]["port"] != "53" || got[4]["network"] != "udp" {
		t.Fatalf("unexpected rule[4]: %#v", got[4])
	}
	// Split rule for both domain and IP.
	if got[5]["ruleTag"] != "__route__:both:domain" || got[5]["outboundTag"] != "__out__:hk-exit" {
		t.Fatalf("unexpected rule[5]: %#v", got[5])
	}
	if !reflect.DeepEqual(got[5]["domain"], []string{"full:full.example.com", "domain:example.com", "keyword:openai"}) {
		t.Fatalf("unexpected rule[5].domain: %#v", got[5]["domain"])
	}
	if _, hasIP := got[5]["ip"]; hasIP {
		t.Fatalf("domain split rule must not have ip field: %#v", got[5])
	}
	if got[6]["ruleTag"] != "__route__:both:ip" || !reflect.DeepEqual(got[6]["ip"], []string{"1.1.1.1/32"}) {
		t.Fatalf("unexpected rule[6]: %#v", got[6])
	}
	if _, hasDomain := got[6]["domain"]; hasDomain {
		t.Fatalf("ip split rule must not have domain field: %#v", got[6])
	}
}

func TestRenderMihomoRules_AndSniffer(t *testing.T) {
	chainRules := []string{"IN-NAME,chain-a,__chain_out__:chain-a"}
	rules := []ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "combo", Priority: 10, Enabled: true, OutboundTag: "hk-exit",
				Inbounds: []string{"in1", "in2"}, Network: "tcp", Ports: []string{"80", "443"},
			},
			Domain:        []string{"a.com"},
			DomainSuffix:  []string{"b.com"},
			DomainKeyword: []string{"kw"},
			IPCIDR:        []string{"1.1.1.1/32", "2001:db8::/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "plain", Priority: 20, Enabled: true, OutboundTag: "block",
			},
			DomainSuffix: []string{"ads.example"},
			IPCIDR:       []string{"8.8.8.8/32", "2001:db8::/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "single-scope", Priority: 30, Enabled: true, OutboundTag: "direct",
				Inbounds: []string{"in3"},
			},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "multi-scope", Priority: 40, Enabled: true, OutboundTag: "direct",
				Inbounds: []string{"in3", "in4"}, Network: "udp",
			},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "multi-inbound-only", Priority: 50, Enabled: true, OutboundTag: "direct",
				Inbounds: []string{"in5", "in6"},
			},
		},
	}

	got := RenderMihomoRules(chainRules, rules)
	want := []string{
		"IN-NAME,chain-a,__chain_out__:chain-a",
		"AND,((OR,((IN-NAME,in1),(IN-NAME,in2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN,a.com)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in1),(IN-NAME,in2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN-SUFFIX,b.com)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in1),(IN-NAME,in2))),(NETWORK,tcp),(DST-PORT,80/443),(DOMAIN-KEYWORD,kw)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in1),(IN-NAME,in2))),(NETWORK,tcp),(DST-PORT,80/443),(IP-CIDR,1.1.1.1/32,no-resolve)),__out__:hk-exit",
		"AND,((OR,((IN-NAME,in1),(IN-NAME,in2))),(NETWORK,tcp),(DST-PORT,80/443),(IP-CIDR6,2001:db8::/32,no-resolve)),__out__:hk-exit",
		"DOMAIN-SUFFIX,ads.example,REJECT",
		"IP-CIDR,8.8.8.8/32,REJECT,no-resolve",
		"IP-CIDR6,2001:db8::/32,REJECT,no-resolve",
		"IN-NAME,in3,DIRECT",
		"AND,((OR,((IN-NAME,in3),(IN-NAME,in4))),(NETWORK,udp)),DIRECT",
		"OR,((IN-NAME,in5),(IN-NAME,in6)),DIRECT",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RenderMihomoRules mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}

	sniffer := BuildMihomoSnifferConfig()
	if sniffer["enable"] != true || sniffer["parse-pure-ip"] != true || sniffer["override-destination"] != false {
		t.Fatalf("unexpected sniffer config: %#v", sniffer)
	}
	sniffMap, ok := sniffer["sniff"].(map[string]any)
	if !ok || len(sniffMap) != 3 {
		t.Fatalf("unexpected sniffer.sniff: %#v", sniffer["sniff"])
	}
}

func TestRenderSingboxRouteRules(t *testing.T) {
	chainRules := []map[string]any{
		{"inbound": []string{"chain-in"}, "action": "route", "outbound": "__chain_out__:chain-in"},
	}
	directMap := map[string][]string{
		"stls-in": {"stls-in", "stls-in__ss"},
	}
	rules := []ResolvedRule{
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "block-rule", Priority: 10, Enabled: true, OutboundTag: "block",
				Inbounds: []string{"stls-in", "vless-in"}, Network: "tcp", Ports: []string{"443", "8000-8080"},
			},
			Domain:       []string{"full.example.com"},
			DomainSuffix: []string{"ads.example"},
			IPCIDR:       []string{"1.1.1.1/32"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "out-rule", Priority: 20, Enabled: true, OutboundTag: "hk-exit",
			},
			DomainKeyword: []string{"openai"},
		},
		{
			Spec: contracts.RoutingRuleSpec{
				Tag: "direct-scope", Priority: 30, Enabled: true, OutboundTag: "direct",
				Network: "udp",
			},
		},
	}

	got := RenderSingboxRouteRules(chainRules, rules, directMap, true)
	if len(got) != 7 {
		t.Fatalf("len(got) = %d, want 7: %#v", len(got), got)
	}
	if got[0]["outbound"] != "__chain_out__:chain-in" {
		t.Fatalf("chain rule must stay at index 0: %#v", got[0])
	}
	if got[1]["action"] != "sniff" || !reflect.DeepEqual(got[1]["sniffer"], []string{"http", "tls", "quic"}) {
		t.Fatalf("sniff rule must be index 1: %#v", got[1])
	}
	if got[2]["action"] != "reject" {
		t.Fatalf("block rule must use action=reject: %#v", got[2])
	}
	if _, hasOB := got[2]["outbound"]; hasOB {
		t.Fatalf("reject rule must not set outbound: %#v", got[2])
	}
	if !reflect.DeepEqual(got[2]["inbound"], []string{"stls-in", "stls-in__ss", "vless-in"}) {
		t.Fatalf("shadow-tls inbound expansion failed: %#v", got[2]["inbound"])
	}
	if !reflect.DeepEqual(got[2]["port_range"], []string{"443:443", "8000:8080"}) {
		t.Fatalf("port_range conversion failed: %#v", got[2]["port_range"])
	}
	if !reflect.DeepEqual(got[3]["domain_suffix"], []string{"ads.example"}) {
		t.Fatalf("unexpected rule[3]: %#v", got[3])
	}
	if !reflect.DeepEqual(got[4]["ip_cidr"], []string{"1.1.1.1/32"}) {
		t.Fatalf("unexpected rule[4]: %#v", got[4])
	}
	if got[5]["action"] != "route" || got[5]["outbound"] != "__out__:hk-exit" || !reflect.DeepEqual(got[5]["domain_keyword"], []string{"openai"}) {
		t.Fatalf("unexpected rule[5]: %#v", got[5])
	}
	if got[6]["action"] != "route" || got[6]["outbound"] != "direct" || !reflect.DeepEqual(got[6]["network"], []string{"udp"}) {
		t.Fatalf("unexpected rule[6]: %#v", got[6])
	}
}

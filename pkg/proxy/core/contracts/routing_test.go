package contracts_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestRoutingSentinelErrorsAndConstants(t *testing.T) {
	errs := []error{
		contracts.ErrRoutingRuleExists,
		contracts.ErrRoutingRuleNotFound,
		contracts.ErrRoutingRuleNotSupported,
	}
	for i, err := range errs {
		if err == nil {
			t.Fatalf("sentinel error[%d] is nil", i)
		}
		for j := i + 1; j < len(errs); j++ {
			if errors.Is(err, errs[j]) {
				t.Errorf("sentinel errors[%d] and [%d] must be distinct", i, j)
			}
		}
	}
	if contracts.RoutingTargetDirect != "direct" {
		t.Errorf("RoutingTargetDirect = %q, want direct", contracts.RoutingTargetDirect)
	}
	if contracts.RoutingTargetBlock != "block" {
		t.Errorf("RoutingTargetBlock = %q, want block", contracts.RoutingTargetBlock)
	}
	if contracts.RoutingRuleKernelTagPrefix != "__route__:" {
		t.Errorf("RoutingRuleKernelTagPrefix = %q, want __route__:", contracts.RoutingRuleKernelTagPrefix)
	}
}

func TestValidateRoutingRuleTagAndTarget(t *testing.T) {
	for _, okTag := range []string{"a", "rule-1_2.3", "_single", strings.Repeat("r", 64)} {
		if err := contracts.ValidateRoutingRuleTag(okTag); err != nil {
			t.Errorf("ValidateRoutingRuleTag(%q) unexpected error: %v", okTag, err)
		}
	}
	for _, badTag := range []string{"", "__", "__route__:a", "bad:tag", "bad tag", "bad,tag", strings.Repeat("r", 65)} {
		if err := contracts.ValidateRoutingRuleTag(badTag); err == nil {
			t.Errorf("ValidateRoutingRuleTag(%q) = nil, want error", badTag)
		}
	}

	for _, okTarget := range []string{"direct", "DIRECT", "block", "Block", "hk-exit", "us_01.out"} {
		if err := contracts.ValidateRoutingTarget(okTarget); err != nil {
			t.Errorf("ValidateRoutingTarget(%q) unexpected error: %v", okTarget, err)
		}
	}
	for _, badTarget := range []string{"", "reject", "api", "proxy", "__out__:hk", "bad:tag"} {
		if err := contracts.ValidateRoutingTarget(badTarget); err == nil {
			t.Errorf("ValidateRoutingTarget(%q) = nil, want error", badTarget)
		}
	}
}

func TestValidateAndNormalizeRoutingRule(t *testing.T) {
	in := contracts.RoutingRuleSpec{
		Tag:           "  rule-hk  ",
		ContainerType: "sing-box",
		Priority:      20,
		Enabled:       true,
		OutboundTag:   "DIRECT",
		Inbounds:      []string{"vless-in", " ", "hy2-in", "vless-in"},
		Domain:        []string{"Example.COM", "", "api.example.com", "example.com"},
		DomainSuffix:  []string{"+.Google.com", ".youtube.com", "google.com", " "},
		DomainKeyword: []string{"OPENAI", "anthropic", "openai"},
		IPCIDR:        []string{"1.1.1.5/24", "8.8.8.8", "2001:db8::1", "1.1.1.0/24", "2001:db8::1/128"},
		Ports:         []string{"443", "8080-8080", "8000-8080", "80", "443"},
		Network:       "TCP",
		RemoteURL:     "  https://example.com/rules.list  ",
		Remark:        "  test rule  ",
	}

	got, err := contracts.ValidateAndNormalizeRoutingRule(in)
	if err != nil {
		t.Fatalf("ValidateAndNormalizeRoutingRule unexpected error: %v", err)
	}
	if got.Tag != "rule-hk" || got.ContainerType != contracts.ContainerSingbox || got.OutboundTag != "direct" {
		t.Fatalf("unexpected header fields: %+v", got)
	}
	if !reflect.DeepEqual(got.Inbounds, []string{"hy2-in", "vless-in"}) {
		t.Errorf("Inbounds = %v", got.Inbounds)
	}
	if !reflect.DeepEqual(got.Domain, []string{"api.example.com", "example.com"}) {
		t.Errorf("Domain = %v", got.Domain)
	}
	if !reflect.DeepEqual(got.DomainSuffix, []string{"google.com", "youtube.com"}) {
		t.Errorf("DomainSuffix = %v", got.DomainSuffix)
	}
	if !reflect.DeepEqual(got.DomainKeyword, []string{"anthropic", "openai"}) {
		t.Errorf("DomainKeyword = %v", got.DomainKeyword)
	}
	if !reflect.DeepEqual(got.IPCIDR, []string{"1.1.1.0/24", "2001:db8::1/128", "8.8.8.8/32"}) {
		t.Errorf("IPCIDR = %v", got.IPCIDR)
	}
	if !reflect.DeepEqual(got.Ports, []string{"443", "80", "8000-8080", "8080"}) {
		t.Errorf("Ports = %v", got.Ports)
	}
	if got.Network != "tcp" || got.RemoteURL != "https://example.com/rules.list" || got.Remark != "test rule" {
		t.Errorf("unexpected tail fields: net=%q url=%q remark=%q", got.Network, got.RemoteURL, got.Remark)
	}
	if !got.HasInlineDomainMatchers() {
		t.Error("expected HasInlineDomainMatchers() == true")
	}

	// Mutating normalized slices must not mutate input.
	got.Inbounds[0] = "mutated"
	if in.Inbounds[0] == "mutated" {
		t.Error("mutating normalized Inbounds affected input")
	}

	// Reject cases.
	badCases := []struct {
		name string
		spec contracts.RoutingRuleSpec
	}{
		{"bad tag", contracts.RoutingRuleSpec{Tag: "__bad", OutboundTag: "direct", Network: "tcp"}},
		{"bad target", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "reject", Network: "tcp"}},
		{"bad inbound", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Inbounds: []string{"__in"}, Network: "tcp"}},
		{"no condition", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Inbounds: []string{"in1"}}},
		{"domain with space", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Domain: []string{"bad domain.com"}}},
		{"domain with comma", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com,b.com"}}},
		{"domain with control", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Domain: []string{"a.com\n"}}},
		{"suffix dot only", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", DomainSuffix: []string{"+."}}},
		{"keyword with comma", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", DomainKeyword: []string{"foo,bar"}}},
		{"bad cidr", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", IPCIDR: []string{"not-an-ip"}}},
		{"ipv6 zone", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", IPCIDR: []string{"fe80::1%eth0"}}},
		{"port zero", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Ports: []string{"0"}}},
		{"port too high", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Ports: []string{"65536"}}},
		{"port range reversed", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Ports: []string{"443-80"}}},
		{"port signed", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Ports: []string{"+80"}}},
		{"bad network", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", Network: "icmp"}},
		{"bad scheme", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", RemoteURL: "file:///etc/passwd"}},
		{"empty host", contracts.RoutingRuleSpec{Tag: "r1", OutboundTag: "direct", RemoteURL: "https:///list.txt"}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := contracts.ValidateAndNormalizeRoutingRule(tc.spec); err == nil {
				t.Errorf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRoutingRuleSpec_CloneAndSort(t *testing.T) {
	orig := contracts.RoutingRuleSpec{
		Tag:           "r1",
		Inbounds:      []string{"in1"},
		Domain:        []string{"a.com"},
		DomainSuffix:  []string{"b.com"},
		DomainKeyword: []string{"kw"},
		IPCIDR:        []string{"1.1.1.1/32"},
		Ports:         []string{"443"},
	}
	cp := orig.Clone()
	cp.Inbounds[0] = "x"
	cp.Domain[0] = "x"
	cp.DomainSuffix[0] = "x"
	cp.DomainKeyword[0] = "x"
	cp.IPCIDR[0] = "x"
	cp.Ports[0] = "x"
	if orig.Inbounds[0] != "in1" || orig.Domain[0] != "a.com" || orig.DomainSuffix[0] != "b.com" ||
		orig.DomainKeyword[0] != "kw" || orig.IPCIDR[0] != "1.1.1.1/32" || orig.Ports[0] != "443" {
		t.Fatalf("Clone did not deep copy slices: orig=%+v", orig)
	}

	rules := []contracts.RoutingRuleSpec{
		{Tag: "z", Priority: 10},
		{Tag: "b", Priority: 5},
		{Tag: "a", Priority: 10},
		{Tag: "a", Priority: 5},
	}
	contracts.SortRoutingRules(rules)
	for i, w := range []struct {
		tag  string
		prio int32
	}{{"a", 5}, {"b", 5}, {"a", 10}, {"z", 10}} {
		if rules[i].Tag != w.tag || rules[i].Priority != w.prio {
			t.Fatalf("SortRoutingRules[%d] = (%s, %d), want (%s, %d)", i, rules[i].Tag, rules[i].Priority, w.tag, w.prio)
		}
	}
}

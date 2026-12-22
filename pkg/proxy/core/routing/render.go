package routing

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// XrayChainRule represents a pinned chain-inbound routing rule in Xray.
type XrayChainRule struct {
	RuleTag     string
	InboundTag  string
	OutboundTag string
}

// RenderXrayRoutingRules renders Xray routing rules with __api__ pinned at index 0,
// sorted chainRules immediately after, and enabled custom rules sorted by (Priority, Tag).
// Rules containing both domain and IP matchers are split into separate :domain and :ip
// rules so Xray evaluates them with OR rather than AND semantics.
func RenderXrayRoutingRules(chainRules []XrayChainRule, rules []ResolvedRule) []map[string]any {
	out := make([]map[string]any, 0, 1+len(chainRules)+len(rules))
	out = append(out, map[string]any{
		"type":        "field",
		"ruleTag":     "__api__",
		"inboundTag":  []string{"api"},
		"outboundTag": "api",
	})

	sortedChain := slices.Clone(chainRules)
	slices.SortFunc(sortedChain, func(a, b XrayChainRule) int {
		if c := cmp.Compare(a.RuleTag, b.RuleTag); c != 0 {
			return c
		}
		if c := cmp.Compare(a.InboundTag, b.InboundTag); c != 0 {
			return c
		}
		return cmp.Compare(a.OutboundTag, b.OutboundTag)
	})
	for _, cr := range sortedChain {
		out = append(out, map[string]any{
			"type":        "field",
			"ruleTag":     cr.RuleTag,
			"inboundTag":  []string{cr.InboundTag},
			"outboundTag": cr.OutboundTag,
		})
	}

	sortedRules := slices.Clone(rules)
	SortResolvedRules(sortedRules)
	for _, r := range sortedRules {
		if !r.Spec.Enabled {
			continue
		}
		target := xrayOutboundTarget(r.Spec.OutboundTag)
		domains := buildXrayDomains(r)
		hasDomain := len(domains) > 0
		hasIP := len(r.IPCIDR) > 0
		baseTag := contracts.RoutingRuleKernelTagPrefix + r.Spec.Tag

		makeRule := func(ruleTag string) map[string]any {
			m := map[string]any{
				"type":        "field",
				"ruleTag":     ruleTag,
				"outboundTag": target,
			}
			if len(r.Spec.Inbounds) > 0 {
				m["inboundTag"] = slices.Clone(r.Spec.Inbounds)
			}
			if len(r.Spec.Ports) > 0 {
				m["port"] = strings.Join(r.Spec.Ports, ",")
			}
			if r.Spec.Network != "" {
				m["network"] = r.Spec.Network
			}
			return m
		}

		if hasDomain && hasIP {
			dr := makeRule(baseTag + ":domain")
			dr["domain"] = domains
			out = append(out, dr)

			ir := makeRule(baseTag + ":ip")
			ir["ip"] = slices.Clone(r.IPCIDR)
			out = append(out, ir)
		} else if hasDomain {
			dr := makeRule(baseTag)
			dr["domain"] = domains
			out = append(out, dr)
		} else if hasIP {
			ir := makeRule(baseTag)
			ir["ip"] = slices.Clone(r.IPCIDR)
			out = append(out, ir)
		} else {
			out = append(out, makeRule(baseTag))
		}
	}
	return out
}

func xrayOutboundTarget(outboundTag string) string {
	switch strings.ToLower(outboundTag) {
	case contracts.RoutingTargetDirect:
		return contracts.RoutingTargetDirect
	case contracts.RoutingTargetBlock:
		return contracts.RoutingTargetBlock
	default:
		return chain.OutboundKernelTag(outboundTag)
	}
}

func buildXrayDomains(r ResolvedRule) []string {
	total := len(r.Domain) + len(r.DomainSuffix) + len(r.DomainKeyword)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	for _, d := range r.Domain {
		out = append(out, "full:"+d)
	}
	for _, s := range r.DomainSuffix {
		out = append(out, "domain:"+s)
	}
	for _, k := range r.DomainKeyword {
		out = append(out, "keyword:"+k)
	}
	return out
}

// RenderMihomoRules renders Mihomo rule lines with chainRules pinned strictly at top
// and enabled custom rules sorted by (Priority, Tag). Does not append MATCH,DIRECT.
func RenderMihomoRules(chainRules []string, rules []ResolvedRule) []string {
	out := make([]string, 0, len(chainRules)+len(rules))
	out = append(out, chainRules...)

	sortedRules := slices.Clone(rules)
	SortResolvedRules(sortedRules)
	for _, r := range sortedRules {
		if !r.Spec.Enabled {
			continue
		}
		target := mihomoOutboundTarget(r.Spec.OutboundTag)
		scopePreds := buildMihomoScopePredicates(r.Spec)
		matchers := buildMihomoMatchers(r)

		if len(scopePreds) == 0 {
			for _, m := range matchers {
				if base, hasNoResolve := strings.CutSuffix(m, ",no-resolve"); hasNoResolve {
					out = append(out, base+","+target+",no-resolve")
				} else {
					out = append(out, m+","+target)
				}
			}
			continue
		}
		if len(matchers) > 0 {
			prefix := "AND,(" + strings.Join(scopePreds, ",") + ",("
			for _, m := range matchers {
				out = append(out, prefix+m+")),"+target)
			}
			continue
		}
		if len(scopePreds) == 1 {
			pred := scopePreds[0]
			if len(pred) >= 2 && pred[0] == '(' && pred[len(pred)-1] == ')' {
				pred = pred[1 : len(pred)-1]
			}
			out = append(out, pred+","+target)
		} else {
			out = append(out, "AND,("+strings.Join(scopePreds, ",")+"),"+target)
		}
	}
	return out
}

func mihomoOutboundTarget(outboundTag string) string {
	switch strings.ToLower(outboundTag) {
	case contracts.RoutingTargetDirect:
		return "DIRECT"
	case contracts.RoutingTargetBlock:
		return "REJECT"
	default:
		return chain.OutboundKernelTag(outboundTag)
	}
}

func buildMihomoScopePredicates(spec contracts.RoutingRuleSpec) []string {
	var preds []string
	if len(spec.Inbounds) == 1 {
		preds = append(preds, "(IN-NAME,"+spec.Inbounds[0]+")")
	} else if len(spec.Inbounds) > 1 {
		parts := make([]string, len(spec.Inbounds))
		for i, tag := range spec.Inbounds {
			parts[i] = "(IN-NAME," + tag + ")"
		}
		preds = append(preds, "(OR,("+strings.Join(parts, ",")+"))")
	}
	if spec.Network != "" {
		preds = append(preds, "(NETWORK,"+spec.Network+")")
	}
	if len(spec.Ports) > 0 {
		preds = append(preds, "(DST-PORT,"+strings.Join(spec.Ports, "/")+")")
	}
	return preds
}

func buildMihomoMatchers(r ResolvedRule) []string {
	total := len(r.Domain) + len(r.DomainSuffix) + len(r.DomainKeyword) + len(r.IPCIDR)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	for _, d := range r.Domain {
		out = append(out, "DOMAIN,"+d)
	}
	for _, s := range r.DomainSuffix {
		out = append(out, "DOMAIN-SUFFIX,"+s)
	}
	for _, k := range r.DomainKeyword {
		out = append(out, "DOMAIN-KEYWORD,"+k)
	}
	for _, cidr := range r.IPCIDR {
		if strings.Contains(cidr, ":") {
			out = append(out, "IP-CIDR6,"+cidr+",no-resolve")
		} else {
			out = append(out, "IP-CIDR,"+cidr+",no-resolve")
		}
	}
	return out
}

// BuildMihomoSnifferConfig returns the verified Mihomo sniffer configuration for domain routing.
func BuildMihomoSnifferConfig() map[string]any {
	return map[string]any{
		"enable":               true,
		"parse-pure-ip":        true,
		"override-destination": false,
		"sniff": map[string]any{
			"HTTP": map[string]any{"ports": []any{80, "8080-8880"}, "override-destination": false},
			"TLS":  map[string]any{"ports": []any{443, 8443}},
			"QUIC": map[string]any{"ports": []any{443, 8443}},
		},
	}
}

// RenderSingboxRouteRules renders sing-box route rules with chainRules pinned strictly at top,
// an optional sniff action rule inserted immediately after chainRules when needsSniff is true,
// and enabled custom rules sorted by (Priority, Tag) and split per matcher category.
func RenderSingboxRouteRules(chainRules []map[string]any, rules []ResolvedRule, directInboundTags map[string][]string, needsSniff bool) []map[string]any {
	out := make([]map[string]any, 0, len(chainRules)+1+len(rules))
	for _, cr := range chainRules {
		out = append(out, maps.Clone(cr))
	}
	if needsSniff {
		out = append(out, map[string]any{
			"action":  "sniff",
			"sniffer": []string{"http", "tls", "quic"},
		})
	}

	sortedRules := slices.Clone(rules)
	SortResolvedRules(sortedRules)
	for _, r := range sortedRules {
		if !r.Spec.Enabled {
			continue
		}
		inbounds := expandSingboxInbounds(r.Spec.Inbounds, directInboundTags)
		portRanges := buildSingboxPortRanges(r.Spec.Ports)

		makeRule := func() map[string]any {
			m := make(map[string]any)
			if len(inbounds) > 0 {
				m["inbound"] = slices.Clone(inbounds)
			}
			if r.Spec.Network != "" {
				m["network"] = []string{r.Spec.Network}
			}
			if len(portRanges) > 0 {
				m["port_range"] = slices.Clone(portRanges)
			}
			switch strings.ToLower(r.Spec.OutboundTag) {
			case contracts.RoutingTargetBlock:
				m["action"] = "reject"
			case contracts.RoutingTargetDirect:
				m["action"] = "route"
				m["outbound"] = contracts.RoutingTargetDirect
			default:
				m["action"] = "route"
				m["outbound"] = chain.OutboundKernelTag(r.Spec.OutboundTag)
			}
			return m
		}

		emitted := false
		if len(r.Domain) > 0 {
			m := makeRule()
			m["domain"] = slices.Clone(r.Domain)
			out = append(out, m)
			emitted = true
		}
		if len(r.DomainSuffix) > 0 {
			m := makeRule()
			m["domain_suffix"] = slices.Clone(r.DomainSuffix)
			out = append(out, m)
			emitted = true
		}
		if len(r.DomainKeyword) > 0 {
			m := makeRule()
			m["domain_keyword"] = slices.Clone(r.DomainKeyword)
			out = append(out, m)
			emitted = true
		}
		if len(r.IPCIDR) > 0 {
			m := makeRule()
			m["ip_cidr"] = slices.Clone(r.IPCIDR)
			out = append(out, m)
			emitted = true
		}
		if !emitted {
			out = append(out, makeRule())
		}
	}
	return out
}

func expandSingboxInbounds(inbounds []string, directInboundTags map[string][]string) []string {
	if len(inbounds) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(inbounds))
	out := make([]string, 0, len(inbounds))
	add := func(tag string) {
		if tag == "" {
			return
		}
		if _, dup := seen[tag]; dup {
			return
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	for _, tag := range inbounds {
		if expanded, ok := directInboundTags[tag]; ok && len(expanded) > 0 {
			for _, et := range expanded {
				add(et)
			}
		} else {
			add(tag)
		}
	}
	return out
}

func buildSingboxPortRanges(ports []string) []string {
	if len(ports) == 0 {
		return nil
	}
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		if a, b, isRange := strings.Cut(p, "-"); isRange {
			out = append(out, a+":"+b)
		} else {
			out = append(out, p+":"+p)
		}
	}
	return out
}

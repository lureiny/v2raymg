package routing

import (
	"cmp"
	"slices"
	"sort"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// ResolvedRule combines a RoutingRuleSpec with merged inline and remote matchers.
type ResolvedRule struct {
	Spec          contracts.RoutingRuleSpec
	Domain        []string
	DomainSuffix  []string
	DomainKeyword []string
	IPCIDR        []string
}

// MergeSpecAndRemote merges inline matchers from spec with parsed remote matchers,
// deduplicating and sorting each matcher slice.
func MergeSpecAndRemote(spec contracts.RoutingRuleSpec, remote *ParsedRuleSet) ResolvedRule {
	res := ResolvedRule{
		Spec: spec.Clone(),
	}
	if remote == nil {
		res.Domain = mergeDedupSorted(spec.Domain, nil)
		res.DomainSuffix = mergeDedupSorted(spec.DomainSuffix, nil)
		res.DomainKeyword = mergeDedupSorted(spec.DomainKeyword, nil)
		res.IPCIDR = mergeDedupSorted(spec.IPCIDR, nil)
		return res
	}
	res.Domain = mergeDedupSorted(spec.Domain, remote.Domain)
	res.DomainSuffix = mergeDedupSorted(spec.DomainSuffix, remote.DomainSuffix)
	res.DomainKeyword = mergeDedupSorted(spec.DomainKeyword, remote.DomainKeyword)
	res.IPCIDR = mergeDedupSorted(spec.IPCIDR, remote.IPCIDR)
	return res
}

// HasDomainMatchers reports whether r has any domain, domain_suffix, or domain_keyword matcher.
func (r ResolvedRule) HasDomainMatchers() bool {
	return len(r.Domain)+len(r.DomainSuffix)+len(r.DomainKeyword) > 0
}

// AnyEnabledHasDomainMatchers reports whether any enabled rule in rules has domain matchers.
func AnyEnabledHasDomainMatchers(rules []ResolvedRule) bool {
	for _, r := range rules {
		if r.Spec.Enabled && r.HasDomainMatchers() {
			return true
		}
	}
	return false
}

// SortResolvedRules sorts rules in place by ascending Spec.Priority, tie-breaking by ascending Spec.Tag.
func SortResolvedRules(rules []ResolvedRule) {
	slices.SortFunc(rules, func(a, b ResolvedRule) int {
		if c := cmp.Compare(a.Spec.Priority, b.Spec.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.Spec.Tag, b.Spec.Tag)
	})
}

func mergeDedupSorted(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, s := range b {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

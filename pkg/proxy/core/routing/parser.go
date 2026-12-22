package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxRemoteRuleBytes is the maximum accepted byte size for a remote rule list.
	MaxRemoteRuleBytes = 4 * 1024 * 1024
	// MaxRemoteRuleEntries is the maximum accepted total unique entry count.
	MaxRemoteRuleEntries = 50000
)

// ParsedRuleSet holds normalized, deduplicated, sorted matchers parsed from a rule list.
type ParsedRuleSet struct {
	Domain        []string `json:"domain,omitempty"`
	DomainSuffix  []string `json:"domain_suffix,omitempty"`
	DomainKeyword []string `json:"domain_keyword,omitempty"`
	IPCIDR        []string `json:"ip_cidr,omitempty"`
	ContentHash   string   `json:"content_hash"`
	EntryCount    int      `json:"entry_count"`
	FetchedAt     int64    `json:"fetched_at,omitempty"`
}

// ParseRuleList parses a plain-text or Clash/YAML payload rule list into a
// normalized ParsedRuleSet with a deterministic SHA-256 ContentHash.
func ParseRuleList(raw []byte) (*ParsedRuleSet, error) {
	if len(raw) > MaxRemoteRuleBytes {
		return nil, fmt.Errorf("rule list exceeds maximum size of %d bytes", MaxRemoteRuleBytes)
	}

	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	domainSet := make(map[string]struct{})
	suffixSet := make(map[string]struct{})
	keywordSet := make(map[string]struct{})
	cidrSet := make(map[string]struct{})
	total := 0

	addEntry := func(set map[string]struct{}, val string) error {
		if _, exists := set[val]; exists {
			return nil
		}
		if total >= MaxRemoteRuleEntries {
			return fmt.Errorf("rule list exceeds maximum entry count of %d", MaxRemoteRuleEntries)
		}
		set[val] = struct{}{}
		total++
		return nil
	}

	for _, rawLine := range strings.Split(text, "\n") {
		line := stripInlineComments(rawLine)
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.EqualFold(line, "payload:") {
			continue
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "-\t") {
			line = strings.TrimSpace(line[1:])
		}
		line = stripSurroundingQuotes(line)
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}

		if strings.ContainsRune(line, ',') {
			parts := strings.Split(line, ",")
			directive := strings.ToUpper(strings.TrimSpace(parts[0]))
			if len(parts) < 2 {
				continue
			}
			val := strings.TrimSpace(stripSurroundingQuotes(strings.TrimSpace(parts[1])))
			if val == "" {
				continue
			}
			switch directive {
			case "DOMAIN", "HOST":
				norm, ok := normalizeDomainEntry(val, false)
				if !ok {
					continue
				}
				if err := addEntry(domainSet, norm); err != nil {
					return nil, err
				}
			case "DOMAIN-SUFFIX", "HOST-SUFFIX":
				norm, ok := normalizeDomainEntry(val, true)
				if !ok {
					continue
				}
				if err := addEntry(suffixSet, norm); err != nil {
					return nil, err
				}
			case "DOMAIN-KEYWORD", "HOST-KEYWORD":
				norm, ok := normalizeKeywordEntry(val)
				if !ok {
					continue
				}
				if err := addEntry(keywordSet, norm); err != nil {
					return nil, err
				}
			case "IP-CIDR", "IP-CIDR6":
				norm, ok := normalizeIPCidREntry(val)
				if !ok {
					continue
				}
				if err := addEntry(cidrSet, norm); err != nil {
					return nil, err
				}
			default:
				// Ignore unsupported directives (USER-AGENT, PROCESS-NAME, AND, GEOIP, GEOSITE, RULE-SET, etc.).
			}
			continue
		}

		// Bare line (no comma): IP/CIDR -> IPCIDR; +.domain / .domain / bare domain -> DomainSuffix.
		if norm, ok := normalizeIPCidREntry(line); ok {
			if err := addEntry(cidrSet, norm); err != nil {
				return nil, err
			}
			continue
		}
		if strings.HasPrefix(line, "+.") || strings.HasPrefix(line, ".") {
			if norm, ok := normalizeDomainEntry(line, true); ok {
				if err := addEntry(suffixSet, norm); err != nil {
					return nil, err
				}
			}
			continue
		}
		if norm, ok := normalizeDomainEntry(line, false); ok {
			if err := addEntry(suffixSet, norm); err != nil {
				return nil, err
			}
		}
	}

	if total == 0 {
		return nil, fmt.Errorf("rule list contains no supported entries")
	}

	rs := &ParsedRuleSet{
		Domain:        sortedKeys(domainSet),
		DomainSuffix:  sortedKeys(suffixSet),
		DomainKeyword: sortedKeys(keywordSet),
		IPCIDR:        sortedKeys(cidrSet),
		EntryCount:    total,
		FetchedAt:     time.Now().Unix(),
	}
	rs.ContentHash = computeRuleSetHash(rs)
	return rs, nil
}

func stripInlineComments(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '#' {
			return line[:i]
		}
		if ch == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}

func stripSurroundingQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func normalizeDomainEntry(raw string, stripLeadingDot bool) (string, bool) {
	item := strings.TrimSpace(raw)
	if stripLeadingDot {
		if strings.HasPrefix(item, "+.") {
			item = item[2:]
		} else if strings.HasPrefix(item, ".") {
			item = item[1:]
		}
	}
	if item == "" {
		return "", false
	}
	for _, r := range item {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ',' || r == '/' || r == '\\' ||
			r == '<' || r == '>' || r == ':' || r == ';' || r == '{' || r == '}' || r == '"' || r == '\'' {
			return "", false
		}
	}
	return strings.ToLower(item), true
}

func normalizeKeywordEntry(raw string) (string, bool) {
	item := strings.TrimSpace(raw)
	if item == "" {
		return "", false
	}
	for _, r := range item {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ',' {
			return "", false
		}
	}
	return strings.ToLower(item), true
}

func normalizeIPCidREntry(raw string) (string, bool) {
	item := strings.TrimSpace(raw)
	if p, err := netip.ParsePrefix(item); err == nil {
		return p.Masked().String(), true
	}
	if addr, err := netip.ParseAddr(item); err == nil && addr.Zone() == "" {
		return netip.PrefixFrom(addr, addr.BitLen()).Masked().String(), true
	}
	return "", false
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func computeRuleSetHash(rs *ParsedRuleSet) string {
	canonical := struct {
		Domain        []string `json:"domain,omitempty"`
		DomainSuffix  []string `json:"domain_suffix,omitempty"`
		DomainKeyword []string `json:"domain_keyword,omitempty"`
		IPCIDR        []string `json:"ip_cidr,omitempty"`
	}{
		Domain:        rs.Domain,
		DomainSuffix:  rs.DomainSuffix,
		DomainKeyword: rs.DomainKeyword,
		IPCIDR:        rs.IPCIDR,
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

package routing

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseRuleList_MixedClashAndPlain(t *testing.T) {
	input := strings.Join([]string{
		"\xef\xbb\xbf# header comment",
		"; semicolon comment",
		"payload:",
		"  - 'DOMAIN,Exact.Example.com' # inline comment",
		"  - \"host,exact.example.com\"",
		"  - 'DOMAIN-SUFFIX,+.Google.com' // slash comment",
		"  - HOST-SUFFIX, .youtube.com",
		"  - DOMAIN-KEYWORD,OpenAI",
		"  - HOST-KEYWORD,anthropic",
		"  - IP-CIDR,1.1.1.9/24,no-resolve",
		"  - IP-CIDR6,2001:db8::9/64,no-resolve",
		"  - 'DOMAIN-SUFFIX, 'quoted.example.com''",
		"  - USER-AGENT,Mozilla*",
		"  - PROCESS-NAME,curl",
		"  - AND,((DOMAIN,skip.com),(DST-PORT,443))",
		"  - GEOIP,CN",
		"  - GEOSITE,cn",
		"  - RULE-SET,ads",
		"bare.example.com",
		"+.plus.example.com",
		".dot.example.com",
		"8.8.8.8",
		"2001:db8:1::1",
		"10.0.0.5/8",
		"",
	}, "\r\n")

	parsed, err := ParseRuleList([]byte(input))
	if err != nil {
		t.Fatalf("ParseRuleList unexpected error: %v", err)
	}

	if !reflect.DeepEqual(parsed.Domain, []string{"exact.example.com"}) {
		t.Errorf("Domain = %v", parsed.Domain)
	}
	wantSuffix := []string{"bare.example.com", "dot.example.com", "google.com", "plus.example.com", "quoted.example.com", "youtube.com"}
	if !reflect.DeepEqual(parsed.DomainSuffix, wantSuffix) {
		t.Errorf("DomainSuffix = %v, want %v", parsed.DomainSuffix, wantSuffix)
	}
	if !reflect.DeepEqual(parsed.DomainKeyword, []string{"anthropic", "openai"}) {
		t.Errorf("DomainKeyword = %v", parsed.DomainKeyword)
	}
	wantCIDR := []string{"1.1.1.0/24", "10.0.0.0/8", "2001:db8:1::1/128", "2001:db8::/64", "8.8.8.8/32"}
	if !reflect.DeepEqual(parsed.IPCIDR, wantCIDR) {
		t.Errorf("IPCIDR = %v, want %v", parsed.IPCIDR, wantCIDR)
	}
	if parsed.EntryCount != 1+len(wantSuffix)+2+len(wantCIDR) {
		t.Errorf("EntryCount = %d", parsed.EntryCount)
	}
	if parsed.ContentHash == "" || parsed.FetchedAt == 0 {
		t.Errorf("expected non-empty hash and timestamp, got hash=%q fetched=%d", parsed.ContentHash, parsed.FetchedAt)
	}

	// Deterministic hash regardless of ordering, comments, and CRLF.
	reordered := "8.8.8.8\n2001:db8:1::1\n10.0.0.0/8\nIP-CIDR,1.1.1.0/24\nIP-CIDR6,2001:db8::/64\n" +
		"DOMAIN,exact.example.com\nDOMAIN-KEYWORD,openai\nDOMAIN-KEYWORD,anthropic\n" +
		"DOMAIN-SUFFIX,youtube.com\nDOMAIN-SUFFIX,quoted.example.com\nDOMAIN-SUFFIX,plus.example.com\n" +
		"DOMAIN-SUFFIX,google.com\nDOMAIN-SUFFIX,dot.example.com\nDOMAIN-SUFFIX,bare.example.com\n"
	parsed2, err := ParseRuleList([]byte(reordered))
	if err != nil {
		t.Fatalf("ParseRuleList(reordered) error: %v", err)
	}
	if parsed.ContentHash != parsed2.ContentHash {
		t.Errorf("ContentHash mismatch: %s vs %s", parsed.ContentHash, parsed2.ContentHash)
	}
}

func TestParseRuleList_ErrorsAndLimits(t *testing.T) {
	if _, err := ParseRuleList(bytes.Repeat([]byte("a"), MaxRemoteRuleBytes+1)); err == nil {
		t.Error("expected error for oversized payload")
	}
	if _, err := ParseRuleList([]byte("# only comments\n; nothing\npayload:\nUSER-AGENT,foo\nGEOIP,CN\n")); err == nil {
		t.Error("expected error for empty supported entries")
	}
	if _, err := ParseRuleList([]byte("<html><body>502 Bad Gateway</body></html>")); err == nil {
		t.Error("expected error for HTML error page")
	}

	var buf strings.Builder
	for i := 0; i < MaxRemoteRuleEntries+1; i++ {
		fmt.Fprintf(&buf, "d%d.example.com\n", i)
	}
	if _, err := ParseRuleList([]byte(buf.String())); err == nil {
		t.Error("expected error when entry count exceeds MaxRemoteRuleEntries")
	}
}

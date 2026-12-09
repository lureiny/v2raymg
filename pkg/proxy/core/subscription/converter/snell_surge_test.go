package converter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestSurgeConvertSnell_Version_DefaultsTo5(t *testing.T) {
	c := &SurgeConverter{}
	line, ok := c.convertSpec(contracts.SubscriptionSpec{
		Protocol: contracts.ProtocolSnell,
		Host:     "h", Port: 443, Password: "psk",
		Extensions: map[string]any{},
	})
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !strings.Contains(line, "version=5") {
		t.Errorf("line = %q, want to contain version=5", line)
	}
}

// Regression: convertSnell must not silently rewrite the user's version.
// Previously it hardcoded "version=5" regardless of spec.Extensions.
func TestSurgeConvertSnell_Version_RespectsSpec(t *testing.T) {
	c := &SurgeConverter{}
	line, ok := c.convertSpec(contracts.SubscriptionSpec{
		Protocol: contracts.ProtocolSnell,
		Host:     "h", Port: 443, Password: "psk",
		Extensions: map[string]any{"version": 3},
	})
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !strings.Contains(line, "version=3") {
		t.Errorf("line = %q, want to contain version=3 (not rewritten to 5)", line)
	}
	if strings.Contains(line, "version=5") {
		t.Errorf("line = %q, must not contain version=5 (stale hardcode)", line)
	}
}

func TestSurgeConvertSnell_ObfsAndVersionGating(t *testing.T) {
	c := &SurgeConverter{}

	tests := []struct {
		name    string
		ext     map[string]any
		wantOK  bool
		wantSub []string
		forbid  []string
	}{
		{
			name:    "v5 http with obfs_host",
			ext:     map[string]any{"version": 5, "obfs": "http", "obfs_host": "cdn.example.com"},
			wantOK:  true,
			wantSub: []string{"version=5", "obfs=http", "obfs-host=cdn.example.com"},
		},
		{
			name:    "v4 http without obfs_host",
			ext:     map[string]any{"version": 4, "obfs": " HTTP "},
			wantOK:  true,
			wantSub: []string{"version=4", "obfs=http"},
			forbid:  []string{"obfs-host="},
		},
		{
			name:    "v3 tls with obfs_host",
			ext:     map[string]any{"version": 3, "obfs": "TLS", "obfs_host": "tls.example.com"},
			wantOK:  true,
			wantSub: []string{"version=3", "obfs=tls", "obfs-host=tls.example.com"},
		},
		{
			name:    "v5 off omits obfs and obfs-host",
			ext:     map[string]any{"version": 5, "obfs": "off", "obfs_host": "ignored.example.com"},
			wantOK:  true,
			wantSub: []string{"version=5"},
			forbid:  []string{"obfs=", "obfs-host="},
		},
		{
			name:    "v5 none omits obfs",
			ext:     map[string]any{"version": 5, "obfs": "none"},
			wantOK:  true,
			wantSub: []string{"version=5"},
			forbid:  []string{"obfs="},
		},
		{
			name:    "v6 without obfs allowed",
			ext:     map[string]any{"version": 6},
			wantOK:  true,
			wantSub: []string{"version=6"},
			forbid:  []string{"obfs="},
		},
		{
			name:   "v4 rejects tls",
			ext:    map[string]any{"version": 4, "obfs": "tls"},
			wantOK: false,
		},
		{
			name:   "v5 rejects tls",
			ext:    map[string]any{"version": 5, "obfs": "tls"},
			wantOK: false,
		},
		{
			name:   "v6 rejects http",
			ext:    map[string]any{"version": 6, "obfs": "http"},
			wantOK: false,
		},
		{
			name:   "unknown obfs rejected",
			ext:    map[string]any{"version": 5, "obfs": "salamander"},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := contracts.SubscriptionSpec{
				Protocol:   contracts.ProtocolSnell,
				Host:       "snell.example.com",
				Port:       443,
				Password:   "psk-secret",
				NodeName:   "Snell=A,1",
				Extensions: tc.ext,
			}
			// Roundtrip through JSON to verify float64 version & extension types.
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var rtSpec contracts.SubscriptionSpec
			if err := json.Unmarshal(raw, &rtSpec); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}

			if gotSupport := c.supportsSpec(rtSpec); gotSupport != tc.wantOK {
				t.Fatalf("supportsSpec = %v, want %v", gotSupport, tc.wantOK)
			}
			line, ok := c.convertSpec(rtSpec)
			if ok != tc.wantOK {
				t.Fatalf("convertSpec ok = %v, want %v (line=%q)", ok, tc.wantOK, line)
			}
			if !tc.wantOK {
				return
			}
			if !strings.HasPrefix(line, "🌿 SNELL_Snell A 1 = snell,") {
				t.Errorf("expected sanitized name prefix, got %q", line)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(line, sub) {
					t.Errorf("line %q missing %q", line, sub)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(line, bad) {
					t.Errorf("line %q should not contain %q", line, bad)
				}
			}
		})
	}
}

func TestSurgeConvert_SnellUnsupportedObfsDoesNotTriggerDedupSuffix(t *testing.T) {
	c := &SurgeConverter{}
	specs := []contracts.SubscriptionSpec{
		{
			Protocol:   contracts.ProtocolSnell,
			Host:       "1.1.1.1",
			Port:       8000,
			Password:   "psk1",
			NodeName:   "Home",
			Extensions: map[string]any{"version": 5, "obfs": "tls"}, // unsupported on v5
		},
		{
			Protocol:   contracts.ProtocolSnell,
			Host:       "2.2.2.2",
			Port:       8000,
			Password:   "psk2",
			NodeName:   "Home",
			Extensions: map[string]any{"version": 5, "obfs": "http", "obfs_host": "bing.com"},
		},
	}
	out, err := c.Convert(specs)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], "🌿 SNELL_Home = snell,") {
		t.Errorf("unexpected dedup suffix when unsupported sibling skipped: %q", lines[0])
	}
	if !strings.Contains(lines[0], "obfs=http, obfs-host=bing.com") {
		t.Errorf("missing obfs params in %q", lines[0])
	}
}

package contracts_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestNormalizeInboundType(t *testing.T) {
	cases := []struct {
		raw     string
		want    contracts.InboundType
		wantErr bool
	}{
		{"", contracts.InboundTypeDirect, false},
		{"   ", contracts.InboundTypeDirect, false},
		{"direct", contracts.InboundTypeDirect, false},
		{" DIRECT ", contracts.InboundTypeDirect, false},
		{"chain", contracts.InboundTypeChain, false},
		{" Chain ", contracts.InboundTypeChain, false},
		{"socks", "", true},
		{"relay", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := contracts.NormalizeInboundType(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeInboundType(%q) = %q, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeInboundType(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("NormalizeInboundType(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestValidateInboundTag(t *testing.T) {
	valid := []string{
		"a",
		"vless-in_1.2",
		"Chain_SH.01-test",
		strings.Repeat("a", 64),
		"_single_underscore",
	}
	for _, tag := range valid {
		if err := contracts.ValidateInboundTag(tag); err != nil {
			t.Errorf("ValidateInboundTag(%q) unexpected error: %v", tag, err)
		}
	}

	invalid := []string{
		"",
		strings.Repeat("a", 65),
		"__",
		"__chain_out__",
		"__chain_out__:test",
		"bad,tag",
		"bad:tag",
		"bad/tag",
		"bad tag",
		"bad\ntag",
	}
	for _, tag := range invalid {
		if err := contracts.ValidateInboundTag(tag); err == nil {
			t.Errorf("ValidateInboundTag(%q) = nil, want error", tag)
		}
	}
}

func TestNormalizeGroups(t *testing.T) {
	t.Run("empty_and_whitespace", func(t *testing.T) {
		for _, in := range [][]string{nil, {}, {"", "   ", "\t"}} {
			got, err := contracts.NormalizeGroups(in)
			if err != nil {
				t.Fatalf("NormalizeGroups(%v) unexpected error: %v", in, err)
			}
			if len(got) != 0 {
				t.Errorf("NormalizeGroups(%v) = %v, want empty", in, got)
			}
		}
	})

	t.Run("trim_dedup_sort", func(t *testing.T) {
		got, err := contracts.NormalizeGroups([]string{" vip ", "", "home-sh", "vip", "  alpha.1_2  "})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"alpha.1_2", "home-sh", "vip"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("rejects_invalid_chars_or_length", func(t *testing.T) {
		for _, bad := range [][]string{
			{"good", "bad,group"},
			{"bad:group"},
			{"bad group"},
			{"bad\ngroup"},
			{strings.Repeat("x", 65)},
		} {
			_, err := contracts.NormalizeGroups(bad)
			if err == nil {
				t.Errorf("NormalizeGroups(%v) expected error, got nil", bad)
			} else if strings.Contains(err.Error(), "tag") {
				t.Errorf("NormalizeGroups(%v) error %q must not reference 'tag'", bad, err.Error())
			}
		}
	})
}

func TestChainRef_CloneIsEmptyAndJSON(t *testing.T) {
	var nilRef *contracts.ChainRef
	if !nilRef.IsEmpty() {
		t.Error("nil ChainRef should report IsEmpty() == true")
	}
	if nilRef.Clone() != nil {
		t.Error("nil ChainRef.Clone() should return nil")
	}

	empty := &contracts.ChainRef{}
	if !empty.IsEmpty() {
		t.Error("zero ChainRef should report IsEmpty() == true")
	}
	if cloned := empty.Clone(); cloned == nil || !cloned.IsEmpty() || cloned == empty {
		t.Errorf("zero ChainRef.Clone() = %+v, want distinct empty copy", cloned)
	}

	orig := &contracts.ChainRef{
		ExitNodeID:     "node-1",
		ExitNodeName:   "hk-edge",
		ExitContainer:  "hysteria",
		ExitInboundTag: "hy2-default",
		RelayID:        "relay-123",
	}
	if orig.IsEmpty() {
		t.Error("populated ChainRef should not be empty")
	}
	cloned := orig.Clone()
	if cloned == orig {
		t.Fatal("Clone() returned same pointer")
	}
	if !reflect.DeepEqual(cloned, orig) {
		t.Errorf("Clone() = %+v, want %+v", cloned, orig)
	}
	cloned.RelayID = "mutated"
	if orig.RelayID != "relay-123" {
		t.Error("mutating clone affected original ChainRef")
	}

	// Single non-empty field is not empty.
	for _, tc := range []contracts.ChainRef{
		{ExitNodeID: "id"},
		{ExitNodeName: "name"},
		{ExitContainer: "xray"},
		{ExitInboundTag: "tag"},
		{RelayID: "relay"},
	} {
		if tc.IsEmpty() {
			t.Errorf("ChainRef %+v should not be empty", tc)
		}
	}

	meta := contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		OutboundTag: "chain-hk",
		ChainRef:    orig,
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("json.Marshal(InboundMeta): %v", err)
	}
	var decoded contracts.InboundMeta
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(InboundMeta): %v", err)
	}
	if !reflect.DeepEqual(decoded.ChainRef, orig) {
		t.Errorf("JSON round-trip ChainRef = %+v, want %+v", decoded.ChainRef, orig)
	}
	if decoded.OutboundTag != "chain-hk" {
		t.Errorf("JSON round-trip OutboundTag = %q, want chain-hk", decoded.OutboundTag)
	}
}

package contracts_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestValidateOutboundTag(t *testing.T) {
	valid := []string{
		"a",
		"exit-hk_1.2",
		"SH_Exit.01-home",
		strings.Repeat("x", 64),
		"_single_underscore",
		"direct-1",
		"my-proxy",
		"global_exit",
		"api2",
		"blocklist",
	}
	for _, tag := range valid {
		if err := contracts.ValidateOutboundTag(tag); err != nil {
			t.Errorf("ValidateOutboundTag(%q) unexpected error: %v", tag, err)
		}
	}

	invalid := []string{
		"",
		strings.Repeat("x", 65),
		"__",
		"__out__",
		"__out__:hk",
		"__chain_out__:in1",
		"bad,tag",
		"bad:tag",
		"bad/tag",
		"bad tag",
		"bad\ntag",
		"direct", "DIRECT", "Direct",
		"block", "BLOCK", "Block",
		"reject", "REJECT", "ReJeCt",
		"api", "API", "Api",
		"proxy", "PROXY", "Proxy",
		"pass", "PASS", "Pass",
		"compatible", "COMPATIBLE", "Compatible",
		"global", "GLOBAL", "Global",
	}
	for _, tag := range invalid {
		if err := contracts.ValidateOutboundTag(tag); err == nil {
			t.Errorf("ValidateOutboundTag(%q) = nil, want error", tag)
		}
	}
}

func TestOutboundSpec_JSONOmitsURI(t *testing.T) {
	const secretURI = "vless://super-secret-uuid@1.2.3.4:443?security=reality#exit"
	spec := contracts.OutboundSpec{
		Tag:           "hk-exit",
		ContainerType: contracts.ContainerXray,
		URI:           secretURI,
		Remark:        "HK Exit",
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "node-2",
			ExitNodeName:   "hk",
			ExitContainer:  "xray",
			ExitInboundTag: "vless-in",
			RelayID:        "relay-1",
		},
		ManagedBy: "chain_inbound",
		CreatedAt: 1700000001,
		UpdatedAt: 1700000002,
	}

	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("json.Marshal(OutboundSpec): %v", err)
	}
	encoded := string(raw)
	if strings.Contains(encoded, secretURI) {
		t.Fatalf("marshaled JSON leaked URI: %s", encoded)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("json.Unmarshal(map): %v", err)
	}
	if _, exists := fields["uri"]; exists {
		t.Fatalf("marshaled JSON must not contain \"uri\" key: %s", encoded)
	}
	if _, exists := fields["URI"]; exists {
		t.Fatalf("marshaled JSON must not contain \"URI\" key: %s", encoded)
	}

	// Unmarshaling JSON carrying a uri field must not populate URI.
	input := `{"tag":"hk-exit","container_type":"xray","uri":"socks5://secret:pass@1.2.3.4:1080","remark":"HK Exit"}`
	var decoded contracts.OutboundSpec
	if err := json.Unmarshal([]byte(input), &decoded); err != nil {
		t.Fatalf("json.Unmarshal(OutboundSpec): %v", err)
	}
	if decoded.URI != "" {
		t.Fatalf("decoded.URI = %q, want empty", decoded.URI)
	}
	if decoded.Tag != "hk-exit" || decoded.ContainerType != contracts.ContainerXray || decoded.Remark != "HK Exit" {
		t.Fatalf("unexpected decoded OutboundSpec: %+v", decoded)
	}
}

func TestOutboundSpec_CloneDeepCopiesChainRef(t *testing.T) {
	noRef := contracts.OutboundSpec{
		Tag:           "standalone",
		ContainerType: contracts.ContainerXray,
		URI:           "socks5://127.0.0.1:1080",
	}
	noRefClone := noRef.Clone()
	if noRefClone.ChainRef != nil {
		t.Fatalf("Clone() with nil ChainRef got %+v, want nil", noRefClone.ChainRef)
	}
	if !reflect.DeepEqual(noRefClone, noRef) {
		t.Fatalf("Clone() mismatch: got %+v, want %+v", noRefClone, noRef)
	}

	orig := contracts.OutboundSpec{
		Tag:           "hk-exit",
		ContainerType: contracts.ContainerXray,
		URI:           "ss://method:pass@1.2.3.4:8388",
		Remark:        "HK",
		ChainRef: &contracts.ChainRef{
			ExitNodeID:     "node-1",
			ExitNodeName:   "hk",
			ExitContainer:  "xray",
			ExitInboundTag: "in-1",
			RelayID:        "relay-1",
		},
		ManagedBy: "chain_inbound",
		CreatedAt: 100,
		UpdatedAt: 200,
	}
	cloned := orig.Clone()
	if cloned.ChainRef == orig.ChainRef {
		t.Fatal("Clone() returned same ChainRef pointer")
	}
	if !reflect.DeepEqual(cloned, orig) {
		t.Fatalf("Clone() = %+v, want %+v", cloned, orig)
	}
	cloned.ChainRef.RelayID = "relay-mutated"
	cloned.URI = "mutated"
	if orig.ChainRef.RelayID != "relay-1" {
		t.Errorf("mutating clone ChainRef modified original: got %q", orig.ChainRef.RelayID)
	}
	if orig.URI != "ss://method:pass@1.2.3.4:8388" {
		t.Errorf("mutating clone URI modified original: got %q", orig.URI)
	}
}

func TestOutboundSentinelErrors(t *testing.T) {
	errs := []error{
		contracts.ErrOutboundExists,
		contracts.ErrOutboundNotFound,
		contracts.ErrOutboundNotSupported,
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
}

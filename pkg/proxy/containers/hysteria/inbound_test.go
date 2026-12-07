package hysteria

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/store"
)

func TestHysteriaInbound_DefaultConfigAndBuildDetail(t *testing.T) {
	var cfg HysteriaConfig
	if err := cfg.Decode(nil); err != nil {
		t.Fatalf("HysteriaConfig.Decode(nil): %v", err)
	}

	hc, err := NewHysteriaContainer(cfg, WithHTTPPort(8080))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	rawInb, err := hc.GetInboundConfig(defaultInboundTag)
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	inb, ok := rawInb.(*HysteriaInbound)
	if !ok {
		t.Fatalf("expected *HysteriaInbound, got %T", rawInb)
	}

	if inb.Tag() != defaultInboundTag {
		t.Errorf("Tag() = %q, want %q", inb.Tag(), defaultInboundTag)
	}
	if inb.Protocol() != contracts.ProtocolHysteria2 {
		t.Errorf("Protocol() = %q, want %q", inb.Protocol(), contracts.ProtocolHysteria2)
	}
	if inb.Port() != 9443 {
		t.Errorf("Port() = %d, want 9443", inb.Port())
	}
	if inb.ListenAddr() != "127.0.0.1" {
		t.Errorf("ListenAddr() = %q, want 127.0.0.1", inb.ListenAddr())
	}
	if inb.ConfiguredListen() != "0.0.0.0" {
		t.Errorf("ConfiguredListen() = %q, want 0.0.0.0", inb.ConfiguredListen())
	}
	if inb.Transport() != contracts.TransportQUIC {
		t.Errorf("Transport() = %q, want %q", inb.Transport(), contracts.TransportQUIC)
	}
	if inb.Security() != contracts.SecurityTLS {
		t.Errorf("Security() = %q, want %q", inb.Security(), contracts.SecurityTLS)
	}
	if inb.AuthType() != "http" {
		t.Errorf("AuthType() = %q, want http", inb.AuthType())
	}
	if inb.AuthCallbackPort() != 8080 {
		t.Errorf("AuthCallbackPort() = %d, want 8080", inb.AuthCallbackPort())
	}
	if inb.Version() != "app/v2.7.1" {
		t.Errorf("Version() = %q, want app/v2.7.1", inb.Version())
	}
	if !inb.Enabled() {
		t.Error("Enabled() = false, want true")
	}
	if err := inb.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}

	list := hc.ListInboundConfigs()
	if len(list) != 1 || list[0].Tag() != defaultInboundTag {
		t.Fatalf("ListInboundConfigs() = %+v, want single %q", list, defaultInboundTag)
	}

	meta, found := hc.GetInboundMeta(defaultInboundTag)
	if !found {
		t.Fatal("GetInboundMeta returned false")
	}

	detail, err := inbound.BuildDetail(contracts.ContainerHysteria, rawInb, &meta, nil)
	if err != nil {
		t.Fatalf("inbound.BuildDetail: %v", err)
	}
	if detail.Container != contracts.ContainerHysteria {
		t.Errorf("detail.Container = %q, want hysteria", detail.Container)
	}
	if detail.Tag != defaultInboundTag {
		t.Errorf("detail.Tag = %q, want %q", detail.Tag, defaultInboundTag)
	}
	if detail.Protocol != contracts.ProtocolHysteria2 {
		t.Errorf("detail.Protocol = %q, want hysteria2", detail.Protocol)
	}
	if detail.Port != 9443 {
		t.Errorf("detail.Port = %d, want 9443", detail.Port)
	}
	if detail.ListenAddr != "127.0.0.1" {
		t.Errorf("detail.ListenAddr = %q, want 127.0.0.1", detail.ListenAddr)
	}
	if detail.Transport != contracts.TransportQUIC {
		t.Errorf("detail.Transport = %q, want quic", detail.Transport)
	}
	if detail.Security != contracts.SecurityTLS {
		t.Errorf("detail.Security = %q, want tls", detail.Security)
	}
	if detail.InboundType != contracts.InboundTypeDirect {
		t.Errorf("detail.InboundType = %q, want direct", detail.InboundType)
	}
	if detail.Extensions["configured_listen"] != "0.0.0.0" {
		t.Errorf("Extensions[configured_listen] = %v, want 0.0.0.0", detail.Extensions["configured_listen"])
	}
	if detail.Extensions["auth_type"] != "http" {
		t.Errorf("Extensions[auth_type] = %v, want http", detail.Extensions["auth_type"])
	}
	if detail.Extensions["auth_callback_port"] != 8080 {
		t.Errorf("Extensions[auth_callback_port] = %v, want 8080", detail.Extensions["auth_callback_port"])
	}
	if detail.Extensions["version"] != "app/v2.7.1" {
		t.Errorf("Extensions[version] = %v, want app/v2.7.1", detail.Extensions["version"])
	}
	if detail.Extensions["enabled"] != true {
		t.Errorf("Extensions[enabled] = %v, want true", detail.Extensions["enabled"])
	}

	// Verify ContainerMgr polymorphic GetInboundDetail & ListInboundDetails work with legacy alias.
	mgr := container.NewContainerMgr(nil, container.BuildOptions{})
	mgr.SetForTest(contracts.ContainerHysteria, hc)

	mgrDetail, err := mgr.GetInboundDetail(defaultInboundTag, "hysteria2", nil)
	if err != nil {
		t.Fatalf("ContainerMgr.GetInboundDetail: %v", err)
	}
	if mgrDetail.Transport != contracts.TransportQUIC || mgrDetail.Security != contracts.SecurityTLS {
		t.Errorf("mgrDetail transport/security = (%q, %q), want (quic, tls)", mgrDetail.Transport, mgrDetail.Security)
	}
	listed, err := mgr.ListInboundDetails("", nil)
	if err != nil {
		t.Fatalf("ContainerMgr.ListInboundDetails: %v", err)
	}
	if len(listed) != 1 || listed[0].Tag != defaultInboundTag {
		t.Fatalf("unexpected ListInboundDetails: %+v", listed)
	}
}

func TestHysteriaInbound_ConfigCombinations(t *testing.T) {
	t.Run("direct cert_file and key_file with custom fields", func(t *testing.T) {
		sm, _, um := newIsolationTestDeps(t, nil)
		if err := um.AddUserForTest("alice", nil); err != nil {
			t.Fatalf("AddUserForTest: %v", err)
		}

		cfg := HysteriaConfig{
			Listen:   "10.20.30.40",
			Port:     18443,
			CertFile: "/etc/certs/hy.crt",
			KeyFile:  "/etc/certs/hy.key",
			Version:  "app/v2.8.0",
		}
		hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithUserManager(um), WithHTTPPort(9091))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("Restore: %v", err)
		}

		rawInb, err := hc.GetInboundConfig(defaultInboundTag)
		if err != nil {
			t.Fatalf("GetInboundConfig: %v", err)
		}
		inb := rawInb.(*HysteriaInbound)
		if inb.Port() != 18443 || inb.ListenAddr() != "127.0.0.1" {
			t.Errorf("Port/ListenAddr = (%d, %q), want (18443, 127.0.0.1)", inb.Port(), inb.ListenAddr())
		}
		if inb.ConfiguredListen() != "10.20.30.40" {
			t.Errorf("ConfiguredListen() = %q, want 10.20.30.40", inb.ConfiguredListen())
		}
		if inb.CertFile() != "/etc/certs/hy.crt" || inb.KeyFile() != "/etc/certs/hy.key" {
			t.Errorf("CertFile/KeyFile = (%q, %q)", inb.CertFile(), inb.KeyFile())
		}
		if inb.AuthCallbackPort() != 9091 || inb.Version() != "app/v2.8.0" {
			t.Errorf("AuthCallbackPort/Version = (%d, %q)", inb.AuthCallbackPort(), inb.Version())
		}
		if err := inb.Validate(); err != nil {
			t.Errorf("Validate(): %v", err)
		}

		subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
			User: contracts.UserSpec{Username: "alice", AuthToken: "tok"},
			Host: "edge.example.com",
		})
		if err != nil {
			t.Fatalf("GetUserSubscriptions: %v", err)
		}
		if len(subs) != 1 || !strings.Contains(subs[0].URI, "insecure=1") {
			t.Fatalf("expected direct cert subscription with insecure=1, got %+v", subs)
		}
	})

	t.Run("domain-only ACME config", func(t *testing.T) {
		_, _, um := newIsolationTestDeps(t, nil)
		if err := um.AddUserForTest("alice", nil); err != nil {
			t.Fatalf("AddUserForTest: %v", err)
		}
		um.SetPortMappingForTest("alice", 19443, 24123)

		cfg := HysteriaConfig{
			Listen:  "0.0.0.0",
			Port:    19443,
			Domain:  "acme.example.com",
			Version: "app/v2.7.5",
		}
		hc, err := NewHysteriaContainer(cfg, WithUserManager(um), WithHTTPPort(18080))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}

		rawInb, err := hc.GetInboundConfig(defaultInboundTag)
		if err != nil {
			t.Fatalf("GetInboundConfig: %v", err)
		}
		inb := rawInb.(*HysteriaInbound)
		if inb.Domain() != "acme.example.com" || inb.Host() != "" {
			t.Errorf("Domain/Host = (%q, %q), want (acme.example.com, empty)", inb.Domain(), inb.Host())
		}
		if inb.CertFile() != "" || inb.KeyFile() != "" {
			t.Errorf("CertFile/KeyFile should be empty for ACME, got (%q, %q)", inb.CertFile(), inb.KeyFile())
		}
		if err := inb.Validate(); err != nil {
			t.Errorf("Validate(): %v", err)
		}

		subs, err := hc.GetUserSubscriptions(contracts.SubscriptionRequest{
			User: contracts.UserSpec{Username: "alice", AuthToken: "tok"},
			Host: "acme.example.com",
		})
		if err != nil {
			t.Fatalf("GetUserSubscriptions: %v", err)
		}
		if len(subs) != 1 || strings.Contains(subs[0].URI, "insecure=1") {
			t.Fatalf("ACME subscription must not include insecure=1: %+v", subs)
		}
	})

	t.Run("host fallback to domain via Decode, NewHysteriaContainer, and Init", func(t *testing.T) {
		var decoded HysteriaConfig
		if err := decoded.Decode(map[string]any{
			"host":    "decoded-host.example.com",
			"port":    10443,
			"listen":  "192.168.10.1",
			"version": "app/v2.6.9",
		}); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if decoded.Domain != "decoded-host.example.com" {
			t.Fatalf("Decode Domain = %q, want decoded-host.example.com", decoded.Domain)
		}

		hc, err := NewHysteriaContainer(HysteriaConfig{
			Host:    "direct-host.example.com",
			Port:    11443,
			Listen:  "172.16.0.5",
			Version: "app/v2.7.0",
		}, WithHTTPPort(8888))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		inb := hc.inbound
		if inb.Domain() != "direct-host.example.com" || inb.Host() != "direct-host.example.com" {
			t.Errorf("Domain/Host = (%q, %q), want direct-host.example.com", inb.Domain(), inb.Host())
		}
		if inb.Port() != 11443 || inb.ListenAddr() != "127.0.0.1" || inb.ConfiguredListen() != "172.16.0.5" {
			t.Errorf("Port/ListenAddr/ConfiguredListen = (%d, %q, %q)", inb.Port(), inb.ListenAddr(), inb.ConfiguredListen())
		}
		if inb.AuthCallbackPort() != 8888 || inb.Version() != "app/v2.7.0" {
			t.Errorf("AuthCallbackPort/Version = (%d, %q)", inb.AuthCallbackPort(), inb.Version())
		}

		// Init updates cfg and inbound while applying host->domain fallback and keeping explicit domain priority.
		if err := hc.Init(&HysteriaConfig{
			Host:    "init-host.example.com",
			Port:    12443,
			Listen:  "10.0.0.9",
			Version: "app/v2.7.2",
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		inbAfterInit := hc.inbound
		if inbAfterInit.Domain() != "init-host.example.com" || inbAfterInit.Host() != "init-host.example.com" {
			t.Errorf("after Init Domain/Host = (%q, %q)", inbAfterInit.Domain(), inbAfterInit.Host())
		}
		if inbAfterInit.Port() != 12443 || inbAfterInit.ConfiguredListen() != "10.0.0.9" || inbAfterInit.Version() != "app/v2.7.2" {
			t.Errorf("after Init Port/Listen/Version = (%d, %q, %q)", inbAfterInit.Port(), inbAfterInit.ConfiguredListen(), inbAfterInit.Version())
		}

		// Explicit Domain must not be overwritten by different Host.
		if err := hc.Init(&HysteriaConfig{
			Domain: "explicit-cert.example.com",
			Host:   "cdn-edge.example.com",
			Port:   13443,
		}); err != nil {
			t.Fatalf("Init explicit domain: %v", err)
		}
		if hc.inbound.Domain() != "explicit-cert.example.com" || hc.inbound.Host() != "cdn-edge.example.com" {
			t.Errorf("explicit Domain overwritten: Domain=%q Host=%q", hc.inbound.Domain(), hc.inbound.Host())
		}
	})
}

func TestHysteriaInbound_FastAdd_MetaAndRollback(t *testing.T) {
	sm, _, _ := newIsolationTestDeps(t, nil)
	hc, err := NewHysteriaContainer(HysteriaConfig{
		Listen:  "0.0.0.0",
		Port:    9443,
		Domain:  "hy.example.com",
		Version: "app/v2.7.1",
	}, WithStoreMgr(sm), WithHTTPPort(8080))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	// Custom tags & chain parameters rejected.
	for _, tc := range []struct {
		name   string
		tag    string
		params map[string]any
	}{
		{"custom tag", "hy-custom", nil},
		{"chain inbound_type", defaultInboundTag, map[string]any{"inbound_type": "chain", "chain_uri": "socks5://1.2.3.4:1080"}},
		{"chain_uri with direct", defaultInboundTag, map[string]any{"inbound_type": "direct", "chain_uri": "hy2://pw@1.2.3.4:443"}},
		{"chain_uri alone", defaultInboundTag, map[string]any{"chain_uri": "socks5://1.2.3.4:1080"}},
		{"invalid access_tags", defaultInboundTag, map[string]any{"access_tags": []string{"bad tag"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := hc.FastAddInbound(tc.tag, tc.params); err == nil {
				t.Fatalf("FastAddInbound(%q, %v) expected error", tc.tag, tc.params)
			}
		})
	}

	// Valid FastAddInbound with access_tags, remark, and legacy ignored protocol params.
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{" vip ", "jp", "vip"},
		"remark":      "  JP Edge  ",
		"protocol":    "vless",
		"port":        uint32(443),
		"password":    "ignored-legacy",
		"obfs":        "salamander",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	rawInb, err := hc.GetInboundConfig(defaultInboundTag)
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	inb := rawInb.(*HysteriaInbound)
	if inb.Port() != 9443 || inb.Protocol() != contracts.ProtocolHysteria2 {
		t.Errorf("legacy ignored params mutated inbound: port=%d protocol=%q", inb.Port(), inb.Protocol())
	}
	if !reflect.DeepEqual(inb.AccessTags(), []string{"jp", "vip"}) || inb.Remark() != "JP Edge" {
		t.Errorf("inbound meta = (%v, %q), want ([jp vip], JP Edge)", inb.AccessTags(), inb.Remark())
	}

	meta, ok := hc.GetInboundMeta(defaultInboundTag)
	if !ok || !reflect.DeepEqual(meta.AccessTags, []string{"jp", "vip"}) || meta.Remark != "JP Edge" {
		t.Fatalf("GetInboundMeta = (%+v, %v)", meta, ok)
	}

	detail, err := inbound.BuildDetail(contracts.ContainerHysteria, inb, &meta, nil)
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}
	if !reflect.DeepEqual(detail.AccessTags, []string{"jp", "vip"}) || detail.Remark != "JP Edge" {
		t.Errorf("detail meta = (%v, %q)", detail.AccessTags, detail.Remark)
	}

	// Runtime SetInboundAccessTags update + DB persistence.
	if err := hc.SetInboundAccessTags(defaultInboundTag, []string{" pro ", "jp"}); err != nil {
		t.Fatalf("SetInboundAccessTags: %v", err)
	}
	if !reflect.DeepEqual(inb.AccessTags(), []string{"jp", "pro"}) {
		t.Errorf("inb.AccessTags() = %v, want [jp pro]", inb.AccessTags())
	}

	// Rollback on DB error for both SetInboundAccessTags and FastAddInbound.
	_ = sm.Close()
	if err := hc.SetInboundAccessTags(defaultInboundTag, []string{"broken"}); err == nil {
		t.Fatal("expected SetInboundAccessTags error when DB closed")
	}
	if !reflect.DeepEqual(inb.AccessTags(), []string{"jp", "pro"}) {
		t.Errorf("inb.AccessTags() did not roll back: %v", inb.AccessTags())
	}
	metaAfterTagFail, _ := hc.GetInboundMeta(defaultInboundTag)
	if !reflect.DeepEqual(metaAfterTagFail.AccessTags, []string{"jp", "pro"}) {
		t.Errorf("GetInboundMeta did not roll back: %v", metaAfterTagFail.AccessTags)
	}

	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"broken"},
		"remark":      "ShouldRollback",
	}); err == nil {
		t.Fatal("expected FastAddInbound error when DB closed")
	}
	if !reflect.DeepEqual(inb.AccessTags(), []string{"jp", "pro"}) || inb.Remark() != "JP Edge" {
		t.Errorf("FastAddInbound did not roll back inbound state: tags=%v remark=%q", inb.AccessTags(), inb.Remark())
	}
}

func TestHysteriaInbound_ToNativeFromNative_AndExplicitConfigWins(t *testing.T) {
	t.Run("full round-trip", func(t *testing.T) {
		orig := NewHysteriaInbound(
			defaultInboundTag,
			14443,
			WithInboundConfiguredListen("0.0.0.0"),
			WithInboundDomain("hy.example.com"),
			WithInboundHost("cdn.example.com"),
			WithInboundCertFiles("/etc/hy/cert.pem", "/etc/hy/key.pem"),
			WithInboundAuthType("http"),
			WithInboundAuthCallbackPort(8081),
			WithInboundVersion("app/v2.7.1"),
			WithInboundEnabled(false),
		)

		raw, err := orig.ToNative()
		if err != nil {
			t.Fatalf("ToNative: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		for _, key := range []string{
			"tag", "protocol", "port", "listen", "listen_addr",
			"domain", "host", "cert_file", "key_file",
			"auth_type", "auth_callback_port", "version", "enabled",
		} {
			if _, exists := m[key]; !exists {
				t.Errorf("ToNative missing canonical key %q in %s", key, string(raw))
			}
		}
		if m["listen"] != "0.0.0.0" || m["listen_addr"] != "127.0.0.1" || m["enabled"] != false {
			t.Errorf("unexpected listen/enabled fields in ToNative: %+v", m)
		}

		restored, err := FromNative(raw)
		if err != nil {
			t.Fatalf("FromNative: %v", err)
		}
		if restored.Tag() != orig.Tag() ||
			restored.Protocol() != orig.Protocol() ||
			restored.Port() != orig.Port() ||
			restored.ListenAddr() != "127.0.0.1" ||
			restored.ConfiguredListen() != orig.ConfiguredListen() ||
			restored.Domain() != orig.Domain() ||
			restored.Host() != orig.Host() ||
			restored.CertFile() != orig.CertFile() ||
			restored.KeyFile() != orig.KeyFile() ||
			restored.AuthType() != orig.AuthType() ||
			restored.AuthCallbackPort() != orig.AuthCallbackPort() ||
			restored.Version() != orig.Version() ||
			restored.Enabled() != orig.Enabled() {
			t.Fatalf("FromNative round-trip mismatch:\n  orig=%+v\n  got=%+v", orig.Extra(), restored.Extra())
		}
	})

	t.Run("legacy minimal JSON records", func(t *testing.T) {
		legacy := `{"tag":"hysteria-default","protocol":"hysteria2","port":9443,"listen":"0.0.0.0","domain":"legacy.example.com","enabled":true}`
		inb, err := FromNative([]byte(legacy))
		if err != nil {
			t.Fatalf("FromNative(legacy): %v", err)
		}
		if inb.Port() != 9443 || inb.ConfiguredListen() != "0.0.0.0" || inb.ListenAddr() != "127.0.0.1" {
			t.Errorf("unexpected port/listen: port=%d configured=%q listen=%q", inb.Port(), inb.ConfiguredListen(), inb.ListenAddr())
		}
		if inb.Domain() != "legacy.example.com" || inb.AuthType() != "http" || !inb.Enabled() {
			t.Errorf("unexpected domain/auth/enabled: %+v", inb.Extra())
		}

		// Minimal record without protocol and enabled defaults cleanly.
		minimal := `{"tag":"hysteria-default","port":8443,"listen":"127.0.0.1"}`
		inbMin, err := FromNative([]byte(minimal))
		if err != nil {
			t.Fatalf("FromNative(minimal): %v", err)
		}
		if inbMin.Protocol() != contracts.ProtocolHysteria2 || !inbMin.Enabled() || inbMin.AuthType() != "http" {
			t.Errorf("unexpected minimal defaults: proto=%q extra=%+v", inbMin.Protocol(), inbMin.Extra())
		}
	})

	t.Run("restore from zero config populates all fields", func(t *testing.T) {
		sm, _, _ := newIsolationTestDeps(t, nil)
		stored := NewHysteriaInbound(
			defaultInboundTag,
			8443,
			WithInboundConfiguredListen("10.0.0.1"),
			WithInboundDomain("stored.example.com"),
			WithInboundHost("stored-host.example.com"),
			WithInboundCertFiles("/stored/cert.pem", "/stored/key.pem"),
			WithInboundAuthCallbackPort(7777),
			WithInboundVersion("app/v2.6.0"),
			WithInboundEnabled(true),
		)
		native, err := stored.ToNative()
		if err != nil {
			t.Fatalf("ToNative: %v", err)
		}
		if err := sm.InboundStore().Save(&store.InboundRecord{
			Tag:           defaultInboundTag,
			ContainerType: string(contracts.ContainerHysteria),
			CertSource:    "none",
			NativeJSON:    native,
			InboundType:   string(contracts.InboundTypeDirect),
			AccessTags:    []string{"vip"},
			Remark:        "StoredRemark",
		}); err != nil {
			t.Fatalf("InboundStore.Save: %v", err)
		}

		hc, err := NewHysteriaContainer(HysteriaConfig{}, WithStoreMgr(sm))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		inb := hc.inbound
		if inb.Port() != 8443 || inb.ConfiguredListen() != "10.0.0.1" ||
			inb.Domain() != "stored.example.com" || inb.Host() != "stored-host.example.com" ||
			inb.CertFile() != "/stored/cert.pem" || inb.KeyFile() != "/stored/key.pem" ||
			inb.AuthCallbackPort() != 7777 || inb.Version() != "app/v2.6.0" {
			t.Fatalf("restored fields mismatch: %+v", inb.Extra())
		}
		meta, ok := hc.GetInboundMeta(defaultInboundTag)
		if !ok || !reflect.DeepEqual(meta.AccessTags, []string{"vip"}) || meta.Remark != "StoredRemark" {
			t.Fatalf("restored meta mismatch: %+v (ok=%v)", meta, ok)
		}
	})

	t.Run("explicit config wins over stored values", func(t *testing.T) {
		sm, _, _ := newIsolationTestDeps(t, nil)
		stored := NewHysteriaInbound(
			defaultInboundTag,
			8443,
			WithInboundConfiguredListen("10.0.0.1"),
			WithInboundDomain("stored.example.com"),
			WithInboundHost("stored-host.example.com"),
			WithInboundCertFiles("/stored/cert.pem", "/stored/key.pem"),
			WithInboundAuthCallbackPort(7777),
			WithInboundVersion("app/v2.6.0"),
			WithInboundEnabled(true),
		)
		native, _ := stored.ToNative()
		if err := sm.InboundStore().Save(&store.InboundRecord{
			Tag:           defaultInboundTag,
			ContainerType: string(contracts.ContainerHysteria),
			CertSource:    "none",
			NativeJSON:    native,
			InboundType:   string(contracts.InboundTypeDirect),
			AccessTags:    []string{"vip"},
			Remark:        "StoredRemark",
		}); err != nil {
			t.Fatalf("InboundStore.Save: %v", err)
		}

		hc, err := NewHysteriaContainer(HysteriaConfig{
			Port:     19443,
			Listen:   "0.0.0.0",
			Domain:   "explicit.example.com",
			Host:     "explicit-host.example.com",
			CertFile: "/explicit/cert.pem",
			KeyFile:  "/explicit/key.pem",
			Version:  "app/v2.7.1",
		}, WithStoreMgr(sm), WithHTTPPort(8080))
		if err != nil {
			t.Fatalf("NewHysteriaContainer: %v", err)
		}
		if err := hc.Restore(context.Background()); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		inb := hc.inbound
		if inb.Port() != 19443 || inb.ConfiguredListen() != "0.0.0.0" ||
			inb.Domain() != "explicit.example.com" || inb.Host() != "explicit-host.example.com" ||
			inb.CertFile() != "/explicit/cert.pem" || inb.KeyFile() != "/explicit/key.pem" ||
			inb.AuthCallbackPort() != 8080 || inb.Version() != "app/v2.7.1" {
			t.Fatalf("explicit config did not win: %+v", inb.Extra())
		}
		if inb.ListenAddr() != "127.0.0.1" {
			t.Errorf("ListenAddr() = %q, want 127.0.0.1", inb.ListenAddr())
		}
	})
}

func TestHysteriaInbound_ConfigAndExtra_DefensiveCloning(t *testing.T) {
	inb := NewHysteriaInbound(
		defaultInboundTag,
		9443,
		WithInboundConfiguredListen("0.0.0.0"),
		WithInboundDomain("hy.example.com"),
		WithInboundHost("hy.example.com"),
		WithInboundAuthCallbackPort(8080),
		WithInboundVersion("app/v2.7.1"),
		WithInboundAccessTags([]string{"vip"}),
		WithInboundRemark("Main"),
	)

	cfg := inb.Config()
	cfg.Tag = "tampered"
	cfg.Port = 1111
	cfg.ListenAddr = "0.0.0.0"
	cfg.Extensions["domain"] = "tampered.example.com"
	cfg.Extensions["enabled"] = false
	cfg.Extensions["injected"] = "boom"

	extra := inb.Extra()
	extra["domain"] = "tampered-extra.example.com"
	extra["transport"] = "tcp"
	extra["injected2"] = "boom2"

	tags := inb.AccessTags()
	tags[0] = "tampered-tag"

	if inb.Tag() != defaultInboundTag || inb.Port() != 9443 || inb.ListenAddr() != "127.0.0.1" {
		t.Errorf("Config mutation affected inbound core fields: tag=%q port=%d listen=%q", inb.Tag(), inb.Port(), inb.ListenAddr())
	}
	if inb.Domain() != "hy.example.com" || !inb.Enabled() {
		t.Errorf("Config/Extra mutation affected domain/enabled: domain=%q enabled=%v", inb.Domain(), inb.Enabled())
	}
	if !reflect.DeepEqual(inb.AccessTags(), []string{"vip"}) {
		t.Errorf("AccessTags mutation affected internal slice: %v", inb.AccessTags())
	}

	freshExtra := inb.Extra()
	if freshExtra["domain"] != "hy.example.com" || freshExtra["transport"] != "quic" {
		t.Errorf("fresh Extra() affected: %+v", freshExtra)
	}
	if _, leaked := freshExtra["injected"]; leaked {
		t.Error("injected key leaked into fresh Extra()")
	}
	if _, leaked := freshExtra["injected2"]; leaked {
		t.Error("injected2 key leaked into fresh Extra()")
	}
}

func TestHysteriaInbound_RemoveAndReEnable(t *testing.T) {
	sm, _, _ := newIsolationTestDeps(t, nil)
	hc, err := NewHysteriaContainer(HysteriaConfig{
		Listen: "0.0.0.0",
		Port:   9443,
		Domain: "hy.example.com",
	}, WithStoreMgr(sm), WithHTTPPort(8080))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"vip"},
		"remark":      "Initial",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	if err := hc.RemoveInboundConfig("other-tag"); err == nil {
		t.Fatal("expected error removing non-default tag")
	}
	if err := hc.RemoveInboundConfig(defaultInboundTag); err != nil {
		t.Fatalf("RemoveInboundConfig: %v", err)
	}

	if _, err := hc.GetInboundConfig(defaultInboundTag); err == nil {
		t.Fatal("expected GetInboundConfig error while disabled")
	}
	if got := hc.ListInboundConfigs(); len(got) != 0 {
		t.Fatalf("expected empty ListInboundConfigs while disabled, got %+v", got)
	}
	if _, ok := hc.GetInboundMeta(defaultInboundTag); ok {
		t.Fatal("expected GetInboundMeta=false while disabled")
	}

	// Persisted NativeJSON must contain enabled=false compatible with isStoredInboundDisabled.
	rec, err := sm.InboundStore().Get(defaultInboundTag)
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get: rec=%v err=%v", rec, err)
	}
	var nativeMap map[string]any
	if err := json.Unmarshal(rec.NativeJSON, &nativeMap); err != nil {
		t.Fatalf("unmarshal stored NativeJSON: %v", err)
	}
	enabledVal, ok := nativeMap["enabled"].(bool)
	if !ok || enabledVal {
		t.Fatalf("expected persisted enabled=false bool, got %#v", nativeMap["enabled"])
	}

	// Simulated restart keeps disabled state.
	hc2, err := NewHysteriaContainer(HysteriaConfig{Listen: "0.0.0.0", Port: 9443}, WithStoreMgr(sm))
	if err != nil {
		t.Fatalf("NewHysteriaContainer 2: %v", err)
	}
	if err := hc2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore 2: %v", err)
	}
	if hc2.inbound.Enabled() || len(hc2.ListInboundConfigs()) != 0 {
		t.Fatal("restored container should remain disabled")
	}

	// Re-enable via FastAddInbound persists enabled=true.
	if err := hc2.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"pro"},
		"remark":      "ReEnabled",
	}); err != nil {
		t.Fatalf("re-enable FastAddInbound: %v", err)
	}
	inb2, err := hc2.GetInboundConfig(defaultInboundTag)
	if err != nil {
		t.Fatalf("GetInboundConfig after re-enable: %v", err)
	}
	if !inb2.(*HysteriaInbound).Enabled() {
		t.Fatal("expected Enabled() == true after re-enable")
	}
	rec2, err := sm.InboundStore().Get(defaultInboundTag)
	if err != nil {
		t.Fatalf("InboundStore.Get 2: %v", err)
	}
	var nativeMap2 map[string]any
	if err := json.Unmarshal(rec2.NativeJSON, &nativeMap2); err != nil {
		t.Fatalf("unmarshal stored NativeJSON 2: %v", err)
	}
	if enabledVal2, ok := nativeMap2["enabled"].(bool); !ok || !enabledVal2 {
		t.Fatalf("expected persisted enabled=true after re-enable, got %#v", nativeMap2["enabled"])
	}
}

func TestHysteriaInbound_ValidateErrors_AndCorruptFailClosed(t *testing.T) {
	t.Run("Validate error cases", func(t *testing.T) {
		var nilInb *HysteriaInbound
		if err := nilInb.Validate(); !errors.Is(err, inbound.ErrInvalidConfig) {
			t.Errorf("nil Validate() = %v, want ErrInvalidConfig", err)
		}

		cases := []struct {
			name    string
			inb     *HysteriaInbound
			wantErr error
		}{
			{
				name:    "empty tag",
				inb:     NewHysteriaInbound("", 9443),
				wantErr: inbound.ErrInboundTagRequired,
			},
			{
				name:    "reserved __ tag prefix",
				inb:     NewHysteriaInbound("__internal", 9443),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "invalid tag characters",
				inb:     NewHysteriaInbound("bad tag!", 9443),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "port zero",
				inb:     NewHysteriaInbound(defaultInboundTag, 0),
				wantErr: inbound.ErrInboundPortOutOfRange,
			},
			{
				name:    "port below 100",
				inb:     NewHysteriaInbound(defaultInboundTag, 99),
				wantErr: inbound.ErrInboundPortOutOfRange,
			},
			{
				name:    "port above 65535",
				inb:     NewHysteriaInbound(defaultInboundTag, 65536),
				wantErr: inbound.ErrInboundPortOutOfRange,
			},
			{
				name:    "cert_file without key_file",
				inb:     NewHysteriaInbound(defaultInboundTag, 9443, WithInboundCertFiles("/etc/cert.pem", "")),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "key_file without cert_file",
				inb:     NewHysteriaInbound(defaultInboundTag, 9443, WithInboundCertFiles("", "/etc/key.pem")),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "unsupported protocol",
				inb:     NewHysteriaInbound(defaultInboundTag, 9443, withInboundProtocol(contracts.ProtocolVMess)),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "negative auth_callback_port",
				inb:     NewHysteriaInbound(defaultInboundTag, 9443, WithInboundAuthCallbackPort(-1)),
				wantErr: inbound.ErrInvalidConfig,
			},
			{
				name:    "auth_callback_port above 65535",
				inb:     NewHysteriaInbound(defaultInboundTag, 9443, WithInboundAuthCallbackPort(70000)),
				wantErr: inbound.ErrInvalidConfig,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.inb.Validate()
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Validate() = %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
			})
		}

		// Port boundaries 100 and 65535 succeed.
		for _, p := range []uint32{100, 65535} {
			if err := NewHysteriaInbound(defaultInboundTag, p).Validate(); err != nil {
				t.Errorf("port %d should be valid, got %v", p, err)
			}
		}
	})

	t.Run("FromNative rejects corrupt payloads", func(t *testing.T) {
		badPayloads := []string{
			"",
			"null",
			"[]",
			"{not-json",
			`{"tag":"hysteria-default","port":9443,"enabled":"false"}`,
			`{"tag":"hysteria-default","port":9443,"enabled":null}`,
			`{"tag":"hysteria-default","port":9443,"enabled":1}`,
			`{"tag":"hysteria-default","port":0,"enabled":true}`,
			`{"tag":"hysteria-default","port":80,"enabled":true}`,
			`{"tag":"hysteria-default","port":70000,"enabled":true}`,
			`{"tag":"","port":9443,"enabled":true}`,
			`{"tag":"hysteria-default","protocol":"vmess","port":9443,"enabled":true}`,
			`{"tag":"hysteria-default","port":9443,"cert_file":"/only-cert.pem","enabled":true}`,
			`{"tag":"hysteria-default","port":9443,"key_file":"/only-key.pem","enabled":true}`,
		}
		for _, raw := range badPayloads {
			if _, err := FromNative([]byte(raw)); err == nil {
				t.Errorf("FromNative(%q) expected error, got nil", raw)
			}
		}
	})

	t.Run("corrupt persisted store fails closed", func(t *testing.T) {
		queries := []struct {
			name  string
			query string
		}{
			{"null enabled", `UPDATE inbounds SET native_json = '{"tag":"hysteria-default","port":9443,"enabled":null}' WHERE tag = ?`},
			{"mismatched cert_file", `UPDATE inbounds SET native_json = '{"tag":"hysteria-default","port":9443,"cert_file":"/a.crt","enabled":true}' WHERE tag = ?`},
			{"bad port", `UPDATE inbounds SET native_json = '{"tag":"hysteria-default","port":10,"enabled":true}' WHERE tag = ?`},
		}
		for _, tc := range queries {
			t.Run(tc.name, func(t *testing.T) {
				sm, _, _ := newIsolationTestDeps(t, nil)
				hc, err := NewHysteriaContainer(HysteriaConfig{Port: 9443}, WithStoreMgr(sm))
				if err != nil {
					t.Fatalf("NewHysteriaContainer: %v", err)
				}
				if err := hc.FastAddInbound(defaultInboundTag, nil); err != nil {
					t.Fatalf("FastAddInbound: %v", err)
				}
				if _, err := sm.DB().DB().Exec(tc.query, defaultInboundTag); err != nil {
					t.Fatalf("corrupt SQL: %v", err)
				}
				if err := hc.Restore(context.Background()); err == nil {
					t.Fatalf("expected Restore error for %s", tc.name)
				}
				if hc.inbound.Enabled() || len(hc.ListInboundConfigs()) != 0 {
					t.Fatal("inbound must fail closed on corrupt persisted record")
				}
				if _, ok := hc.GetInboundMeta(defaultInboundTag); ok {
					t.Fatal("GetInboundMeta must be false when fail-closed")
				}
			})
		}
	})
}

func TestHysteriaInbound_SecurityInvariant_NoTrafficStatsLeak(t *testing.T) {
	const secret = "super-secret-hy-stats-token-999"
	sm, _, _ := newIsolationTestDeps(t, nil)

	cfg := HysteriaConfig{
		Listen:             "0.0.0.0",
		Port:               9443,
		Domain:             "hy.example.com",
		Host:               "hy.example.com",
		TrafficStatsPort:   19999,
		TrafficStatsSecret: secret,
		Version:            "app/v2.7.1",
	}
	hc, err := NewHysteriaContainer(cfg, WithStoreMgr(sm), WithHTTPPort(8080))
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"vip"},
		"remark":      "SecCheck",
	}); err != nil {
		t.Fatalf("FastAddInbound: %v", err)
	}

	rawInb, err := hc.GetInboundConfig(defaultInboundTag)
	if err != nil {
		t.Fatalf("GetInboundConfig: %v", err)
	}
	inb := rawInb.(*HysteriaInbound)

	assertNoLeak := func(where string, payload []byte) {
		t.Helper()
		s := string(payload)
		for _, forbidden := range []string{secret, "traffic_stats_secret", "traffic_stats_port", "19999"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("%s leaked %q: %s", where, forbidden, s)
			}
		}
	}

	nativeBytes, err := inb.ToNative()
	if err != nil {
		t.Fatalf("ToNative: %v", err)
	}
	assertNoLeak("ToNative()", nativeBytes)

	cfgBytes, err := json.Marshal(inb.Config())
	if err != nil {
		t.Fatalf("Marshal(Config()): %v", err)
	}
	assertNoLeak("Config()", cfgBytes)

	extraBytes, err := json.Marshal(inb.Extra())
	if err != nil {
		t.Fatalf("Marshal(Extra()): %v", err)
	}
	assertNoLeak("Extra()", extraBytes)

	meta, _ := hc.GetInboundMeta(defaultInboundTag)
	detail, err := inbound.BuildDetail(contracts.ContainerHysteria, inb, &meta, nil)
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}
	detailBytes, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("Marshal(Detail): %v", err)
	}
	assertNoLeak("BuildDetail", detailBytes)

	sanitized := inbound.SanitizeDetailJSONForMCP(string(detailBytes))
	assertNoLeak("SanitizeDetailJSONForMCP", []byte(sanitized))

	rec, err := sm.InboundStore().Get(defaultInboundTag)
	if err != nil || rec == nil {
		t.Fatalf("InboundStore.Get: rec=%v err=%v", rec, err)
	}
	assertNoLeak("SQLite NativeJSON", rec.NativeJSON)

	// Even if a legacy/external JSON contains traffic_stats_secret/port, FromNative drops them.
	injected := `{"tag":"hysteria-default","protocol":"hysteria2","port":9443,"listen":"0.0.0.0","traffic_stats_secret":"injected-secret","traffic_stats_port":19999,"enabled":true}`
	deserialized, err := FromNative([]byte(injected))
	if err != nil {
		t.Fatalf("FromNative(injected): %v", err)
	}
	reSerialized, err := deserialized.ToNative()
	if err != nil {
		t.Fatalf("deserialized.ToNative: %v", err)
	}
	if strings.Contains(string(reSerialized), "injected-secret") || strings.Contains(string(reSerialized), "traffic_stats") {
		t.Fatalf("FromNative failed to strip traffic_stats fields: %s", string(reSerialized))
	}
}

func TestHysteriaInbound_SettersSyncDefaultInbound(t *testing.T) {
	inb := NewHysteriaInbound("hy-orig", 9443)

	inb.SetTag("hy-renamed")
	if got := inb.Tag(); got != "hy-renamed" {
		t.Fatalf("Tag() = %q, want %q", got, "hy-renamed")
	}
	if got := inb.DefaultInbound.Tag(); got != "hy-renamed" {
		t.Fatalf("DefaultInbound.Tag() = %q, want %q", got, "hy-renamed")
	}

	inb.SetProtocol(contracts.Protocol("hy2-custom"))
	if got := inb.Protocol(); got != contracts.Protocol("hy2-custom") {
		t.Fatalf("Protocol() = %q, want %q", got, "hy2-custom")
	}
	if got := inb.DefaultInbound.Protocol(); got != contracts.Protocol("hy2-custom") {
		t.Fatalf("DefaultInbound.Protocol() = %q, want %q", got, "hy2-custom")
	}

	inb.SetPort(19443)
	if got := inb.Port(); got != 19443 {
		t.Fatalf("Port() = %d, want 19443", got)
	}
	if got := inb.DefaultInbound.Port(); got != 19443 {
		t.Fatalf("DefaultInbound.Port() = %d, want 19443", got)
	}

	inb.SetListenAddr("0.0.0.0")
	if got := inb.ListenAddr(); got != "127.0.0.1" {
		t.Fatalf("ListenAddr() = %q, want 127.0.0.1", got)
	}
	if got := inb.DefaultInbound.ListenAddr(); got != "127.0.0.1" {
		t.Fatalf("DefaultInbound.ListenAddr() = %q, want 127.0.0.1", got)
	}
}

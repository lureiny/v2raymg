package snell

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnellInbound_DefaultConfigAndBuildDetail(t *testing.T) {
	var cfg SnellConfig
	require.NoError(t, cfg.Decode(nil))

	assert.Equal(t, 16160, cfg.Port)
	assert.Equal(t, "v5.0.1", cfg.Version)
	assert.Equal(t, "127.0.0.1", cfg.Listen)
	assert.Len(t, cfg.PSK, 32)

	sc, err := NewSnellContainer(cfg)
	require.NoError(t, err)

	inb, err := sc.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	require.NotNil(t, inb)

	snellInb, ok := inb.(*SnellInbound)
	require.True(t, ok, "GetInboundConfig must return *SnellInbound")

	var tsp inbound.TransportSecurityProvider = snellInb
	assert.Equal(t, contracts.TransportTCP, tsp.Transport())
	assert.Equal(t, contracts.SecurityNone, tsp.Security())
	assert.Equal(t, defaultInboundTag, snellInb.Tag())
	assert.Equal(t, contracts.ProtocolSnell, snellInb.Protocol())
	assert.Equal(t, uint32(16160), snellInb.Port())
	assert.Equal(t, "127.0.0.1", snellInb.ListenAddr())
	assert.Equal(t, "v5.0.1", snellInb.Version())
	assert.Equal(t, cfg.PSK, snellInb.PSK())
	assert.False(t, snellInb.IPv6())
	assert.True(t, snellInb.Enabled())
	assert.Equal(t, "127.0.0.1", snellInb.ConfiguredListen())
	require.NoError(t, snellInb.Validate())

	list := sc.ListInboundConfigs()
	require.Len(t, list, 1)
	assert.Same(t, snellInb, list[0])

	meta, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)

	detail, err := inbound.BuildDetail(contracts.ContainerSnell, inb, &meta, nil)
	require.NoError(t, err)
	assert.Equal(t, contracts.ContainerSnell, detail.Container)
	assert.Equal(t, defaultInboundTag, detail.Tag)
	assert.Equal(t, contracts.ProtocolSnell, detail.Protocol)
	assert.Equal(t, uint32(16160), detail.Port)
	assert.Equal(t, "127.0.0.1", detail.ListenAddr)
	assert.Equal(t, contracts.TransportTCP, detail.Transport)
	assert.Equal(t, contracts.SecurityNone, detail.Security)
	assert.Equal(t, contracts.InboundTypeDirect, detail.InboundType)
	assert.Equal(t, map[string]any{
		"transport":         "tcp",
		"security":          "none",
		"version":           "v5.0.1",
		"ipv6":              false,
		"enabled":           true,
		"configured_listen": "127.0.0.1",
		"inbound_type":      "direct",
	}, detail.Extensions)

	var nativeMap map[string]any
	require.NoError(t, json.Unmarshal(detail.Native, &nativeMap))
	assert.Equal(t, defaultInboundTag, nativeMap["tag"])
	assert.Equal(t, "snell", nativeMap["protocol"])
	assert.Equal(t, float64(16160), nativeMap["port"])
	assert.Equal(t, "127.0.0.1", nativeMap["listen"])
	assert.Equal(t, cfg.PSK, nativeMap["psk"])
	assert.Equal(t, "v5.0.1", nativeMap["version"])
	assert.Equal(t, false, nativeMap["ipv6"])
	assert.Equal(t, true, nativeMap["enabled"])
	assert.Equal(t, "127.0.0.1", nativeMap["configured_listen"])

	// Verify ContainerMgr.GetInboundDetail and ListInboundDetails end-to-end.
	mgr := container.NewContainerMgr(nil, container.BuildOptions{})
	mgr.SetForTest(contracts.ContainerSnell, sc)

	mgrDetail, err := mgr.GetInboundDetail(defaultInboundTag, "snell", nil)
	require.NoError(t, err)
	assert.Equal(t, detail, mgrDetail)

	mgrDetails, err := mgr.ListInboundDetails("", nil)
	require.NoError(t, err)
	require.Len(t, mgrDetails, 1)
	assert.Equal(t, detail, mgrDetails[0])
}

func TestSnellInbound_CustomConfigsAndLoopbackListen(t *testing.T) {
	cases := []struct {
		name             string
		cfg              SnellConfig
		wantPort         uint32
		wantVersion      string
		wantPSK          string
		wantConfigListen string
		wantOmitCfgList  bool
	}{
		{
			name: "custom port v4.0.1 custom psk 0.0.0.0 listen",
			cfg: SnellConfig{
				Listen:  "0.0.0.0",
				Port:    26160,
				PSK:     "custom-psk-v4",
				Version: "v4.0.1",
			},
			wantPort:         26160,
			wantVersion:      "v4.0.1",
			wantPSK:          "custom-psk-v4",
			wantConfigListen: "0.0.0.0",
		},
		{
			name: "custom port v5.0.0 ipv6 wildcard listen",
			cfg: SnellConfig{
				Listen:  "::",
				Port:    36160,
				PSK:     "custom-psk-v5",
				Version: "v5.0.0",
			},
			wantPort:         36160,
			wantVersion:      "v5.0.0",
			wantPSK:          "custom-psk-v5",
			wantConfigListen: "::",
		},
		{
			name: "empty configured listen omitted in ToNative",
			cfg: SnellConfig{
				Listen:  "",
				Port:    16161,
				PSK:     "custom-psk-empty-listen",
				Version: "v5.0.1",
			},
			wantPort:         16161,
			wantVersion:      "v5.0.1",
			wantPSK:          "custom-psk-empty-listen",
			wantConfigListen: "",
			wantOmitCfgList:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, err := NewSnellContainer(tc.cfg)
			require.NoError(t, err)

			inb, err := sc.GetInboundConfig(defaultInboundTag)
			require.NoError(t, err)
			snellInb := inb.(*SnellInbound)

			assert.Equal(t, tc.wantPort, snellInb.Port())
			assert.Equal(t, tc.wantVersion, snellInb.Version())
			assert.Equal(t, tc.wantPSK, snellInb.PSK())
			assert.Equal(t, tc.wantConfigListen, snellInb.ConfiguredListen())
			assert.Equal(t, "127.0.0.1", snellInb.ListenAddr())

			// Even calling SetListenAddr does not override loopback runtime listen.
			snellInb.SetListenAddr(tc.wantConfigListen)
			assert.Equal(t, "127.0.0.1", snellInb.ListenAddr())

			ext := snellInb.Extra()
			assert.Equal(t, tc.wantConfigListen, ext["configured_listen"])
			assert.Equal(t, tc.wantVersion, ext["version"])

			rawNative, err := snellInb.ToNative()
			require.NoError(t, err)
			var m map[string]any
			require.NoError(t, json.Unmarshal(rawNative, &m))
			assert.Equal(t, "127.0.0.1", m["listen"])
			if tc.wantOmitCfgList {
				_, hasConfiguredListen := m["configured_listen"]
				assert.False(t, hasConfiguredListen, "configured_listen should be omitted when empty")
			} else {
				assert.Equal(t, tc.wantConfigListen, m["configured_listen"])
			}
		})
	}

	t.Run("Init updates inbound config and preserves runtime metadata", func(t *testing.T) {
		sc, err := NewSnellContainer(SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "p1", Version: "v5.0.0"})
		require.NoError(t, err)
		require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{
			"access_tags": []string{"vip"},
			"remark":      "KeepMe",
		}))
		sc.inbound.SetIPv6(true)

		require.Error(t, sc.Init(nil))
		require.Error(t, sc.Init("wrong-type"))

		require.NoError(t, sc.Init(&SnellConfig{
			Listen:  "0.0.0.0",
			Port:    28888,
			PSK:     "p2",
			Version: "v5.0.1",
		}))

		inb, err := sc.GetInboundConfig(defaultInboundTag)
		require.NoError(t, err)
		snellInb := inb.(*SnellInbound)
		assert.Equal(t, uint32(28888), snellInb.Port())
		assert.Equal(t, "p2", snellInb.PSK())
		assert.Equal(t, "v5.0.1", snellInb.Version())
		assert.Equal(t, "0.0.0.0", snellInb.ConfiguredListen())
		assert.Equal(t, "127.0.0.1", snellInb.ListenAddr())
		assert.True(t, snellInb.IPv6())
		assert.True(t, snellInb.Enabled())
		assert.Equal(t, []string{"vip"}, snellInb.AccessTags())
		assert.Equal(t, "KeepMe", snellInb.Remark())
	})
}

func TestSnellInbound_FastAddInbound_CombinationsAndRejections(t *testing.T) {
	sm, _, _ := newIsolationTestDeps(t, nil)
	sc, err := NewSnellContainer(
		SnellConfig{Listen: "0.0.0.0", Port: 16160, PSK: "fastadd-psk", Version: "v5.0.1"},
		WithStoreMgr(sm),
	)
	require.NoError(t, err)

	// Empty / nil params succeed on snell-default.
	require.NoError(t, sc.FastAddInbound(defaultInboundTag, nil))
	meta, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, contracts.InboundTypeDirect, meta.InboundType)
	assert.Empty(t, meta.AccessTags)
	assert.Empty(t, meta.Remark)

	require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{}))

	// With access_tags & remark.
	require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []any{" vip ", "hk", "vip", ""},
		"remark":      "  HK Edge  ",
	}))
	meta, ok = sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, []string{"hk", "vip"}, meta.AccessTags)
	assert.Equal(t, "HK Edge", meta.Remark)

	inb, err := sc.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	snellInb := inb.(*SnellInbound)
	assert.Equal(t, []string{"hk", "vip"}, snellInb.AccessTags())
	assert.Equal(t, "HK Edge", snellInb.Remark())

	rec, err := sm.InboundStore().Get(defaultInboundTag)
	require.NoError(t, err)
	require.NotNil(t, rec)
	restored, err := FromNative(rec.NativeJSON)
	require.NoError(t, err)
	assert.Equal(t, uint32(16160), restored.Port())
	assert.Equal(t, "fastadd-psk", restored.PSK())
	assert.Equal(t, "0.0.0.0", restored.ConfiguredListen())
	assert.True(t, restored.Enabled())

	// Rejections: custom tag & chain params & bad types.
	rejectCases := []struct {
		name   string
		tag    string
		params map[string]any
	}{
		{name: "empty tag", tag: "", params: nil},
		{name: "custom tag", tag: "snell-custom", params: nil},
		{name: "chain inbound_type", tag: defaultInboundTag, params: map[string]any{"inbound_type": "chain", "chain_uri": "socks5://1.2.3.4:1080"}},
		{name: "chain_uri without inbound_type", tag: defaultInboundTag, params: map[string]any{"chain_uri": "vmess://abc"}},
		{name: "direct with chain_uri", tag: defaultInboundTag, params: map[string]any{"inbound_type": "direct", "chain_uri": "trojan://pw@1.2.3.4:443"}},
		{name: "invalid inbound_type", tag: defaultInboundTag, params: map[string]any{"inbound_type": "relay"}},
		{name: "non-string inbound_type", tag: defaultInboundTag, params: map[string]any{"inbound_type": 123}},
		{name: "non-string chain_uri", tag: defaultInboundTag, params: map[string]any{"chain_uri": 123}},
		{name: "non-string remark", tag: defaultInboundTag, params: map[string]any{"remark": 123}},
		{name: "invalid access_tags element", tag: defaultInboundTag, params: map[string]any{"access_tags": []any{"ok", 42}}},
		{name: "invalid access_tags chars", tag: defaultInboundTag, params: map[string]any{"access_tags": []string{"bad tag"}}},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, sc.FastAddInbound(tc.tag, tc.params))
		})
	}

	// FastAddInbound DB rollback preserves previous state on both container and SnellInbound.
	require.NoError(t, sm.Close())
	err = sc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"other"},
		"remark":      "ShouldRollback",
	})
	require.Error(t, err)
	metaAfterErr, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, []string{"hk", "vip"}, metaAfterErr.AccessTags)
	assert.Equal(t, "HK Edge", metaAfterErr.Remark)
	assert.Equal(t, []string{"hk", "vip"}, snellInb.AccessTags())
	assert.Equal(t, "HK Edge", snellInb.Remark())
}

func TestSnellInbound_SetInboundAccessTags_SyncsInboundAndRollsBack(t *testing.T) {
	sm, _, _ := newIsolationTestDeps(t, nil)
	sc, err := NewSnellContainer(
		SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "tag-psk", Version: "v5.0.1"},
		WithStoreMgr(sm),
	)
	require.NoError(t, err)

	require.NoError(t, sc.SetInboundAccessTags(defaultInboundTag, []string{" vip ", "alpha", "vip"}))

	inb, err := sc.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	snellInb := inb.(*SnellInbound)
	assert.Equal(t, []string{"alpha", "vip"}, snellInb.AccessTags())

	meta, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, []string{"alpha", "vip"}, meta.AccessTags)

	rec, err := sm.InboundStore().Get(defaultInboundTag)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "vip"}, rec.AccessTags)

	// Store failure must roll back both container and SnellInbound.
	require.NoError(t, sm.Close())
	err = sc.SetInboundAccessTags(defaultInboundTag, []string{"beta"})
	require.Error(t, err)
	assert.Equal(t, []string{"alpha", "vip"}, snellInb.AccessTags())
	metaAfter, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, []string{"alpha", "vip"}, metaAfter.AccessTags)
}

func TestSnellInbound_ToNativeFromNativeAndDefensiveCloning(t *testing.T) {
	t.Run("full JSON round-trip with ipv6 true and enabled false", func(t *testing.T) {
		orig := NewSnellInbound(defaultInboundTag, 24433, "roundtrip-psk", "v4.0.1", "0.0.0.0")
		orig.SetIPv6(true)
		orig.SetEnabled(false)

		raw, err := orig.ToNative()
		require.NoError(t, err)

		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		assert.Equal(t, defaultInboundTag, m["tag"])
		assert.Equal(t, "snell", m["protocol"])
		assert.Equal(t, float64(24433), m["port"])
		assert.Equal(t, "127.0.0.1", m["listen"])
		assert.Equal(t, "roundtrip-psk", m["psk"])
		assert.Equal(t, "v4.0.1", m["version"])
		assert.Equal(t, true, m["ipv6"])
		assert.Equal(t, false, m["enabled"])
		assert.Equal(t, "0.0.0.0", m["configured_listen"])

		restored, err := FromNative(raw)
		require.NoError(t, err)
		assert.Equal(t, orig.Tag(), restored.Tag())
		assert.Equal(t, orig.Protocol(), restored.Protocol())
		assert.Equal(t, orig.Port(), restored.Port())
		assert.Equal(t, "127.0.0.1", restored.ListenAddr())
		assert.Equal(t, orig.PSK(), restored.PSK())
		assert.Equal(t, orig.Version(), restored.Version())
		assert.Equal(t, orig.IPv6(), restored.IPv6())
		assert.Equal(t, orig.Enabled(), restored.Enabled())
		assert.Equal(t, orig.ConfiguredListen(), restored.ConfiguredListen())

		raw2, err := restored.ToNative()
		require.NoError(t, err)
		assert.JSONEq(t, string(raw), string(raw2))
	})

	t.Run("legacy minimal JSON compatibility", func(t *testing.T) {
		legacyWithEnabled := []byte(`{"tag":"snell-default","protocol":"snell","port":16160,"listen":"127.0.0.1","psk":"legacy-psk","enabled":false}`)
		inb, err := FromNative(legacyWithEnabled)
		require.NoError(t, err)
		assert.Equal(t, defaultInboundTag, inb.Tag())
		assert.Equal(t, contracts.ProtocolSnell, inb.Protocol())
		assert.Equal(t, uint32(16160), inb.Port())
		assert.Equal(t, "127.0.0.1", inb.ListenAddr())
		assert.Equal(t, "legacy-psk", inb.PSK())
		assert.False(t, inb.Enabled())
		assert.False(t, inb.IPv6())
		assert.Equal(t, "", inb.Version())
		assert.Equal(t, "", inb.ConfiguredListen())

		// Minimal JSON omitting protocol and enabled defaults to snell and enabled=true.
		legacyMinimal := []byte(`{"tag":"snell-default","port":16160}`)
		inb2, err := FromNative(legacyMinimal)
		require.NoError(t, err)
		assert.Equal(t, contracts.ProtocolSnell, inb2.Protocol())
		assert.True(t, inb2.Enabled())
		assert.Equal(t, "127.0.0.1", inb2.ListenAddr())

		// Legacy non-loopback listen falls back to configuredListen while ListenAddr stays 127.0.0.1.
		legacyNonLoopback := []byte(`{"tag":"snell-default","protocol":"snell","port":16160,"listen":"0.0.0.0","psk":"legacy-psk","enabled":true}`)
		inb3, err := FromNative(legacyNonLoopback)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", inb3.ListenAddr())
		assert.Equal(t, "0.0.0.0", inb3.ConfiguredListen())
	})

	t.Run("Config Extra and AccessTags defensive cloning", func(t *testing.T) {
		inb := NewSnellInbound(defaultInboundTag, 16160, "secret", "v5.0.1", "0.0.0.0")
		inb.SetAccessTags([]string{"vip", "us"})
		inb.SetRemark("Original")

		cfgSnap := inb.Config()
		require.NotNil(t, cfgSnap)
		assert.Equal(t, defaultInboundTag, cfgSnap.Tag)
		assert.Equal(t, "127.0.0.1", cfgSnap.ListenAddr)
		assert.Equal(t, uint32(16160), cfgSnap.Port)
		assert.Equal(t, contracts.ProtocolSnell, cfgSnap.Protocol)

		// Mutate returned Config and Extensions.
		cfgSnap.Tag = "tampered-tag"
		cfgSnap.Port = 9999
		cfgSnap.ListenAddr = "0.0.0.0"
		cfgSnap.Extensions["version"] = "tampered"
		cfgSnap.Extensions["enabled"] = false
		cfgSnap.Extensions["injected"] = "evil"

		// Mutate returned Extra().
		extSnap := inb.Extra()
		extSnap["transport"] = "ws"
		extSnap["security"] = "tls"
		extSnap["configured_listen"] = "tampered"
		delete(extSnap, "ipv6")

		// Mutate returned AccessTags().
		tagsSnap := inb.AccessTags()
		tagsSnap[0] = "tampered"

		// Internal state must be completely untouched.
		assert.Equal(t, defaultInboundTag, inb.Tag())
		assert.Equal(t, uint32(16160), inb.Port())
		assert.Equal(t, "127.0.0.1", inb.ListenAddr())
		assert.Equal(t, "v5.0.1", inb.Version())
		assert.True(t, inb.Enabled())
		assert.Equal(t, []string{"vip", "us"}, inb.AccessTags())

		freshExtra := inb.Extra()
		assert.Equal(t, map[string]any{
			"transport":         "tcp",
			"security":          "none",
			"version":           "v5.0.1",
			"ipv6":              false,
			"enabled":           true,
			"configured_listen": "0.0.0.0",
			"inbound_type":      "direct",
		}, freshExtra)

		freshCfg := inb.Config()
		assert.Equal(t, defaultInboundTag, freshCfg.Tag)
		assert.Equal(t, uint32(16160), freshCfg.Port)
		assert.Equal(t, "127.0.0.1", freshCfg.ListenAddr)
		assert.Equal(t, freshExtra, freshCfg.Extensions)
		assert.NotContains(t, freshCfg.Extensions, "injected")
	})
}

func TestSnellInbound_RemoveAndReenablePersistence(t *testing.T) {
	sm, _, um := newIsolationTestDeps(t, []string{"vip"})
	require.NoError(t, um.AddUser(usermanager.AddUserRequest{
		Username:    "carol",
		Password:    "pw",
		TargetGroup: "vip",
		InboundTags: []string{"vip"},
	}))

	sc, err := NewSnellContainer(
		SnellConfig{Listen: "0.0.0.0", Port: 16160, PSK: "persist-psk", Version: "v5.0.1"},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	require.NoError(t, err)

	require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"vip"},
		"remark":      "InitRemark",
	}))

	// Wrong tag returns error without disabling snell-default.
	require.Error(t, sc.RemoveInboundConfig("other"))
	_, err = sc.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)

	// Disable via RemoveInboundConfig.
	require.NoError(t, sc.RemoveInboundConfig(defaultInboundTag))
	_, err = sc.GetInboundConfig(defaultInboundTag)
	require.Error(t, err)
	assert.Empty(t, sc.ListInboundConfigs())
	_, ok := sc.GetInboundMeta(defaultInboundTag)
	assert.False(t, ok)

	// Verify DB NativeJSON has enabled=false (compatible with isStoredInboundDisabled).
	rec, err := sm.InboundStore().Get(defaultInboundTag)
	require.NoError(t, err)
	require.NotNil(t, rec)
	var storedMap map[string]any
	require.NoError(t, json.Unmarshal(rec.NativeJSON, &storedMap))
	enabledVal, hasBoolEnabled := storedMap["enabled"].(bool)
	require.True(t, hasBoolEnabled)
	assert.False(t, enabledVal)
	assert.Equal(t, false, storedMap["ipv6"])
	assert.Equal(t, "v5.0.1", storedMap["version"])
	assert.Equal(t, "0.0.0.0", storedMap["configured_listen"])

	// Restoring a fresh container keeps disabled state.
	sc2, err := NewSnellContainer(
		SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "different-psk", Version: "v5.0.0"},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	require.NoError(t, err)
	require.NoError(t, sc2.Restore(context.Background()))
	_, err = sc2.GetInboundConfig(defaultInboundTag)
	require.Error(t, err)
	assert.Empty(t, sc2.ListInboundConfigs())

	// Re-enable via FastAddInbound persists enabled=true and updated metadata.
	require.NoError(t, sc2.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"vip"},
		"remark":      "ReEnabled",
	}))
	inb2, err := sc2.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	snellInb2 := inb2.(*SnellInbound)
	assert.True(t, snellInb2.Enabled())
	assert.Equal(t, "persist-psk", snellInb2.PSK())
	assert.Equal(t, "v5.0.1", snellInb2.Version())
	assert.Equal(t, "0.0.0.0", snellInb2.ConfiguredListen())

	rec2, err := sm.InboundStore().Get(defaultInboundTag)
	require.NoError(t, err)
	stored2, err := FromNative(rec2.NativeJSON)
	require.NoError(t, err)
	assert.True(t, stored2.Enabled())

	// Fresh container after re-enable restores active inbound with rules.
	sc3, err := NewSnellContainer(
		SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "ignored", Version: "v5.0.0"},
		WithStoreMgr(sm),
		WithUserManager(um),
	)
	require.NoError(t, err)
	require.NoError(t, sc3.Restore(context.Background()))
	inb3, err := sc3.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	assert.Equal(t, "persist-psk", inb3.(*SnellInbound).PSK())
	meta3, ok := sc3.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)
	assert.Equal(t, []string{"vip"}, meta3.AccessTags)
	assert.Equal(t, "ReEnabled", meta3.Remark)
}

func TestSnellInbound_ValidateAndCorruptFailClosed(t *testing.T) {
	t.Run("Validate error cases and tolerances", func(t *testing.T) {
		var nilInb *SnellInbound
		require.Error(t, nilInb.Validate())

		zeroInb := &SnellInbound{}
		require.Error(t, zeroInb.Validate())

		emptyTag := NewSnellInbound("", 16160, "psk", "v5.0.1", "")
		err := emptyTag.Validate()
		require.Error(t, err)
		assert.True(t, errors.Is(err, inbound.ErrInboundTagRequired))

		spaceTag := NewSnellInbound("   ", 16160, "psk", "v5.0.1", "")
		err = spaceTag.Validate()
		require.Error(t, err)
		assert.True(t, errors.Is(err, inbound.ErrInboundTagRequired))

		for _, badPort := range []uint32{0, 1, 99, 65536, 70000} {
			bad := NewSnellInbound(defaultInboundTag, badPort, "psk", "v5.0.1", "")
			err := bad.Validate()
			require.Error(t, err, "port %d must fail", badPort)
			assert.True(t, errors.Is(err, inbound.ErrInboundPortOutOfRange))
		}

		badProto := NewSnellInbound(defaultInboundTag, 16160, "psk", "v5.0.1", "")
		badProto.SetProtocol(contracts.ProtocolVMess)
		require.Error(t, badProto.Validate())

		// Boundary ports and empty PSK/Version are valid.
		for _, validPort := range []uint32{100, 16160, 65535} {
			okInb := NewSnellInbound(defaultInboundTag, validPort, "", "", "")
			require.NoError(t, okInb.Validate())
		}
	})

	t.Run("FromNative rejects corrupt records", func(t *testing.T) {
		badPayloads := []string{
			"",
			"{not-json",
			"null",
			"[]",
			`{"port":16160}`,
			`{"tag":"","port":16160}`,
			`{"tag":"snell-default","port":0}`,
			`{"tag":"snell-default","port":99}`,
			`{"tag":"snell-default","port":65536}`,
			`{"tag":"snell-default","port":"16160"}`,
			`{"tag":"snell-default","protocol":"vmess","port":16160}`,
			`{"tag":"snell-default","port":16160,"enabled":"false"}`,
			`{"tag":"snell-default","port":16160,"enabled":1}`,
			`{"tag":"snell-default","port":16160,"enabled":null}`,
		}
		for _, payload := range badPayloads {
			_, err := FromNative([]byte(payload))
			require.Error(t, err, "expected FromNative error for %s", payload)
		}
	})

	t.Run("Restore fails closed on corrupt persisted records", func(t *testing.T) {
		queries := []struct {
			name  string
			query string
		}{
			{
				name:  "corrupt native_json",
				query: `UPDATE inbounds SET native_json = '{broken' WHERE tag = ?`,
			},
			{
				name:  "non-bool enabled string",
				query: `UPDATE inbounds SET native_json = '{"tag":"snell-default","enabled":"false","port":16160}' WHERE tag = ?`,
			},
			{
				name:  "non-bool enabled null",
				query: `UPDATE inbounds SET native_json = '{"tag":"snell-default","enabled":null,"port":16160}' WHERE tag = ?`,
			},
			{
				name:  "port out of range",
				query: `UPDATE inbounds SET native_json = '{"tag":"snell-default","enabled":true,"port":80}' WHERE tag = ?`,
			},
			{
				name:  "mismatched tag",
				query: `UPDATE inbounds SET native_json = '{"tag":"other-tag","enabled":true,"port":16160}' WHERE tag = ?`,
			},
			{
				name:  "invalid access_tags",
				query: `UPDATE inbounds SET access_tags = '["bad tag!"]' WHERE tag = ?`,
			},
		}

		for _, tc := range queries {
			t.Run(tc.name, func(t *testing.T) {
				sm, fm, um := newIsolationTestDeps(t, []string{"vip"})
				require.NoError(t, um.AddUser(usermanager.AddUserRequest{
					Username:    "carol",
					Password:    "pw",
					TargetGroup: "vip",
					InboundTags: []string{"vip"},
				}))
				sc, err := NewSnellContainer(
					SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "testpsk", Version: "v5.0.1"},
					WithStoreMgr(sm),
					WithUserManager(um),
				)
				require.NoError(t, err)
				require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{
					"access_tags": []string{"vip"},
				}))
				require.NoError(t, sc.Restore(context.Background()))
				carolKey := string(contracts.ContainerSnell) + ":" + defaultInboundTag + ":carol"
				require.NotNil(t, fm.GetRule(carolKey))

				_, err = sm.DB().DB().Exec(tc.query, defaultInboundTag)
				require.NoError(t, err)

				require.Error(t, sc.Restore(context.Background()))
				_, err = sc.GetInboundConfig(defaultInboundTag)
				require.Error(t, err)
				assert.Empty(t, sc.ListInboundConfigs())
				_, ok := sc.GetInboundMeta(defaultInboundTag)
				assert.False(t, ok)
				assert.False(t, sc.inbound.Enabled())
				assert.Nil(t, fm.GetRule(carolKey))

				subs, err := sc.GetUserSubscriptions(contracts.SubscriptionRequest{
					User: contracts.UserSpec{Username: "carol"},
					Host: "example.com",
				})
				require.NoError(t, err)
				assert.Empty(t, subs)
			})
		}

		// Store Get error also fails closed.
		dsn := filepath.Join(t.TempDir(), "closed.db")
		sm2, err := store.NewStoreManager(dsn, nil)
		require.NoError(t, err)
		scClosed, err := NewSnellContainer(
			SnellConfig{Listen: "127.0.0.1", Port: 16160, PSK: "psk", Version: "v5.0.1"},
			WithStoreMgr(sm2),
		)
		require.NoError(t, err)
		require.NoError(t, sm2.Close())
		require.Error(t, scClosed.Restore(context.Background()))
		_, err = scClosed.GetInboundConfig(defaultInboundTag)
		require.Error(t, err)
	})
}

func TestSnellInbound_BuildDetailHTTPvsMCPSanitization(t *testing.T) {
	const secretPSK = "snell-super-secret-psk-9876543210"

	sm, _, _ := newIsolationTestDeps(t, nil)
	sc, err := NewSnellContainer(
		SnellConfig{
			Listen:  "0.0.0.0",
			Port:    26160,
			PSK:     secretPSK,
			Version: "v5.0.1",
		},
		WithStoreMgr(sm),
	)
	require.NoError(t, err)
	require.NoError(t, sc.FastAddInbound(defaultInboundTag, map[string]any{
		"access_tags": []string{"vip", "hk"},
		"remark":      "HK&Snell",
	}))

	inb, err := sc.GetInboundConfig(defaultInboundTag)
	require.NoError(t, err)
	meta, ok := sc.GetInboundMeta(defaultInboundTag)
	require.True(t, ok)

	detail, err := inbound.BuildDetail(contracts.ContainerSnell, inb, &meta, nil)
	require.NoError(t, err)

	// HTTP response JSON retains PSK verbatim inside Detail.Native.
	httpJSONBytes, err := json.Marshal(detail)
	require.NoError(t, err)
	httpJSON := string(httpJSONBytes)
	assert.Contains(t, httpJSON, secretPSK)

	var httpParsed map[string]any
	require.NoError(t, json.Unmarshal(httpJSONBytes, &httpParsed))
	httpNative := httpParsed["native"].(map[string]any)
	assert.Equal(t, secretPSK, httpNative["psk"])

	// MCP response JSON must redact PSK while preserving all non-secret fields.
	mcpJSON := inbound.SanitizeDetailJSONForMCP(httpJSON)
	assert.NotContains(t, mcpJSON, secretPSK)
	assert.False(t, strings.Contains(mcpJSON, `\u0026`), "HTML escaping must remain disabled")

	var mcpParsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(mcpJSON), &mcpParsed))
	assert.Equal(t, "snell", mcpParsed["container"])
	assert.Equal(t, defaultInboundTag, mcpParsed["tag"])
	assert.Equal(t, "snell", mcpParsed["protocol"])
	assert.Equal(t, float64(26160), mcpParsed["port"])
	assert.Equal(t, "127.0.0.1", mcpParsed["listen_addr"])
	assert.Equal(t, "tcp", mcpParsed["transport"])
	assert.Equal(t, "none", mcpParsed["security"])
	assert.Equal(t, "direct", mcpParsed["inbound_type"])
	assert.Equal(t, "HK&Snell", mcpParsed["remark"])
	assert.True(t, reflect.DeepEqual(mcpParsed["access_tags"], []any{"hk", "vip"}))

	mcpNative := mcpParsed["native"].(map[string]any)
	assert.Equal(t, "[REDACTED]", mcpNative["psk"])
	assert.Equal(t, "127.0.0.1", mcpNative["listen"])
	assert.Equal(t, "0.0.0.0", mcpNative["configured_listen"])
	assert.Equal(t, "v5.0.1", mcpNative["version"])
	assert.Equal(t, false, mcpNative["ipv6"])
	assert.Equal(t, true, mcpNative["enabled"])

	// Empty PSK must stay empty rather than becoming [REDACTED].
	emptyPSKInb := NewSnellInbound(defaultInboundTag, 16160, "", "v5.0.1", "")
	emptyDetail, err := inbound.BuildDetail(contracts.ContainerSnell, emptyPSKInb, nil, nil)
	require.NoError(t, err)
	emptyHTTP, err := json.Marshal(emptyDetail)
	require.NoError(t, err)
	emptyMCP := inbound.SanitizeDetailJSONForMCP(string(emptyHTTP))
	var emptyParsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(emptyMCP), &emptyParsed))
	assert.Equal(t, "", emptyParsed["native"].(map[string]any)["psk"])
}

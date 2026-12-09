package snell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnell_GetUserSubscriptions_VersionPSKIPv6AndObfs(t *testing.T) {
	tests := []struct {
		name         string
		version      string
		psk          string
		obfs         string
		obfsHost     string
		reqHost      string
		wantHost     string
		wantVersion  int
		wantObfs     string
		wantObfsHost string
		wantSubstrs  []string
		wantAbsent   []string
	}{
		{
			name:        "snell v4 ipv4",
			version:     "v4",
			psk:         "plain-psk-v4",
			reqHost:     "1.2.3.4",
			wantHost:    "1.2.3.4",
			wantVersion: 4,
			wantSubstrs: []string{"@1.2.3.4:25200?version=4"},
			wantAbsent:  []string{"obfs="},
		},
		{
			name:        "snell v5 ipv6 bare with special PSK",
			version:     "v5.0.1",
			psk:         "psk with space+plus/slash@at=eq:colon#hash",
			reqHost:     "2001:db8::1",
			wantHost:    "2001:db8::1",
			wantVersion: 5,
			wantSubstrs: []string{"psk%20with%20space+plus%2Fslash%40at=eq%3Acolon%23hash@[2001:db8::1]:25200?version=5"},
			wantAbsent:  []string{"obfs="},
		},
		{
			name:        "snell empty version defaults to v5 and strips outer ipv6 brackets",
			version:     "",
			psk:         "abc def+123",
			reqHost:     "[2001:db8::9]",
			wantHost:    "2001:db8::9",
			wantVersion: 5,
			wantSubstrs: []string{"abc%20def+123@[2001:db8::9]:25200?version=5"},
			wantAbsent:  []string{"obfs="},
		},
		{
			name:         "snell v5 with obfs=http and obfs_host",
			version:      "v5.0.1",
			psk:          "obfs psk+1",
			obfs:         "http",
			obfsHost:     "cdn.example.com",
			reqHost:      "2001:db8::2",
			wantHost:     "2001:db8::2",
			wantVersion:  5,
			wantObfs:     "http",
			wantObfsHost: "cdn.example.com",
			wantSubstrs:  []string{"obfs%20psk+1@[2001:db8::2]:25200?", "obfs=http", "obfs-host=cdn.example.com", "version=5"},
		},
		{
			name:        "snell v4 with obfs=http",
			version:     "v4.1.0",
			psk:         "v4-obfs-psk",
			obfs:        "http",
			reqHost:     "4.5.6.7",
			wantHost:    "4.5.6.7",
			wantVersion: 4,
			wantObfs:    "http",
			wantSubstrs: []string{"v4-obfs-psk@4.5.6.7:25200?", "obfs=http", "version=4"},
			wantAbsent:  []string{"obfs-host="},
		},
		{
			name:        "snell v5 drops unsupported obfs=tls",
			version:     "v5.0.1",
			psk:         "v5-tls-dropped",
			obfs:        "tls",
			obfsHost:    "ignored.example.com",
			reqHost:     "8.8.8.8",
			wantHost:    "8.8.8.8",
			wantVersion: 5,
			wantSubstrs: []string{"v5-tls-dropped@8.8.8.8:25200?version=5"},
			wantAbsent:  []string{"obfs=", "obfs-host="},
		},
		{
			name:         "snell v3 preserves obfs=tls",
			version:      "v3",
			psk:          "v3-tls-psk",
			obfs:         "tls",
			obfsHost:     "bing.com",
			reqHost:      "9.9.9.9",
			wantHost:     "9.9.9.9",
			wantVersion:  3,
			wantObfs:     "tls",
			wantObfsHost: "bing.com",
			wantSubstrs:  []string{"obfs=tls", "obfs-host=bing.com", "version=3"},
		},
		{
			name:        "snell v6 emits version=6 and drops obfs",
			version:     "v6",
			psk:         "v6-no-obfs",
			obfs:        "http",
			obfsHost:    "ignored-v6.example.com",
			reqHost:     "2001:db8::6",
			wantHost:    "2001:db8::6",
			wantVersion: 6,
			wantSubstrs: []string{"v6-no-obfs@[2001:db8::6]:25200?version=6"},
			wantAbsent:  []string{"obfs=", "obfs-host="},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm, _, um := newIsolationTestDeps(t, []string{"vip"})
			sc, err := NewSnellContainer(
				SnellConfig{
					Listen:   "127.0.0.1",
					Port:     16170,
					PSK:      tt.psk,
					Version:  tt.version,
					Obfs:     tt.obfs,
					ObfsHost: tt.obfsHost,
				},
				WithStoreMgr(sm),
				WithUserManager(um),
			)
			require.NoError(t, err)
			require.NoError(t, um.AddUser(usermanager.AddUserRequest{
				Username: "alice",
				Password: "pw",
				Group:    "vip",
			}))
			um.SetPortMappingForTest("alice", 16170, 25200)

			subs, err := sc.GetUserSubscriptions(contracts.SubscriptionRequest{
				User:     contracts.UserSpec{Username: "alice"},
				Host:     tt.reqHost,
				NodeName: "Tokyo Node",
			})
			require.NoError(t, err)
			require.Len(t, subs, 1)

			sub := subs[0]
			assert.Equal(t, tt.wantHost, sub.Host)
			assert.Equal(t, tt.wantVersion, sub.Extensions["version"])
			if tt.wantObfs != "" {
				assert.Equal(t, tt.wantObfs, sub.Extensions["obfs"])
			} else {
				assert.NotContains(t, sub.Extensions, "obfs")
			}
			if tt.wantObfsHost != "" {
				assert.Equal(t, tt.wantObfsHost, sub.Extensions["obfs_host"])
			} else {
				assert.NotContains(t, sub.Extensions, "obfs_host")
			}
			for _, substr := range tt.wantSubstrs {
				assert.Contains(t, sub.URI, substr)
			}
			for _, absent := range tt.wantAbsent {
				assert.NotContains(t, sub.URI, absent)
			}
			assert.False(t, strings.Contains(sub.URI, " "), "URI contains raw space: %q", sub.URI)

			decoded, err := codec.DecodeSnell(sub.URI)
			require.NoError(t, err)
			assert.Equal(t, tt.psk, decoded.PSK)
			assert.Equal(t, tt.wantHost, decoded.Host)
			assert.Equal(t, uint32(25200), decoded.Port)
			assert.Equal(t, tt.wantVersion, decoded.Version)
			assert.Equal(t, tt.wantObfs, decoded.Obfs)
			assert.Equal(t, tt.wantObfsHost, decoded.ObfsHost)
			assert.Equal(t, "Tokyo Node", decoded.NodeName)
		})
	}
}

func TestSnell_ConfigDecodeGenerateConfigRestoreAndRelayWithObfs(t *testing.T) {
	t.Run("Decode validates obfs and obfs_host", func(t *testing.T) {
		var cfg SnellConfig
		require.NoError(t, cfg.Decode(map[string]any{
			"port":      16180,
			"psk":       "psk-http",
			"version":   "v5.0.1",
			"obfs":      "HTTP",
			"obfs_host": "cdn.example.com",
		}))
		assert.Equal(t, "http", cfg.Obfs)
		assert.Equal(t, "cdn.example.com", cfg.ObfsHost)

		// "off" clears obfs and marks explicit override.
		require.NoError(t, cfg.Decode(map[string]any{
			"port":    16180,
			"psk":     "psk-off",
			"version": "v4",
			"obfs":    "off",
		}))
		assert.Equal(t, "", cfg.Obfs)
		assert.True(t, cfg.explicitObfs)

		// v4/v5 reject obfs=tls, v3 accepts it.
		var badV5 SnellConfig
		err := badV5.Decode(map[string]any{"version": "v5.0.1", "obfs": "tls"})
		require.Error(t, err)

		var badObfs SnellConfig
		err = badObfs.Decode(map[string]any{"obfs": "websocket"})
		require.Error(t, err)

		var okV3 SnellConfig
		require.NoError(t, okV3.Decode(map[string]any{"version": "v3", "obfs": "tls"}))
		assert.Equal(t, "tls", okV3.Obfs)

		// v6 rejects any non-empty obfs, while allowing obfs="" or "off".
		var badV6HTTP SnellConfig
		require.Error(t, badV6HTTP.Decode(map[string]any{"version": "v6", "obfs": "http"}))
		var badV6TLS SnellConfig
		require.Error(t, badV6TLS.Decode(map[string]any{"version": "6", "obfs": "tls"}))
		var okV6 SnellConfig
		require.NoError(t, okV6.Decode(map[string]any{"version": "v6", "obfs": "off"}))
		assert.Equal(t, 6, parseSnellVersionNumber(okV6.Version))
		assert.Equal(t, "", okV6.Obfs)
	})

	t.Run("v6 container drops direct-struct obfs in generateConfigFile and BuildRelayURI", func(t *testing.T) {
		confPath := filepath.Join(t.TempDir(), "snell-v6.conf")
		sc, err := NewSnellContainer(SnellConfig{
			ConfigFilePath: confPath,
			Port:           16182,
			PSK:            "psk-v6",
			Version:        "v6",
			Obfs:           "http",
			ObfsHost:       "ignored.example.com",
		})
		require.NoError(t, err)
		require.NoError(t, sc.generateConfigFile())
		rawConf, err := os.ReadFile(confPath)
		require.NoError(t, err)
		assert.NotContains(t, string(rawConf), "obfs =")

		relayURI, err := sc.BuildRelayURI(defaultInboundTag, "2001:db8::6", 31006, "", "exit-v6")
		require.NoError(t, err)
		decodedRelay, err := codec.DecodeSnell(relayURI)
		require.NoError(t, err)
		assert.Equal(t, 6, decodedRelay.Version)
		assert.Equal(t, "", decodedRelay.Obfs)
		assert.Equal(t, "", decodedRelay.ObfsHost)
	})

	t.Run("generateConfigFile persistence restore override and BuildRelayURI", func(t *testing.T) {
		sm, _, um := newIsolationTestDeps(t, []string{"vip"})
		confPath := filepath.Join(t.TempDir(), "snell.conf")

		var cfg SnellConfig
		require.NoError(t, cfg.Decode(map[string]any{
			"config_file_path": confPath,
			"port":             16181,
			"psk":              "psk relay+1",
			"version":          "v4.0.1",
			"obfs":             "http",
			"obfs_host":        "edge.example.com",
		}))

		sc, err := NewSnellContainer(cfg, WithStoreMgr(sm), WithUserManager(um))
		require.NoError(t, err)
		require.NoError(t, sc.generateConfigFile())
		rawConf, err := os.ReadFile(confPath)
		require.NoError(t, err)
		assert.Contains(t, string(rawConf), "obfs = http\n")

		// BuildRelayURI carries obfs + obfs-host + encoded PSK + IPv6.
		relayURI, err := sc.BuildRelayURI(defaultInboundTag, "2001:db8::5", 31001, "", "exit-obfs")
		require.NoError(t, err)
		decodedRelay, err := codec.DecodeSnell(relayURI)
		require.NoError(t, err)
		assert.Equal(t, "psk relay+1", decodedRelay.PSK)
		assert.Equal(t, "2001:db8::5", decodedRelay.Host)
		assert.Equal(t, uint32(31001), decodedRelay.Port)
		assert.Equal(t, 4, decodedRelay.Version)
		assert.Equal(t, "http", decodedRelay.Obfs)
		assert.Equal(t, "edge.example.com", decodedRelay.ObfsHost)

		// Save to store, then restore with omitted obfs (keeps "http"), then restore with obfs="off" (clears).
		require.NoError(t, sc.saveInboundConfig())

		var cfgOmitted SnellConfig
		require.NoError(t, cfgOmitted.Decode(map[string]any{"config_file_path": confPath}))
		sc2, err := NewSnellContainer(cfgOmitted, WithStoreMgr(sm), WithUserManager(um))
		require.NoError(t, err)
		require.NoError(t, sc2.Restore(context.Background()))
		assert.Equal(t, "http", sc2.inbound.Obfs())
		assert.Equal(t, "edge.example.com", sc2.inbound.ObfsHost())

		var cfgOff SnellConfig
		require.NoError(t, cfgOff.Decode(map[string]any{"config_file_path": confPath, "obfs": "off"}))
		sc3, err := NewSnellContainer(cfgOff, WithStoreMgr(sm), WithUserManager(um))
		require.NoError(t, err)
		require.NoError(t, sc3.Restore(context.Background()))
		assert.Equal(t, "", sc3.inbound.Obfs())
		require.NoError(t, sc3.generateConfigFile())
		rawConfOff, err := os.ReadFile(confPath)
		require.NoError(t, err)
		assert.NotContains(t, string(rawConfOff), "obfs =")
	})
}

package appconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// makeContainers returns n enabled ContainerEntry values (type=xray).
func makeContainers(n int) []container.ContainerEntry {
	entries := make([]container.ContainerEntry, n)
	for i := range entries {
		entries[i] = container.ContainerEntry{
			Type:    contracts.ContainerXray,
			Enabled: true,
		}
	}
	return entries
}

func TestLoadFromFile_YAML(t *testing.T) {
	content := `
store:
  dsn: /var/lib/v2raymg/data.db
forward:
  min_port: 10000
  max_port: 60000
  use_random: true
cert_mgmt:
  email: admin@example.com
  path: /etc/certs
  renew_before_days: 30
  renew_before_hours: 12
containers:
  containers:
    - type: xray
      enabled: true
      config:
        binary: /usr/local/bin/xray
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "/var/lib/v2raymg/data.db", cfg.Store.DSN)
	assert.Equal(t, uint32(10000), cfg.Forward.MinPort)
	assert.Equal(t, uint32(60000), cfg.Forward.MaxPort)
	assert.True(t, cfg.Forward.UseRandom)
	assert.Equal(t, "admin@example.com", cfg.CertMgmt.Email)
	assert.Equal(t, "/etc/certs", cfg.CertMgmt.Path)
	assert.Equal(t, 30, cfg.CertMgmt.RenewBeforeDays)
	assert.Equal(t, 12, cfg.CertMgmt.RenewBeforeHours)
	require.Len(t, cfg.Containers.Containers, 1)
	assert.Equal(t, contracts.ContainerXray, cfg.Containers.Containers[0].Type)
	assert.True(t, cfg.Containers.Containers[0].Enabled)
}

func TestLoadFromFile_YML(t *testing.T) {
	content := `
store:
  dsn: /tmp/data.db
forward:
  min_port: 1000
  max_port: 2000
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "/tmp/data.db", cfg.Store.DSN)
	assert.Equal(t, uint32(1000), cfg.Forward.MinPort)
	assert.Equal(t, uint32(2000), cfg.Forward.MaxPort)
	require.Len(t, cfg.Containers.Containers, 1)
	assert.True(t, cfg.Containers.Containers[0].Enabled)
}

// Decoding is plain yaml.Unmarshal without KnownFields, so a key that does not
// match a struct tag is dropped without a word. config.example.yaml shipped
// minport/maxport/userandom for a long time, which meant nobody's configured
// forward port range ever took effect while the file looked correct.
//
// This pins the footgun rather than the fix: if anyone switches the loader to
// strict decoding, this test tells them it will start rejecting configs that
// have been quietly accepted for years, and if anyone reintroduces the wrong
// spelling in an example, the asserted defaults here show what actually happens.
func TestLoadFromFile_MisspelledForwardKeysAreSilentlyDropped(t *testing.T) {
	content := `
store:
  dsn: /tmp/data.db
forward:
  minport: 1000
  maxport: 2000
  userandom: false
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err, "an unknown key must not fail the load")

	assert.Equal(t, uint32(10000), cfg.Forward.MinPort,
		"minport does not match the min_port tag, so the code default stands")
	assert.Equal(t, uint32(60000), cfg.Forward.MaxPort,
		"maxport does not match the max_port tag, so the code default stands")
}

func TestLoadFromFile_JSON(t *testing.T) {
	payload := map[string]interface{}{
		"store": map[string]interface{}{
			"dsn": "/var/lib/v2raymg/data.db",
		},
		"forward": map[string]interface{}{
			"min_port":   float64(10000),
			"max_port":   float64(60000),
			"use_random": true,
		},
		"cert_mgmt": map[string]interface{}{
			"email":              "admin@example.com",
			"path":               "/etc/certs",
			"renew_before_days":  float64(30),
			"renew_before_hours": float64(12),
		},
		// ContainerMgrConfig and ContainerEntry have json:"..." tags.
		"containers": map[string]interface{}{
			"containers": []interface{}{
				map[string]interface{}{
					"type":    "xray",
					"enabled": true,
				},
			},
		},
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "/var/lib/v2raymg/data.db", cfg.Store.DSN)
	assert.Equal(t, uint32(10000), cfg.Forward.MinPort)
	assert.Equal(t, uint32(60000), cfg.Forward.MaxPort)
	assert.True(t, cfg.Forward.UseRandom)
	assert.Equal(t, "admin@example.com", cfg.CertMgmt.Email)
	assert.Equal(t, "/etc/certs", cfg.CertMgmt.Path)
	assert.Equal(t, 30, cfg.CertMgmt.RenewBeforeDays)
	assert.Equal(t, 12, cfg.CertMgmt.RenewBeforeHours)
	require.Len(t, cfg.Containers.Containers, 1)
	assert.Equal(t, contracts.ContainerXray, cfg.Containers.Containers[0].Type)
	assert.True(t, cfg.Containers.Containers[0].Enabled)
}

func TestLoadFromFile_UnsupportedExtension(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))

	_, err := LoadFromFile(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported file extension")
}

func TestLoadFromFile_ReadError(t *testing.T) {
	_, err := LoadFromFile("/nonexistent/path/config.yaml")
	require.Error(t, err)
}

func TestValidate_DSNEmpty(t *testing.T) {
	cfg := &AppConfig{}
	cfg.Forward.MinPort = 1000
	cfg.Forward.MaxPort = 2000
	cfg.Containers.Containers = makeContainers(1)

	err := Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dsn")
}

func TestValidate_MinPortGEMaxPort(t *testing.T) {
	tests := []struct {
		name string
		min  uint32
		max  uint32
	}{
		{"equal", 5000, 5000},
		{"min greater", 6000, 5000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AppConfig{}
			cfg.Store.DSN = "/tmp/test.db"
			cfg.Forward.MinPort = tc.min
			cfg.Forward.MaxPort = tc.max
			cfg.Containers.Containers = makeContainers(1)

			err := Validate(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "min_port")
		})
	}
}

func TestValidate_NoEnabledContainer(t *testing.T) {
	tests := []struct {
		name    string
		entries []container.ContainerEntry
	}{
		{
			name:    "empty list",
			entries: nil,
		},
		{
			name: "all disabled",
			entries: []container.ContainerEntry{
				{Type: contracts.ContainerXray, Enabled: false},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AppConfig{}
			cfg.Store.DSN = "/tmp/test.db"
			cfg.Forward.MinPort = 1000
			cfg.Forward.MaxPort = 2000
			cfg.Containers.Containers = tc.entries

			err := Validate(cfg)
			require.NoError(t, err)
		})
	}
}

func TestValidate_InvalidEmail(t *testing.T) {
	cfg := &AppConfig{}
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 1000
	cfg.Forward.MaxPort = 2000
	cfg.CertMgmt.Email = "not-an-email"
	cfg.Containers.Containers = makeContainers(1)

	err := Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "email")
}

func TestValidate_ValidConfig(t *testing.T) {
	cfg := &AppConfig{}
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 10000
	cfg.Forward.MaxPort = 60000
	cfg.CertMgmt.Email = "admin@example.com"
	cfg.Containers.Containers = makeContainers(1)
	cfg.EndNode.JWTSecret = "a-sufficiently-long-secret"

	require.NoError(t, Validate(cfg))
}

func TestValidate_EmptyEmailAllowed(t *testing.T) {
	cfg := &AppConfig{}
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 10000
	cfg.Forward.MaxPort = 60000
	// Email left empty — should be fine
	cfg.Containers.Containers = makeContainers(1)
	cfg.EndNode.JWTSecret = "a-sufficiently-long-secret"

	require.NoError(t, Validate(cfg))
}

func TestValidate_JWTSecretEmpty_NowAllowed(t *testing.T) {
	// jwt_secret is no longer validated — it is auto-generated by LoadFromFile.
	// Validate() must not reject a config with an empty jwt_secret.
	cfg := &AppConfig{}
	cfg.NodeType = "end"
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 10000
	cfg.Forward.MaxPort = 60000
	cfg.Containers.Containers = makeContainers(1)
	// JWTSecret intentionally left empty

	require.NoError(t, Validate(cfg))
}

func TestValidate_JWTSecretTooShort_NowAllowed(t *testing.T) {
	// jwt_secret is no longer validated — it is auto-generated by LoadFromFile.
	// Validate() must not reject a config with a short jwt_secret.
	cfg := &AppConfig{}
	cfg.NodeType = "end"
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 10000
	cfg.Forward.MaxPort = 60000
	cfg.Containers.Containers = makeContainers(1)
	cfg.EndNode.JWTSecret = "short"

	require.NoError(t, Validate(cfg))
}

func TestLoadFromFile_DefaultsApplied(t *testing.T) {
	// Minimal YAML — omit store, forward, and demo to verify defaults kick in.
	content := `
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "./v2raymg.db", cfg.Store.DSN)
	assert.Equal(t, "./certs", cfg.CertMgmt.Path)
	assert.Equal(t, uint32(10000), cfg.Forward.MinPort)
	assert.Equal(t, uint32(60000), cfg.Forward.MaxPort)
}

func TestLoadFromFile_UserValuesOverrideDefaults(t *testing.T) {
	content := `
store:
  dsn: /custom/path.db
forward:
  min_port: 20000
  max_port: 50000
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "/custom/path.db", cfg.Store.DSN)
	assert.Equal(t, uint32(20000), cfg.Forward.MinPort)
	assert.Equal(t, uint32(50000), cfg.Forward.MaxPort)
}

func TestLoadFromFile_ForwardTCPTimeoutsAndValidation(t *testing.T) {
	t.Run("parses_positive_values", func(t *testing.T) {
		content := `
forward:
  min_port: 10000
  max_port: 20000
  tcp_half_close_timeout_sec: 15
  tcp_write_timeout_sec: 20
  tcp_user_timeout_sec: 25
containers:
  containers:
    - type: xray
      enabled: true
`
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		require.NoError(t, Validate(cfg))
		assert.Equal(t, 15, cfg.Forward.TCPHalfCloseTimeoutSec)
		assert.Equal(t, 20, cfg.Forward.TCPWriteTimeoutSec)
		assert.Equal(t, 25, cfg.Forward.TCPUserTimeoutSec)
	})

	cases := []struct {
		name   string
		mutate func(*AppConfig)
	}{
		{
			name:   "negative_half_close_timeout",
			mutate: func(c *AppConfig) { c.Forward.TCPHalfCloseTimeoutSec = -1 },
		},
		{
			name:   "negative_write_timeout",
			mutate: func(c *AppConfig) { c.Forward.TCPWriteTimeoutSec = -1 },
		},
		{
			name:   "negative_user_timeout",
			mutate: func(c *AppConfig) { c.Forward.TCPUserTimeoutSec = -1 },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AppConfig{}
			cfg.NodeType = "end"
			cfg.Store.DSN = "/tmp/test.db"
			cfg.Forward.MinPort = 10000
			cfg.Forward.MaxPort = 60000
			cfg.Containers.Containers = makeContainers(1)
			tc.mutate(cfg)

			err := Validate(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "must be >= 0")
		})
	}
}

func TestLoadFromFileWithValidate_Valid(t *testing.T) {
	content := `
end_node:
  jwt_secret: "a-sufficiently-long-secret-value"
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFileWithValidate(path)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "./v2raymg.db", cfg.Store.DSN)
}

func TestLoadFromFileWithValidate_LoadError(t *testing.T) {
	_, err := LoadFromFileWithValidate("/nonexistent/config.yaml")
	require.Error(t, err)
}

func TestLoadFromFileWithValidate_ValidationError(t *testing.T) {
	// Invalid forward port range — Validate should reject this.
	content := `
forward:
  min_port: 5000
  max_port: 5000
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	_, err := LoadFromFileWithValidate(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "min_port")
}

func TestWarnRuntimeConfig_DeprecatedContainers(t *testing.T) {
	cfgWithContainers := &AppConfig{}
	cfgWithContainers.Containers.Containers = makeContainers(1)
	warnings := WarnRuntimeConfig(cfgWithContainers)
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "deprecated")
	assert.Contains(t, warnings[0], "container_states")

	cfgWithoutContainers := &AppConfig{}
	assert.Empty(t, WarnRuntimeConfig(cfgWithoutContainers))
}

// --- HttpListen tests ---

// The existing HttpListen tests below only cover PARSING. Resolution — what an
// empty value actually becomes — used to be an inline default in cmd/server.go
// with no test at all, which is how it drifted from its own documentation for
// six releases. These pin it.
func TestResolveHTTPListen(t *testing.T) {
	cases := []struct {
		name       string
		listen     string
		httpListen string
		want       string
		public     bool
		inherited  bool
	}{
		{
			name:   "unset inherits listen",
			listen: "0.0.0.0", httpListen: "",
			want: "0.0.0.0", public: true, inherited: true,
		},
		{
			name:   "explicit loopback keeps the API off this node while gRPC binds all",
			listen: "0.0.0.0", httpListen: "127.0.0.1",
			want: "127.0.0.1", public: false, inherited: false,
		},
		{
			name:   "explicit bind-all publishes the management API",
			listen: "0.0.0.0", httpListen: "0.0.0.0",
			want: "0.0.0.0", public: true, inherited: false,
		},
		{
			name:   "explicit override wins over a loopback listen",
			listen: "127.0.0.1", httpListen: "0.0.0.0",
			want: "0.0.0.0", public: true, inherited: false,
		},
		{
			name:   "inheriting a loopback listen stays private",
			listen: "127.0.0.1", httpListen: "",
			want: "127.0.0.1", public: false, inherited: true,
		},
		{
			name:   "a specific interface IP is reachable from outside",
			listen: "0.0.0.0", httpListen: "10.0.0.5",
			want: "10.0.0.5", public: true, inherited: false,
		},
		{
			name:   "IPv6 loopback is not public",
			listen: "::", httpListen: "::1",
			want: "::1", public: false, inherited: false,
		},
		{
			name:   "IPv6 wildcard inherited is public",
			listen: "::", httpListen: "",
			want: "::", public: true, inherited: true,
		},
		{
			// Nothing configured at all: binding an empty host would mean every
			// interface, so fall back to loopback rather than to accident.
			name:   "both empty falls back to loopback, not to every interface",
			listen: "", httpListen: "",
			want: "127.0.0.1", public: false, inherited: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &EndNodeConfig{}
			cfg.Listen = tc.listen
			cfg.HttpListen = tc.httpListen

			assert.Equal(t, tc.want, cfg.ResolveHTTPListen())
			assert.Equal(t, tc.public, cfg.HTTPIsPubliclyReachable())
			assert.Equal(t, tc.inherited, cfg.HTTPListenIsInherited())
		})
	}
}

// The property the override exists for: setting http_listen must fully decide
// the management API's address, whatever gRPC is doing. This is what lets one
// node in a cluster publish the API while the rest keep it unreachable.
func TestResolveHTTPListen_ExplicitOverrideAlwaysWins(t *testing.T) {
	for _, listen := range []string{"0.0.0.0", "::", "10.0.0.5", "127.0.0.1", ""} {
		cfg := &EndNodeConfig{}
		cfg.Listen = listen
		cfg.HttpListen = "127.0.0.1"

		assert.Equal(t, "127.0.0.1", cfg.ResolveHTTPListen(),
			"listen=%q must not override an explicit http_listen", listen)
		assert.False(t, cfg.HTTPIsPubliclyReachable(),
			"an explicit loopback http_listen must keep the API private (listen=%q)", listen)
		assert.False(t, cfg.HTTPListenIsInherited())
	}
}

// Inheriting a public listen is the upgrade hazard: a node that never set
// http_listen goes from loopback-only to published. It must be reported as
// inherited so the startup path can warn about exactly that case and stay quiet
// about the node that was told to publish.
func TestResolveHTTPListen_InheritedPublicIsDistinguishable(t *testing.T) {
	inherited := &EndNodeConfig{}
	inherited.Listen = "0.0.0.0"

	explicit := &EndNodeConfig{}
	explicit.Listen = "0.0.0.0"
	explicit.HttpListen = "0.0.0.0"

	assert.Equal(t, inherited.ResolveHTTPListen(), explicit.ResolveHTTPListen(),
		"both bind the same address")
	assert.True(t, inherited.HTTPIsPubliclyReachable())
	assert.True(t, explicit.HTTPIsPubliclyReachable())

	assert.True(t, inherited.HTTPListenIsInherited(), "nobody chose this exposure")
	assert.False(t, explicit.HTTPListenIsInherited(), "this exposure was configured")
}

func TestLoadFromFile_HttpListen_Set(t *testing.T) {
	content := `
end_node:
  listen: "0.0.0.0"
  rpc_port: 62789
  http_listen: "127.0.0.1"
  http_port: 62790
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "0.0.0.0", cfg.EndNode.Listen)
	assert.Equal(t, "127.0.0.1", cfg.EndNode.HttpListen)
	assert.Equal(t, 62789, cfg.EndNode.RpcPort)
	assert.Equal(t, 62790, cfg.EndNode.HttpPort)
}

func TestLoadFromFile_HttpListen_Empty(t *testing.T) {
	content := `
end_node:
  listen: "0.0.0.0"
  rpc_port: 62789
  http_port: 62790
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	// http_listen not set → empty string (default 127.0.0.1 is applied in cmd/server.go)
	assert.Equal(t, "", cfg.EndNode.HttpListen)
	assert.Equal(t, "0.0.0.0", cfg.EndNode.Listen)
}

func TestLoadFromFile_HttpListen_BindAll(t *testing.T) {
	content := `
end_node:
  listen: "0.0.0.0"
  http_listen: "0.0.0.0"
  http_port: 62790
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "0.0.0.0", cfg.EndNode.HttpListen)
}

func TestLoadFromFile_HttpListen_SpecificIP(t *testing.T) {
	content := `
end_node:
  listen: "0.0.0.0"
  http_listen: "10.0.0.1"
  http_port: 62790
containers:
  containers:
    - type: xray
      enabled: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "10.0.0.1", cfg.EndNode.HttpListen)
}

func TestLoadFromFile_HttpListen_JSON(t *testing.T) {
	payload := map[string]interface{}{
		"end_node": map[string]interface{}{
			"listen":      "0.0.0.0",
			"http_listen": "127.0.0.1",
			"http_port":   float64(62790),
		},
		"containers": map[string]interface{}{
			"containers": []interface{}{
				map[string]interface{}{
					"type":    "xray",
					"enabled": true,
				},
			},
		},
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)

	assert.Equal(t, "0.0.0.0", cfg.EndNode.Listen)
	assert.Equal(t, "127.0.0.1", cfg.EndNode.HttpListen)
}

// TestLoadFromFile_LegacyMigration_FillsJWTAndNodeSources covers finding #1:
// the legacy-migration path must still apply the shared runtime defaults
// (jwt_secret + ping NodeSources) that a normal load gets — before the fix it
// returned early and left them empty, breaking /login.
func TestLoadFromFile_LegacyMigration_FillsJWTAndNodeSources(t *testing.T) {
	content := "server:\n" +
		"  type: end\n" +
		"  name: node-a\n" +
		"  listen: 0.0.0.0\n" +
		"proxy:\n" +
		"  host: example.com\n" +
		"  port: 443\n" +
		"cluster:\n" +
		"  name: c1\n" +
		"  token: t1\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.EndNode.JWTSecret, "migrated end node must get an auto jwt_secret")
	assert.NotEmpty(t, cfg.EndNode.Ping.NodeSources, "migrated config must get default NodeSources")
}

// TestLoadFromFile_StaticNodeNameIsAcceptedAndIgnored is the upgrade guard for
// dropping the seed name.
//
// static_nodes entries used to carry a `name:`. The field is gone from the
// struct — a seed says WHERE to dial and nothing else, since the peer reports
// its own name in the first response and a label typed here could only ever be
// an unverified guess presented as fact. Decoding is lenient, so an existing
// config keeps loading untouched and the leftover key is silently dropped.
// If anyone ever switches this loader to strict decoding, this test is what
// tells them they just broke every deployed config.
func TestLoadFromFile_StaticNodeNameIsAcceptedAndIgnored(t *testing.T) {
	content := `
store:
  dsn: /var/lib/v2raymg/data.db
end_node:
  name: node-1
  proxy_host: 10.0.0.9
  rpc_port: 9090
  cluster:
    token: cluster-token-abcdef01
    static_nodes:
      - name: a-label-from-an-older-config
        host: 10.0.0.1
        port: 9090
      - host: 10.0.0.2
        port: 9090
`
	path := filepath.Join(t.TempDir(), "conf.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err, "a config still carrying static_nodes[].name must keep loading")

	seeds := cfg.EndNode.Cluster.StaticNodes
	require.Len(t, seeds, 2)
	assert.Equal(t, "10.0.0.1", seeds[0].Host)
	assert.Equal(t, int32(9090), seeds[0].Port)
	assert.Equal(t, "10.0.0.2", seeds[1].Host)
	assert.Equal(t, int32(9090), seeds[1].Port)
}

func TestLoadFromFile_PingConfig(t *testing.T) {
	writeYAML := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}

	t.Run("defaults_to_true_when_unset", func(t *testing.T) {
		path := writeYAML(t, `
node_type: end
end_node:
  listen: 127.0.0.1
  rpc_port: 9090
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.Ping.EnableICMPPing)
		assert.True(t, cfg.EndNode.Ping.EnableTCPPing)
	})

	t.Run("respects_explicit_false_and_true_overrides", func(t *testing.T) {
		cases := []struct {
			name     string
			icmpPing bool
			tcpPing  bool
		}{
			{name: "both_false", icmpPing: false, tcpPing: false},
			{name: "icmp_false_tcp_true", icmpPing: false, tcpPing: true},
			{name: "icmp_true_tcp_false", icmpPing: true, tcpPing: false},
			{name: "both_true", icmpPing: true, tcpPing: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := fmt.Sprintf(`
node_type: end
end_node:
  listen: 127.0.0.1
  rpc_port: 9090
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
  ping:
    enable_icmp_ping: %t
    enable_tcp_ping: %t
`, tc.icmpPing, tc.tcpPing)
				path := writeYAML(t, body)
				cfg, err := LoadFromFile(path)
				require.NoError(t, err)
				assert.Equal(t, tc.icmpPing, cfg.EndNode.Ping.EnableICMPPing)
				assert.Equal(t, tc.tcpPing, cfg.EndNode.Ping.EnableTCPPing)
			})
		}
	})

	t.Run("leftover_enable_ping_check_ignored_and_warns", func(t *testing.T) {
		body := `
node_type: end
end_node:
  listen: 127.0.0.1
  rpc_port: 9090
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
  enable_ping_check: false
`
		path := writeYAML(t, body)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.Ping.EnableICMPPing)
		assert.True(t, cfg.EndNode.Ping.EnableTCPPing)

		var raw map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(body), &raw))
		warnings := WarnRemovedConfig(raw)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "end_node.enable_ping_check")
	})

	t.Run("example_config_loads_enabled_without_removed_warnings", func(t *testing.T) {
		examplePath := filepath.Join("..", "..", "..", "config", "config.example.yaml")
		cfg, err := LoadFromFileWithValidate(examplePath)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.Ping.EnableICMPPing)
		assert.True(t, cfg.EndNode.Ping.EnableTCPPing)

		data, err := os.ReadFile(examplePath)
		require.NoError(t, err)
		var raw map[string]any
		require.NoError(t, yaml.Unmarshal(data, &raw))
		assert.Empty(t, WarnRemovedConfig(raw))
	})

	t.Run("test_endnode_config_loads_disabled_without_removed_warnings", func(t *testing.T) {
		testEndnodePath := filepath.Join("..", "..", "..", "config", "test-endnode.yaml")
		cfg, err := LoadFromFile(testEndnodePath)
		require.NoError(t, err)
		assert.False(t, cfg.EndNode.Ping.EnableICMPPing)
		assert.False(t, cfg.EndNode.Ping.EnableTCPPing)
		require.NotEmpty(t, cfg.Containers.Containers)
		assert.Equal(t, contracts.ContainerXray, cfg.Containers.Containers[0].Type)
		assert.Equal(t, "/tmp/xray-test.json", cfg.Containers.Containers[0].Config["config_file"])
		assert.Equal(t, 62790, cfg.Containers.Containers[0].Config["grpc_port"])
		assert.Nil(t, cfg.Containers.Containers[0].Config["config_file_path"])
		assert.Nil(t, cfg.Containers.Containers[0].Config["grpc_address"])

		data, err := os.ReadFile(testEndnodePath)
		require.NoError(t, err)
		var raw map[string]any
		require.NoError(t, yaml.Unmarshal(data, &raw))
		assert.Empty(t, WarnRemovedConfig(raw))
	})

	t.Run("legacy_migration_maps_ping_fields", func(t *testing.T) {
		cases := []struct {
			name         string
			pingCheck    bool
			icmpCheck    bool
			wantTCPPing  bool
			wantICMPPing bool
		}{
			{
				name:         "tcp_true_icmp_false",
				pingCheck:    true,
				icmpCheck:    false,
				wantTCPPing:  true,
				wantICMPPing: false,
			},
			{
				name:         "both_false",
				pingCheck:    false,
				icmpCheck:    false,
				wantTCPPing:  false,
				wantICMPPing: false,
			},
			{
				name:         "tcp_false_icmp_true",
				pingCheck:    false,
				icmpCheck:    true,
				wantTCPPing:  false,
				wantICMPPing: true,
			},
			{
				name:         "both_true",
				pingCheck:    true,
				icmpCheck:    true,
				wantTCPPing:  true,
				wantICMPPing: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := fmt.Sprintf(`
server:
  type: end
  listen: 127.0.0.1
  ping_check: %t
  icmp_ping_check: %t
  rpc:
    port: 9090
  http:
    port: 8080
proxy:
  host: 127.0.0.1
`, tc.pingCheck, tc.icmpCheck)
				path := writeYAML(t, body)
				cfg, err := LoadFromFile(path)
				require.NoError(t, err)
				assert.Equal(t, tc.wantTCPPing, cfg.EndNode.Ping.EnableTCPPing)
				assert.Equal(t, tc.wantICMPPing, cfg.EndNode.Ping.EnableICMPPing)
			})
		}
	})
}

func TestLoadFromFile_MCPConfig(t *testing.T) {
	writeFile := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}

	t.Run("yaml_unset_uses_defaults", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.False(t, cfg.EndNode.MCP.Enabled)
		assert.True(t, cfg.EndNode.MCP.ReadOnly)
	})

	t.Run("yaml_enabled_true_keeps_read_only_default", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
  mcp:
    enabled: true
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.MCP.Enabled)
		assert.True(t, cfg.EndNode.MCP.ReadOnly)
	})

	t.Run("yaml_enabled_true_read_only_false", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
  mcp:
    enabled: true
    read_only: false
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.MCP.Enabled)
		assert.False(t, cfg.EndNode.MCP.ReadOnly)
	})

	t.Run("yaml_empty_mcp_mapping_keeps_defaults", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
  jwt_secret: test-jwt-secret-key-at-least-32-bytes-long
  mcp: {}
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.False(t, cfg.EndNode.MCP.Enabled)
		assert.True(t, cfg.EndNode.MCP.ReadOnly)
	})

	t.Run("json_unset_and_overrides", func(t *testing.T) {
		cases := []struct {
			name         string
			endNode      map[string]any
			wantEnabled  bool
			wantReadOnly bool
		}{
			{
				name: "unset",
				endNode: map[string]any{
					"listen":     "127.0.0.1",
					"http_port":  8080,
					"jwt_secret": "test-jwt-secret-key-at-least-32-bytes-long",
				},
				wantEnabled:  false,
				wantReadOnly: true,
			},
			{
				name: "enabled_only",
				endNode: map[string]any{
					"listen":     "127.0.0.1",
					"http_port":  8080,
					"jwt_secret": "test-jwt-secret-key-at-least-32-bytes-long",
					"mcp": map[string]any{
						"enabled": true,
					},
				},
				wantEnabled:  true,
				wantReadOnly: true,
			},
			{
				name: "enabled_and_writable",
				endNode: map[string]any{
					"listen":     "127.0.0.1",
					"http_port":  8080,
					"jwt_secret": "test-jwt-secret-key-at-least-32-bytes-long",
					"mcp": map[string]any{
						"enabled":   true,
						"read_only": false,
					},
				},
				wantEnabled:  true,
				wantReadOnly: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := json.Marshal(map[string]any{"end_node": tc.endNode})
				require.NoError(t, err)
				path := writeFile(t, "config.json", string(raw))
				cfg, err := LoadFromFile(path)
				require.NoError(t, err)
				assert.Equal(t, tc.wantEnabled, cfg.EndNode.MCP.Enabled)
				assert.Equal(t, tc.wantReadOnly, cfg.EndNode.MCP.ReadOnly)
			})
		}
	})

	t.Run("example_config_loads_with_mcp_defaults", func(t *testing.T) {
		examplePath := filepath.Join("..", "..", "..", "config", "config.example.yaml")
		cfg, err := LoadFromFileWithValidate(examplePath)
		require.NoError(t, err)
		assert.False(t, cfg.EndNode.MCP.Enabled)
		assert.True(t, cfg.EndNode.MCP.ReadOnly)
		assert.False(t, cfg.EndNode.AllowLoopbackChainTarget)
	})
}

func TestLoadFromFile_AllowLoopbackChainTarget(t *testing.T) {
	writeFile := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}

	t.Run("defaults_to_false", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.False(t, cfg.EndNode.AllowLoopbackChainTarget)
	})

	t.Run("yaml_true", func(t *testing.T) {
		path := writeFile(t, "config.yaml", `
end_node:
  listen: 127.0.0.1
  http_port: 8080
  allow_loopback_chain_target: true
`)
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.AllowLoopbackChainTarget)
	})

	t.Run("json_true", func(t *testing.T) {
		raw, err := json.Marshal(map[string]any{
			"end_node": map[string]any{
				"listen":                      "127.0.0.1",
				"http_port":                   8080,
				"allow_loopback_chain_target": true,
			},
		})
		require.NoError(t, err)
		path := writeFile(t, "config.json", string(raw))
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		assert.True(t, cfg.EndNode.AllowLoopbackChainTarget)
	})
}

func TestLogConfig_ApplyToLogger_AddSource(t *testing.T) {
	dir := t.TempDir()

	falsePath := filepath.Join(dir, "false.log")
	lFalse := LogConfig{Level: "info", Format: "text", Output: falsePath, AddSource: false}.ApplyToLogger()
	lFalse.Info("no source")
	dataFalse, err := os.ReadFile(falsePath)
	require.NoError(t, err)
	assert.NotContains(t, string(dataFalse), "source=")

	truePath := filepath.Join(dir, "true.log")
	lTrue := LogConfig{Level: "info", Format: "text", Output: truePath, AddSource: true}.ApplyToLogger()
	lTrue.Info("with source")
	dataTrue, err := os.ReadFile(truePath)
	require.NoError(t, err)
	assert.Contains(t, string(dataTrue), "source=")
}

func TestValidate_ResolveAdvertise(t *testing.T) {
	cfg := &AppConfig{}
	cfg.Store.DSN = "/tmp/test.db"
	cfg.Forward.MinPort = 10000
	cfg.Forward.MaxPort = 60000
	cfg.EndNode.ReverseProxy.GrpcAddr = "https://bad.example.com"

	err := Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reverse_proxy.grpc_addr")
}

func TestWarnRuntimeConfig_MihomoPortCollisions(t *testing.T) {
	t.Run("explicit_collides_with_rpc_and_http", func(t *testing.T) {
		cfg := &AppConfig{}
		cfg.EndNode.RpcPort = 9090
		cfg.EndNode.HttpPort = 8080
		cfg.Containers.Containers = []container.ContainerEntry{
			{
				Type:    contracts.ContainerMihomo,
				Enabled: true,
				Config:  map[string]any{"external_controller": "127.0.0.1:9090"},
			},
		}
		warnings := WarnRuntimeConfig(cfg)
		joined := strings.Join(warnings, "\n")
		assert.Contains(t, joined, "end_node.rpc_port")

		cfg.Containers.Containers[0].Config["external_controller"] = "127.0.0.1:8080"
		warnings = WarnRuntimeConfig(cfg)
		joined = strings.Join(warnings, "\n")
		assert.Contains(t, joined, "end_node.http_port")
	})

	t.Run("default_19090_collides_with_rpc_19090", func(t *testing.T) {
		cfg := &AppConfig{}
		cfg.EndNode.RpcPort = 19090
		cfg.Containers.Containers = []container.ContainerEntry{
			{
				Type:    contracts.ContainerMihomo,
				Enabled: true,
				Config:  map[string]any{},
			},
		}
		warnings := WarnRuntimeConfig(cfg)
		joined := strings.Join(warnings, "\n")
		assert.Contains(t, joined, "19090")
		assert.Contains(t, joined, "end_node.rpc_port")
	})

	t.Run("disabled_or_non_colliding_no_collision_warning", func(t *testing.T) {
		cfg := &AppConfig{}
		cfg.EndNode.RpcPort = 9090
		cfg.EndNode.HttpPort = 8080
		cfg.Containers.Containers = []container.ContainerEntry{
			{
				Type:    contracts.ContainerMihomo,
				Enabled: false,
				Config:  map[string]any{"external_controller": "127.0.0.1:9090"},
			},
		}
		warnings := WarnRuntimeConfig(cfg)
		assert.NotContains(t, strings.Join(warnings, "\n"), "collides")
	})
}

func TestLoadFromFile_RemotePingSourceDefaultUpdateInterval(t *testing.T) {
	body := `
end_node:
  ping:
    node_sources:
      - type: remote
        source: https://example.com/nodes.yaml
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.Len(t, cfg.EndNode.Ping.NodeSources, 1)
	assert.Equal(t, DefaultPingRemoteUpdateInterval, cfg.EndNode.Ping.NodeSources[0].UpdateInterval)
}

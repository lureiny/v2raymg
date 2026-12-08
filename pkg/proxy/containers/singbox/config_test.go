package singbox

import (
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func TestSingboxConfigDecodeDefaultsAndOverrides(t *testing.T) {
	var cfg SingboxConfig
	if err := cfg.Decode(nil); err != nil {
		t.Fatalf("Decode(nil) failed: %v", err)
	}
	if cfg.BinaryPath != "/usr/local/bin/sing-box" {
		t.Fatalf("BinaryPath = %q", cfg.BinaryPath)
	}
	if cfg.ConfigFilePath != "/etc/v2raymg/sing-box.json" {
		t.Fatalf("ConfigFilePath = %q", cfg.ConfigFilePath)
	}
	if cfg.DataDir != "/var/lib/v2raymg/sing-box" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.ReleaseTag != "latest" {
		t.Fatalf("ReleaseTag = %q", cfg.ReleaseTag)
	}
	if !cfg.AutoDownload {
		t.Fatal("AutoDownload should default to true")
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("LogLevel = %q", cfg.LogLevel)
	}
	if cfg.ManagementPorts() != nil {
		t.Fatalf("ManagementPorts() = %v, want nil", cfg.ManagementPorts())
	}
	if cfg.FixedInboundPorts() != nil {
		t.Fatalf("FixedInboundPorts() = %v, want nil", cfg.FixedInboundPorts())
	}

	// "config_file" alias when config_file_path is absent.
	var aliasCfg SingboxConfig
	if err := aliasCfg.Decode(map[string]any{
		"binary_path":   "/opt/bin/sing-box",
		"config_file":   "/tmp/sb-alias.json",
		"data_dir":      "/tmp/sb-data",
		"release_tag":   "v1.14.8",
		"auto_download": false,
		"log_level":     "WARN",
	}); err != nil {
		t.Fatalf("Decode(alias) failed: %v", err)
	}
	if aliasCfg.BinaryPath != "/opt/bin/sing-box" ||
		aliasCfg.ConfigFilePath != "/tmp/sb-alias.json" ||
		aliasCfg.DataDir != "/tmp/sb-data" ||
		aliasCfg.ReleaseTag != "v1.14.8" ||
		aliasCfg.AutoDownload ||
		aliasCfg.LogLevel != "warn" {
		t.Fatalf("unexpected decoded aliasCfg: %+v", aliasCfg)
	}

	// Explicit config_file_path takes precedence over config_file alias.
	var bothCfg SingboxConfig
	if err := bothCfg.Decode(map[string]any{
		"config_file_path": "/etc/sb-explicit.json",
		"config_file":      "/etc/sb-alias.json",
	}); err != nil {
		t.Fatalf("Decode(both) failed: %v", err)
	}
	if bothCfg.ConfigFilePath != "/etc/sb-explicit.json" {
		t.Fatalf("ConfigFilePath = %q, want explicit path", bothCfg.ConfigFilePath)
	}

	// All documented log levels should succeed.
	for _, lvl := range []string{"trace", "debug", "info", "warn", "warning", "error", "fatal", "panic"} {
		var lcfg SingboxConfig
		if err := lcfg.Decode(map[string]any{"log_level": lvl}); err != nil {
			t.Fatalf("Decode(log_level=%q) failed: %v", lvl, err)
		}
		if lcfg.LogLevel != lvl {
			t.Fatalf("LogLevel = %q, want %q", lcfg.LogLevel, lvl)
		}
	}
}

func TestSingboxConfigDecodeErrors(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want string
	}{
		{"bad_binary_path_type", map[string]any{"binary_path": 123}, "binary_path must be a string"},
		{"empty_binary_path", map[string]any{"binary_path": "  "}, "binary_path must not be empty"},
		{"bad_config_file_path_type", map[string]any{"config_file_path": 42}, "config_file_path must be a string"},
		{"empty_config_file_path", map[string]any{"config_file_path": ""}, "config_file_path must not be empty"},
		{"bad_config_file_type", map[string]any{"config_file": true}, "config_file must be a string"},
		{"empty_config_file", map[string]any{"config_file": "   "}, "config_file must not be empty"},
		{"bad_data_dir_type", map[string]any{"data_dir": 1}, "data_dir must be a string"},
		{"empty_data_dir", map[string]any{"data_dir": ""}, "data_dir must not be empty"},
		{"bad_release_tag_type", map[string]any{"release_tag": []string{}}, "release_tag must be a string"},
		{"empty_release_tag", map[string]any{"release_tag": " "}, "release_tag must not be empty"},
		{"bad_auto_download_type", map[string]any{"auto_download": "true"}, "auto_download must be a bool"},
		{"bad_log_level_type", map[string]any{"log_level": 2}, "log_level must be a string"},
		{"invalid_log_level", map[string]any{"log_level": "verbose"}, "invalid log_level"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg SingboxConfig
			err := cfg.Decode(tc.raw)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestSingboxFactoryRegistration(t *testing.T) {
	f, ok := container.GetFactory(contracts.ContainerSingbox)
	if !ok || f == nil {
		t.Fatalf("GetFactory(%q) not registered", contracts.ContainerSingbox)
	}
	if contracts.NormalizeContainerType("sing-box") != contracts.ContainerSingbox {
		t.Fatalf("NormalizeContainerType(sing-box) = %q", contracts.NormalizeContainerType("sing-box"))
	}
	cfgObj := f.NewConfigObj()
	cfg, ok := cfgObj.(*SingboxConfig)
	if !ok {
		t.Fatalf("NewConfigObj returned %T, want *SingboxConfig", cfgObj)
	}
	if err := cfg.Decode(map[string]any{
		"config_file_path": t.TempDir() + "/sing-box.json",
		"data_dir":         t.TempDir() + "/data",
	}); err != nil {
		t.Fatalf("cfg.Decode failed: %v", err)
	}
	c, err := f.New(container.BuildOptions{Config: cfg})
	if err != nil {
		t.Fatalf("factory.New failed: %v", err)
	}
	if c.Type() != contracts.ContainerSingbox {
		t.Fatalf("Type() = %q, want %q", c.Type(), contracts.ContainerSingbox)
	}
	if sc, ok := c.(interface{ Close() error }); ok {
		if err := sc.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}

	if _, err := f.New(container.BuildOptions{Config: struct{}{}}); err == nil {
		t.Fatal("expected error for wrong config type")
	}
	if _, err := f.New(container.BuildOptions{Config: (*SingboxConfig)(nil)}); err == nil {
		t.Fatal("expected error for nil *SingboxConfig")
	}
}

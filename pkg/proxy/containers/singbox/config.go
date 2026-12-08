package singbox

import (
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
)

// SingboxConfig holds configuration for the Mode B sing-box container.
type SingboxConfig struct {
	BinaryPath     string `json:"binary_path"`
	ConfigFilePath string `json:"config_file_path"`
	DataDir        string `json:"data_dir"`
	ReleaseTag     string `json:"release_tag"`
	AutoDownload   bool   `json:"auto_download"`
	LogLevel       string `json:"log_level"`
}

var validSingboxLogLevels = map[string]struct{}{
	"trace":   {},
	"debug":   {},
	"info":    {},
	"warn":    {},
	"warning": {},
	"error":   {},
	"fatal":   {},
	"panic":   {},
}

// Decode implements container.ContainerConfig.
func (c *SingboxConfig) Decode(cfg map[string]any) error {
	c.BinaryPath = "/usr/local/bin/sing-box"
	c.ConfigFilePath = "/etc/v2raymg/sing-box.json"
	c.DataDir = "/var/lib/v2raymg/sing-box"
	c.ReleaseTag = "latest"
	c.AutoDownload = true
	c.LogLevel = "info"

	if err := decodeStringField(cfg, "binary_path", &c.BinaryPath); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "config_file_path", &c.ConfigFilePath); err != nil {
		return err
	}
	if raw, exists := cfg["config_file"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return fmt.Errorf("singbox: config_file must be a string")
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("singbox: config_file must not be empty")
		}
		explicitVal, hasExplicit := cfg["config_file_path"]
		if !hasExplicit || explicitVal == nil {
			c.ConfigFilePath = v
		}
	}
	if err := decodeStringField(cfg, "data_dir", &c.DataDir); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "release_tag", &c.ReleaseTag); err != nil {
		return err
	}
	if raw, exists := cfg["auto_download"]; exists && raw != nil {
		v, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("singbox: auto_download must be a bool")
		}
		c.AutoDownload = v
	}
	if err := decodeStringField(cfg, "log_level", &c.LogLevel); err != nil {
		return err
	}

	return c.validate()
}

func decodeStringField(cfg map[string]any, key string, target *string) error {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return nil
	}
	v, ok := raw.(string)
	if !ok {
		return fmt.Errorf("singbox: %s must be a string", key)
	}
	*target = v
	return nil
}

func (c *SingboxConfig) validate() error {
	if strings.TrimSpace(c.BinaryPath) == "" {
		return fmt.Errorf("singbox: binary_path must not be empty")
	}
	if strings.TrimSpace(c.ConfigFilePath) == "" {
		return fmt.Errorf("singbox: config_file_path must not be empty")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("singbox: data_dir must not be empty")
	}
	if strings.TrimSpace(c.ReleaseTag) == "" {
		return fmt.Errorf("singbox: release_tag must not be empty")
	}
	lvl := strings.ToLower(strings.TrimSpace(c.LogLevel))
	if _, ok := validSingboxLogLevels[lvl]; !ok {
		return fmt.Errorf("singbox: invalid log_level %q (allowed: trace|debug|info|warn|warning|error|fatal|panic)", c.LogLevel)
	}
	c.LogLevel = lvl
	return nil
}

// ManagementPorts returns nil because sing-box runs without a control/API port.
func (c *SingboxConfig) ManagementPorts() []uint32 {
	return nil
}

// FixedInboundPorts returns nil because sing-box inbounds are dynamically managed.
func (c *SingboxConfig) FixedInboundPorts() []uint32 {
	return nil
}

var (
	_ container.ContainerConfig = (*SingboxConfig)(nil)
	_ container.PortDeclarator  = (*SingboxConfig)(nil)
)

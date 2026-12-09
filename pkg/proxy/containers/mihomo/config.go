package mihomo

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// MihomoConfig holds configuration for the mihomo container.
type MihomoConfig struct {
	BinaryPath     string `json:"binary_path"`
	ConfigFilePath string `json:"config_file_path"`
	// DataDir maps to mihomo's -d flag: the home directory where mihomo reads
	// GeoIP/GeoSite data files and writes runtime state.
	DataDir string `json:"data_dir"`
	// ExternalController is the mihomo REST API listen address (host:port).
	// v2raymg uses it as the sole control channel; bind to loopback only —
	// the API is not meant to be exposed.
	ExternalController string `json:"external_controller"`
	// Secret is the REST API bearer token. When empty, mihomo skips
	// authentication entirely; acceptable as long as ExternalController is
	// bound to 127.0.0.1.
	Secret string `json:"secret"`
	// ReleaseTag is the mihomo release tag used by the updater / auto-download
	// path. The default "latest" resolves via GitHub's /releases/latest endpoint
	// (returns the most recent non-prerelease stable). To track the permanent
	// Alpha pre-release, set this to "Prerelease-Alpha" explicitly.
	//
	// Name: "ReleaseTag" (not "Version") to avoid collision with the running
	// mihomo build string exposed by Container.Version().
	ReleaseTag string `json:"release_tag"`
	// AutoDownload enables fetching the binary via the updater when it is
	// missing at Start, and makes Container.Update() a real implementation
	// instead of an ErrNotSupported stub. Default true — set to false only
	// when the binary is pre-installed and its version is externally managed.
	AutoDownload bool `json:"auto_download"`
}

// Decode implements container.ContainerConfig.
func (c *MihomoConfig) Decode(cfg map[string]any) error {
	c.BinaryPath = "/usr/local/bin/mihomo"
	c.ConfigFilePath = "/etc/v2raymg/mihomo.yaml"
	c.DataDir = "/var/lib/v2raymg/mihomo"
	c.ExternalController = "127.0.0.1:19090"
	c.Secret = ""
	c.ReleaseTag = "latest"
	c.AutoDownload = true

	if err := decodeStringField(cfg, "binary_path", &c.BinaryPath); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "config_file_path", &c.ConfigFilePath); err != nil {
		return err
	}
	if raw, exists := cfg["config_file"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return fmt.Errorf("mihomo: config_file must be a string")
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("mihomo: config_file must not be empty")
		}
		if _, hasExplicit := cfg["config_file_path"]; !hasExplicit {
			c.ConfigFilePath = v
		}
	}
	if err := decodeStringField(cfg, "data_dir", &c.DataDir); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "external_controller", &c.ExternalController); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "secret", &c.Secret); err != nil {
		return err
	}
	if err := decodeStringField(cfg, "release_tag", &c.ReleaseTag); err != nil {
		return err
	}
	if v, ok := cfg["auto_download"].(bool); ok {
		c.AutoDownload = v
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
		return fmt.Errorf("mihomo: %s must be a string", key)
	}
	*target = v
	return nil
}

func (c *MihomoConfig) validate() error {
	if strings.TrimSpace(c.BinaryPath) == "" {
		return fmt.Errorf("mihomo: binary_path must not be empty")
	}
	if strings.TrimSpace(c.ConfigFilePath) == "" {
		return fmt.Errorf("mihomo: config_file_path must not be empty")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("mihomo: data_dir must not be empty")
	}
	if strings.TrimSpace(c.ExternalController) == "" {
		return fmt.Errorf("mihomo: external_controller must not be empty")
	}
	host, portStr, err := net.SplitHostPort(c.ExternalController)
	if err != nil {
		return fmt.Errorf("mihomo: external_controller %q is not a valid host:port: %w", c.ExternalController, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("mihomo: external_controller %q port must be an integer in 1..65535", c.ExternalController)
	}
	if !isLoopbackControllerHost(host) && strings.TrimSpace(c.Secret) == "" {
		return fmt.Errorf("mihomo: secret must not be empty when external_controller host %q is non-loopback", host)
	}
	if strings.TrimSpace(c.ReleaseTag) == "" {
		return fmt.Errorf("mihomo: release_tag must not be empty")
	}
	return nil
}

func isLoopbackControllerHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ManagementPorts returns the REST controller port parsed from ExternalController, if valid.
func (c *MihomoConfig) ManagementPorts() []uint32 {
	if c == nil {
		return nil
	}
	addr := strings.TrimSpace(c.ExternalController)
	if addr == "" {
		return nil
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || port <= 0 || port > 65535 {
		return nil
	}
	return []uint32{uint32(port)}
}

// FixedInboundPorts returns nil because mihomo inbounds are dynamically managed.
func (c *MihomoConfig) FixedInboundPorts() []uint32 {
	return nil
}

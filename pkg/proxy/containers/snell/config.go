package snell

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// SnellConfig holds configuration for the snell container.
type SnellConfig struct {
	BinaryPath     string `json:"binary_path"`
	ConfigFilePath string `json:"config_file_path"`
	Listen         string `json:"listen"`
	Port           int    `json:"port"`
	PSK            string `json:"psk"`
	Version        string `json:"version"`
	Obfs           string `json:"obfs"`
	ObfsHost       string `json:"obfs_host"`

	explicitListen   bool
	explicitPort     bool
	explicitPSK      bool
	explicitVersion  bool
	explicitObfs     bool
	explicitObfsHost bool
}

// Decode implements container.ContainerConfig.
func (c *SnellConfig) Decode(cfg map[string]any) error {
	c.BinaryPath = "/usr/local/bin/snell-server"
	c.ConfigFilePath = "/etc/v2raymg/snell.conf"
	c.Listen = "127.0.0.1"
	c.Port = 16160
	c.Version = "v5.0.1"
	c.Obfs = ""
	c.ObfsHost = ""
	c.explicitListen = false
	c.explicitPort = false
	c.explicitPSK = false
	c.explicitVersion = false
	c.explicitObfs = false
	c.explicitObfsHost = false

	if err := decodeOptionalPath(cfg, "binary_path", &c.BinaryPath); err != nil {
		return err
	}
	if err := decodeOptionalPath(cfg, "config_file_path", &c.ConfigFilePath); err != nil {
		return err
	}
	if v, ok := cfg["listen"].(string); ok && v != "" {
		c.Listen = v
		c.explicitListen = true
	}
	port, hasPort, err := decodeOptionalPort(cfg, "port")
	if err != nil {
		return err
	}
	if hasPort {
		c.Port = port
		c.explicitPort = true
	}
	if v, ok := cfg["psk"].(string); ok && v != "" {
		c.PSK = v
		if v != "auto" {
			c.explicitPSK = true
		}
	}
	if v, ok := cfg["version"].(string); ok && v != "" {
		c.Version = v
		c.explicitVersion = true
	}
	if rawObfs, exists := cfg["obfs"]; exists && rawObfs != nil {
		v, ok := rawObfs.(string)
		if !ok {
			return fmt.Errorf("snell: obfs must be a string")
		}
		norm := strings.ToLower(strings.TrimSpace(v))
		switch norm {
		case "":
		case "off", "none":
			c.Obfs = ""
			c.explicitObfs = true
		case "http", "tls":
			c.Obfs = norm
			c.explicitObfs = true
		default:
			return fmt.Errorf("snell: invalid obfs %q (supported: http, tls, off)", v)
		}
	}
	if rawObfsHost, exists := cfg["obfs_host"]; exists && rawObfsHost != nil {
		v, ok := rawObfsHost.(string)
		if !ok {
			return fmt.Errorf("snell: obfs_host must be a string")
		}
		trimmed := strings.TrimSpace(v)
		c.ObfsHost = trimmed
		c.explicitObfsHost = true
	}
	verNum := parseSnellVersionNumber(c.Version)
	if c.Obfs != "" && verNum >= 6 {
		return fmt.Errorf("snell: obfs is not supported on snell v%d", verNum)
	}
	if c.Obfs == "tls" && verNum >= 4 {
		return fmt.Errorf("snell: obfs=tls is only supported on snell v1-v3 (v4/v5 support http only)")
	}

	if c.PSK == "" || c.PSK == "auto" {
		psk, err := generatePSK()
		if err != nil {
			return fmt.Errorf("snell: generate psk: %w", err)
		}
		c.PSK = psk
		c.explicitPSK = false
	}

	return nil
}

func decodeOptionalPath(cfg map[string]any, key string, target *string) error {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return nil
	}
	v, ok := raw.(string)
	if !ok {
		return fmt.Errorf("snell: %s must be a string", key)
	}
	if v == "" {
		return nil
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("snell: %s must not be whitespace-only", key)
	}
	*target = v
	return nil
}

func decodeOptionalPort(cfg map[string]any, key string) (int, bool, error) {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	port, err := parseStrictIntPort(key, raw)
	if err != nil {
		return 0, false, err
	}
	if port <= 0 {
		return 0, false, nil
	}
	if port > 65535 {
		return 0, false, fmt.Errorf("snell: %s %d out of range [1, 65535]", key, port)
	}
	return port, true, nil
}

func parseStrictIntPort(key string, raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		if v > 65535 {
			return 0, fmt.Errorf("snell: %s %d out of range [1, 65535]", key, v)
		}
		if v < 0 {
			return -1, nil
		}
		return int(v), nil
	case uint64:
		if v > 65535 {
			return 0, fmt.Errorf("snell: %s %d out of range [1, 65535]", key, v)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("snell: %s must be an integer, got %v", key, v)
		}
		if v > 65535 {
			return 0, fmt.Errorf("snell: %s %v out of range [1, 65535]", key, v)
		}
		if v < 0 {
			return -1, nil
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("snell: %s must be an integer: %w", key, err)
		}
		if n > 65535 {
			return 0, fmt.Errorf("snell: %s %d out of range [1, 65535]", key, n)
		}
		if n < 0 {
			return -1, nil
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("snell: %s must be an integer, got %T", key, raw)
	}
}

// ManagementPorts returns the management ports used by snell (none).
func (c *SnellConfig) ManagementPorts() []uint32 {
	return nil
}

// FixedInboundPorts returns the fixed inbound port configured for snell, if valid.
func (c *SnellConfig) FixedInboundPorts() []uint32 {
	if c == nil || c.Port <= 0 || c.Port > 65535 {
		return nil
	}
	return []uint32{uint32(c.Port)}
}

// generatePSK generates a random 16-byte hex PSK.
func generatePSK() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

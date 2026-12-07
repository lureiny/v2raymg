package snell

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// SnellConfig holds configuration for the snell container.
type SnellConfig struct {
	BinaryPath     string `json:"binary_path"`
	ConfigFilePath string `json:"config_file_path"`
	Listen         string `json:"listen"`
	Port           int    `json:"port"`
	PSK            string `json:"psk"`
	Version        string `json:"version"`
}

// Decode implements container.ContainerConfig.
func (c *SnellConfig) Decode(cfg map[string]any) error {
	c.BinaryPath = "/usr/local/bin/snell-server"
	c.ConfigFilePath = "/etc/v2raymg/snell.conf"
	c.Listen = "127.0.0.1"
	c.Port = 16160
	c.Version = "v5.0.1"

	if v, ok := cfg["binary_path"].(string); ok {
		c.BinaryPath = v
	}
	if v, ok := cfg["config_file_path"].(string); ok {
		c.ConfigFilePath = v
	}
	if v, ok := cfg["listen"].(string); ok {
		c.Listen = v
	}
	var port int
	switch v := cfg["port"].(type) {
	case int:
		port = v
	case int64:
		port = int(v)
	case uint64:
		port = int(v)
	case float64:
		port = int(v)
	}
	if port > 0 {
		c.Port = port
	}
	if v, ok := cfg["psk"].(string); ok {
		c.PSK = v
	}
	if v, ok := cfg["version"].(string); ok {
		c.Version = v
	}

	if c.PSK == "" || c.PSK == "auto" {
		psk, err := generatePSK()
		if err != nil {
			return fmt.Errorf("snell: generate psk: %w", err)
		}
		c.PSK = psk
	}

	return nil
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

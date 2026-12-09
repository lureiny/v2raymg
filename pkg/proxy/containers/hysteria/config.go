package hysteria

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// HysteriaConfig holds configuration for the hysteria container.
type HysteriaConfig struct {
	BinaryPath     string `json:"binary_path"`
	ConfigFilePath string `json:"config_file_path"`
	Listen         string `json:"listen"`
	Port           int    `json:"port"`
	// Host is the public hostname clients use to reach this node. When
	// Domain is empty, Host is used as the TLS/ACME domain. Keeping the
	// two names separate lets configs that already use `host` (e.g.
	// subscription URIs) avoid duplicating the value.
	Host               string `json:"host"`
	Domain             string `json:"domain"`
	CertFile           string `json:"cert_file"` // TLS cert file path (optional fallback if certReader unavailable)
	KeyFile            string `json:"key_file"`  // TLS key file path (optional fallback if certReader unavailable)
	TrafficStatsPort   int    `json:"traffic_stats_port"`
	TrafficStatsSecret string `json:"traffic_stats_secret"`
	Version            string `json:"version"`

	fromDecode                 bool
	explicitListen             bool
	explicitPort               bool
	explicitDomain             bool
	explicitHost               bool
	explicitCertFile           bool
	explicitKeyFile            bool
	explicitTrafficStatsSecret bool
	explicitVersion            bool
}

func (c *HysteriaConfig) isExplicitListen() bool {
	return c.explicitListen || (!c.fromDecode && c.Listen != "")
}

func (c *HysteriaConfig) isExplicitPort() bool {
	return c.explicitPort || (!c.fromDecode && c.Port > 0)
}

func (c *HysteriaConfig) isExplicitVersion() bool {
	return c.explicitVersion || (!c.fromDecode && c.Version != "")
}

// Decode implements container.ContainerConfig.
func (c *HysteriaConfig) Decode(cfg map[string]any) error {
	c.BinaryPath = "/usr/local/bin/hysteria"
	c.ConfigFilePath = "/etc/v2raymg/hysteria.yaml"
	c.Listen = "0.0.0.0"
	// hysteria now sits behind the UDP forward layer and only listens on
	// 127.0.0.1, so the actual port number is an implementation detail.
	// Keep it below the default forward-pool range (10000–65535) to avoid
	// colliding with per-user public ports, and pick something other than
	// 443 so upgrading deployments release their public 443 automatically.
	c.Port = 9443
	c.TrafficStatsPort = 9999
	c.Version = "app/v2.7.1"
	c.fromDecode = true
	c.explicitListen = false
	c.explicitPort = false
	c.explicitDomain = false
	c.explicitHost = false
	c.explicitCertFile = false
	c.explicitKeyFile = false
	c.explicitTrafficStatsSecret = false
	c.explicitVersion = false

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
	if err := decodeOptionalPort(cfg, "port", &c.Port); err != nil {
		return err
	}
	if rawPort, exists := cfg["port"]; exists && rawPort != nil {
		if parsedPort, err := parseStrictIntPort("port", rawPort); err == nil && parsedPort != 0 {
			c.explicitPort = true
		}
	}
	if v, ok := cfg["host"].(string); ok && v != "" {
		c.Host = v
		c.explicitHost = true
	}
	if v, ok := cfg["domain"].(string); ok && v != "" {
		c.Domain = v
		c.explicitDomain = true
	}
	if err := decodeOptionalPort(cfg, "traffic_stats_port", &c.TrafficStatsPort); err != nil {
		return err
	}
	if v, ok := cfg["cert_file"].(string); ok && v != "" {
		c.CertFile = v
		c.explicitCertFile = true
	}
	if v, ok := cfg["key_file"].(string); ok && v != "" {
		c.KeyFile = v
		c.explicitKeyFile = true
	}
	if v, ok := cfg["traffic_stats_secret"].(string); ok && v != "" {
		c.TrafficStatsSecret = v
		c.explicitTrafficStatsSecret = true
	}
	if v, ok := cfg["version"].(string); ok && v != "" {
		c.Version = v
		c.explicitVersion = true
	}

	if c.TrafficStatsSecret == "" {
		secret, err := generateSecret()
		if err != nil {
			return fmt.Errorf("hysteria: generate traffic stats secret: %w", err)
		}
		c.TrafficStatsSecret = secret
	}

	// Fall back to host when domain is unset so deployments can configure a
	// single hostname instead of both `host` and `domain`. A further
	// fallback to the node-level ProxyHost is applied in hysteriaFactory.New
	// so upgrades don't require touching the hysteria config at all.
	if c.Domain == "" && c.Host != "" {
		c.Domain = c.Host
	}

	return nil
}

// ManagementPorts returns the management ports configured for hysteria.
func (c *HysteriaConfig) ManagementPorts() []uint32 {
	if c == nil || c.TrafficStatsPort <= 0 || c.TrafficStatsPort > 65535 {
		return nil
	}
	return []uint32{uint32(c.TrafficStatsPort)}
}

// FixedInboundPorts returns the fixed inbound port configured for hysteria, if valid.
func (c *HysteriaConfig) FixedInboundPorts() []uint32 {
	if c == nil || c.Port <= 0 || c.Port > 65535 {
		return nil
	}
	return []uint32{uint32(c.Port)}
}

// generateSecret generates a random 16-byte hex string.
func generateSecret() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func decodeOptionalPath(cfg map[string]any, key string, target *string) error {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return nil
	}
	v, ok := raw.(string)
	if !ok {
		return fmt.Errorf("hysteria: %s must be a string", key)
	}
	if v == "" {
		return nil
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("hysteria: %s must not be whitespace-only", key)
	}
	*target = v
	return nil
}

func decodeOptionalPort(cfg map[string]any, key string, target *int) error {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return nil
	}
	port, err := parseStrictIntPort(key, raw)
	if err != nil {
		return err
	}
	if port == 0 {
		return nil
	}
	if port < 0 || port > 65535 {
		return fmt.Errorf("hysteria: %s %d out of range [1, 65535]", key, port)
	}
	*target = port
	return nil
}

func parseStrictIntPort(key string, raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		if v < -1 || v > 65535 {
			return 0, fmt.Errorf("hysteria: %s %d out of range [1, 65535]", key, v)
		}
		return int(v), nil
	case uint64:
		if v > 65535 {
			return 0, fmt.Errorf("hysteria: %s %d out of range [1, 65535]", key, v)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("hysteria: %s must be an integer, got %v", key, v)
		}
		if v < -1e15 || v > 65535 {
			return 0, fmt.Errorf("hysteria: %s %v out of range [1, 65535]", key, v)
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("hysteria: %s must be an integer: %w", key, err)
		}
		if n > 65535 {
			return 0, fmt.Errorf("hysteria: %s %d out of range [1, 65535]", key, n)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("hysteria: %s must be an integer, got %T", key, raw)
	}
}

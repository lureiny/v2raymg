// Package xray provides Xray container implementation.
package xray

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func init() {
	container.RegisterFactory(contracts.ContainerXray, &xrayFactory{})
}

type xrayFactory struct{}

func (f *xrayFactory) NewConfigObj() container.ContainerConfig {
	return &ExecutorConfig{}
}

func (f *xrayFactory) New(opts container.BuildOptions) (container.Container, error) {
	cfg, ok := opts.Config.(*ExecutorConfig)
	if !ok || cfg == nil {
		return nil, fmt.Errorf("xray: invalid config type, expected *ExecutorConfig")
	}
	cfg.UserManager = opts.UserManager
	cfg.CertManager, _ = opts.CertManager.(CertManagerGetter)
	cfg.StoreMgr = opts.StoreMgr
	cfg.PortClaimer = opts.PortClaimer
	return NewExecutor(*cfg)
}

// Decode implements container.ContainerConfig for ExecutorConfig.
// It decodes a generic map into the fields relevant for xray configuration.
func (c *ExecutorConfig) Decode(cfg map[string]any) error {
	// 设置默认值
	c.BinaryPath = "/tmp/xray-bin/xray"
	c.ConfigFilePath = "/tmp/xray-config.json"
	c.GRPCAPIAddress = "127.0.0.1:62789"
	c.AutoDownload = true // 默认自动下载 xray 二进制

	// 用配置文件值覆盖
	if err := decodeOptionalExpandedPath(cfg, "binary_path", &c.BinaryPath); err != nil {
		return err
	}
	if err := decodeOptionalExpandedPath(cfg, "config_file", &c.ConfigFilePath); err != nil {
		return err
	}
	grpcPort, hasGRPCPort, err := decodeOptionalGRPCPort(cfg, "grpc_port")
	if err != nil {
		return err
	}
	if hasGRPCPort {
		c.GRPCAPIAddress = fmt.Sprintf("127.0.0.1:%d", grpcPort)
	}
	if v, ok := cfg["debug"].(bool); ok {
		c.Debug = v
	}
	if v, ok := cfg["auto_download"].(bool); ok {
		c.AutoDownload = v
	}
	return nil
}

func decodeOptionalExpandedPath(cfg map[string]any, key string, target *string) error {
	raw, exists := cfg[key]
	if !exists || raw == nil {
		return nil
	}
	v, ok := raw.(string)
	if !ok {
		return fmt.Errorf("xray: %s must be a string", key)
	}
	if v == "" {
		return nil
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("xray: %s must not be whitespace-only", key)
	}
	if strings.HasPrefix(v, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			v = home + v[1:]
		}
	}
	*target = v
	return nil
}

func decodeOptionalGRPCPort(cfg map[string]any, key string) (int, bool, error) {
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
		return 0, false, fmt.Errorf("xray: %s %d out of range [1, 65535]", key, port)
	}
	return port, true, nil
}

func parseStrictIntPort(key string, raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		if v > 65535 {
			return 0, fmt.Errorf("xray: %s %d out of range [1, 65535]", key, v)
		}
		if v < 0 {
			return -1, nil
		}
		return int(v), nil
	case uint64:
		if v > 65535 {
			return 0, fmt.Errorf("xray: %s %d out of range [1, 65535]", key, v)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("xray: %s must be an integer, got %v", key, v)
		}
		if v > 65535 {
			return 0, fmt.Errorf("xray: %s %v out of range [1, 65535]", key, v)
		}
		if v < 0 {
			return -1, nil
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("xray: %s must be an integer: %w", key, err)
		}
		if n > 65535 {
			return 0, fmt.Errorf("xray: %s %d out of range [1, 65535]", key, n)
		}
		if n < 0 {
			return -1, nil
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("xray: %s must be an integer, got %T", key, raw)
	}
}

// ManagementPorts returns the gRPC API port parsed from GRPCAPIAddress, if valid.
func (c *ExecutorConfig) ManagementPorts() []uint32 {
	if c == nil {
		return nil
	}
	addr := strings.TrimSpace(c.GRPCAPIAddress)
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

// FixedInboundPorts returns nil because xray inbounds are dynamically managed.
func (c *ExecutorConfig) FixedInboundPorts() []uint32 {
	return nil
}

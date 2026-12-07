// Package xray provides Xray container implementation.
package xray

import (
	"fmt"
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
	if v, ok := cfg["binary_path"].(string); ok && v != "" {
		if strings.HasPrefix(v, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				v = home + v[1:]
			}
		}
		c.BinaryPath = v
	}
	if v, ok := cfg["config_file"].(string); ok && v != "" {
		if strings.HasPrefix(v, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				v = home + v[1:]
			}
		}
		c.ConfigFilePath = v
	}
	var grpcPort int
	switch v := cfg["grpc_port"].(type) {
	case int:
		grpcPort = v
	case int64:
		grpcPort = int(v)
	case uint64:
		grpcPort = int(v)
	case float64:
		grpcPort = int(v)
	}
	if grpcPort > 0 {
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

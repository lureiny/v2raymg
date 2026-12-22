// Package xray provides Xray container implementation.
package xray

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/lureiny/v2raymg/pkg/log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray/profilegen"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	errs "github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/proxy/tools/process"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/app/proxyman"
	netpb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/common/net"
	ss2022pb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/shadowsocks_2022"
	trojanpb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/trojan"
	vlessaccount "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/vless"
	vlessinbound "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/vless/inbound"
	vmesspb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/vmess"
	vmessinbound "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/proxy/vmess/inbound"
	grpcpkg "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/grpc"
	hupkg "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/httpupgrade"
	realitypb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/reality"
	splithttppb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/splithttp"
	tlspb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/tls"
	wspb "github.com/lureiny/v2raymg/pkg/xrayapi/internalproto/gen/transport/internet/websocket"
	"github.com/lureiny/v2raymg/pkg/xrayapi/types"
	"google.golang.org/protobuf/proto"
)

// Executor runs Xray process.
// It embeds BaseContainer for generic lifecycle management and adds xray-specific functionality.
type Executor struct {
	*container.BaseContainer // embedded base container for lifecycle management
	*process.Runner          // embedded generic process runner
	config                   ExecutorConfig
	updater                  *Updater
	grpcAPIAddress           string
	inbounds                 map[string]*XrayInbound           // in-memory inbound storage
	outbounds                map[string]contracts.OutboundSpec // in-memory standalone outbound storage (protected by leaf outboundsMu)
	routingRules             map[string]contracts.RoutingRuleSpec
	remoteResolved           map[string]*routing.ParsedRuleSet
	inboundsMu               sync.RWMutex
	outboundsMu              sync.RWMutex // strict leaf lock guarding e.outbounds; lock order: inboundOpMu -> inboundsMu -> outboundsMu -> routingRulesMu
	routingRulesMu           sync.RWMutex // strict leaf lock guarding e.routingRules and e.remoteResolved
	inboundOpMu              sync.Mutex   // serializes inbound/outbound/routing lifecycle mutations
	autoSniffActive          bool         // guarded by inboundOpMu
	remoteFetcherMu          sync.Mutex   // standalone leaf lock guarding lazy initialization of remoteFetcher
	remoteFetcher            *routing.RemoteRuleFetcher
	renderer                 *Renderer

	// UserManager integration
	userMgr         *usermanager.UserManager
	userEventCh     chan usermanager.UserEvent
	userEventStopCh chan struct{}
	userEventWg     sync.WaitGroup
	userMgrSubCh    <-chan usermanager.UserEvent
	forwardStopCh   chan struct{}
	forwardWg       sync.WaitGroup
	lifecycleMu     sync.Mutex
	closeOnce       sync.Once

	// certManager provides certificate lookup for TLS inbounds.
	// Optional: only required when FastAddInbound is called with a domain parameter.
	certManager CertManagerGetter

	// storeMgr provides unified access to persistence stores.
	storeMgr *store.StoreManager

	// portClaimer is the process-wide port authority. Every inbound listen
	// port goes through it so no forward rule can be handed a port an xray
	// inbound already owns, and vice versa. The ports claimed here are for
	// xray's own 127.0.0.1 listeners; the public relay in front of one is
	// separate and goes through UserManager.GetBindPort -> forward.AddRule.
	// nil in unit tests, which then take ports at face value.
	portClaimer container.PortClaimer

	// Reconcile loop for periodic user sync
	reconcileStopCh chan struct{}
	reconcileWg     sync.WaitGroup

	// routingRunner overrides subprocess execution for xray api routing commands in tests.
	routingRunner cliRunner
}

func (e *Executor) routingCLI() *routingCLIClient {
	return newRoutingCLIClient(e.config.BinaryPath, e.grpcAPIAddress, e.routingRunner)
}

// ExecutorConfig holds executor configuration.
type ExecutorConfig struct {
	BinaryPath     string
	ConfigFilePath string
	ContainerType  container.ContainerType
	VersionRegex   string
	GRPCAPIAddress string // e.g., "127.0.0.1:62789"
	UpdateConfig   UpdaterConfig
	AutoDownload   bool // auto download binary if not exists

	// Debug enables debug logging for gRPC operations
	Debug bool

	// PortClaimer is the process-wide port authority. Inbound listen ports are
	// claimed there so no other component — another container, or the forward
	// layer — can be handed the same port. nil disables claiming, which is only
	// correct for tests that construct an Executor in isolation.
	PortClaimer container.PortClaimer

	// StoreMgr provides unified access to persistence stores (UserStore + InboundStore).
	// When set, inbounds are persisted and Restore() can reload them after restart.
	StoreMgr *store.StoreManager

	// UserManager provides user manager for event handling and periodic sync.
	// When set, the executor subscribes to user events on creation.
	UserManager *usermanager.UserManager

	// CertManager provides certificate lookup for TLS inbounds.
	// Optional: only required when FastAddInbound is called with a domain parameter.
	CertManager CertManagerGetter

	// ReconcileInterval specifies how often to sync users from UserManager to inbounds.
	// Default: 30 seconds. Set to 0 to disable.
	ReconcileInterval time.Duration
}

// executorHooks implements container.Hooks for the Executor.
type executorHooks struct {
	executor *Executor
}

// GetRunFunc returns the run and stop functions for the Xray process.
// This is the key integration point with BaseContainer.
func (h *executorHooks) GetRunFunc() (run func() error, stop func() error) {
	return h.executor.startInternal, h.executor.stopInternal
}

// NewExecutor creates a new Xray executor.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if cfg.BinaryPath == "" {
		return nil, fmt.Errorf("binary path required")
	}
	if cfg.ContainerType == "" {
		cfg.ContainerType = container.ContainerXray
	}
	if cfg.GRPCAPIAddress == "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			port := ln.Addr().(*net.TCPAddr).Port
			_ = ln.Close()
			cfg.GRPCAPIAddress = fmt.Sprintf("127.0.0.1:%d", port)
		} else {
			cfg.GRPCAPIAddress = "127.0.0.1:62789"
		}
	}

	// Create generic process runner with xray-specific config
	runner, err := process.NewRunner(process.RunnerConfig{
		BinaryPath: cfg.BinaryPath,
		Args:       []string{"run"}, // xray specific: "run" command
		ConfigFile: cfg.ConfigFilePath,
		Stdout:     log.NewPrefixWriter(os.Stdout, string(cfg.ContainerType)),
		Stderr:     log.NewPrefixWriter(os.Stderr, string(cfg.ContainerType)),
	})
	if err != nil {
		return nil, err
	}

	e := &Executor{
		Runner:         runner,
		config:         cfg,
		grpcAPIAddress: cfg.GRPCAPIAddress,
		inbounds:       make(map[string]*XrayInbound),
		outbounds:      make(map[string]contracts.OutboundSpec),
		routingRules:   make(map[string]contracts.RoutingRuleSpec),
		remoteResolved: make(map[string]*routing.ParsedRuleSet),
		renderer:       NewRenderer(),
		storeMgr:       cfg.StoreMgr,
		portClaimer:    cfg.PortClaimer,
	}

	// Wire dependencies from config
	if cfg.UserManager != nil {
		e.userMgr = cfg.UserManager
		e.userEventCh = make(chan usermanager.UserEvent, 100)
		e.forwardStopCh = make(chan struct{})
	}
	if cfg.CertManager != nil {
		e.certManager = cfg.CertManager
	}

	// Initialize BaseContainer with hooks
	hooks := &executorHooks{executor: e}
	e.BaseContainer = container.NewBaseContainer(contracts.ContainerXray, hooks)

	// Initialize updater if:
	// 1. Explicit update config is provided (UpdateConfig.BinaryPath != "")
	// 2. OR AutoDownload is enabled (need default updater for auto-download)
	if cfg.UpdateConfig.BinaryPath != "" || cfg.AutoDownload {
		// Build updater config: use explicit config or create default
		updaterConfig := cfg.UpdateConfig
		if updaterConfig.BinaryPath == "" {
			// Create default updater config based on BinaryPath
			// Default config source:
			// - BinaryPath: uses the executor's BinaryPath
			// - DownloadDir: /tmp (or same directory as binary path)
			// - Repo: XTLS/Xray-core
			// - AssetName: Xray-linux-64.zip
			binaryDir := filepath.Dir(cfg.BinaryPath)
			if binaryDir == "." {
				binaryDir = "/tmp"
			}
			updaterConfig = UpdaterConfig{
				BinaryPath:  cfg.BinaryPath,
				DownloadDir: binaryDir,
				Owner:       "XTLS",
				Repo:        "Xray-core",
				AssetName:   defaultXrayAssetName(),
				BinaryName:  "xray",
			}
		}

		updater, err := NewUpdater(updaterConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create updater: %w", err)
		}
		updater.SetProcessController(e)
		e.updater = updater
	}

	if cfg.UserManager != nil {
		sub := cfg.UserManager.Subscribe()
		e.userMgrSubCh = sub
		e.forwardWg.Add(1)
		go e.forwardUserEvents(sub, e.forwardStopCh)
	}

	return e, nil
}

// EnsureBinary checks if the xray binary exists.
// If not found and AutoDownload is enabled, it will try to download the binary.
// Returns error if:
// - Binary not found and AutoDownload is false
// - AutoDownload is true but updater is not available (should not happen after NewExecutor fix)
func (e *Executor) EnsureBinary(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Check if binary exists
	verCtx, verCancel := context.WithTimeout(ctx, 5*time.Second)
	cmd := exec.CommandContext(verCtx, e.config.BinaryPath, "version")
	err := cmd.Run()
	verCancel()
	if err == nil {
		return nil // Binary exists
	}

	// Binary not found
	// Ensure DownloadDir exists before auto-download
	downloadDir := filepath.Dir(e.config.BinaryPath)
	if err := os.MkdirAll(downloadDir, 0755); err != nil {
		return fmt.Errorf("create download dir %s: %w", downloadDir, err)
	}

	// Binary not found
	if e.config.AutoDownload {
		// Strong validation: AutoDownload=true must have updater
		if e.updater == nil {
			return fmt.Errorf("auto-download is enabled but updater is not available; please configure UpdateConfig or use NewExecutor with AutoDownload=true")
		}

		// Auto-download binary
		targetTag := e.config.VersionRegex
		if targetTag == "" {
			targetTag = "latest"
		}

		log.Info("[Xray Executor] binary not found, starting auto-download", "path", e.config.BinaryPath, "target", targetTag)

		_, err := e.updater.Update(ctx, container.UpdateRequest{
			TargetTag:     targetTag,
			RestartPolicy: container.RestartPolicyNever, // Don't start process during auto-download
		})
		if err != nil {
			log.Error("[Xray Executor] auto-download failed", "err", err)
			return fmt.Errorf("failed to auto-download xray: %w", err)
		}

		log.Info("[Xray Executor] auto-download successful", "path", e.config.BinaryPath)
		return nil
	}

	return fmt.Errorf("xray binary not found at %s", e.config.BinaryPath)
}

// EnsureConfig checks if a valid config file exists.
// If present on disk, ensures api.services contains "RoutingService" (updating
// the file if missing) and emits warnings if outbounds[0] is not "direct" or
// routing.rules ends with a catch-all rule that would shadow appended chain rules.
// If not provided or missing, generates a default config with API enabled.
func (e *Executor) EnsureConfig() error {
	if e.config.ConfigFilePath != "" {
		if info, err := os.Stat(e.config.ConfigFilePath); err == nil {
			return e.prepareExistingConfig(e.config.ConfigFilePath, info.Mode().Perm())
		}
	}

	// Generate default config
	return e.generateDefaultConfig()
}

func (e *Executor) prepareExistingConfig(configPath string, perm os.FileMode) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("failed to read existing xray config %s: %w", configPath, err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("failed to parse existing xray config %s: %w", configPath, err)
	}
	if raw == nil {
		raw = map[string]interface{}{}
	}

	needsWrite := false
	apiMap, ok := raw["api"].(map[string]interface{})
	if !ok || apiMap == nil {
		raw["api"] = map[string]interface{}{
			"tag":      APIInboundTag,
			"services": []string{"HandlerService", "LoggerService", "StatsService", "RoutingService"},
		}
		needsWrite = true
	} else {
		if _, hasTag := apiMap["tag"]; !hasTag {
			apiMap["tag"] = APIInboundTag
			needsWrite = true
		}
		rawServices, hasServices := apiMap["services"].([]interface{})
		if !hasServices {
			apiMap["services"] = []string{"HandlerService", "LoggerService", "StatsService", "RoutingService"}
			needsWrite = true
		} else {
			hasRouting := false
			for _, svc := range rawServices {
				if s, _ := svc.(string); s == "RoutingService" {
					hasRouting = true
					break
				}
			}
			if !hasRouting {
				apiMap["services"] = append(rawServices, "RoutingService")
				needsWrite = true
			}
		}
	}

	if needsWrite {
		updated, err := json.MarshalIndent(raw, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal updated xray config %s: %w", configPath, err)
		}
		updated = append(updated, '\n')
		if perm == 0 {
			perm = 0644
		}
		if err := os.WriteFile(configPath, updated, perm); err != nil {
			return fmt.Errorf("failed to write updated xray config %s: %w", configPath, err)
		}
	}

	// Warn if outbounds[0] is not "direct" (default fallback could misroute).
	warnOutbound0 := false
	if outbounds, ok := raw["outbounds"].([]interface{}); !ok || len(outbounds) == 0 {
		warnOutbound0 = true
	} else if first, ok := outbounds[0].(map[string]interface{}); !ok {
		warnOutbound0 = true
	} else if tag, _ := first["tag"].(string); tag != "direct" {
		warnOutbound0 = true
	}
	if warnOutbound0 {
		log.Warn("[EnsureConfig] xray config outbounds[0] is not tagged \"direct\"; direct traffic without matching routing rules may misroute", "config", configPath)
	}

	// Warn if routing.rules ends with a catch-all rule that shadows -append chain rules.
	if routing, ok := raw["routing"].(map[string]interface{}); ok {
		if rules, ok := routing["rules"].([]interface{}); ok && len(rules) > 0 {
			if lastRule, ok := rules[len(rules)-1].(map[string]interface{}); ok && isCatchAllRoutingRule(lastRule) {
				log.Warn("[EnsureConfig] xray config routing.rules ends with a catch-all rule that may shadow dynamically appended chain rules", "config", configPath)
			}
		}
	}

	return nil
}

func isCatchAllRoutingRule(rule map[string]interface{}) bool {
	if rule == nil {
		return false
	}
	outTag, _ := rule["outboundTag"].(string)
	balTag, _ := rule["balancerTag"].(string)
	if strings.TrimSpace(outTag) == "" && strings.TrimSpace(balTag) == "" {
		return false
	}

	for _, key := range []string{"inboundTag", "domain", "source", "sourceIP", "user", "protocol", "attrs", "sourcePort"} {
		if hasNonEmptyRuleSelector(rule[key]) {
			return false
		}
	}

	if ipVal, exists := rule["ip"]; exists && hasNonEmptyRuleSelector(ipVal) {
		if !isAllIPSelector(ipVal) {
			return false
		}
	}

	if portVal, exists := rule["port"]; exists && portVal != nil {
		portStr := strings.TrimSpace(fmt.Sprint(portVal))
		if portStr != "" && portStr != "0-65535" && portStr != "1-65535" {
			return false
		}
	}

	if netVal, exists := rule["network"]; exists && netVal != nil {
		netStr := strings.ToLower(strings.TrimSpace(fmt.Sprint(netVal)))
		if netStr != "" {
			hasTCP := strings.Contains(netStr, "tcp")
			hasUDP := strings.Contains(netStr, "udp")
			if !(hasTCP && hasUDP) {
				return false
			}
		}
	}

	return true
}

func hasNonEmptyRuleSelector(v interface{}) bool {
	if v == nil {
		return false
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) != ""
	case []string:
		return len(val) > 0
	case []interface{}:
		return len(val) > 0
	case map[string]interface{}:
		return len(val) > 0
	default:
		return true
	}
}

func isAllIPSelector(v interface{}) bool {
	items, ok := v.([]interface{})
	if !ok {
		return false
	}
	hasV4, hasV6 := false, false
	for _, item := range items {
		s, _ := item.(string)
		switch strings.TrimSpace(s) {
		case "0.0.0.0/0":
			hasV4 = true
		case "::/0":
			hasV6 = true
		}
	}
	return hasV4 && hasV6
}

// killProcessOnPort kills any process listening on the given TCP port.
// Uses /proc/net/tcp (Linux) to find the PID, then sends SIGKILL.
// Returns nil if no process is found or if kill succeeds.
func killProcessOnPort(port int) error {
	// Read /proc/net/tcp for listening sockets
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		// Not Linux or no access — skip silently
		return nil
	}

	// Format: sl  local_address rem_address st tx_queue:rx_queue ...
	// local_address is hex "IPADDR:PORT" in little-endian
	hexPort := fmt.Sprintf("%04X", port)
	var inodes []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		local := fields[1] // e.g. "0100007F:F5B5"
		parts := strings.Split(local, ":")
		if len(parts) != 2 {
			continue
		}
		if strings.EqualFold(parts[1], hexPort) {
			inodes = append(inodes, fields[9]) // inode field
		}
	}

	if len(inodes) == 0 {
		return nil // nothing listening on that port
	}

	// Walk /proc/*/fd to find PID owning the inode
	inodeSet := make(map[string]bool)
	for _, ino := range inodes {
		inodeSet[ino] = true
	}

	procDirs, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	killed := false
	for _, fdPath := range procDirs {
		target, err := os.Readlink(fdPath)
		if err != nil {
			continue
		}
		// target looks like "socket:[12345]"
		if !strings.HasPrefix(target, "socket:[") {
			continue
		}
		ino := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
		if !inodeSet[ino] {
			continue
		}
		// Extract PID from path /proc/<pid>/fd/<n>
		parts := strings.Split(fdPath, "/")
		if len(parts) < 3 {
			continue
		}
		pidInt := 0
		if _, err := fmt.Sscanf(parts[2], "%d", &pidInt); err != nil || pidInt <= 1 || pidInt == os.Getpid() {
			continue
		}
		proc, err := os.FindProcess(pidInt)
		if err != nil {
			continue
		}
		if err := proc.Kill(); err != nil {
			log.Warn("[killProcessOnPort] kill failed", "pid", pidInt, "err", err)
		} else {
			log.Info("[killProcessOnPort] killed stale process", "pid", pidInt, "port", port)
			killed = true
		}
	}

	if killed {
		// Brief pause to let the kernel release the port
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

// parsePortFromAddr extracts the port number from a "host:port" address.
// Falls back to 62789 if parsing fails.
func parsePortFromAddr(addr string) int {
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return 62789
	}
	port, err := strconv.Atoi(strings.TrimSpace(addr[idx+1:]))
	if err != nil || port <= 0 || port > 65535 {
		return 62789
	}
	return port
}

// generateDefaultConfig creates a minimal xray config with API enabled.
func (e *Executor) generateDefaultConfig() error {
	// Create a temp config file
	tmpDir := os.TempDir()
	configPath := filepath.Join(tmpDir, "xray-"+time.Now().Format("20060102150405")+".json")

	// Generate minimal config with API port aligned to grpcAPIAddress
	model := contracts.ContainerModel{
		Type:     contracts.ContainerXray,
		APIPort:  parsePortFromAddr(e.grpcAPIAddress),
		Inbounds: []contracts.InboundSpec{}, // 空，不创建默认 inbound
	}

	nativeConfig, err := e.renderer.ToProvider(model)
	if err != nil {
		return fmt.Errorf("failed to generate default config: %w", err)
	}

	if err := os.WriteFile(configPath, nativeConfig.JSON, 0644); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	e.config.ConfigFilePath = configPath
	e.Runner.SetConfig(process.RunnerConfig{
		BinaryPath: e.config.BinaryPath,
		Args:       []string{"run"},
		ConfigFile: configPath,
		Stdout:     log.NewPrefixWriter(os.Stdout, string(e.config.ContainerType)),
		Stderr:     log.NewPrefixWriter(os.Stderr, string(e.config.ContainerType)),
	})

	return nil
}

// Start runs the full startup sequence:
// 0. Check usermanager is set (required)
// 1. Start user event handler and reconcile loop
// 2. Ensure binary exists
// 3. Ensure config exists
// 4. Start the process
func (e *Executor) Start() error {
	if e.userMgr == nil {
		return errs.New(errs.ErrUserManagerRequired,
			"usermanager is required to start container; call SetUserManager before Start")
	}
	// Reconcile crashed subprocess state: if BaseContainer thinks we are Running
	// after the child process exited, stop BaseContainer cleanly so Start() restarts.
	if e.BaseContainer.State() == container.ContainerStateRunning && !e.IsRunning() {
		if err := e.BaseContainer.Stop(); err != nil {
			return err
		}
	}
	if err := e.BaseContainer.Start(); err != nil {
		return err
	}
	e.waitForAPIReadyBeforeRestore()
	if err := e.restoreOutbounds(context.Background()); err != nil {
		log.Warn("[Start] failed to replay outbounds", "err", err)
	}
	return nil
}

func (e *Executor) startInternal() error {
	// Step 0: Check usermanager is set (required for user management)
	if e.userMgr == nil {
		return errs.New(errs.ErrUserManagerRequired,
			"usermanager is required to start container; call SetUserManager before Start")
	}

	// Step 0b: Kill any stale xray process occupying the gRPC port.
	// This can happen when the previous demo run was killed (SIGKILL) and the
	// xray child process became an orphan. If we don't kill it, the new xray
	// process will bind the same config port and the stale one's in-memory state
	// (including inbound tags) will be visible on the gRPC API.
	if e.grpcAPIAddress != "" {
		if err := killProcessOnPort(parsePortFromAddr(e.grpcAPIAddress)); err != nil {
			log.Warn("[Start] failed to kill stale process on port",
				"port", parsePortFromAddr(e.grpcAPIAddress), "err", err)
		}
	}

	// Step 1: Start user event handler (for checkUser sync)
	// This must be done before starting to process user events
	startedHandler := e.startUserEventHandler()

	// Step 1b: Start periodic user reconciliation
	startedReconcile := e.startReconcileLoop()

	started := false
	defer func() {
		if !started {
			if startedReconcile {
				e.stopReconcileLoop()
			}
			if startedHandler {
				e.stopUserEventHandler()
			}
		}
	}()

	// Step 2: Ensure binary exists
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer dlCancel()
	if err := e.EnsureBinary(dlCtx); err != nil {
		return fmt.Errorf("binary check failed: %w", err)
	}

	// Step 3: Ensure config exists
	if err := e.EnsureConfig(); err != nil {
		return fmt.Errorf("config check failed: %w", err)
	}

	// Step 4: Start the process
	if err := e.Runner.Start(); err != nil {
		return err
	}

	// Give the OS a moment to schedule the xray process before returning.
	// Without this delay, subsequent gRPC calls may fail because xray hasn't
	// begun execution yet.
	time.Sleep(500 * time.Millisecond)
	started = true
	return nil
}

// Reload triggers config reload via restart and restores persisted inbounds.
func (e *Executor) Reload() error {
	return e.Restart()
}

// IsRunning checks if the Xray process is running.
// This is needed to satisfy ProcessController interface used by Updater.
func (e *Executor) IsRunning() bool {
	return e != nil && e.Runner != nil && e.Runner.IsRunning()
}

// State returns the container's runtime state reconciled with live runner status.
func (e *Executor) State() container.ContainerState {
	st := e.BaseContainer.State()
	if st == container.ContainerStateRunning && (e.Runner == nil || !e.Runner.IsRunning()) {
		return container.ContainerStateStopped
	}
	return st
}

// Stop stops the Xray container via BaseContainer lifecycle management.
func (e *Executor) Stop() error {
	if err := e.BaseContainer.Stop(); err != nil {
		return err
	}
	if e.Runner != nil && e.Runner.IsRunning() {
		return e.stopInternal()
	}
	return nil
}

func (e *Executor) stopInternal() error {
	// Stop background loops before stopping the process.
	e.stopReconcileLoop()
	e.stopUserEventHandler()
	if e.Runner == nil {
		return nil
	}
	return e.Runner.Stop()
}

// Close tears down background loops and the UserManager event subscription
// started at construction. Safe to call multiple times and concurrently.
func (e *Executor) Close() {
	e.closeOnce.Do(func() {
		e.stopReconcileLoop()
		e.stopUserEventHandler()

		e.lifecycleMu.Lock()
		stopCh := e.forwardStopCh
		sub := e.userMgrSubCh
		e.userMgrSubCh = nil
		e.lifecycleMu.Unlock()

		if stopCh != nil {
			close(stopCh)
		}
		if e.userMgr != nil && sub != nil {
			e.userMgr.Unsubscribe(sub)
		}
		e.forwardWg.Wait()
	})
}

// Restart restarts the Xray process directly (for Container interface)
// and replays persisted inbounds and chain routing state.
func (e *Executor) Restart() error {
	if e.BaseContainer.State() == container.ContainerStateStopped && e.Runner != nil && e.Runner.IsRunning() {
		if err := e.stopInternal(); err != nil {
			return err
		}
	}
	if err := e.BaseContainer.Restart(); err != nil {
		return err
	}
	e.waitForAPIReadyBeforeRestore()
	return e.Restore(context.Background())
}

// WaitForAPIReady blocks until xray's gRPC API is accepting connections.
// Used by Restart, Reload, and Updater after restarting the xray subprocess.
func (e *Executor) WaitForAPIReady(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if e.grpcAPIAddress == "" {
		return nil
	}
	timeout := 5 * time.Second
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return context.DeadlineExceeded
			}
			if remaining < timeout {
				timeout = remaining
			}
		}
	}
	if err := NewXrayAPI(e.grpcAPIAddress, e.config.Debug).WaitForReady(timeout); err != nil {
		return fmt.Errorf("xray gRPC API %s not ready: %w", e.grpcAPIAddress, err)
	}
	return nil
}

func (e *Executor) waitForAPIReadyBeforeRestore() {
	if e.storeMgr == nil {
		return
	}
	if err := e.WaitForAPIReady(context.Background()); err != nil {
		log.Warn("[Restart] xray gRPC API not ready before restore", "addr", e.grpcAPIAddress, "err", err)
	}
}

// Type returns the container type.
func (e *Executor) Type() container.ContainerType {
	return e.config.ContainerType
}

// ConfigFile returns the config file path.
func (e *Executor) ConfigFile() string {
	return e.config.ConfigFilePath
}

// GRPCAddress returns the gRPC API address.
func (e *Executor) GRPCAddress() string {
	return e.grpcAPIAddress
}

// Version returns the Xray version.
// This is xray-specific as different proxies have different version commands.
func (e *Executor) Version() string {
	if !e.IsRunning() {
		return ""
	}
	cmd := exec.Command(e.config.BinaryPath, "version")
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

// Update updates the Xray binary.
func (e *Executor) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	if e.updater != nil {
		return e.updater.Update(ctx, req)
	}
	return &container.UpdateResult{
		FromVersion: e.Version(),
		ToVersion:   req.TargetTag,
	}, nil
}

// Inbound management implementation

// RemoveInboundConfig removes an inbound from the container.
// It first releases all user ports associated with this inbound (synchronous).
// Uses two-phase lock: read inbound, release outside lock, then delete.
func (e *Executor) RemoveInboundConfig(tag string) error {
	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	// Phase 1: First lock - read and get inbound reference
	e.inboundsMu.Lock()
	xrayIn, exists := e.inbounds[tag]
	e.inboundsMu.Unlock()

	if !exists {
		return fmt.Errorf("inbound %s not found", tag)
	}

	// Phase 2: Mark removed before releasing user ports so any concurrent
	// AddUser racing with RemoveInboundConfig rolls back its forward rule
	// instead of leaking an orphan listening port.
	xrayIn.removed.Store(true)
	_ = xrayIn.ReleaseAllUserPorts()

	api := NewXrayAPI(e.grpcAPIAddress)
	if xrayIn.GetInboundType() == contracts.InboundTypeChain {
		if !e.ensureInboundRemovedFailClosed(api, tag) {
			log.Error("[RemoveInboundConfig] chain inbound remained live or liveness unconfirmed; aborting rule/outbound cleanup (fail-closed)", "tag", tag)
			return fmt.Errorf("remove chain inbound %s via gRPC failed; keeping routing rule and outbound intact (fail-closed)", tag)
		}
		if e.storeMgr != nil {
			if err := e.storeMgr.InboundStore().Delete(tag); err != nil {
				log.Warn("[RemoveInboundConfig] failed to delete inbound from store", "tag", tag, "err", err)
			}
		}
		ctx := context.Background()
		cli := e.routingCLI()
		if err := cli.RemoveRule(ctx, chainRuleTag(tag)); err != nil {
			log.Warn("[RemoveInboundConfig] failed to remove chain rule, continuing cleanup", "tag", tag, "ruleTag", chainRuleTag(tag), "err", err)
		}
		// Only legacy unmigrated inbounds (empty outboundTag) own __chain_out__:<tag>.
		// Unified Stage 2 inbounds keep their __out__:<outboundTag> alive until removed via RemoveOutbound.
		if xrayIn.GetOutboundTag() == "" {
			if err := cli.RemoveOutbound(ctx, chainOutboundTag(tag)); err != nil {
				log.Warn("[RemoveInboundConfig] failed to remove chain outbound, continuing cleanup", "tag", tag, "outboundTag", chainOutboundTag(tag), "err", err)
			}
		}
	} else {
		// Phase 3: Delete persistent store first — ensures restart won't resurrect the inbound
		if e.storeMgr != nil {
			if err := e.storeMgr.InboundStore().Delete(tag); err != nil {
				log.Warn("[RemoveInboundConfig] failed to delete inbound from store", "tag", tag, "err", err)
			}
		}

		// Phase 4: Remove from xray runtime via gRPC (idempotent)
		if err := api.RemoveInbound(tag); err != nil {
			log.Warn("[RemoveInboundConfig] failed to remove inbound via gRPC, continuing with local cleanup", "tag", tag, "err", err)
		}
	}

	// Phase 5: Delete from memory
	e.inboundsMu.Lock()
	defer e.inboundsMu.Unlock()

	if _, exists := e.inbounds[tag]; !exists {
		return nil
	}

	// Clean up temporary cert/key files, but keep any file another live inbound
	// still tracks (identical PEM content shares hash-named scratch files).
	survivorFiles := make(map[string]struct{})
	for otherTag, other := range e.inbounds {
		if otherTag == tag || other == nil {
			continue
		}
		for _, f := range other.tempCertFiles {
			if f != "" {
				survivorFiles[f] = struct{}{}
			}
		}
	}
	for _, f := range xrayIn.tempCertFiles {
		if f == "" {
			continue
		}
		if _, shared := survivorFiles[f]; shared {
			continue
		}
		_ = os.Remove(f)
	}

	delete(e.inbounds, tag)

	// Give the listen port back to the shared allocator. After the store delete
	// (phase 3) on purpose: a claim outlives everything except the record
	// itself, so releasing while the record still existed would let a forward
	// rule take a port this inbound would reclaim on the next restart.
	container.ReleaseInboundPort(e.portClaimer, xrayIn.Port())

	return nil
}

// GetInboundConfig returns an inbound by tag.
func (e *Executor) GetInboundConfig(tag string) (inbound.Inbound, error) {
	e.inboundsMu.RLock()
	defer e.inboundsMu.RUnlock()

	in, exists := e.inbounds[tag]
	if !exists {
		return nil, fmt.Errorf("inbound %s not found", tag)
	}
	return in, nil
}

// ListInboundConfigs returns all inbounds.
func (e *Executor) ListInboundConfigs() []inbound.Inbound {
	e.inboundsMu.RLock()
	defer e.inboundsMu.RUnlock()

	result := make([]inbound.Inbound, 0, len(e.inbounds))
	for _, in := range e.inbounds {
		result = append(result, in)
	}
	return result
}

type inboundAddOptions struct {
	meta              contracts.InboundMeta
	certSource        string
	certDomain        string
	tempCertFiles     []string
	runtimeNativeJSON []byte
	autoSniffInjected bool
	persist           bool
	reconcile         bool
}

// AddInbound adds an inbound via gRPC (for RuntimeAPI compatibility).
// After a successful gRPC call, the inbound is also registered in the in-memory
// map so that GetUserSubscriptions and other local queries can find it.
// If an InboundRecord already exists in the store for this tag, its metadata
// (inbound_type, groups, chain_outbound_uri, remark, cert_source, cert_domain)
// is preserved instead of being overwritten with blank defaults.
func (e *Executor) AddInboundNative(nativeInboundJSON []byte) error {
	e.inboundOpMu.Lock()
	tag, err := e.addInboundNativeLocked(nativeInboundJSON, true)
	e.inboundOpMu.Unlock()
	if err != nil {
		return err
	}
	if tag != "" {
		e.reconcileUsersForInbound(tag)
	}
	return nil
}

// addInboundNativeLocked adds a native inbound while caller holds e.inboundOpMu.
// It never calls reconcileUsersForInbound directly so callers can reconcile
// outside inboundOpMu.
func (e *Executor) addInboundNativeLocked(nativeInboundJSON []byte, persist bool) (string, error) {
	opts := inboundAddOptions{
		meta: contracts.InboundMeta{
			InboundType: contracts.InboundTypeDirect,
		},
		certSource: "none",
		persist:    persist,
		reconcile:  false,
	}

	var tag string
	var peek struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(nativeInboundJSON, &peek); err == nil {
		tag = peek.Tag
	}

	if e.storeMgr != nil && tag != "" {
		if existingRec, err := e.storeMgr.InboundStore().Get(tag); err == nil && existingRec != nil {
			it, normErr := contracts.NormalizeInboundType(existingRec.InboundType)
			if normErr != nil {
				it = contracts.InboundTypeDirect
			}
			outboundTag := ""
			chainOutboundURI := existingRec.ChainOutboundURI
			var chainRef *contracts.ChainRef
			if it == contracts.InboundTypeChain {
				outboundTag = strings.TrimSpace(existingRec.OutboundTag)
				if outboundTag != "" {
					chainOutboundURI = ""
				} else if strings.TrimSpace(existingRec.ChainRefJSON) != "" {
					var refErr error
					chainRef, refErr = unmarshalChainRefJSON(existingRec.ChainRefJSON)
					if refErr != nil {
						log.Warn("[AddInboundNative] invalid chain_ref_json in existing record, ignoring",
							"tag", tag, "err", refErr)
					}
				}
			}
			opts.meta = contracts.InboundMeta{
				InboundType:      it,
				Groups:           slices.Clone(existingRec.Groups),
				ChainOutboundURI: chainOutboundURI,
				OutboundTag:      outboundTag,
				Remark:           existingRec.Remark,
				ChainRef:         chainRef,
			}
			if existingRec.CertSource != "" {
				opts.certSource = existingRec.CertSource
			}
			opts.certDomain = existingRec.CertDomain
		}
	}

	if err := e.addInboundNativeInternal(nativeInboundJSON, opts); err != nil {
		return "", err
	}
	return tag, nil
}

func (e *Executor) addInboundNativeInternal(nativeInboundJSON []byte, opts inboundAddOptions) error {
	addJSON := nativeInboundJSON
	if len(opts.runtimeNativeJSON) > 0 {
		addJSON = opts.runtimeNativeJSON
	}
	api := NewXrayAPI(e.grpcAPIAddress, e.config.Debug)
	if err := api.AddInbound(addJSON); err != nil {
		return err
	}
	return e.registerNativeInboundLocally(nativeInboundJSON, opts)
}

func (e *Executor) registerNativeInboundLocally(nativeInboundJSON []byte, opts inboundAddOptions) error {
	// Parse native JSON to register inbound in the local map.
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeInboundJSON, &raw); err != nil {
		// gRPC succeeded; log parse failure but don't fail the caller.
		log.Warn("[AddInboundNative] failed to parse native JSON for local registration", "err", err)
		return nil
	}

	tag, _ := raw["tag"].(string)
	if tag == "" {
		return nil
	}

	protocolStr, _ := raw["protocol"].(string)
	protocolStr = strings.ToLower(strings.TrimSpace(protocolStr))
	protocol := contracts.Protocol(protocolStr)
	if protocolStr == "socks" {
		protocol = contracts.ProtocolSOCKS5
	}

	var port uint32
	switch v := raw["port"].(type) {
	case string:
		fmt.Sscanf(v, "%d", &port)
	case float64:
		port = uint32(v)
	}

	listenAddr, _ := raw["listen"].(string)

	transport := contracts.TransportTCP
	security := contracts.SecurityNone
	if ss, ok := raw["streamSettings"].(map[string]interface{}); ok {
		if n, ok := ss["network"].(string); ok {
			n = strings.ToLower(strings.TrimSpace(n))
			// xray-core uses "splithttp" as the network name internally;
			// normalize to "xhttp" so our layer always uses a single canonical value.
			if n == "splithttp" {
				n = "xhttp"
			}
			if n != "" {
				transport = contracts.Transport(n)
			}
		}
		if s, ok := ss["security"].(string); ok {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "xtls" {
				s = string(contracts.SecurityTLS)
			}
			if s != "" {
				security = contracts.Security(s)
			}
		}
	}

	// Extract default client UUID from settings.clients[0].id
	// This UUID is used for VMess/VLESS subscription generation
	defaultClientUUID := ""
	// Extract default password from settings for Trojan/Shadowsocks
	// - Trojan: settings.clients[0].password
	// - Shadowsocks: settings.password
	defaultPassword := ""
	if settings, ok := raw["settings"].(map[string]interface{}); ok {
		// VMess/VLESS: extract UUID from clients[0].id
		if clients, ok := settings["clients"].([]interface{}); ok && len(clients) > 0 {
			if firstClient, ok := clients[0].(map[string]interface{}); ok {
				if uuid, ok := firstClient["id"].(string); ok {
					defaultClientUUID = uuid
				}
				// Trojan: extract password from clients[0].password
				if protocol == contracts.ProtocolTrojan {
					if password, ok := firstClient["password"].(string); ok {
						defaultPassword = password
					}
				}
			}
		}
		// Shadowsocks: extract password directly from settings.password
		if protocol == contracts.ProtocolShadowsocks {
			if password, ok := settings["password"].(string); ok {
				defaultPassword = password
			}
		}
	}

	// Surface (but do not reject on) a credential-less vmess/vless/trojan inbound
	// restored from the store: it predates the FastAddInbound guard and is a dead
	// inbound whose empty credential poisons subscriptions. We keep restoring it
	// so a batch restore isn't aborted, but operators should delete and recreate
	// it. Rejecting here could turn a subscription issue into a startup failure.
	if credentialLessInbound(protocol, defaultClientUUID, defaultPassword) {
		log.Warnf("xray: restored credential-less %s inbound %q (dead inbound; recreate it to fix subscriptions)", protocol, tag)
	}

	// Build extra map from native JSON for subscription URI generation.
	// Without extra, subscription URIs won't contain transport-specific params.
	extra := extractNativeExtra(raw, transport, security)

	inboundType := opts.meta.InboundType
	if inboundType == "" {
		inboundType = contracts.InboundTypeDirect
	}
	certSource := opts.certSource
	if certSource == "" {
		certSource = "none"
	}
	if certSource != "none" {
		extra["cert_source"] = certSource
	}

	var outboundTag string
	var chainOutboundURI string
	var chainRef *contracts.ChainRef
	if inboundType == contracts.InboundTypeChain {
		outboundTag = strings.TrimSpace(opts.meta.OutboundTag)
		if outboundTag == "" {
			chainOutboundURI = opts.meta.ChainOutboundURI
			chainRef = opts.meta.ChainRef.Clone()
		}
	}

	xi := &XrayInbound{
		tag:               tag,
		protocol:          protocol,
		port:              port,
		listenAddr:        listenAddr,
		security:          security,
		transport:         transport,
		nativeJSON:        slices.Clone(nativeInboundJSON),
		defaultClientUUID: defaultClientUUID,
		defaultPassword:   defaultPassword,
		extra:             extra,
		tempCertFiles:     slices.Clone(opts.tempCertFiles),
		certSource:        certSource,
		certDomain:        opts.certDomain,
		inboundType:       inboundType,
		groups:            slices.Clone(opts.meta.Groups),
		outboundTag:       outboundTag,
		outboundLookup:    e.GetOutbound,
		chainOutboundURI:  chainOutboundURI,
		remark:            opts.meta.Remark,
		chainRef:          chainRef,
		addedUsers:        make(map[string]struct{}),
	}
	xi.autoSniffInjected.Store(opts.autoSniffInjected)

	// Inject user manager dependency
	if e.userMgr != nil {
		xi.SetUserManager(e.userMgr)
	}

	// Avoid duplicate ClaimInboundPort noise when Restore replaces an already-tracked
	// inbound on the same port (e.g. after Executor.Restart or binary upgrade).
	e.inboundsMu.RLock()
	existingIn, hadExisting := e.inbounds[tag]
	samePortAsExisting := hadExisting && existingIn.Port() == port
	e.inboundsMu.RUnlock()

	if port != 0 && !samePortAsExisting {
		if _, err := container.ClaimInboundPort(e.portClaimer, port); err != nil {
			log.Warn("[AddInboundNative] could not record inbound port with the shared allocator; "+
				"it may be handed to a forward rule later", "tag", tag, "port", port, "err", err)
		}
	}

	e.inboundsMu.Lock()
	replaced := e.inbounds[tag]
	if replaced != nil && replaced.Port() == port {
		for _, u := range replaced.listAddedUsers() {
			xi.addedUsers[u] = struct{}{}
		}
	}
	e.inbounds[tag] = xi
	e.inboundsMu.Unlock()

	// Clean up replaced inbound's temp cert files and changed port claim outside lock.
	if replaced != nil {
		newCertSet := make(map[string]struct{}, len(xi.tempCertFiles))
		for _, f := range xi.tempCertFiles {
			if f != "" {
				newCertSet[f] = struct{}{}
			}
		}
		for _, f := range replaced.tempCertFiles {
			if f == "" {
				continue
			}
			if _, kept := newCertSet[f]; !kept {
				_ = os.Remove(f)
			}
		}
		if replaced.Port() != 0 && replaced.Port() != port {
			container.ReleaseInboundPort(e.portClaimer, replaced.Port())
		}
	}

	// Persist to store (best effort — log only, no rollback on failure)
	if opts.persist && e.storeMgr != nil && tag != "" {
		rec := xi.toInboundRecord()
		if err := e.storeMgr.InboundStore().Save(rec); err != nil {
			log.Warn("[AddInboundNative] failed to persist inbound", "tag", tag, "err", err)
		}
	}

	// Sync existing users to this new inbound
	if opts.reconcile {
		e.reconcileUsersForInbound(tag)
	}

	return nil
}

// SupportsChainOutbound implements container.ChainCapable.
func (e *Executor) SupportsChainOutbound() bool {
	return true
}

// ValidateChainURI implements container.ChainCapable by parsing rawURI and verifying
// that Xray can render an outbound configuration for it.
func (e *Executor) ValidateChainURI(rawURI string) error {
	_, _, err := parseAndRenderXrayChainOutbound("__validate__", rawURI)
	return err
}

// SetInboundGroups implements container.InboundGroupUpdater.
// It updates the inbound's visibility groups in memory and persistent store without
// restarting or reloading xray, rolling back memory on store failure, and
// immediately runs bidirectional user reconciliation for the inbound.
func (e *Executor) SetInboundGroups(tag string, groups []string) error {
	if strings.TrimSpace(tag) == "" {
		return errs.Newf(errs.ErrInvalidInboundSpec, "inbound tag is required")
	}
	normalized, err := contracts.NormalizeGroups(groups)
	if err != nil {
		return errs.Wrap(errs.ErrInvalidInboundSpec, "invalid groups", err)
	}

	e.inboundOpMu.Lock()
	e.inboundsMu.Lock()
	xi, exists := e.inbounds[tag]
	if !exists {
		e.inboundsMu.Unlock()
		e.inboundOpMu.Unlock()
		return errs.Newf(errs.ErrInboundNotFound, "inbound %s not found", tag)
	}

	prevGroups := xi.GetGroups()
	xi.SetGroups(normalized)

	if e.storeMgr != nil {
		rec, getErr := e.storeMgr.InboundStore().Get(tag)
		if getErr != nil {
			xi.SetGroups(prevGroups)
			e.inboundsMu.Unlock()
			e.inboundOpMu.Unlock()
			return errs.Wrap(errs.ErrInternal, "failed to load inbound record for group update", getErr)
		}
		if rec == nil {
			rec = xi.toInboundRecord()
		} else {
			rec.Groups = slices.Clone(normalized)
		}
		if saveErr := e.storeMgr.InboundStore().Save(rec); saveErr != nil {
			xi.SetGroups(prevGroups)
			e.inboundsMu.Unlock()
			e.inboundOpMu.Unlock()
			return errs.Wrap(errs.ErrInternal, "failed to persist inbound groups", saveErr)
		}
	}
	e.inboundsMu.Unlock()
	e.inboundOpMu.Unlock()

	e.reconcileUsersForInbound(tag)
	return nil
}

// GetInboundMeta implements container.InboundMetaProvider.
func (e *Executor) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	e.inboundsMu.RLock()
	xi, exists := e.inbounds[tag]
	e.inboundsMu.RUnlock()
	if !exists {
		return contracts.InboundMeta{}, false
	}
	meta := xi.GetMeta()
	if meta.OutboundTag != "" {
		if ob, ok := e.GetOutbound(meta.OutboundTag); ok {
			meta.ChainOutboundURI = ob.URI
			meta.ChainRef = ob.ChainRef.Clone()
		}
	}
	return meta, true
}

// extractNativeExtra parses the native xray JSON to extract subscription-relevant fields.
func extractNativeExtra(raw map[string]interface{}, transport contracts.Transport, security contracts.Security) map[string]interface{} {
	extra := map[string]interface{}{
		"transport": string(transport),
		"security":  string(security),
	}

	// Extract method from settings (for Shadowsocks)
	if settings, ok := raw["settings"].(map[string]interface{}); ok {
		if method, ok := settings["method"].(string); ok {
			extra["method"] = method
		}
		// Extract flow from VLESS clients (aligned with Xray-core issue #91)
		if clients, ok := settings["clients"].([]interface{}); ok && len(clients) > 0 {
			if client0, ok := clients[0].(map[string]interface{}); ok {
				if flow, ok := client0["flow"].(string); ok && flow != "" {
					extra["flow"] = flow
				}
			}
		}
	}

	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return extra
	}

	// WebSocket settings
	if wsSettings, ok := ss["wsSettings"].(map[string]interface{}); ok {
		if path, ok := wsSettings["path"].(string); ok {
			extra["ws_path"] = path
		}
		if headers, ok := wsSettings["headers"].(map[string]interface{}); ok {
			if host, ok := headers["Host"].(string); ok {
				extra["ws_host"] = host
			}
		}
	}

	// gRPC settings
	if grpcSettings, ok := ss["grpcSettings"].(map[string]interface{}); ok {
		if sn, ok := grpcSettings["serviceName"].(string); ok {
			extra["grpc_service_name"] = sn
		}
	}

	// HTTPUpgrade settings
	if huSettings, ok := ss["httpupgradeSettings"].(map[string]interface{}); ok {
		if path, ok := huSettings["path"].(string); ok {
			extra["httpupgrade_path"] = path
		}
		if host, ok := huSettings["host"].(string); ok {
			extra["httpupgrade_host"] = host
		}
	}

	// Sniffing settings
	if sniffing, ok := raw["sniffing"].(map[string]interface{}); ok {
		if enabled, ok := sniffing["enabled"].(bool); ok && enabled {
			extra["sniffing_enabled"] = true
			if dests := toStringSlice(sniffing["destOverride"]); len(dests) > 0 {
				extra["sniffing_dest_override"] = dests
			}
			if routeOnly, ok := sniffing["routeOnly"].(bool); ok && routeOnly {
				extra["sniffing_route_only"] = true
			}
		}
	}

	// SplitHTTP / XHTTP settings
	if shSettings, ok := firstMap(ss["splithttpSettings"], ss["xhttpSettings"]); ok {
		if path, ok := shSettings["path"].(string); ok {
			extra["xhttp_path"] = path
		}
		switch host := shSettings["host"].(type) {
		case string:
			if host != "" {
				extra["xhttp_host"] = []string{host}
			}
		default:
			if hosts := toStringSlice(host); len(hosts) > 0 {
				extra["xhttp_host"] = hosts
			}
		}
		if mode, ok := shSettings["mode"].(string); ok {
			extra["xhttp_mode"] = mode
		}
	}

	// HTTP/2 settings
	if httpSettings, ok := ss["httpSettings"].(map[string]interface{}); ok {
		if path, ok := httpSettings["path"].(string); ok {
			extra["http_path"] = path
		}
		if hosts := toStringSlice(httpSettings["host"]); len(hosts) > 0 {
			extra["http_host"] = hosts
		}
	}

	// TLS settings
	if tlsSettings, ok := ss["tlsSettings"].(map[string]interface{}); ok {
		if sn, ok := tlsSettings["serverName"].(string); ok {
			extra["server_name"] = sn
		}
		if fp, ok := tlsSettings["fingerprint"].(string); ok {
			extra["utls_fingerprint"] = fp
		}
		if alpn := toStringSlice(tlsSettings["alpn"]); len(alpn) > 0 {
			extra["alpn"] = alpn
		}
		if minVer, ok := tlsSettings["minVersion"].(string); ok && minVer != "" {
			extra["tls_min_version"] = minVer
		}
		if rejectUnknown, ok := tlsSettings["rejectUnknownSni"].(bool); ok && rejectUnknown {
			extra["tls_reject_unknown_sni"] = true
		}
		if skip, ok := tlsSettings["skip_cert_verify"].(bool); ok && skip {
			extra["skip_cert_verify"] = true
		}
	}
	if skip, ok := raw["skip_cert_verify"].(bool); ok && skip {
		extra["skip_cert_verify"] = true
	}

	// Reality settings
	if realitySettings, ok := ss["realitySettings"].(map[string]interface{}); ok {
		if target, ok := realitySettings["target"].(string); ok && target != "" {
			extra["reality_target"] = target
		} else if dest, ok := realitySettings["dest"].(string); ok && dest != "" {
			extra["reality_target"] = dest
		}
		if names := toStringSlice(realitySettings["serverNames"]); len(names) > 0 {
			extra["server_name"] = names[0] // keep for backward compat
			extra["reality_server_names"] = names
		}
		if sids := toStringSlice(realitySettings["shortIds"]); len(sids) > 0 {
			extra["reality_short_ids"] = sids
		} else if sid, ok := realitySettings["shortId"].(string); ok && sid != "" {
			extra["reality_short_ids"] = []string{sid}
		}
		// Save private key for persistence (internal use only, not for subscription)
		if pk, ok := realitySettings["privateKey"].(string); ok && pk != "" {
			extra["reality_private_key"] = pk
			// Derive public key from private key for subscription URI
			if pubKey, err := DeriveRealityPublicKey(pk); err == nil {
				extra["reality_public_key"] = pubKey
			}
		}
	}

	return extra
}

func firstMap(candidates ...interface{}) (map[string]interface{}, bool) {
	for _, c := range candidates {
		if m, ok := c.(map[string]interface{}); ok {
			return m, true
		}
	}
	return nil, false
}

func toStringSlice(v interface{}) []string {
	switch raw := v.(type) {
	case []string:
		return slices.Clone(raw)
	case []interface{}:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// RemoveInboundNative removes an inbound via gRPC and cleans up local state.
// It releases all user ports associated with this inbound before removing.
// Uses two-phase lock: read inbound, release outside lock, then delete.
func (e *Executor) RemoveInboundNative(tag string) error {
	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	// Phase 1: First lock - read and get inbound reference
	e.inboundsMu.Lock()
	xrayIn, exists := e.inbounds[tag]
	e.inboundsMu.Unlock()

	if !exists {
		// Try to remove via gRPC anyway (idempotent)
		api := NewXrayAPI(e.grpcAPIAddress)
		_ = api.RemoveInbound(tag)
		return nil
	}

	// Phase 2: Mark removed and release all user ports (outside lock)
	// This ensures synchronous completion before gRPC call and prevents concurrent
	// AddUser calls from leaking orphan forward rules.
	xrayIn.removed.Store(true)
	_ = xrayIn.ReleaseAllUserPorts()

	// Remove via gRPC
	api := NewXrayAPI(e.grpcAPIAddress)
	if err := api.RemoveInbound(tag); err != nil {
		// Even if gRPC fails, we should clean up local state
		// Phase 3: Second lock - verify and delete
		e.inboundsMu.Lock()
		delete(e.inbounds, tag)
		e.inboundsMu.Unlock()
		return err
	}

	// Phase 3: Second lock - verify and delete
	e.inboundsMu.Lock()
	defer e.inboundsMu.Unlock()

	// Verify inbound still exists before deleting
	if _, exists := e.inbounds[tag]; !exists {
		return nil // Already deleted by another operation
	}

	delete(e.inbounds, tag)
	return nil
}

// AddUser adds a user to an inbound via gRPC.
func (e *Executor) AddUser(tag string, user contracts.UserSpec) error {
	api := NewXrayAPI(e.grpcAPIAddress)
	return api.AddUser(tag, user)
}

// RemoveUser removes a user from an inbound via gRPC.
func (e *Executor) RemoveUser(tag string, email string) error {
	api := NewXrayAPI(e.grpcAPIAddress)
	return api.RemoveUser(tag, email)
}

// QueryStats queries traffic statistics via gRPC.
func (e *Executor) QueryStats(pattern string, reset bool) (map[string]*contracts.Stats, error) {
	api := NewXrayAPI(e.grpcAPIAddress)
	return api.QueryStats(pattern, reset)
}

// UserEventChannel returns the container's channel for receiving user events.
// The container should distribute events to appropriate inbounds.
func (e *Executor) UserEventChannel() <-chan usermanager.UserEvent {
	return e.userEventCh
}

// forwardUserEvents forwards events from UserManager to local channel.
func (e *Executor) forwardUserEvents(source <-chan usermanager.UserEvent, stopCh <-chan struct{}) {
	defer e.forwardWg.Done()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return
			}
			if e.userEventCh != nil {
				select {
				case e.userEventCh <- event:
				default:
					// Channel full, event dropped
				}
			}
		case <-stopCh:
			return
		}
	}
}

// startUserEventHandler starts a goroutine to process user events from the channel.
// It is idempotent so repeated Start() calls cannot spawn duplicate consumers,
// returning true only when a new handler loop was started.
func (e *Executor) startUserEventHandler() bool {
	if e.userEventCh == nil {
		return false
	}

	e.lifecycleMu.Lock()
	if e.userEventStopCh != nil {
		e.lifecycleMu.Unlock()
		return false
	}
	stopCh := make(chan struct{})
	e.userEventStopCh = stopCh
	e.userEventWg.Add(1)
	e.lifecycleMu.Unlock()

	go func(stopCh <-chan struct{}) {
		defer e.userEventWg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			select {
			case <-stopCh:
				return
			case event, ok := <-e.userEventCh:
				if !ok {
					return
				}
				e.handleUserEvent(event)
			}
		}
	}(stopCh)
	return true
}

// stopUserEventHandler stops the user event handler goroutine and waits for it to exit.
func (e *Executor) stopUserEventHandler() {
	e.lifecycleMu.Lock()
	stopCh := e.userEventStopCh
	e.userEventStopCh = nil
	e.lifecycleMu.Unlock()

	if stopCh != nil {
		close(stopCh)
		e.userEventWg.Wait()
	}
}

// handleUserEvent processes a single user event from usermanager.
// Explicit inbound groups override node default groups when non-empty;
// empty inbound groups inherit node default groups via CanUserAccessInbound:
// - Add/Update: evaluate CanUserAccessInbound per inbound -> AddUser if allowed, RemoveUser if denied
// - Remove/Expire: remove user from all inbounds -> release forward ports
func (e *Executor) handleUserEvent(event usermanager.UserEvent) error {
	if e.userMgr == nil {
		return errs.New(errs.ErrUserManagerRequired,
			"usermanager is required for user event handling; container must have usermanager set")
	}

	switch event.Type {
	case usermanager.UserEventAdd, usermanager.UserEventUpdate:
		e.syncUserToInbound(event.Username, event.User)

	case usermanager.UserEventRemove, usermanager.UserEventExpire:
		e.removeUserFromInbounds(event.Username)
	}

	return nil
}

// syncUserToInbound evaluates per-inbound access control for a user across all
// inbounds, adding forward ports where allowed and removing them where denied.
func (e *Executor) syncUserToInbound(username string, user *contracts.User) {
	if user == nil {
		return
	}

	e.inboundsMu.RLock()
	inbounds := make([]*XrayInbound, 0, len(e.inbounds))
	for _, in := range e.inbounds {
		inbounds = append(inbounds, in)
	}
	e.inboundsMu.RUnlock()

	for _, inbound := range inbounds {
		if e.userMgr != nil && !e.userMgr.CanUserAccessInbound(user, inbound.GetGroups()) {
			if err := inbound.RemoveUser(username); err != nil {
				log.Warn("[syncUserToInbound] failed to remove denied user from inbound", "user", username, "inbound", inbound.Tag(), "err", err)
			}
			continue
		}
		if _, err := inbound.AddUser(username, user); err != nil {
			log.Warn("[syncUserToInbound] failed to add user to inbound", "user", username, "inbound", inbound.Tag(), "err", err)
			continue
		}
		if e.userMgr != nil && !e.userMgr.CanUserAccessInbound(user, inbound.GetGroups()) {
			_ = inbound.RemoveUser(username)
		}
	}
}

// removeUserFromInbounds removes a user from all inbounds.
func (e *Executor) removeUserFromInbounds(username string) {
	// Get inbounds
	e.inboundsMu.RLock()
	inbounds := make([]*XrayInbound, 0, len(e.inbounds))
	for _, in := range e.inbounds {
		inbounds = append(inbounds, in)
	}
	e.inboundsMu.RUnlock()

	// For each inbound, call the inbound's RemoveUser method
	// This handles inbound user removal + forward rule removal + mapping cleanup
	// This is idempotent - calling multiple times has no additional effect
	for _, inbound := range inbounds {
		if err := inbound.RemoveUser(username); err != nil {
			// Log but continue - other inbounds should still be processed
			log.Warn("[removeUserFromInbounds] failed to remove user from inbound",
				"user", username, "inbound", inbound.Tag(), "err", err)
		}
	}
}

// reconcileUsers syncs all active users from UserManager to all inbounds using
// per-inbound CanUserAccessInbound (inbound groups override node default groups
// when non-empty). Both adds newly authorized users and removes unauthorized/stale users.
func (e *Executor) reconcileUsers() {
	if e.userMgr == nil {
		return
	}

	users := e.userMgr.ListAllUsers()
	userByName := make(map[string]*contracts.User, len(users))
	for _, u := range users {
		userByName[u.Username] = u
	}

	// Sync to all inbounds
	e.inboundsMu.RLock()
	inbounds := make([]*XrayInbound, 0, len(e.inbounds))
	for _, in := range e.inbounds {
		inbounds = append(inbounds, in)
	}
	e.inboundsMu.RUnlock()

	for _, inbound := range inbounds {
		inboundGroups := inbound.GetGroups()

		// Remove users that are tracked but no longer active or no longer authorized.
		for _, username := range inbound.listAddedUsers() {
			u, active := userByName[username]
			if !active || !e.userMgr.CanUserAccessInbound(u, inboundGroups) {
				if err := inbound.RemoveUser(username); err != nil {
					log.Warn("[reconcileUsers] failed to remove stale/unauthorized user from inbound",
						"user", username, "inbound", inbound.Tag(), "err", err)
				}
			}
		}

		// Add active users that pass CanUserAccessInbound and are not yet tracked.
		for _, user := range users {
			if !e.userMgr.CanUserAccessInbound(user, inboundGroups) {
				continue
			}
			if inbound.hasAddedUser(user.Username) {
				continue
			}
			if _, err := inbound.AddUser(user.Username, user); err != nil {
				log.Warn("[reconcileUsers] failed to add user to inbound", "user", user.Username, "inbound", inbound.Tag(), "err", err)
				continue
			}
			if !e.userMgr.CanUserAccessInbound(user, inbound.GetGroups()) {
				_ = inbound.RemoveUser(user.Username)
			}
		}
	}
}

// reconcileUsersForInbound performs bidirectional user reconciliation for a specific inbound:
// removes tracked users who fail CanUserAccessInbound and adds active users who pass it.
// inbound must already be registered in e.inbounds before calling this.
// This function does NOT acquire inboundsMu across AddUser/RemoveUser to avoid deadlock.
func (e *Executor) reconcileUsersForInbound(tag string) {
	if e.userMgr == nil {
		return
	}

	e.inboundsMu.RLock()
	inbound, exists := e.inbounds[tag]
	e.inboundsMu.RUnlock()

	if !exists {
		return
	}

	inboundGroups := inbound.GetGroups()
	users := e.userMgr.ListAllUsers()
	userByName := make(map[string]*contracts.User, len(users))
	for _, u := range users {
		userByName[u.Username] = u
	}

	// Remove tracked users who are no longer active or fail CanUserAccessInbound.
	for _, username := range inbound.listAddedUsers() {
		u, active := userByName[username]
		if !active || !e.userMgr.CanUserAccessInbound(u, inboundGroups) {
			if err := inbound.RemoveUser(username); err != nil {
				log.Warn("[reconcileUsersForInbound] failed to remove stale/unauthorized user from inbound",
					"user", username, "inbound", tag, "err", err)
			}
		}
	}

	// Add active users who pass CanUserAccessInbound and are not yet tracked.
	for _, user := range users {
		if !e.userMgr.CanUserAccessInbound(user, inboundGroups) {
			continue
		}
		if inbound.hasAddedUser(user.Username) {
			continue
		}
		if _, err := inbound.AddUser(user.Username, user); err != nil {
			log.Warn("[reconcileUsersForInbound] failed to add user to inbound", "user", user.Username, "inbound", tag, "err", err)
			continue
		}
		if !e.userMgr.CanUserAccessInbound(user, inbound.GetGroups()) {
			_ = inbound.RemoveUser(user.Username)
		}
	}
}

// startReconcileLoop starts the periodic user reconciliation goroutine.
// It is idempotent and returns true only when a new reconcile loop was started.
func (e *Executor) startReconcileLoop() bool {
	// Idempotent: a non-nil reconcileStopCh means a loop is already running.
	// Now that IsRunning reflects real liveness, the updater can skip Stop and
	// call Start on a crashed executor; without this guard that would spawn a
	// second reconcile goroutine and race on reconcileStopCh.
	e.lifecycleMu.Lock()
	if e.reconcileStopCh != nil {
		e.lifecycleMu.Unlock()
		return false
	}
	interval := e.config.ReconcileInterval
	if interval <= 0 {
		interval = 30 * time.Second // default
	}

	stopCh := make(chan struct{})
	e.reconcileStopCh = stopCh
	e.reconcileWg.Add(1)
	e.lifecycleMu.Unlock()

	go func(stopCh <-chan struct{}) {
		defer e.reconcileWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				e.reconcileUsers()
			case <-stopCh:
				return
			}
		}
	}(stopCh)
	return true
}

// stopReconcileLoop stops the periodic user reconciliation goroutine gracefully.
func (e *Executor) stopReconcileLoop() {
	e.lifecycleMu.Lock()
	stopCh := e.reconcileStopCh
	e.reconcileStopCh = nil
	e.lifecycleMu.Unlock()

	if stopCh != nil {
		close(stopCh)
		e.reconcileWg.Wait()
	}
}

// XrayInbound is the xray-specific implementation of inbound.Inbound.
type XrayInbound struct {
	tag        string
	protocol   contracts.Protocol
	port       uint32
	listenAddr string
	security   contracts.Security
	transport  contracts.Transport
	config     *inbound.Config
	extra      map[string]interface{}
	nativeJSON []byte

	// defaultClientUUID is the UUID from the first client in the inbound's client list.
	// This is used for VMess/VLESS subscription generation - all users share this UUID.
	defaultClientUUID string

	// defaultPassword is the password from the inbound's settings.
	// This is used for Trojan/Shadowsocks subscription generation - all users share this password.
	// For Trojan: extracted from settings.clients[0].password
	// For Shadowsocks: extracted from settings.password
	defaultPassword string

	// tempCertFiles holds paths to temporary cert/key files created by FastAddInbound
	// (cases: PEM content written to temp files, or self-signed cert).
	// These are deleted when the inbound is removed via RemoveInboundConfig.
	tempCertFiles []string

	// forwardPort is the frontend port used for port forwarding.
	// If set, subscription should use this port instead of the internal port.
	// This is used when multiple users share a single xray inbound via forward layer.
	forwardPort uint32

	// userEmail is the user email associated with this inbound.
	// Used in the forward layer for port mapping lookups.
	userEmail string

	// userMgr provides access to user management capabilities.
	// This is injected by the container (Executor) and used for AddUser/RemoveUser.
	userMgr *usermanager.UserManager

	// certSource / certDomain preserve certificate metadata across tag updates.
	certSource string
	certDomain string

	// Chain proxy & access-group metadata. groups can be updated at
	// runtime via SetInboundGroups while concurrent readers inspect it.
	// metaMu is a strict leaf lock and must never call back into Executor while held.
	metaMu            sync.RWMutex
	removed           atomic.Bool
	autoSniffInjected atomic.Bool
	inboundType       contracts.InboundType
	groups            []string
	outboundTag       string
	outboundLookup    func(string) (contracts.OutboundSpec, bool)
	chainOutboundURI  string
	remark            string
	chainRef          *contracts.ChainRef

	// addedUsers tracks users that have been successfully added to this inbound.
	// Reconcile uses this to skip users that are already wired up, avoiding
	// redundant GetBindPort calls every cycle.
	//
	// All access MUST go through the helper methods (hasAddedUser, listAddedUsers,
	// markAddedUser, unmarkAddedUser) which serialize access via addedUsersMu.
	// Direct map access is not permitted because multiple goroutines (user event
	// handler, periodic reconcile loop, new inbound registration) touch this map
	// concurrently.
	addedUsersMu sync.Mutex
	addedUsers   map[string]struct{}
}

// hasAddedUser reports whether the given user is already tracked on this inbound.
// Thread-safe.
func (in *XrayInbound) hasAddedUser(email string) bool {
	in.addedUsersMu.Lock()
	defer in.addedUsersMu.Unlock()
	_, ok := in.addedUsers[email]
	return ok
}

// listAddedUsers returns a snapshot of the currently tracked user names.
// Thread-safe. Callers may iterate over the returned slice freely.
func (in *XrayInbound) listAddedUsers() []string {
	in.addedUsersMu.Lock()
	defer in.addedUsersMu.Unlock()
	out := make([]string, 0, len(in.addedUsers))
	for u := range in.addedUsers {
		out = append(out, u)
	}
	return out
}

// markAddedUser records that the given user has been wired up on this inbound.
// Thread-safe.
func (in *XrayInbound) markAddedUser(email string) {
	in.addedUsersMu.Lock()
	defer in.addedUsersMu.Unlock()
	in.addedUsers[email] = struct{}{}
}

// unmarkAddedUser removes the given user from the tracking set.
// Thread-safe. Idempotent.
func (in *XrayInbound) unmarkAddedUser(email string) {
	in.addedUsersMu.Lock()
	defer in.addedUsersMu.Unlock()
	delete(in.addedUsers, email)
}

// GetInboundType returns the inbound type ("direct" by default).
func (in *XrayInbound) GetInboundType() contracts.InboundType {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	if in.inboundType == "" {
		return contracts.InboundTypeDirect
	}
	return in.inboundType
}

// GetGroups returns a cloned slice of this inbound's Layer-2 visibility groups.
func (in *XrayInbound) GetGroups() []string {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	return slices.Clone(in.groups)
}

// SetGroups replaces this inbound's Layer-2 visibility groups safely.
func (in *XrayInbound) SetGroups(groups []string) {
	in.metaMu.Lock()
	defer in.metaMu.Unlock()
	in.groups = slices.Clone(groups)
}

// GetOutboundTag returns the bound standalone outbound tag for a chain inbound.
func (in *XrayInbound) GetOutboundTag() string {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	return in.outboundTag
}

// GetChainOutboundURI returns the raw backend URI for a chain inbound.
func (in *XrayInbound) GetChainOutboundURI() string {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	return in.chainOutboundURI
}

// GetRemark returns the inbound remark.
func (in *XrayInbound) GetRemark() string {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	return in.remark
}

// GetChainRef returns a defensive clone of the inbound's cluster chain ref.
func (in *XrayInbound) GetChainRef() *contracts.ChainRef {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	return in.chainRef.Clone()
}

// GetMeta returns a snapshot of the inbound's chain and visibility metadata.
func (in *XrayInbound) GetMeta() contracts.InboundMeta {
	in.metaMu.RLock()
	defer in.metaMu.RUnlock()
	it := in.inboundType
	if it == "" {
		it = contracts.InboundTypeDirect
	}
	return contracts.InboundMeta{
		InboundType:      it,
		Groups:           slices.Clone(in.groups),
		ChainOutboundURI: in.chainOutboundURI,
		OutboundTag:      in.outboundTag,
		Remark:           in.remark,
		ChainRef:         in.chainRef.Clone(),
	}
}

// getEnrichedMeta snapshots metadata under metaMu, releases metaMu, and enriches
// ChainOutboundURI and ChainRef from outboundLookup when OutboundTag is set.
func (in *XrayInbound) getEnrichedMeta() contracts.InboundMeta {
	in.metaMu.RLock()
	it := in.inboundType
	if it == "" {
		it = contracts.InboundTypeDirect
	}
	meta := contracts.InboundMeta{
		InboundType:      it,
		Groups:           slices.Clone(in.groups),
		ChainOutboundURI: in.chainOutboundURI,
		OutboundTag:      in.outboundTag,
		Remark:           in.remark,
		ChainRef:         in.chainRef.Clone(),
	}
	lookup := in.outboundLookup
	in.metaMu.RUnlock()

	if meta.OutboundTag != "" && lookup != nil {
		if ob, ok := lookup(meta.OutboundTag); ok {
			meta.ChainOutboundURI = ob.URI
			meta.ChainRef = ob.ChainRef.Clone()
		}
	}
	return meta
}

// SetMeta replaces the inbound's chain and visibility metadata safely.
func (in *XrayInbound) SetMeta(meta contracts.InboundMeta) {
	it := meta.InboundType
	if it == "" {
		it = contracts.InboundTypeDirect
	}
	in.metaMu.Lock()
	defer in.metaMu.Unlock()
	in.inboundType = it
	in.groups = slices.Clone(meta.Groups)
	in.outboundTag = strings.TrimSpace(meta.OutboundTag)
	in.chainOutboundURI = meta.ChainOutboundURI
	in.remark = meta.Remark
	in.chainRef = meta.ChainRef.Clone()
}

func (in *XrayInbound) toInboundRecord() *InboundRecord {
	meta := in.GetMeta()
	certSource := in.certSource
	if certSource == "" {
		certSource = "none"
	}
	nativeJSON := in.nativeJSON
	if len(nativeJSON) == 0 {
		nativeJSON, _ = in.ToNative()
	}
	if certSource == "pem" && len(in.tempCertFiles) == 2 {
		if certBytes, err1 := os.ReadFile(in.tempCertFiles[0]); err1 == nil {
			if keyBytes, err2 := os.ReadFile(in.tempCertFiles[1]); err2 == nil {
				if updated, embErr := embedPEMIntoNativeJSON(nativeJSON, string(certBytes), string(keyBytes)); embErr == nil {
					nativeJSON = updated
				}
			}
		}
	}
	chainOutboundURI := meta.ChainOutboundURI
	chainRefJSON := marshalChainRefJSON(meta.ChainRef)
	if meta.OutboundTag != "" {
		chainOutboundURI = ""
		chainRefJSON = ""
	}
	return &InboundRecord{
		Tag:              in.tag,
		ContainerType:    string(contracts.ContainerXray),
		CertSource:       certSource,
		CertDomain:       in.certDomain,
		NativeJSON:       nativeJSON,
		InboundType:      string(meta.InboundType),
		Groups:           slices.Clone(meta.Groups),
		ChainOutboundURI: chainOutboundURI,
		Remark:           meta.Remark,
		ChainRefJSON:     chainRefJSON,
		OutboundTag:      meta.OutboundTag,
	}
}

// Tag returns the inbound tag.
func (in *XrayInbound) Tag() string { return in.tag }

// Protocol returns the protocol.
func (in *XrayInbound) Protocol() contracts.Protocol { return in.protocol }

// Port returns the port.
func (in *XrayInbound) Port() uint32 { return in.port }

// ListenAddr returns the listen address.
func (in *XrayInbound) ListenAddr() string { return in.listenAddr }

// Security returns the security mode.
func (in *XrayInbound) Security() contracts.Security { return in.security }

// Transport returns the network transport.
func (in *XrayInbound) Transport() contracts.Transport { return in.transport }

// Config returns a fresh defensive copy of the generic inbound configuration.
func (in *XrayInbound) Config() *inbound.Config {
	if in == nil {
		return nil
	}
	extensions := make(map[string]any)
	if in.config != nil && in.config.Extensions != nil {
		for k, v := range cloneExtraMap(in.config.Extensions) {
			extensions[k] = v
		}
	}
	for k, v := range cloneExtraMap(in.extra) {
		extensions[k] = v
	}
	// Store xray-specific fields in extensions for portability without mutating in.extra.
	if in.security != "" {
		extensions["security"] = string(in.security)
	}
	if in.transport != "" {
		extensions["transport"] = string(in.transport)
	}

	tag := in.tag
	listenAddr := in.listenAddr
	port := in.port
	protocol := in.protocol
	if in.config != nil {
		if tag == "" {
			tag = in.config.Tag
		}
		if listenAddr == "" {
			listenAddr = in.config.ListenAddr
		}
		if port == 0 {
			port = in.config.Port
		}
		if protocol == "" {
			protocol = in.config.Protocol
		}
	}

	return &inbound.Config{
		Tag:        tag,
		ListenAddr: listenAddr,
		Port:       port,
		Protocol:   protocol,
		Extensions: extensions,
	}
}

// Extra returns a fresh defensive clone of the inbound's non-secret extra config.
func (in *XrayInbound) Extra() map[string]interface{} {
	if in == nil {
		return nil
	}
	extra := cloneExtraMap(in.extra)
	if obTag := in.GetOutboundTag(); obTag != "" {
		if extra == nil {
			extra = make(map[string]interface{}, 1)
		}
		extra["outbound_tag"] = obTag
	}
	return extra
}

func isSensitiveXrayExtraKey(key string) bool {
	switch key {
	case "reality_private_key", "reality_mldsa65_seed", "chain_uri", "chain_outbound_uri":
		return true
	default:
		return false
	}
}

func cloneExtraMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		if isSensitiveXrayExtraKey(k) {
			continue
		}
		dst[k] = deepCloneAny(v)
	}
	return dst
}

func deepCloneAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		if val == nil {
			return nil
		}
		out := make(map[string]any, len(val))
		for k, item := range val {
			if isSensitiveXrayExtraKey(k) {
				continue
			}
			out[k] = deepCloneAny(item)
		}
		return out
	case map[string]string:
		return maps.Clone(val)
	case []string:
		return slices.Clone(val)
	case []map[string]any:
		if val == nil {
			return nil
		}
		out := make([]map[string]any, len(val))
		for i, item := range val {
			cloned, _ := deepCloneAny(item).(map[string]any)
			out[i] = cloned
		}
		return out
	case []any:
		if val == nil {
			return nil
		}
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = deepCloneAny(item)
		}
		return out
	case []byte:
		return slices.Clone(val)
	default:
		rv := reflect.ValueOf(v)
		if !rv.IsValid() {
			return v
		}
		switch rv.Kind() {
		case reflect.Slice, reflect.Map, reflect.Ptr, reflect.Struct:
			return deepCloneReflectValue(rv).Interface()
		default:
			return v
		}
	}
}

func deepCloneReflectValue(rv reflect.Value) reflect.Value {
	if !rv.IsValid() {
		return rv
	}
	switch rv.Kind() {
	case reflect.Interface:
		if rv.IsNil() {
			return rv
		}
		cloned := deepCloneAny(rv.Elem().Interface())
		if cloned == nil {
			return reflect.Zero(rv.Type())
		}
		cv := reflect.ValueOf(cloned)
		if cv.Type().AssignableTo(rv.Type()) {
			return cv
		}
		return rv
	case reflect.Slice:
		if rv.IsNil() {
			return rv
		}
		cloned := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		for i := 0; i < rv.Len(); i++ {
			cloned.Index(i).Set(deepCloneReflectValue(rv.Index(i)))
		}
		return cloned
	case reflect.Map:
		if rv.IsNil() {
			return rv
		}
		cloned := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := iter.Key()
			if k.Kind() == reflect.String && isSensitiveXrayExtraKey(k.String()) {
				continue
			}
			cloned.SetMapIndex(k, deepCloneReflectValue(iter.Value()))
		}
		return cloned
	case reflect.Ptr:
		if rv.IsNil() {
			return rv
		}
		ptr := reflect.New(rv.Type().Elem())
		ptr.Elem().Set(deepCloneReflectValue(rv.Elem()))
		return ptr
	case reflect.Struct:
		cloned := reflect.New(rv.Type()).Elem()
		cloned.Set(rv)
		for i := 0; i < rv.NumField(); i++ {
			if !rv.Type().Field(i).IsExported() {
				continue
			}
			fv := deepCloneReflectValue(rv.Field(i))
			if fv.IsValid() && fv.Type().AssignableTo(cloned.Field(i).Type()) {
				cloned.Field(i).Set(fv)
			}
		}
		return cloned
	default:
		return rv
	}
}

// ToNative returns a defensive copy of the native xray config JSON.
func (in *XrayInbound) ToNative() ([]byte, error) {
	if len(in.nativeJSON) > 0 {
		return slices.Clone(in.nativeJSON), nil
	}
	proto := in.protocol.String()
	if in.protocol == contracts.ProtocolSOCKS5 {
		proto = "socks"
	}
	// Generate from config
	return json.Marshal(map[string]interface{}{
		"tag":      in.tag,
		"protocol": proto,
		"port":     in.port,
		"listen":   in.listenAddr,
	})
}

// Validate validates the inbound.
func (in *XrayInbound) Validate() error {
	if in.tag == "" {
		return fmt.Errorf("tag is required")
	}
	if in.port < 100 || in.port > 65535 {
		return fmt.Errorf("port must be between 100 and 65535")
	}
	return nil
}

// ForwardPort returns the forward port for this inbound.
// Returns 0 if no forward port is configured.
func (in *XrayInbound) ForwardPort() uint32 {
	return in.forwardPort
}

// SetForwardPort sets the forward port for this inbound.
func (in *XrayInbound) SetForwardPort(port uint32) {
	in.forwardPort = port
}

// Username returns the username associated with this inbound.
func (in *XrayInbound) Username() string {
	return in.userEmail
}

// SetUsername sets the username for this inbound.
func (in *XrayInbound) SetUsername(username string) {
	in.userEmail = username
}

// DefaultClientUUID returns the default client UUID for this inbound.
// Used for VMess/VLESS subscription generation.
func (in *XrayInbound) DefaultClientUUID() string {
	return in.defaultClientUUID
}

// SetDefaultClientUUID sets the default client UUID for this inbound.
func (in *XrayInbound) SetDefaultClientUUID(uuid string) {
	in.defaultClientUUID = uuid
}

// SetUserManager sets the user manager for this inbound.
// This is called by the container (Executor) when creating or updating the inbound.
func (in *XrayInbound) SetUserManager(userMgr *usermanager.UserManager) {
	in.userMgr = userMgr
}

// AddUser adds a user to this inbound.
// It allocates a forward port via usermanager.GetBindPort.
// Note: This does NOT call xray gRPC AddUser - users are distinguished by forward ports.
// Returns the allocated frontend port and error if any step fails.
func (in *XrayInbound) AddUser(email string, user *contracts.User) (uint32, error) {
	if in.userMgr == nil {
		return 0, fmt.Errorf("user manager not configured for inbound %s", in.tag)
	}
	if in.removed.Load() {
		return 0, nil
	}

	// Fast path: user already tracked in memory
	if in.hasAddedUser(email) {
		if port, ok := in.userMgr.GetUserPortByDst(email, in.port); ok {
			return port, nil
		}
		// Stale tracking — forward rule gone, fall through to recreate
		in.unmarkAddedUser(email)
	}

	// Call GetBindPort to allocate forward rule
	bindPort, err := in.userMgr.GetBindPort(usermanager.GetBindPortRequest{
		Username:      email,
		TargetPort:    in.port,
		ContainerType: contracts.ContainerXray,
		InboundTag:    in.tag,
		Protocol:      in.protocol,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to get bind port: %w", err)
	}

	// If this inbound was concurrently removed while GetBindPort was running,
	// immediately roll back the newly created rule so we never leak an orphan port.
	if in.removed.Load() {
		_ = in.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: email,
			BindPort: bindPort,
		})
		return 0, nil
	}

	in.markAddedUser(email)
	return bindPort, nil
}

// RemoveUser removes a user from this inbound.
// It removes the forward rule via UserManager.
// Note: This does NOT call xray gRPC RemoveUser.
// This is idempotent - calling multiple times has no additional effect.
func (in *XrayInbound) RemoveUser(email string) error {
	// Always clean tracking, even if userMgr is nil
	in.unmarkAddedUser(email)

	if in.userMgr == nil {
		return nil
	}

	// Use ForCleanup variant so we can find port mappings even when the user
	// is already in "deleting" state. This is critical for two-phase deletion:
	// RemoveUser marks deleting first, then emits UserEventRemove; we must
	// still locate the port so ReleaseBindPort can finalize the deletion.
	port, exists := in.userMgr.GetUserPortByDstForCleanup(email, in.port)
	if !exists {
		return nil
	}

	// Release the bind port via UserManager
	_ = in.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
		Username: email,
		BindPort: port,
	})

	return nil
}

// ListUsers returns all users authorized for this inbound.
// Returns a map of email -> frontend port by querying UserManager.
func (in *XrayInbound) ListUsers() map[string]uint32 {
	result := make(map[string]uint32)
	if in.userMgr == nil {
		return result
	}
	inboundGroups := in.GetGroups()
	for _, user := range in.userMgr.ListAllUsers() {
		if !in.userMgr.CanUserAccessInbound(user, inboundGroups) {
			continue
		}
		if port, ok := in.GetUserPort(user.Username); ok {
			result[user.Username] = port
		}
	}
	return result
}

// ReleaseAllUserPorts releases all user ports for this inbound.
// This is called when the inbound is stopped/destroyed.
// Delegates to UserManager.ReleaseInboundPorts for cleanup.
func (in *XrayInbound) ReleaseAllUserPorts() error {
	if in.userMgr == nil {
		return nil
	}
	return in.userMgr.ReleaseInboundPorts(in.tag, in.port)
}

// GetUserPort returns the frontend port for a user in this inbound.
// Returns 0 and false if user not found.
func (in *XrayInbound) GetUserPort(email string) (uint32, bool) {
	if in.userMgr == nil {
		return 0, false
	}
	return in.userMgr.GetUserPortByDst(email, in.port)
}

// HasUser returns true if the user exists in this inbound.
func (in *XrayInbound) HasUser(email string) bool {
	_, exists := in.GetUserPort(email)
	return exists
}

// SetUserPortForTest sets a user port mapping for testing purposes.
// This is only for testing - not for production use.
// It delegates to UserManager.SetPortMappingForTest to set PortMappings[dstPort] = port.
func (in *XrayInbound) SetUserPortForTest(email string, port uint32) {
	if in.userMgr != nil {
		in.userMgr.SetPortMappingForTest(email, in.port, port)
	}
}

// GetSub generates a subscription spec for a user on this inbound.
// It enforces per-inbound access control via UserManager.CanUserAccessInboundByUsername
// and uses UserManager.GetUserPortByDst as the authoritative source for the frontend port.
// Returns error if the user is denied or not found in UserManager's port mapping.
func (in *XrayInbound) GetSub(req contracts.SubscriptionRequest) (contracts.SubscriptionSpec, error) {
	meta := in.getEnrichedMeta()
	if in.userMgr != nil && !in.userMgr.CanUserAccessInboundByUsername(req.User.Username, meta.Groups) {
		return contracts.SubscriptionSpec{}, fmt.Errorf("user %s not found in inbound %s", req.User.Username, in.tag)
	}

	// Check if user exists in this inbound's mapping
	port, exists := in.GetUserPort(req.User.Username)
	if !exists {
		return contracts.SubscriptionSpec{}, fmt.Errorf("user %s not found in inbound %s", req.User.Username, in.tag)
	}

	// Port override: if req.Port is explicitly provided (non-zero), use it instead of internal mapping
	if req.Port != 0 {
		port = req.Port
	}

	// Get password/credential for this protocol
	password, err := in.getCredentialForUser(req.User)
	if err != nil {
		return contracts.SubscriptionSpec{}, err
	}

	// Build extensions from inbound extra
	extensions := in.buildSubscriptionExtensions(req.User)

	nodeName := resolveSubscriptionNodeName(req.NodeName, in.tag, meta)

	spec := contracts.SubscriptionSpec{
		Protocol:   in.protocol,
		Host:       stripIPv6Brackets(req.Host),
		Port:       port,
		Password:   password,
		NodeName:   nodeName,
		InboundTag: in.tag,
		Username:   req.User.Username,
		Extensions: extensions,
	}

	// Generate URI based on protocol
	uri, err := in.generateSubscriptionURI(spec)
	if err != nil {
		return contracts.SubscriptionSpec{}, err
	}
	spec.URI = uri

	return spec, nil
}

// getCredentialForUser extracts the credential (password/uuid) for the given user and protocol.
// For VMess/VLESS, uuid comes from inbound's defaultClientUUID.
// For Trojan/SS, password comes from inbound's defaultPassword (not from user extensions).
// For SOCKS5, password still comes from user extensions (supports per-user auth).
func (in *XrayInbound) getCredentialForUser(user contracts.UserSpec) (string, error) {
	switch in.protocol {
	case contracts.ProtocolVMess, contracts.ProtocolVLess:
		// UUID comes from inbound's default client
		uuid := in.defaultClientUUID
		if uuid == "" {
			return "", fmt.Errorf("default client uuid not found for inbound %s", in.tag)
		}
		return uuid, nil
	case contracts.ProtocolTrojan, contracts.ProtocolShadowsocks:
		// Password MUST come from inbound's internal default password
		// This unifies credential source: inbound stores the password from native settings
		password := in.defaultPassword
		if password == "" {
			return "", fmt.Errorf("default password not found for inbound %s", in.tag)
		}
		return password, nil
	case contracts.ProtocolSOCKS5:
		// SOCKS5 supports per-user auth; auth token is used as the SOCKS5 password.
		if user.AuthToken != "" {
			return user.AuthToken, nil
		}
		return "", fmt.Errorf("password not found for user %s", user.Username)
	default:
		return "", fmt.Errorf("unsupported protocol for subscription: %s", in.protocol)
	}
}

// buildSubscriptionExtensions builds extension fields for subscription URI generation.
func (in *XrayInbound) buildSubscriptionExtensions(user contracts.UserSpec) map[string]any {
	return buildSubscriptionExtensions(in, user)
}

// generateSubscriptionURI generates the subscription URI based on the protocol.
// Delegates to the existing generateURI function from subscription.go.
func (in *XrayInbound) generateSubscriptionURI(spec contracts.SubscriptionSpec) (string, error) {
	return generateURI(spec)
}

// Init implements container.Container.Init.
// It initializes the executor with the given configuration.
// The config must be *ExecutorConfig, or nil for default initialization.
func (e *Executor) Init(config any) error {
	if config == nil {
		// No config provided, use existing configuration
		return nil
	}

	cfg, ok := config.(*ExecutorConfig)
	if !ok {
		return fmt.Errorf("invalid config type: expected *ExecutorConfig, got %T", config)
	}

	// Apply the new configuration
	e.config = *cfg

	// Reinitialize components with new config
	// Update process runner config
	e.Runner.SetConfig(process.RunnerConfig{
		BinaryPath: e.config.BinaryPath,
		Args:       []string{"run"},
		ConfigFile: e.config.ConfigFilePath,
		Stdout:     log.NewPrefixWriter(os.Stdout, string(cfg.ContainerType)),
		Stderr:     log.NewPrefixWriter(os.Stderr, string(cfg.ContainerType)),
	})

	// Reinitialize updater if:
	// 1. Explicit update config is provided (UpdateConfig.BinaryPath != "")
	// 2. OR AutoDownload is enabled (need default updater for auto-download)
	if e.config.UpdateConfig.BinaryPath != "" || e.config.AutoDownload {
		// Build updater config: use explicit config or create default
		updaterConfig := e.config.UpdateConfig
		if updaterConfig.BinaryPath == "" {
			// Create default updater config based on BinaryPath
			binaryDir := filepath.Dir(e.config.BinaryPath)
			if binaryDir == "." {
				binaryDir = "/tmp"
			}
			updaterConfig = UpdaterConfig{
				BinaryPath:  e.config.BinaryPath,
				DownloadDir: binaryDir,
				Owner:       "XTLS",
				Repo:        "Xray-core",
				AssetName:   defaultXrayAssetName(),
				BinaryName:  "xray",
			}
		}

		updater, err := NewUpdater(updaterConfig)
		if err != nil {
			return fmt.Errorf("failed to reinitialize updater: %w", err)
		}
		updater.SetProcessController(e)
		e.updater = updater
	}

	return nil
}

// FastAddInbound quickly adds an inbound with minimal parameters.
// Required params:
//   - "protocol": proxy protocol (vmess/vless/trojan/shadowsocks/socks5/http)
//
// Optional params with defaults:
//   - "port": listen port (defaults to random available port from PortClaimer)
//   - "listen": listen address (defaults to "127.0.0.1"; chain inbounds require "127.0.0.1")
//   - "security": security mode (defaults to "tls" for non-ss protocols, "none" for ss)
//   - "transport": network transport (defaults to "tcp")
//   - "server_name": SNI name for TLS (defaults to "localhost")
//   - "inbound_type": "direct" (default) or "chain"
//   - "chain_uri": backend proxy URI (required when inbound_type=="chain", forbidden when "direct")
//   - "groups": []string Layer-2 visibility groups
//   - "remark": display remark (for chain inbounds defaults to URI #fragment)
//
// TLS Certificate handling (priority order):
//   - certificateFile + keyFile: explicit file paths
//   - certificate + key: PEM content (written to temp files)
//   - domain: lookup from certManager
//   - self_signed=true: auto-generate self-signed cert
//
// Protocol-specific required params:
//   - shadowsocks: "method", "password"
//
// Returns error if:
//   - tag is empty or invalid
//   - protocol is missing or invalid
//   - inbound_type / chain_uri / listen / groups invalid
//   - TLS required but no certificate provided
//   - shadowsocks protocol missing method or password
func (e *Executor) FastAddInbound(tag string, params map[string]any) error {
	// Temp cert/key files may already be materialized on disk by the caller
	// (params.FillDefaults writes cert_file/key_file with cert_source="pem" or
	// "self_signed" before we are invoked). Take ownership of them up front so
	// EVERY early-error return below (validation, duplicate tag, port claim,
	// security checks, cert resolution) removes them instead of leaking them.
	// Files that a live inbound already tracks (hash-named PEM scratch files are
	// shared between inbounds with identical PEM) are never removed.
	//
	// Deadlock note: this defer runs on function exit, when inboundsMu is never
	// held (every Lock() in this method is released before its return).
	var ownedCertFile, ownedKeyFile string
	ownedCertCleanup := false
	certCommitted := false
	switch fastGetString(params, "cert_source", "") {
	case "self_signed", "pem":
		cf := fastGetStringAlias(params, "", "certificateFile", "cert_file")
		kf := fastGetStringAlias(params, "", "keyFile", "key_file")
		if cf != "" && kf != "" {
			ownedCertFile, ownedKeyFile, ownedCertCleanup = cf, kf, true
		}
	}
	// One exit defer owns both the temp-cert rollback and the inboundOpMu
	// release so the removal always happens while inboundOpMu is held: a
	// concurrent FastAddInbound sharing the same hash-named PEM files cannot
	// commit between our failure and the os.Remove. Lock order is
	// inboundOpMu -> inboundsMu. Failures that return before inboundOpMu was
	// taken acquire it here just for the cleanup.
	opLocked := false
	defer func() {
		if !certCommitted && ownedCertCleanup {
			if !opLocked {
				e.inboundOpMu.Lock()
				opLocked = true
			}
			e.cleanupUncommittedTempCertFiles(ownedCertFile, ownedKeyFile)
		}
		if opLocked {
			e.inboundOpMu.Unlock()
		}
	}()

	// Validate tag
	if tag == "" {
		return errs.Newf(errs.ErrFastAddInboundFailed, "tag is required")
	}
	if err := contracts.ValidateInboundTag(tag); err != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid inbound tag", err)
	}

	// Get protocol (required)
	protocolStr, ok := params["protocol"].(string)
	if !ok || protocolStr == "" {
		return errs.Newf(errs.ErrFastAddInboundProtocolRequired, "protocol is required")
	}

	protocol := contracts.Protocol(protocolStr)
	if !protocol.IsValid() {
		return errs.Newf(errs.ErrFastAddInboundFailed, "invalid protocol: %s", protocolStr)
	}

	// Parse & validate chain / visibility metadata before locking or claiming resources.
	inboundType, chainURI, outboundTag, err := parseInboundTypeAndChainParams(params)
	if err != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid inbound chain parameters", err)
	}
	if outboundTag != "" {
		if err := contracts.ValidateOutboundTag(outboundTag); err != nil {
			return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid outbound_tag", err)
		}
	}
	inboundGroups, err := parseGroupsParam(params)
	if err != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid groups", err)
	}
	listenAddr, err := parseListenParam(params, inboundType)
	if err != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid listen address", err)
	}

	remark := strings.TrimSpace(fastGetString(params, "remark", ""))
	chainRef := extractChainRefParam(params)
	if inboundType != contracts.InboundTypeChain {
		chainRef = nil
	}
	var specChain *chain.OutboundSpec
	if inboundType == contracts.InboundTypeChain && chainURI != "" {
		parsed, _, chainErr := parseAndRenderXrayChainOutbound("__validate__", chainURI)
		if chainErr != nil {
			return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid chain_uri", sanitizeOutboundCLIError(chainErr, chainURI))
		}
		specChain = parsed
		if remark == "" {
			remark = strings.TrimSpace(specChain.Remark)
		}
	}

	// Serialize lifecycle mutations (FastAdd/Remove/Restore) so concurrent
	// same-tag chain requests cannot tear down a live inbound's routing rule
	// or outbound and leak traffic to direct.
	e.inboundOpMu.Lock()
	opLocked = true

	// Fail fast on duplicate tag before claiming resources or touching live chain routing.
	e.inboundsMu.RLock()
	_, alreadyExists := e.inbounds[tag]
	e.inboundsMu.RUnlock()
	if alreadyExists {
		return errs.Newf(errs.ErrInboundAlreadyExists, "inbound %s already exists", tag)
	}

	// Path A: verify bound standalone outbound exists before claiming ports or resolving certs.
	var boundOutbound contracts.OutboundSpec
	if outboundTag != "" {
		ob, ok := e.getOutboundLocked(outboundTag)
		if !ok {
			return errs.Wrap(errs.ErrFastAddInboundFailed, fmt.Sprintf("outbound %q not found", outboundTag), contracts.ErrOutboundNotFound)
		}
		boundOutbound = ob
		if remark == "" {
			remark = strings.TrimSpace(ob.Remark)
			if remark == "" && ob.URI != "" {
				if parsed, parseErr := chain.ParseURI(ob.URI); parseErr == nil && parsed != nil {
					remark = strings.TrimSpace(parsed.Remark)
				}
			}
		}
	}

	// Resolve port through the shared allocator — the single authority over
	// every port this process binds. An explicitly requested port is claimed
	// verbatim or rejected, never substituted.
	requestedPort := fastGetUint32(params, "port", 0)
	if requestedPort != 0 && (requestedPort < 100 || requestedPort > 65535) {
		return errs.Newf(errs.ErrFastAddInboundFailed, "port must be between 100 and 65535, got %d", requestedPort)
	}
	port, err := container.ClaimInboundPort(e.portClaimer, requestedPort)
	if err != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "failed to claim inbound listen port", err)
	}
	// The claim is provisional until the inbound is committed to the map and
	// the store. Any early return below must give the port back, or a failed
	// add leaks it for the lifetime of the process.
	portCommitted := false
	defer func() {
		if !portCommitted {
			container.ReleaseInboundPort(e.portClaimer, port)
		}
	}()

	// Normalize: domain implies server_name for TLS SNI
	// If domain is set, server_name must match for certificate validation
	if domain, ok := params["domain"].(string); ok && domain != "" {
		params["server_name"] = domain
	}

	// Determine security
	security := contracts.SecurityTLS
	if protocol == contracts.ProtocolShadowsocks {
		security = contracts.SecurityNone
	}
	if s, ok := params["security"].(string); ok && s != "" {
		// Legacy xtls → tls (xray-core removed xtls security type)
		if s == "xtls" {
			s = "tls"
		}
		security = contracts.Security(s)
		if !security.IsValid() {
			return errs.Newf(errs.ErrFastAddInboundFailed, "invalid security: %s", s)
		}
	}

	// Bug 4: SOCKS5 and HTTP do not support TLS/Reality
	if (protocol == contracts.ProtocolSOCKS5 || protocol == contracts.ProtocolHTTP) &&
		security != contracts.SecurityNone {
		return errs.Newf(errs.ErrFastAddInboundFailed,
			"protocol %s does not support security=%s; only security=none is allowed", protocol, security)
	}

	// Step 1: Cert resolution (only for TLS). On error the pre-detected temp
	// files (if any) stay tracked by the deferred cleanup registered at entry;
	// resolveFastAddCert cleans up anything it created itself before failing.
	var certFile, keyFile, certDomain string
	certSource := "none"
	var certShouldCleanup bool
	if security == contracts.SecurityTLS {
		rCertFile, rKeyFile, rCertSource, rCertDomain, rShouldCleanup, certErr := e.resolveFastAddCert(params)
		if certErr != nil {
			return certErr
		}
		certFile, keyFile, certSource, certDomain, certShouldCleanup = rCertFile, rKeyFile, rCertSource, rCertDomain, rShouldCleanup
		// The resolved pair is now the one to roll back on failure.
		ownedCertFile, ownedKeyFile, ownedCertCleanup = certFile, keyFile, certShouldCleanup
	}

	// Step 2: Route to profilegen or simple path
	var spec contracts.InboundSpec
	switch protocol {
	case contracts.ProtocolVMess:
		if security == contracts.SecurityNone {
			var simpleErr error
			spec, simpleErr = buildFastAddSimpleSpec(tag, port, protocol, params)
			if simpleErr != nil {
				return simpleErr
			}
		} else {
			p := profilegen.GenerateVMessTLSParams{
				Host:       fastGetString(params, "server_name", "localhost"),
				Transport:  fastGetString(params, "transport", "tcp"),
				Port:       port,
				Tag:        tag,
				UUID:       fastGetString(params, "uuid", ""),
				ListenAddr: listenAddr,
				WSPath:     fastGetString(params, "ws_path", ""),
				HTTPPath:   fastGetString(params, "http_path", ""),
				HTTPHost:   fastGetStringSlice(params, "http_host"),
				CertFile:   certFile,
				KeyFile:    keyFile,
			}
			genSpec, genErr := profilegen.GenerateVMessTLSInboundSpec(p)
			if genErr != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed, "vmess spec generation failed", genErr)
			}
			spec = genSpec
		}

	case contracts.ProtocolVLess:
		if security == contracts.SecurityNone {
			var simpleErr error
			spec, simpleErr = buildFastAddSimpleSpec(tag, port, protocol, params)
			if simpleErr != nil {
				return simpleErr
			}
		} else {
			sniffEnabled := fastGetBool(params, "sniffing_enabled")
			sniffRouteOnly := fastGetBool(params, "sniffing_route_only")
			if inboundType == contracts.InboundTypeChain && sniffEnabled {
				sniffRouteOnly = true
			}
			realityShortIDs := fastGetStringSlice(params, "reality_short_ids")
			if len(realityShortIDs) == 0 {
				if sid := fastGetString(params, "reality_short_id", ""); sid != "" {
					realityShortIDs = []string{sid}
				}
			}
			p := profilegen.GenerateVLessParams{
				Host:               fastGetString(params, "server_name", "localhost"),
				Transport:          fastGetString(params, "transport", "tcp"),
				Security:           string(security),
				Port:               port,
				Tag:                tag,
				ListenAddr:         listenAddr,
				UUID:               fastGetString(params, "uuid", ""),
				Flow:               fastGetString(params, "flow", ""),
				WSPath:             fastGetString(params, "ws_path", ""),
				GRPCServiceName:    fastGetString(params, "grpc_service_name", ""),
				HTTPUpgradePath:    fastGetString(params, "httpupgrade_path", ""),
				HTTPUpgradeHost:    fastGetString(params, "httpupgrade_host", ""),
				XHTTPMode:          fastGetString(params, "xhttp_mode", ""),
				XHTTPPath:          fastGetString(params, "xhttp_path", ""),
				XHTTPHost:          fastGetStringSlice(params, "xhttp_host"),
				RealityPrivateKey:  fastGetString(params, "reality_private_key", ""),
				RealityPublicKey:   fastGetString(params, "reality_public_key", ""),
				RealityTarget:      fastGetString(params, "reality_target", ""),
				RealityServerNames: fastGetStringSlice(params, "reality_server_names"),
				RealityShortIDs:    realityShortIDs,
				CertFile:           certFile,
				KeyFile:            keyFile,
				// Sniffing
				SniffingEnabled:      sniffEnabled,
				SniffingDestOverride: fastGetStringSlice(params, "sniffing_dest_override"),
				SniffingRouteOnly:    sniffRouteOnly,
				// TLS advanced
				TLSRejectUnknownSNI: fastGetBool(params, "tls_reject_unknown_sni"),
				TLSMinVersion:       fastGetString(params, "tls_min_version", ""),
				ALPN:                fastGetStringSlice(params, "alpn"),
				OCSPStapling:        int(fastGetUint32(params, "ocsp_stapling", 0)),
			}
			genSpec, genErr := profilegen.GenerateVLessInboundSpec(p)
			if genErr != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed, "vless spec generation failed", genErr)
			}
			spec = genSpec
		}

	case contracts.ProtocolTrojan:
		if security == contracts.SecurityNone {
			var simpleErr error
			spec, simpleErr = buildFastAddSimpleSpec(tag, port, protocol, params)
			if simpleErr != nil {
				return simpleErr
			}
		} else {
			p := profilegen.GenerateTrojanTLSParams{
				Host:            fastGetString(params, "server_name", "localhost"),
				Transport:       fastGetString(params, "transport", "tcp"),
				Port:            port,
				Tag:             tag,
				ListenAddr:      listenAddr,
				Password:        fastGetString(params, "password", ""),
				GRPCServiceName: fastGetString(params, "grpc_service_name", ""),
				CertFile:        certFile,
				KeyFile:         keyFile,
			}
			genSpec, genErr := profilegen.GenerateTrojanTLSInboundSpec(p)
			if genErr != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed, "trojan spec generation failed", genErr)
			}
			spec = genSpec
		}

	case contracts.ProtocolShadowsocks:
		method := fastGetStringAlias(params, "2022-blake3-aes-256-gcm", "method", "cipher")
		if !isValidShadowsocksMethod(method, false) {
			return errs.Newf(errs.ErrFastAddInboundFailed,
				"shadowsocks inbound only supports SS-2022 methods, got: %s", method)
		}
		password := fastGetString(params, "password", "")
		if password == "" {
			// Auto-generate password based on SS-2022 method
			var genErr error
			password, genErr = generateSSPassword(method)
			if genErr != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed, "failed to generate SS password", genErr)
			}
		} else if err := types.ValidateSS2022Params(method, password); err != nil {
			return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid SS-2022 password", err)
		}
		p := profilegen.GenerateShadowsocksParams{
			Host:            fastGetString(params, "server_name", "localhost"),
			Transport:       fastGetString(params, "transport", "tcp"),
			Security:        string(security),
			Port:            port,
			Tag:             tag,
			ListenAddr:      listenAddr,
			Method:          method,
			Password:        password,
			GRPCServiceName: fastGetString(params, "grpc_service_name", ""),
			WSPath:          fastGetString(params, "ws_path", ""),
			CertFile:        certFile,
			KeyFile:         keyFile,
		}
		genSpec, genErr := profilegen.GenerateShadowsocksInboundSpec(p)
		if genErr != nil {
			return errs.Wrap(errs.ErrFastAddInboundFailed, "shadowsocks spec generation failed", genErr)
		}
		spec = genSpec

	case contracts.ProtocolSOCKS5, contracts.ProtocolHTTP:
		spec = contracts.InboundSpec{
			Tag:      tag,
			Port:     port,
			Protocol: protocol,
			Extensions: map[string]any{
				"security":    "none",
				"transport":   fastGetString(params, "transport", "tcp"),
				"listen_addr": listenAddr,
			},
		}

	default:
		return errs.Newf(errs.ErrFastAddInboundFailed, "unsupported protocol: %s", protocol)
	}

	if spec.Extensions == nil {
		spec.Extensions = make(map[string]any)
	}
	spec.Extensions["listen_addr"] = listenAddr

	// For chain inbounds, sniffing MUST set routeOnly: true so local DNS
	// sniffing never rewrites the destination domain into a local-resolved IP.
	if fastGetBool(params, "sniffing_enabled") {
		spec.Extensions["sniffing_enabled"] = true
		if dest := fastGetStringSlice(params, "sniffing_dest_override"); len(dest) > 0 {
			spec.Extensions["sniffing_dest_override"] = dest
		}
		if fastGetBool(params, "sniffing_route_only") {
			spec.Extensions["sniffing_route_only"] = true
		}
	}
	if inboundType == contracts.InboundTypeChain {
		if enabled, _ := spec.Extensions["sniffing_enabled"].(bool); enabled {
			spec.Extensions["sniffing_route_only"] = true
		}
	}
	if fastGetBool(params, "skip_cert_verify") {
		spec.Extensions["skip_cert_verify"] = true
	}

	// Step 3: Convert to native config using adapter
	adapter := NewAdapter()
	nativeInbound, nativeErr := adapter.ToProvider(spec)
	if nativeErr != nil {
		return errs.Wrap(errs.ErrFastAddInboundFailed, "failed to convert inbound to native config", nativeErr)
	}

	// Read security/transport/listenAddr from spec.Extensions (set by profilegen or simple path)
	specSecurity := contracts.Security(fastGetStringFromMap(spec.Extensions, "security", "none"))
	specTransport := contracts.Transport(fastGetStringFromMap(spec.Extensions, "transport", "tcp"))
	specListenAddr := fastGetStringFromMap(spec.Extensions, "listen_addr", listenAddr)

	// Extract default credentials from native JSON for subscription support
	// This mirrors the logic in AddInbound
	defaultClientUUID := ""
	defaultPassword := ""
	if nativeInbound.JSON != nil {
		var raw map[string]interface{}
		if err := json.Unmarshal(nativeInbound.JSON, &raw); err == nil {
			if settings, ok := raw["settings"].(map[string]interface{}); ok {
				// VMess/VLESS: extract UUID from clients[0].id
				if clients, ok := settings["clients"].([]interface{}); ok && len(clients) > 0 {
					if firstClient, ok := clients[0].(map[string]interface{}); ok {
						if uuid, ok := firstClient["id"].(string); ok {
							defaultClientUUID = uuid
						}
						// Trojan: extract password from clients[0].password
						if protocol == contracts.ProtocolTrojan {
							if password, ok := firstClient["password"].(string); ok {
								defaultPassword = password
							}
						}
					}
				}
				// Shadowsocks: extract password directly from settings.password
				if protocol == contracts.ProtocolShadowsocks {
					if password, ok := settings["password"].(string); ok {
						defaultPassword = password
					}
				}
			}
		}
	}

	// Refuse to persist a credential-less vmess/vless/trojan inbound: it is a
	// dead inbound (no client can authenticate) and, worse, its empty
	// credential makes subscription generation fail-fast, killing the user's
	// whole subscription. Catch it here at the entry point rather than at
	// subscription time.
	if credentialLessInbound(protocol, defaultClientUUID, defaultPassword) {
		return errs.Newf(errs.ErrFastAddInboundFailed,
			"refusing to add credential-less %s inbound %q", protocol, tag)
	}

	// Store cert_source in extensions for subscription SNI logic
	if certSource != "none" {
		spec.Extensions["cert_source"] = certSource
	}
	// Propagate skip_cert_verify from caller params into extensions so the
	// subscription URI can emit insecure=1 (self-signed cert hint for clients).
	if fastGetBool(params, "skip_cert_verify") {
		spec.Extensions["skip_cert_verify"] = true
	}

	cfgObj := inbound.NewConfig(tag, protocol, spec.Port)
	cfgObj.ListenAddr = specListenAddr

	xrayInbound := &XrayInbound{
		tag:               tag,
		protocol:          protocol,
		port:              spec.Port,
		listenAddr:        specListenAddr,
		security:          specSecurity,
		transport:         specTransport,
		config:            cfgObj,
		extra:             spec.Extensions,
		nativeJSON:        nativeInbound.JSON,
		defaultClientUUID: defaultClientUUID,
		defaultPassword:   defaultPassword,
		certSource:        certSource,
		certDomain:        certDomain,
		inboundType:       inboundType,
		groups:            slices.Clone(inboundGroups),
		outboundTag:       outboundTag,
		outboundLookup:    e.GetOutbound,
		chainOutboundURI:  "",
		remark:            remark,
		chainRef:          nil,
		addedUsers:        make(map[string]struct{}),
	}
	// Track temp cert files so they are cleaned up when the inbound is removed (Bug 2)
	if certShouldCleanup && certFile != "" && keyFile != "" {
		xrayInbound.tempCertFiles = []string{certFile, keyFile}
	}

	// Inject user manager dependency
	if e.userMgr != nil {
		xrayInbound.SetUserManager(e.userMgr)
	}

	// Step 4 (zero-leak chain setup):
	// - Path A (outboundTag != ""): bind to existing live __out__:<outboundTag>; only add rule.
	// - Path B (chainURI != ""): auto-create __out__:<derivedTag>, persist OutboundSpec, then add rule.
	ctx := context.Background()
	cli := e.routingCLI()
	rTag := chainRuleTag(tag)
	var kernelOutTag string
	var autoOutboundTag string
	obPersisted := false
	rollbackAutoOutbound := func(reason string) {
		if autoOutboundTag == "" {
			return
		}
		if rbErr := cli.RemoveOutbound(ctx, kernelOutTag); rbErr != nil {
			log.Warn("[FastAddInbound] rollback RemoveOutbound failed "+reason,
				"tag", tag, "outboundTag", kernelOutTag,
				"err", sanitizeOutboundCLIError(rbErr, chainURI))
		}
		if obPersisted {
			if obStore := e.outboundStore(); obStore != nil {
				if dbErr := obStore.Delete(string(contracts.ContainerXray), autoOutboundTag); dbErr != nil {
					log.Warn("[FastAddInbound] rollback outbound store Delete failed "+reason,
						"tag", tag, "outboundTag", autoOutboundTag, "err", dbErr)
				}
			}
		}
		e.deleteOutboundSafe(autoOutboundTag)
	}
	if inboundType == contracts.InboundTypeChain {
		if outboundTag != "" {
			_ = boundOutbound // validated above under inboundOpMu
			kernelOutTag = chain.OutboundKernelTag(outboundTag)
			if e.hasRoutingRules() {
				pendingRule := routing.XrayChainRule{
					RuleTag:     rTag,
					InboundTag:  tag,
					OutboundTag: kernelOutTag,
				}
				if err := e.syncRoutingRulesLocked(ctx, cli, pendingRule); err != nil {
					return errs.Wrap(errs.ErrFastAddInboundFailed,
						fmt.Sprintf("failed to pin chain routing rule for %s", tag), err)
				}
			} else {
				_ = cli.RemoveRule(ctx, rTag)
				if err := cli.AddRule(ctx, rTag, tag, kernelOutTag); err != nil {
					return errs.Wrap(errs.ErrFastAddInboundFailed,
						fmt.Sprintf("failed to add chain routing rule for %s", tag), err)
				}
			}
		} else {
			obTag := contracts.DeriveChainOutboundTag(tag, func(c string) bool {
				_, ok := e.getOutboundLocked(c)
				return ok
			})
			kernelOutTag = chain.OutboundKernelTag(obTag)
			_, chainOutboundJSON, renderErr := parseAndRenderXrayChainOutbound(kernelOutTag, chainURI)
			if renderErr != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed, "invalid chain_uri", sanitizeOutboundCLIError(renderErr, chainURI))
			}

			obRemark := remark
			if obRemark == "" && specChain != nil {
				obRemark = strings.TrimSpace(specChain.Remark)
			}
			now := time.Now().Unix()
			obSpec := contracts.OutboundSpec{
				Tag:           obTag,
				ContainerType: contracts.ContainerXray,
				URI:           chainURI,
				Remark:        obRemark,
				ChainRef:      chainRef.Clone(),
				ManagedBy:     contracts.OutboundManagedByChainInbound,
				CreatedAt:     now,
				UpdatedAt:     now,
			}

			hasRules := e.hasRoutingRules()
			if !hasRules {
				_ = cli.RemoveRule(ctx, rTag)
			}
			_ = cli.RemoveOutbound(ctx, kernelOutTag)

			if err := cli.AddOutbound(ctx, chainOutboundJSON); err != nil {
				return errs.Wrap(errs.ErrFastAddInboundFailed,
					fmt.Sprintf("failed to add chain outbound for %s (%s)", tag, chain.RedactURI(chainURI)),
					sanitizeOutboundCLIError(err, chainURI))
			}
			if obStore := e.outboundStore(); obStore != nil {
				if err := obStore.Save(outboundSpecToRecord(obSpec)); err != nil {
					if rbErr := cli.RemoveOutbound(ctx, kernelOutTag); rbErr != nil {
						log.Warn("[FastAddInbound] rollback RemoveOutbound failed after outbound store error",
							"tag", tag, "outboundTag", kernelOutTag,
							"err", sanitizeOutboundCLIError(rbErr, chainURI))
					}
					return errs.Wrap(errs.ErrFastAddInboundFailed,
						fmt.Sprintf("failed to persist chain outbound %q for %s", obTag, tag), err)
				}
				obPersisted = true
			}
			e.setOutboundSafe(obSpec)
			autoOutboundTag = obTag
			xrayInbound.outboundTag = obTag

			if hasRules {
				pendingRule := routing.XrayChainRule{
					RuleTag:     rTag,
					InboundTag:  tag,
					OutboundTag: kernelOutTag,
				}
				if err := e.syncRoutingRulesLocked(ctx, cli, pendingRule); err != nil {
					rollbackAutoOutbound("after syncRoutingRulesLocked failure")
					return errs.Wrap(errs.ErrFastAddInboundFailed,
						fmt.Sprintf("failed to pin chain routing rule for %s", tag),
						sanitizeOutboundCLIError(err, chainURI))
				}
			} else if err := cli.AddRule(ctx, rTag, tag, kernelOutTag); err != nil {
				rollbackAutoOutbound("after AddRule failure")
				return errs.Wrap(errs.ErrFastAddInboundFailed,
					fmt.Sprintf("failed to add chain routing rule for %s", tag),
					sanitizeOutboundCLIError(err, chainURI))
			}
		}
	}

	rollbackChainRule := func(reason string) {
		if e.hasRoutingRules() {
			if rbErr := e.syncRoutingRulesLocked(ctx, cli); rbErr != nil {
				log.Warn("[FastAddInbound] rollback syncRoutingRulesLocked failed "+reason, "tag", tag, "err", rbErr)
			}
			return
		}
		if rbErr := cli.RemoveRule(ctx, rTag); rbErr != nil {
			log.Warn("[FastAddInbound] rollback RemoveRule failed "+reason, "tag", tag, "ruleTag", rTag, "err", rbErr)
		}
	}

	// Step 5: Add inbound to running xray process via gRPC
	addInboundJSON := nativeInbound.JSON
	if inboundType == contracts.InboundTypeDirect && e.autoSniffActive {
		if sniffedJSON, injected, sniffErr := injectRouteOnlySniffing(nativeInbound.JSON); sniffErr != nil {
			log.Warn("[FastAddInbound] failed to inject auto route-only sniffing", "tag", tag, "err", sniffErr)
		} else if injected {
			addInboundJSON = sniffedJSON
			xrayInbound.autoSniffInjected.Store(true)
		}
	}
	api := NewXrayAPI(e.grpcAPIAddress, e.config.Debug)
	if err := api.AddInbound(addInboundJSON); err != nil {
		if inboundType == contracts.InboundTypeChain {
			if e.ensureInboundRemovedFailClosed(api, tag) {
				rollbackChainRule("")
				rollbackAutoOutbound("after AddInbound failure")
			} else {
				log.Error("[FastAddInbound] live chain inbound could not be confirmed removed during AddInbound rollback; keeping routing rule/outbound intact (fail-closed)", "tag", tag)
			}
		}
		// Map xray's "existing tag" gRPC error to ErrInboundAlreadyExists
		if strings.Contains(err.Error(), "existing tag found") {
			return errs.Newf(errs.ErrInboundAlreadyExists, "inbound %s already exists in xray", tag)
		}
		return errs.Wrap(errs.ErrFastAddInboundFailed, "failed to add inbound to xray process", err)
	}

	// Store in map & persist atomically with rollback if persistence fails.
	e.inboundsMu.Lock()

	if _, exists := e.inbounds[tag]; exists {
		e.inboundsMu.Unlock()
		if inboundType == contracts.InboundTypeChain {
			if e.ensureInboundRemovedFailClosed(api, tag) {
				rollbackChainRule("after duplicate tag check")
				rollbackAutoOutbound("after duplicate tag check")
			} else {
				log.Error("[FastAddInbound] live chain inbound could not be confirmed removed after duplicate tag check; keeping routing rule/outbound intact (fail-closed)", "tag", tag)
			}
		} else if rbErr := api.RemoveInbound(tag); rbErr != nil {
			log.Warn("[FastAddInbound] rollback RemoveInbound failed after duplicate tag check", "tag", tag, "err", rbErr)
		}
		return errs.Newf(errs.ErrInboundAlreadyExists, "inbound %s already exists", tag)
	}

	if e.storeMgr != nil {
		rec := xrayInbound.toInboundRecord()
		if err := e.storeMgr.InboundStore().Save(rec); err != nil {
			e.inboundsMu.Unlock()
			if inboundType == contracts.InboundTypeChain {
				if e.ensureInboundRemovedFailClosed(api, tag) {
					rollbackChainRule("after store error")
					rollbackAutoOutbound("after store error")
				} else {
					log.Error("[FastAddInbound] live chain inbound could not be confirmed removed after store error; keeping routing rule/outbound intact (fail-closed)", "tag", tag)
				}
			} else if rbErr := api.RemoveInbound(tag); rbErr != nil {
				log.Warn("[FastAddInbound] rollback RemoveInbound failed after store error", "tag", tag, "err", rbErr)
			}
			return errs.Wrap(errs.ErrFastAddInboundFailed, "failed to persist inbound", err)
		}
	}

	e.inbounds[tag] = xrayInbound
	e.inboundsMu.Unlock()
	portCommitted = true
	// Only a pair adopted into tempCertFiles is committed. Pre-populated temp
	// files of a non-TLS inbound (security=none/ss) are unused by it and are
	// removed by the exit defer (unless a live inbound still tracks them).
	certCommitted = len(xrayInbound.tempCertFiles) > 0
	opLocked = false
	e.inboundOpMu.Unlock()

	// Sync existing users to this new inbound (must be outside locks to avoid deadlock,
	// since reconcileUsersForInbound acquires inboundsMu.RLock internally).
	e.reconcileUsersForInbound(tag)

	return nil
}

// cleanupUncommittedTempCertFiles removes temp cert/key files of a FastAddInbound
// that did not commit, skipping empty paths and any file still referenced by a
// live inbound's tempCertFiles (identical PEM content maps to shared scratch
// files). inboundsMu is held for writing across the scan AND the removal (like
// RemoveInboundConfig) so no inbound can adopt a file between the check and the
// delete. Callers must not hold inboundsMu; FastAddInbound holds inboundOpMu
// (order inboundOpMu -> inboundsMu).
func (e *Executor) cleanupUncommittedTempCertFiles(files ...string) {
	if len(files) == 0 {
		return
	}
	referenced := make(map[string]struct{})
	e.inboundsMu.Lock()
	defer e.inboundsMu.Unlock()
	for _, in := range e.inbounds {
		if in == nil {
			continue
		}
		for _, f := range in.tempCertFiles {
			if f != "" {
				referenced[f] = struct{}{}
			}
		}
	}
	for _, f := range files {
		if f == "" {
			continue
		}
		if _, live := referenced[f]; live {
			continue
		}
		_ = os.Remove(f)
	}
}

func parseInboundTypeAndChainParams(params map[string]any) (contracts.InboundType, string, string, error) {
	var rawType string
	if v, exists := params["inbound_type"]; exists && v != nil {
		switch t := v.(type) {
		case string:
			rawType = t
		case contracts.InboundType:
			rawType = string(t)
		default:
			return "", "", "", fmt.Errorf("inbound_type must be a string, got %T", v)
		}
	}

	var chainURI string
	if v, exists := params["chain_uri"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", "", "", fmt.Errorf("chain_uri must be a string, got %T", v)
		}
		chainURI = strings.TrimSpace(s)
	}

	var outboundTag string
	if v, exists := params["outbound_tag"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", "", "", fmt.Errorf("outbound_tag must be a string, got %T", v)
		}
		outboundTag = strings.TrimSpace(s)
	}

	if chainURI != "" && outboundTag != "" {
		return "", "", "", fmt.Errorf("chain_uri and outbound_tag are mutually exclusive")
	}

	var inboundType contracts.InboundType
	if strings.TrimSpace(rawType) == "" && (chainURI != "" || outboundTag != "") {
		inboundType = contracts.InboundTypeChain
	} else {
		var err error
		inboundType, err = contracts.NormalizeInboundType(rawType)
		if err != nil {
			return "", "", "", err
		}
	}

	if inboundType == contracts.InboundTypeChain && chainURI == "" && outboundTag == "" {
		return "", "", "", fmt.Errorf("inbound_type=chain requires non-empty chain_uri or outbound_tag")
	}
	if inboundType == contracts.InboundTypeDirect && chainURI != "" {
		return "", "", "", fmt.Errorf("inbound_type=direct forbids non-empty chain_uri")
	}
	if inboundType == contracts.InboundTypeDirect && outboundTag != "" {
		return "", "", "", fmt.Errorf("inbound_type=direct forbids non-empty outbound_tag")
	}
	return inboundType, chainURI, outboundTag, nil
}

func parseGroupsParam(params map[string]any) ([]string, error) {
	raw, exists := params["groups"]
	if !exists || raw == nil {
		return nil, nil
	}
	var items []string
	switch v := raw.(type) {
	case []string:
		items = v
	case []interface{}:
		items = make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("groups[%d] must be a string, got %T", i, item)
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("groups must be a string slice, got %T", raw)
	}
	return contracts.NormalizeGroups(items)
}

func parseListenParam(params map[string]any, inboundType contracts.InboundType) (string, error) {
	var rawListen string
	if v, exists := params["listen"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("listen must be a string, got %T", v)
		}
		rawListen = strings.TrimSpace(s)
	}
	var rawListenAddr string
	if v, exists := params["listen_addr"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("listen_addr must be a string, got %T", v)
		}
		rawListenAddr = strings.TrimSpace(s)
	}
	if inboundType == contracts.InboundTypeChain {
		if rawListen != "" && rawListen != "127.0.0.1" {
			return "", fmt.Errorf("chain inbound requires listen=\"127.0.0.1\", got %q", rawListen)
		}
		if rawListenAddr != "" && rawListenAddr != "127.0.0.1" {
			return "", fmt.Errorf("chain inbound requires listen_addr=\"127.0.0.1\", got %q", rawListenAddr)
		}
		return "127.0.0.1", nil
	}
	if rawListen != "" {
		return rawListen, nil
	}
	if rawListenAddr != "" {
		return rawListenAddr, nil
	}
	return "127.0.0.1", nil
}

func parseAndRenderXrayChainOutbound(outboundTag, rawURI string) (*chain.OutboundSpec, []byte, error) {
	spec, err := chain.ParseURI(rawURI)
	if err != nil {
		return nil, nil, fmt.Errorf("parse chain URI (%s): %w", chain.RedactURI(rawURI), err)
	}
	outboundJSON, err := chain.RenderXrayOutbound(outboundTag, spec)
	if err != nil {
		return nil, nil, fmt.Errorf("render xray chain outbound (%s): %w", chain.RedactURI(rawURI), err)
	}
	return spec, outboundJSON, nil
}

func resolveSubscriptionNodeName(reqNodeName, tag string, meta contracts.InboundMeta) string {
	return chain.ResolveSubscriptionNodeName(reqNodeName, tag, meta)
}

// resolveFastAddCert resolves TLS certificate paths from params.
// Priority: certificateFile/keyFile (or cert_file/key_file aliases) > certificate/key (PEM) > domain lookup > self_signed.
// Honors explicit params["cert_source"] when caller (e.g. params.FillDefaults) already materialized
// temp files on disk, so self_signed/pem temp certs stay tracked for cleanup and Store/Restore.
// Returns (certFile, keyFile, certSource, certDomain, shouldCleanup, error).
// certSource is one of: "file", "pem", "domain", "self_signed".
// shouldCleanup is true when temp files were generated/materialized and must be deleted on removal/rollback.
func (e *Executor) resolveFastAddCert(params map[string]any) (certFile, keyFile, certSource, certDomain string, shouldCleanup bool, err error) {
	cf := fastGetStringAlias(params, "", "certificateFile", "cert_file")
	kf := fastGetStringAlias(params, "", "keyFile", "key_file")
	cert := fastGetString(params, "certificate", "")
	key := fastGetString(params, "key", "")
	domain := fastGetString(params, "domain", "")
	selfSigned := fastGetBool(params, "self_signed")
	explicitSource := fastGetString(params, "cert_source", "")

	switch {
	case cf != "" && kf != "":
		switch explicitSource {
		case "self_signed":
			return cf, kf, "self_signed", "", true, nil
		case "pem":
			return cf, kf, "pem", "", true, nil
		case "domain":
			return cf, kf, "domain", domain, false, nil
		default:
			// Case 1: explicit file paths — caller manages lifecycle
			return cf, kf, "file", "", false, nil
		}

	case cert != "" && key != "":
		// Case 2: PEM content — write to temp files, must clean up on removal
		cf2, kf2, tmpErr := writeCertToTempFiles(cert, key)
		return cf2, kf2, "pem", "", true, tmpErr

	case domain != "":
		// Case 3: lookup from certManager — files managed externally
		if e.certManager == nil {
			return "", "", "", "", false, errs.Newf(errs.ErrCertRequired,
				"domain provided but no certManager configured; call SetCertManager first")
		}
		record := e.certManager.GetCert(domain)
		if record == nil {
			return "", "", "", "", false, errs.Newf(errs.ErrCertNotFound,
				"no certificate found for domain %q; issue a certificate first", domain)
		}
		return record.CertFile, record.KeyFile, "domain", domain, false, nil

	case selfSigned:
		// Case 4: self-signed cert — write to temp files, must clean up on removal
		serverName := fastGetString(params, "server_name", "localhost")
		certPEM, keyPEM, genErr := GenerateSelfSignedCert(serverName)
		if genErr != nil {
			return "", "", "", "", false, errs.Wrap(errs.ErrFastAddInboundFailed, "failed to generate TLS certificate", genErr)
		}
		cf2, kf2, tmpErr := writeCertToTempFiles(certPEM, keyPEM)
		return cf2, kf2, "self_signed", "", true, tmpErr

	default:
		return "", "", "", "", false, errs.Newf(errs.ErrCertRequired,
			"TLS requires a certificate; provide certificateFile/keyFile, domain, or set self_signed=true")
	}
}

// writeCertToTempFiles writes PEM content to temp files and returns their paths.
func writeCertToTempFiles(certPEM, keyPEM string) (certFile, keyFile string, err error) {
	certF, err := os.CreateTemp("", "xray-fastadd-cert-*.pem")
	if err != nil {
		return "", "", errs.Wrap(errs.ErrFastAddInboundFailed, "failed to create certificate temp file", err)
	}
	keyF, keyErr := os.CreateTemp("", "xray-fastadd-key-*.pem")
	if keyErr != nil {
		certF.Close()
		os.Remove(certF.Name())
		return "", "", errs.Wrap(errs.ErrFastAddInboundFailed, "failed to create key temp file", keyErr)
	}
	if _, writeErr := certF.WriteString(certPEM); writeErr != nil {
		certF.Close()
		keyF.Close()
		os.Remove(certF.Name())
		os.Remove(keyF.Name())
		return "", "", errs.Wrap(errs.ErrFastAddInboundFailed, "failed to write certificate file", writeErr)
	}
	if _, writeErr := keyF.WriteString(keyPEM); writeErr != nil {
		certF.Close()
		keyF.Close()
		os.Remove(certF.Name())
		os.Remove(keyF.Name())
		return "", "", errs.Wrap(errs.ErrFastAddInboundFailed, "failed to write key file", writeErr)
	}
	certF.Close()
	keyF.Close()
	return certF.Name(), keyF.Name(), nil
}

// credentialLessInbound reports whether a vmess/vless/trojan inbound has no
// usable default credential (empty settings.clients), which makes it a dead
// inbound nobody can authenticate to and which poisons subscription generation.
// socks5/http (per-user AuthToken) and shadowsocks (settings-level password)
// are intentionally excluded.
func credentialLessInbound(protocol contracts.Protocol, defaultClientUUID, defaultPassword string) bool {
	switch protocol {
	case contracts.ProtocolVMess, contracts.ProtocolVLess:
		return defaultClientUUID == ""
	case contracts.ProtocolTrojan:
		return defaultPassword == ""
	default:
		return false
	}
}

// buildFastAddSimpleSpec builds a minimal InboundSpec for security=none protocols.
func buildFastAddSimpleSpec(tag string, port uint32, protocol contracts.Protocol, params map[string]any) (contracts.InboundSpec, error) {
	transport := fastGetString(params, "transport", "tcp")
	extensions := map[string]any{
		"security":    "none",
		"transport":   transport,
		"listen_addr": fastGetString(params, "listen", "127.0.0.1"),
	}

	// Preserve transport-specific parameters under security=none (D3-12).
	if p := fastGetString(params, "ws_path", ""); p != "" {
		extensions["ws_path"] = p
	}
	if h := fastGetString(params, "ws_host", ""); h != "" {
		extensions["ws_host"] = h
	}
	if sn := fastGetString(params, "grpc_service_name", ""); sn != "" {
		extensions["grpc_service_name"] = sn
	}
	if p := fastGetString(params, "httpupgrade_path", ""); p != "" {
		extensions["httpupgrade_path"] = p
	}
	if h := fastGetString(params, "httpupgrade_host", ""); h != "" {
		extensions["httpupgrade_host"] = h
	}
	if p := fastGetString(params, "xhttp_path", ""); p != "" {
		extensions["xhttp_path"] = p
	}
	if hosts := fastGetStringSlice(params, "xhttp_host"); len(hosts) > 0 {
		extensions["xhttp_host"] = hosts
	} else if h := fastGetString(params, "xhttp_host", ""); h != "" {
		extensions["xhttp_host"] = []string{h}
	}
	if m := fastGetString(params, "xhttp_mode", ""); m != "" {
		extensions["xhttp_mode"] = m
	}
	if p := fastGetString(params, "http_path", ""); p != "" {
		extensions["http_path"] = p
	}
	if hosts := fastGetStringSlice(params, "http_host"); len(hosts) > 0 {
		extensions["http_host"] = hosts
	}

	// Credentials must go into extensions["users"] — the only key Adapter.ToProvider
	// reads to build settings.clients. The old extensions["uuid"]/["password"]
	// keys were never read, so the adapter produced clients:[] and the inbound was
	// unusable (no user could authenticate), which then failed the credential
	// lookup at subscription time and fail-fast killed the user's whole
	// subscription. Field names mirror MapUsers / profilegen exactly.
	switch protocol {
	case contracts.ProtocolVMess:
		uuidStr := fastGetString(params, "uuid", "")
		if uuidStr == "" {
			uuidStr = generateUUID()
		}
		extensions["users"] = []map[string]any{{
			"email":    "auto@vmess.local",
			"uuid":     uuidStr,
			"alter_id": uint32(0),
		}}
	case contracts.ProtocolVLess:
		uuidStr := fastGetString(params, "uuid", "")
		if uuidStr == "" {
			uuidStr = generateUUID()
		}
		user := map[string]any{
			"email": "auto@vless.local",
			"uuid":  uuidStr,
		}
		// security=none is plaintext; flow (xtls-vision) requires TLS/reality, so
		// only carry it through when explicitly provided.
		if flow := fastGetString(params, "flow", ""); flow != "" {
			user["flow"] = flow
		}
		extensions["users"] = []map[string]any{user}
	case contracts.ProtocolTrojan:
		password := fastGetString(params, "password", "")
		if password == "" {
			password = generateTrojanPassword()
		}
		extensions["users"] = []map[string]any{{
			"email":    "auto@trojan.local",
			"password": password,
		}}
	case contracts.ProtocolShadowsocks:
		method := fastGetStringAlias(params, "", "method", "cipher")
		// Only SS-2022 methods are supported on inbound creation.
		if !isValidShadowsocksMethod(method, false) {
			return contracts.InboundSpec{}, errs.Newf(errs.ErrFastAddInboundFailed,
				"shadowsocks simple path only allows 2022 methods, got: %s", method)
		}
		extensions["method"] = method
	}
	return contracts.InboundSpec{
		Tag:        tag,
		Port:       port,
		Protocol:   protocol,
		Extensions: extensions,
	}, nil
}

// fastGetStringAlias extracts the first non-empty string value from params matching any key in keys.
func fastGetStringAlias(params map[string]any, defaultVal string, keys ...string) string {
	for _, k := range keys {
		if v, ok := params[k].(string); ok && v != "" {
			return v
		}
	}
	return defaultVal
}

// fastGetString extracts a string value from params with a default.
func fastGetString(params map[string]any, key, defaultVal string) string {
	if v, ok := params[key].(string); ok && v != "" {
		return v
	}
	return defaultVal
}

// fastGetUint32 extracts a uint32 value from params with a default.
// Handles all Go numeric types including proto int32 (from FastAddInboundReq.GetPort()).
func fastGetUint32(params map[string]any, key string, defaultVal uint32) uint32 {
	const maxU32 = ^uint32(0)
	switch v := params[key].(type) {
	case uint32:
		return v
	case uint16:
		return uint32(v)
	case uint:
		if uint64(v) > uint64(maxU32) {
			return maxU32
		}
		return uint32(v)
	case uint64:
		if v > uint64(maxU32) {
			return maxU32
		}
		return uint32(v)
	case int:
		if v < 0 || uint64(v) > uint64(maxU32) {
			return maxU32
		}
		return uint32(v)
	case int32:
		if v < 0 {
			return maxU32
		}
		return uint32(v)
	case int64:
		if v < 0 || uint64(v) > uint64(maxU32) {
			return maxU32
		}
		return uint32(v)
	case float64:
		if v < 0 || v > float64(maxU32) {
			return maxU32
		}
		return uint32(v)
	default:
		return defaultVal
	}
}

// fastGetStringSlice extracts a []string value from params.
// Handles both []string (native) and []interface{} (JSON deserialization).
func fastGetStringSlice(params map[string]any, key string) []string {
	if v, ok := params[key].([]string); ok {
		return v
	}
	if v, ok := params[key].([]interface{}); ok {
		result := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	}
	return nil
}

// fastGetBool extracts a bool value from params.
func fastGetBool(params map[string]any, key string) bool {
	if v, ok := params[key].(bool); ok {
		return v
	}
	return false
}

// fastGetStringFromMap extracts a string from a map[string]any with a default.
func fastGetStringFromMap(m map[string]any, key, defaultVal string) string {
	if v, ok := m[key].(string); ok && v != "" {
		return v
	}
	return defaultVal
}

// isValidShadowsocksMethod checks if method is a supported Shadowsocks encryption method.
// When allowLegacy is false, only 2022-series methods are accepted.
func isValidShadowsocksMethod(method string, allowLegacy bool) bool {
	switch method {
	case "2022-blake3-aes-256-gcm", "2022-blake3-aes-128-gcm", "2022-blake3-chacha20-poly1305":
		return true
	case "aes-256-gcm", "aes-128-gcm", "chacha20-ietf-poly1305",
		"aes-256-cfb", "aes-128-cfb", "chacha20-ietf", "plain":
		return allowLegacy
	}
	return false
}

// Deliberately no local port generator here. Port selection is the shared
// allocator's job (container.ClaimInboundPort); a private random draw cannot
// see what the forward layer or the other containers already hold, which is
// exactly how identical ports used to be handed out twice.

// generateUUID generates a random UUID v4.
func generateUUID() string {
	// Simplified UUID v4 generation
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40 // Version 4
	b[8] = (b[8] & 0x3f) | 0x80 // Variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// generateTrojanPassword generates a random trojan password.
func generateTrojanPassword() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// generateSSPassword generates a standard base64-encoded key of exact length
// required for the supported Shadowsocks 2022 method.
func generateSSPassword(method string) (string, error) {
	keySize, ok := types.SS2022CipherKeySize(method)
	if !ok {
		return "", fmt.Errorf("shadowsocks inbound only supports SS-2022 methods, got %q", method)
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// Restore reloads all persisted inbounds from the store after a restart.
// When StoreMgr is nil, Restore is a no-op and returns nil.
// For each record, cert handling follows the original cert_source:
//   - "self_signed": generates a fresh self-signed cert from the serverName in native_json
//   - "domain": looks up the cert via certManager (skips with warning if unavailable)
//   - "pem": skips with warning (PEM content is not re-persisted after restart)
//   - "none" / "file": uses native_json as-is
func (e *Executor) Restore(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.storeMgr == nil {
		return nil
	}

	// Load and fetch remote routing rules BEFORE acquiring inboundOpMu (no network I/O under locks).
	loadedRules, loadedRemote, loadedOK, loadRuleErrs := e.loadAndFetchRoutingRulesForRestore(ctx)

	e.inboundOpMu.Lock()
	opLocked := true
	defer func() {
		if opLocked {
			e.inboundOpMu.Unlock()
		}
	}()

	if _, migErr := e.storeMgr.MigrateLegacyChainInbounds(); migErr != nil {
		return fmt.Errorf("restore: migrate legacy chain inbounds: %w", migErr)
	}

	records, err := e.storeMgr.InboundStore().Load()
	if err != nil {
		return fmt.Errorf("restore: load inbounds: %w", err)
	}

	sort.Slice(records, func(i, j int) bool {
		return records[i].Tag < records[j].Tag
	})

	cli := e.routingCLI()
	api := NewXrayAPI(e.grpcAPIAddress, e.config.Debug)
	liveTags := make(map[string]struct{})
	liveKnown := false
	liveInbounds, listErr := api.ListInbounds()
	if listErr == nil {
		liveKnown = true
		for _, inb := range liveInbounds {
			if t := inb.GetTag(); t != "" {
				liveTags[t] = struct{}{}
			}
		}
	} else {
		log.Warn("[Restore] ListInbounds failed; live inbound state unknown", "err", listErr)
	}

	restoredTags := make(map[string]struct{}, len(records))
	dbXrayTags := make(map[string]struct{}, len(records))
	restoreErrs := append([]error(nil), loadRuleErrs...)

	if err := e.restoreOutboundsLocked(ctx, cli); err != nil {
		restoreErrs = append(restoreErrs, err)
	}

	prevHadRules := e.hasRoutingRules()
	if loadedOK {
		validatedRules, validatedRemote, refErrs := e.filterRoutingRulesByOutboundsLocked(loadedRules, loadedRemote)
		restoreErrs = append(restoreErrs, refErrs...)
		e.replaceRoutingRulesLocked(validatedRules, validatedRemote)
	}
	hasRules := e.hasRoutingRules()
	syncRulesAndSniff := hasRules || prevHadRules
	rulesSynced := false
	needsSniff := false
	if syncRulesAndSniff {
		resolved := e.snapshotResolvedRoutingRulesLocked()
		needsSniff = routing.AnyEnabledHasDomainMatchers(resolved)
		plannedChainRules := e.collectPlannedChainRulesLocked(records)
		if err := e.syncRoutingRulesLocked(ctx, cli, plannedChainRules...); err != nil {
			restoreErrs = append(restoreErrs, fmt.Errorf("restore routing rules: %w", err))
		} else {
			rulesSynced = true
		}
	}

	for _, rec := range records {
		// Only restore inbounds belonging to this container type
		if rec.ContainerType != string(contracts.ContainerXray) {
			continue
		}
		// Skip API inbound — already in xray's config, re-adding causes panic
		if rec.Tag == APIInboundTag {
			continue
		}
		dbXrayTags[rec.Tag] = struct{}{}

		inboundType, typeErr := contracts.NormalizeInboundType(rec.InboundType)
		if typeErr != nil {
			log.Error("[Restore] invalid inbound_type, skipping inbound",
				"inbound", rec.Tag, "inbound_type", rec.InboundType, "err", typeErr)
			continue
		}
		inboundGroups, groupErr := contracts.NormalizeGroups(rec.Groups)
		if groupErr != nil {
			// Fail-closed: never downgrade access control by clearing invalid groups.
			log.Error("[Restore] invalid groups, skipping inbound",
				"inbound", rec.Tag, "err", groupErr)
			continue
		}

		var chainRef *contracts.ChainRef
		outboundTag := ""
		chainOutboundURI := rec.ChainOutboundURI
		if inboundType == contracts.InboundTypeChain {
			outboundTag = strings.TrimSpace(rec.OutboundTag)
			if outboundTag != "" {
				chainOutboundURI = ""
			} else if strings.TrimSpace(rec.ChainRefJSON) != "" {
				var refErr error
				chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
				if refErr != nil {
					log.Warn("[Restore] invalid chain_ref_json, ignoring",
						"inbound", rec.Tag, "err", refErr)
				}
			}
		}

		meta := contracts.InboundMeta{
			InboundType:      inboundType,
			Groups:           inboundGroups,
			ChainOutboundURI: chainOutboundURI,
			OutboundTag:      outboundTag,
			Remark:           rec.Remark,
			ChainRef:         chainRef,
		}

		var chainOutboundJSON []byte
		if inboundType == contracts.InboundTypeChain {
			if outboundTag != "" {
				if _, ok := e.getOutboundLocked(outboundTag); !ok {
					log.Error("[Restore] chain inbound references missing outbound, skipping fail-closed",
						"inbound", rec.Tag, "outbound_tag", outboundTag)
					continue
				}
			} else {
				if strings.TrimSpace(rec.ChainOutboundURI) == "" {
					log.Error("[Restore] chain inbound missing chain_outbound_uri and outbound_tag, skipping", "inbound", rec.Tag)
					continue
				}
				_, rendered, chainErr := parseAndRenderXrayChainOutbound(chainOutboundTag(rec.Tag), rec.ChainOutboundURI)
				if chainErr != nil {
					log.Error("[Restore] failed to render chain outbound, skipping",
						"inbound", rec.Tag, "chain_uri", chain.RedactURI(rec.ChainOutboundURI), "err", chainErr)
					continue
				}
				chainOutboundJSON = rendered
			}
		}

		nativeJSON := make([]byte, len(rec.NativeJSON))
		copy(nativeJSON, rec.NativeJSON)

		if inboundType == contracts.InboundTypeChain {
			clamped, clampErr := ensureNativeJSONListenLoopback(nativeJSON)
			if clampErr != nil {
				log.Error("[Restore] failed to clamp chain inbound listen to 127.0.0.1, skipping",
					"inbound", rec.Tag, "err", clampErr)
				continue
			}
			nativeJSON = clamped
		}

		var tempCertFiles []string

		// If the inbound has no TLS settings but cert_source is set (stale/corrupt metadata),
		// skip cert handling and restore with the original native JSON as-is.
		certSource := rec.CertSource
		if certSource != "" && certSource != "none" && certSource != "file" && !nativeJSONHasTLSSettings(nativeJSON) {
			log.Warn("[Restore] cert_source set but inbound has no tlsSettings, restoring as-is",
				"inbound", rec.Tag, "cert_source", certSource)
			certSource = "none"
		}

		// Skip replaying tags already live in running Xray; ensure local memory registration
		// stays synced without disrupting active routing/listeners (D3-1).
		if liveKnown {
			if _, alreadyLive := liveTags[rec.Tag]; alreadyLive {
				e.inboundsMu.RLock()
				_, registered := e.inbounds[rec.Tag]
				e.inboundsMu.RUnlock()
				if !registered {
					if regErr := e.registerNativeInboundLocally(nativeJSON, inboundAddOptions{
						meta:       meta,
						certSource: certSource,
						certDomain: rec.CertDomain,
						persist:    false,
						reconcile:  false,
					}); regErr != nil {
						log.Warn("[Restore] failed to register already-live inbound locally", "inbound", rec.Tag, "err", regErr)
					}
				}
				restoredTags[rec.Tag] = struct{}{}
				continue
			}
		} else if inboundType == contracts.InboundTypeChain && !e.ensureInboundRemovedFailClosed(api, rec.Tag) {
			log.Error("[Restore] live state unknown for chain inbound; refusing to strip routing rule/outbound (fail-closed)",
				"inbound", rec.Tag, "err", listErr)
			restoreErrs = append(restoreErrs, fmt.Errorf("restore chain inbound %s: cannot verify live state (fail-closed): %w", rec.Tag, listErr))
			continue
		}

		switch certSource {
		case "self_signed":
			// Re-generate a fresh self-signed cert (old temp files are gone after restart)
			serverName := extractTLSServerName(nativeJSON)
			if serverName == "" {
				serverName = "localhost"
			}
			certPEM, keyPEM, genErr := GenerateSelfSignedCert(serverName)
			if genErr != nil {
				log.Error("[Restore] failed to generate self-signed cert", "inbound", rec.Tag, "err", genErr)
				continue
			}
			certFile, keyFile, tmpErr := writeCertToTempFiles(certPEM, keyPEM)
			if tmpErr != nil {
				log.Error("[Restore] failed to write cert files", "inbound", rec.Tag, "err", tmpErr)
				continue
			}
			updated, updateErr := updateTLSCertPaths(nativeJSON, certFile, keyFile)
			if updateErr != nil {
				log.Error("[Restore] failed to update cert paths", "inbound", rec.Tag, "err", updateErr)
				_ = os.Remove(certFile)
				_ = os.Remove(keyFile)
				continue
			}
			nativeJSON = updated
			tempCertFiles = []string{certFile, keyFile}

		case "domain":
			if e.certManager == nil {
				log.Warn("[Restore] cert_source=domain but no certManager set, skipping", "inbound", rec.Tag)
				continue
			}
			certRecord := e.certManager.GetCert(rec.CertDomain)
			if certRecord == nil {
				log.Warn("[Restore] no cert found for domain, skipping", "domain", rec.CertDomain, "inbound", rec.Tag)
				continue
			}
			updated, updateErr := updateTLSCertPaths(nativeJSON, certRecord.CertFile, certRecord.KeyFile)
			if updateErr != nil {
				log.Error("[Restore] failed to update cert paths", "inbound", rec.Tag, "err", updateErr)
				continue
			}
			nativeJSON = updated

		case "pem":
			certPEM, keyPEM, pemErr := extractPEMFromNativeJSON(nativeJSON)
			if pemErr != nil {
				log.Error("[Restore] failed to extract PEM from native_json", "inbound", rec.Tag, "err", pemErr)
				continue
			}
			expired, expErr := isCertExpired(certPEM)
			if expErr != nil {
				log.Error("[Restore] failed to check cert expiry", "inbound", rec.Tag, "err", expErr)
				continue
			}
			if expired {
				log.Warn("[Restore] pem cert expired, skipping", "inbound", rec.Tag)
				continue
			}
			certFile, keyFile, tmpErr := writeCertToTempFiles(certPEM, keyPEM)
			if tmpErr != nil {
				log.Error("[Restore] failed to write pem cert files", "inbound", rec.Tag, "err", tmpErr)
				continue
			}
			updated, updateErr := updateTLSCertPaths(nativeJSON, certFile, keyFile)
			if updateErr != nil {
				log.Error("[Restore] failed to update cert paths for pem", "inbound", rec.Tag, "err", updateErr)
				_ = os.Remove(certFile)
				_ = os.Remove(keyFile)
				continue
			}
			nativeJSON = updated
			tempCertFiles = []string{certFile, keyFile}

		default:
			// "none" or "file": use native_json as-is
		}

		outTag := chainOutboundTag(rec.Tag)
		if outboundTag != "" {
			outTag = chain.OutboundKernelTag(outboundTag)
		}
		rTag := chainRuleTag(rec.Tag)
		if inboundType == contracts.InboundTypeChain {
			if hasRules {
				if outboundTag == "" {
					_ = cli.RemoveOutbound(ctx, outTag)
					if err := cli.AddOutbound(ctx, chainOutboundJSON); err != nil {
						safeErr := sanitizeOutboundCLIError(err, rec.ChainOutboundURI)
						log.Error("[Restore] failed to replay chain outbound",
							"inbound", rec.Tag, "chain_uri", chain.RedactURI(rec.ChainOutboundURI), "err", safeErr)
						cleanupTempCertFiles(tempCertFiles)
						restoreErrs = append(restoreErrs, fmt.Errorf("restore chain outbound %s: %w", rec.Tag, safeErr))
						continue
					}
					pendingRule := routing.XrayChainRule{
						RuleTag:     rTag,
						InboundTag:  rec.Tag,
						OutboundTag: outTag,
					}
					if err := e.syncRoutingRulesLocked(ctx, cli, pendingRule); err != nil {
						log.Error("[Restore] failed to pin legacy chain rule", "inbound", rec.Tag, "ruleTag", rTag, "err", err)
						_ = cli.RemoveOutbound(ctx, outTag)
						cleanupTempCertFiles(tempCertFiles)
						restoreErrs = append(restoreErrs, fmt.Errorf("restore chain rule %s: %w", rec.Tag, err))
						continue
					}
				} else if !rulesSynced {
					log.Error("[Restore] routing rule sync failed earlier; skipping bound chain inbound (fail-closed)",
						"inbound", rec.Tag, "outbound_tag", outboundTag)
					cleanupTempCertFiles(tempCertFiles)
					restoreErrs = append(restoreErrs, fmt.Errorf("restore chain inbound %s: routing rules not synced (fail-closed)", rec.Tag))
					continue
				}
			} else {
				_ = cli.RemoveRule(ctx, rTag)
				if outboundTag == "" {
					_ = cli.RemoveOutbound(ctx, outTag)

					if err := cli.AddOutbound(ctx, chainOutboundJSON); err != nil {
						safeErr := sanitizeOutboundCLIError(err, rec.ChainOutboundURI)
						log.Error("[Restore] failed to replay chain outbound",
							"inbound", rec.Tag, "chain_uri", chain.RedactURI(rec.ChainOutboundURI), "err", safeErr)
						cleanupTempCertFiles(tempCertFiles)
						restoreErrs = append(restoreErrs, fmt.Errorf("restore chain outbound %s: %w", rec.Tag, safeErr))
						continue
					}
				}
				if err := cli.AddRule(ctx, rTag, rec.Tag, outTag); err != nil {
					log.Error("[Restore] failed to replay chain rule", "inbound", rec.Tag, "ruleTag", rTag, "err", err)
					if outboundTag == "" {
						_ = cli.RemoveOutbound(ctx, outTag)
					}
					cleanupTempCertFiles(tempCertFiles)
					restoreErrs = append(restoreErrs, fmt.Errorf("restore chain rule %s: %w", rec.Tag, err))
					continue
				}
			}
		}

		addOpts := inboundAddOptions{
			meta:          meta,
			certSource:    certSource,
			certDomain:    rec.CertDomain,
			tempCertFiles: tempCertFiles,
			persist:       false,
			reconcile:     false,
		}
		if inboundType == contracts.InboundTypeDirect && needsSniff {
			if sniffedJSON, injected, sniffErr := injectRouteOnlySniffing(nativeJSON); sniffErr != nil {
				log.Warn("[Restore] failed to inject auto route-only sniffing", "inbound", rec.Tag, "err", sniffErr)
			} else if injected {
				addOpts.runtimeNativeJSON = sniffedJSON
				addOpts.autoSniffInjected = true
			}
		}

		if err := e.addInboundNativeInternal(nativeJSON, addOpts); err != nil {
			log.Error("[Restore] failed to restore inbound", "inbound", rec.Tag, "err", err)
			if inboundType == contracts.InboundTypeChain {
				if e.ensureInboundRemovedFailClosed(api, rec.Tag) {
					_ = cli.RemoveRule(ctx, rTag)
					if outboundTag == "" {
						_ = cli.RemoveOutbound(ctx, outTag)
					}
				} else {
					log.Error("[Restore] live chain inbound could not be removed during rollback; keeping routing rule/outbound intact (fail-closed)",
						"inbound", rec.Tag)
				}
			}
			cleanupTempCertFiles(tempCertFiles)
			restoreErrs = append(restoreErrs, fmt.Errorf("restore inbound %s: %w", rec.Tag, err))
			continue
		}
		restoredTags[rec.Tag] = struct{}{}
	}

	// Sync inbounds from running xray process (catches inbounds defined in config.json
	// that were never registered via FastAddInbound/AddInboundNative) and record all
	// currently live xray inbound tags.
	for _, liveTag := range e.syncInboundsFromXrayLocked() {
		restoredTags[liveTag] = struct{}{}
	}

	if syncRulesAndSniff {
		if err := e.applyAutoSniffLocked(needsSniff, true); err != nil {
			restoreErrs = append(restoreErrs, fmt.Errorf("restore auto-sniff: %w", err))
		}
	}

	// Evict stale e.inbounds entries that failed or skipped restoration (and are not
	// running in xray), releasing their forward rules so users cannot hit dead ports.
	var stale []*XrayInbound
	keptPorts := make(map[uint32]struct{}, len(restoredTags))
	e.inboundsMu.Lock()
	for tag, inb := range e.inbounds {
		if _, ok := restoredTags[tag]; !ok {
			stale = append(stale, inb)
			delete(e.inbounds, tag)
		} else if inb.Port() != 0 {
			keptPorts[inb.Port()] = struct{}{}
		}
	}
	e.inboundsMu.Unlock()

	for _, inb := range stale {
		log.Warn("[Restore] evicting stale inbound not restored after restart/reload", "inbound", inb.Tag())
		inb.removed.Store(true)
		if err := inb.ReleaseAllUserPorts(); err != nil {
			log.Warn("[Restore] failed to release forward rules for stale inbound", "inbound", inb.Tag(), "err", err)
		}
		cleanupTempCertFiles(inb.tempCertFiles)
		// Only release the port claim when the record no longer exists in DB and
		// no surviving inbound uses the port; persisted-but-skipped records retain
		// their port claim so forward rules cannot hijack it before next restore.
		if _, stillPersisted := dbXrayTags[inb.Tag()]; !stillPersisted {
			if _, portUsed := keptPorts[inb.Port()]; !portUsed {
				container.ReleaseInboundPort(e.portClaimer, inb.Port())
			}
		}
	}

	opLocked = false
	e.inboundOpMu.Unlock()

	// Reconcile users after restore to rebuild forward rules
	e.reconcileUsers()

	return errors.Join(restoreErrs...)
}

func cleanupTempCertFiles(files []string) {
	for _, f := range files {
		if f != "" {
			_ = os.Remove(f)
		}
	}
}

func (e *Executor) ensureInboundRemovedFailClosed(api *XrayAPI, tag string) bool {
	hasLiveTag := func(list []*proxyman.InboundHandlerConfig, target string) bool {
		for _, inb := range list {
			if inb.GetTag() == target {
				return true
			}
		}
		return false
	}

	live, err := api.ListInbounds()
	if err == nil && !hasLiveTag(live, tag) {
		return true
	}
	if rmErr := api.RemoveInbound(tag); rmErr != nil {
		log.Warn("[Restore] fail-closed RemoveInbound failed", "inbound", tag, "err", rmErr)
		return false
	}
	liveAfter, errAfter := api.ListInbounds()
	if errAfter != nil {
		log.Warn("[FailClosed] ListInbounds failed after RemoveInbound; cannot confirm removal", "inbound", tag, "err", errAfter)
		return false
	}
	if hasLiveTag(liveAfter, tag) {
		log.Warn("[FailClosed] inbound remained live after RemoveInbound", "inbound", tag)
		return false
	}
	return true
}

// syncInboundsFromXrayLocked queries the running xray process via gRPC to discover
// all inbounds, registers any that are not yet in the in-memory map, and returns
// the tags of all non-API inbounds live in xray. Caller must hold e.inboundOpMu.
func (e *Executor) syncInboundsFromXrayLocked() []string {
	api := NewXrayAPI(e.grpcAPIAddress, e.config.Debug)
	inbounds, err := api.ListInbounds()
	if err != nil {
		log.Warn("[syncInboundsFromXray] failed to list inbounds from xray", "err", err)
		return nil
	}

	var liveTags []string
	for _, inboundCfg := range inbounds {
		tag := inboundCfg.GetTag()
		proxyType := inboundCfg.GetProxySettings().GetType()
		if tag == "" || tag == APIInboundTag || strings.Contains(strings.ToLower(proxyType), "dokodemo") {
			continue
		}
		liveTags = append(liveTags, tag)

		// Skip if already registered
		e.inboundsMu.RLock()
		_, exists := e.inbounds[tag]
		e.inboundsMu.RUnlock()
		if exists {
			continue
		}

		// Decode protobuf InboundHandlerConfig into native-equivalent JSON and register
		// directly into memory/store WITHOUT calling gRPC AddInbound again (D3-11).
		nativeJSON, err := inboundProtoToNativeJSON(inboundCfg)
		if err != nil {
			log.Warn("[syncInboundsFromXray] decode proto inbound failed", "tag", tag, "err", err)
			continue
		}

		opts := inboundAddOptions{
			meta:       contracts.InboundMeta{InboundType: contracts.InboundTypeDirect},
			certSource: "none",
			persist:    true,
			reconcile:  false,
		}
		if e.storeMgr != nil {
			if existingRec, getErr := e.storeMgr.InboundStore().Get(tag); getErr == nil && existingRec != nil {
				if it, normErr := contracts.NormalizeInboundType(existingRec.InboundType); normErr == nil {
					opts.meta.InboundType = it
				}
				opts.meta.Groups = slices.Clone(existingRec.Groups)
				opts.meta.Remark = existingRec.Remark
				if opts.meta.InboundType == contracts.InboundTypeChain {
					if obTag := strings.TrimSpace(existingRec.OutboundTag); obTag != "" {
						opts.meta.OutboundTag = obTag
					} else {
						opts.meta.ChainOutboundURI = existingRec.ChainOutboundURI
						if strings.TrimSpace(existingRec.ChainRefJSON) != "" {
							if chainRef, refErr := unmarshalChainRefJSON(existingRec.ChainRefJSON); refErr == nil {
								opts.meta.ChainRef = chainRef
							}
						}
					}
				}
				if existingRec.CertSource != "" {
					opts.certSource = existingRec.CertSource
				}
				opts.certDomain = existingRec.CertDomain
			}
		}

		if err := e.registerNativeInboundLocally(nativeJSON, opts); err != nil {
			log.Warn("[syncInboundsFromXray] register inbound locally failed", "tag", tag, "err", err)
			continue
		}

		log.Info("[syncInboundsFromXray] registered inbound from xray config", "tag", tag)
	}
	return liveTags
}

func inboundProtoToNativeJSON(inboundCfg *proxyman.InboundHandlerConfig) ([]byte, error) {
	if inboundCfg == nil || inboundCfg.GetTag() == "" {
		return nil, fmt.Errorf("nil or untagged InboundHandlerConfig")
	}

	raw := map[string]interface{}{
		"tag":      inboundCfg.GetTag(),
		"listen":   "0.0.0.0",
		"port":     uint32(0),
		"protocol": "",
	}

	if recvTM := inboundCfg.GetReceiverSettings(); recvTM != nil && len(recvTM.GetValue()) > 0 {
		rc := &proxyman.ReceiverConfig{}
		if err := proto.Unmarshal(recvTM.GetValue(), rc); err == nil {
			if pl := rc.GetPortList(); pl != nil && len(pl.GetRange()) > 0 {
				raw["port"] = pl.GetRange()[0].GetFrom()
			}
			if listen := rc.GetListen(); listen != nil {
				switch addr := listen.Address.(type) {
				case *netpb.IPOrDomain_Ip:
					if len(addr.Ip) > 0 {
						raw["listen"] = net.IP(addr.Ip).String()
					}
				case *netpb.IPOrDomain_Domain:
					if addr.Domain != "" {
						raw["listen"] = addr.Domain
					}
				}
			}
			if sc := rc.GetStreamSettings(); sc != nil {
				netName := strings.ToLower(strings.TrimSpace(sc.GetProtocolName()))
				switch netName {
				case "websocket":
					netName = "ws"
				case "splithttp":
					netName = "xhttp"
				case "":
					netName = "tcp"
				}
				ss := map[string]interface{}{
					"network":  netName,
					"security": "none",
				}
				secType := strings.ToLower(sc.GetSecurityType())
				switch {
				case strings.Contains(secType, "reality"):
					ss["security"] = "reality"
					for _, secMsg := range sc.GetSecuritySettings() {
						rcCfg := &realitypb.Config{}
						if err := proto.Unmarshal(secMsg.GetValue(), rcCfg); err == nil {
							rs := map[string]interface{}{
								"target":      rcCfg.GetDest(),
								"serverNames": rcCfg.GetServerNames(),
							}
							if len(rcCfg.GetPrivateKey()) > 0 {
								rs["privateKey"] = base64.RawURLEncoding.EncodeToString(rcCfg.GetPrivateKey())
							}
							var sids []string
							for _, sid := range rcCfg.GetShortIds() {
								sids = append(sids, hex.EncodeToString(sid))
							}
							if len(sids) == 0 && len(rcCfg.GetShortId()) > 0 {
								sids = []string{hex.EncodeToString(rcCfg.GetShortId())}
							}
							if len(sids) > 0 {
								rs["shortIds"] = sids
							}
							ss["realitySettings"] = rs
							break
						}
					}
				case strings.Contains(secType, "tls"):
					ss["security"] = "tls"
					for _, secMsg := range sc.GetSecuritySettings() {
						tlsCfg := &tlspb.Config{}
						if err := proto.Unmarshal(secMsg.GetValue(), tlsCfg); err == nil {
							ts := map[string]interface{}{}
							if tlsCfg.GetServerName() != "" {
								ts["serverName"] = tlsCfg.GetServerName()
							}
							if len(tlsCfg.GetNextProtocol()) > 0 {
								ts["alpn"] = tlsCfg.GetNextProtocol()
							}
							if tlsCfg.GetMinVersion() != "" {
								ts["minVersion"] = tlsCfg.GetMinVersion()
							}
							if tlsCfg.GetFingerprint() != "" {
								ts["fingerprint"] = tlsCfg.GetFingerprint()
							}
							if len(tlsCfg.GetCertificate()) > 0 {
								c0 := tlsCfg.GetCertificate()[0]
								certEntry := map[string]interface{}{}
								if c0.GetCertificatePath() != "" {
									certEntry["certificateFile"] = c0.GetCertificatePath()
								}
								if c0.GetKeyPath() != "" {
									certEntry["keyFile"] = c0.GetKeyPath()
								}
								if len(certEntry) > 0 {
									ts["certificates"] = []interface{}{certEntry}
								}
							}
							ss["tlsSettings"] = ts
							break
						}
					}
				}

				for _, ts := range sc.GetTransportSettings() {
					if ts == nil || ts.GetSettings() == nil {
						continue
					}
					switch strings.ToLower(ts.GetProtocolName()) {
					case "websocket", "ws":
						wsCfg := &wspb.Config{}
						if err := proto.Unmarshal(ts.GetSettings().GetValue(), wsCfg); err == nil {
							wsMap := map[string]interface{}{"path": wsCfg.GetPath()}
							if len(wsCfg.GetHeader()) > 0 {
								hdrs := make(map[string]interface{}, len(wsCfg.GetHeader()))
								for k, v := range wsCfg.GetHeader() {
									hdrs[k] = v
								}
								wsMap["headers"] = hdrs
							} else if wsCfg.GetHost() != "" {
								wsMap["headers"] = map[string]interface{}{"Host": wsCfg.GetHost()}
							}
							ss["wsSettings"] = wsMap
						}
					case "grpc":
						grpcCfg := &grpcpkg.Config{}
						if err := proto.Unmarshal(ts.GetSettings().GetValue(), grpcCfg); err == nil {
							ss["grpcSettings"] = map[string]interface{}{
								"serviceName": grpcCfg.GetServiceName(),
								"multiMode":   grpcCfg.GetMultiMode(),
							}
						}
					case "httpupgrade":
						huCfg := &hupkg.Config{}
						if err := proto.Unmarshal(ts.GetSettings().GetValue(), huCfg); err == nil {
							ss["httpupgradeSettings"] = map[string]interface{}{
								"path": huCfg.GetPath(),
								"host": huCfg.GetHost(),
							}
						}
					case "splithttp":
						shCfg := &splithttppb.Config{}
						if err := proto.Unmarshal(ts.GetSettings().GetValue(), shCfg); err == nil {
							ss["splithttpSettings"] = map[string]interface{}{
								"path": shCfg.GetPath(),
								"host": shCfg.GetHost(),
								"mode": shCfg.GetMode(),
							}
						}
					}
				}
				raw["streamSettings"] = ss
			}
		}
	}

	if ps := inboundCfg.GetProxySettings(); ps != nil {
		settings := map[string]interface{}{}
		switch ps.GetType() {
		case "xray.proxy.vless.inbound.Config":
			raw["protocol"] = "vless"
			cfg := &vlessinbound.Config{}
			if err := proto.Unmarshal(ps.GetValue(), cfg); err == nil {
				var clients []interface{}
				for _, u := range cfg.GetClients() {
					c := map[string]interface{}{"email": u.GetEmail()}
					if u.GetAccount() != nil {
						acc := &vlessaccount.Account{}
						if err := proto.Unmarshal(u.GetAccount().GetValue(), acc); err == nil {
							c["id"] = acc.GetId()
							if acc.GetFlow() != "" {
								c["flow"] = acc.GetFlow()
							}
						}
					}
					clients = append(clients, c)
				}
				if len(clients) > 0 {
					settings["clients"] = clients
				}
			}
		case "xray.proxy.vmess.inbound.Config":
			raw["protocol"] = "vmess"
			cfg := &vmessinbound.Config{}
			if err := proto.Unmarshal(ps.GetValue(), cfg); err == nil {
				var clients []interface{}
				for _, u := range cfg.GetUser() {
					c := map[string]interface{}{"email": u.GetEmail()}
					if u.GetAccount() != nil {
						acc := &vmesspb.Account{}
						if err := proto.Unmarshal(u.GetAccount().GetValue(), acc); err == nil {
							c["id"] = acc.GetId()
						}
					}
					clients = append(clients, c)
				}
				if len(clients) > 0 {
					settings["clients"] = clients
				}
			}
		case "xray.proxy.trojan.ServerConfig":
			raw["protocol"] = "trojan"
			cfg := &trojanpb.ServerConfig{}
			if err := proto.Unmarshal(ps.GetValue(), cfg); err == nil {
				var clients []interface{}
				for _, u := range cfg.GetUsers() {
					c := map[string]interface{}{"email": u.GetEmail()}
					if u.GetAccount() != nil {
						acc := &trojanpb.Account{}
						if err := proto.Unmarshal(u.GetAccount().GetValue(), acc); err == nil {
							c["password"] = acc.GetPassword()
						}
					}
					clients = append(clients, c)
				}
				if len(clients) > 0 {
					settings["clients"] = clients
				}
			}
		case "xray.proxy.shadowsocks_2022.ServerConfig":
			raw["protocol"] = "shadowsocks"
			cfg := &ss2022pb.ServerConfig{}
			if err := proto.Unmarshal(ps.GetValue(), cfg); err == nil {
				if cfg.GetMethod() != "" {
					settings["method"] = cfg.GetMethod()
				}
				if cfg.GetKey() != "" {
					settings["password"] = cfg.GetKey()
				}
			}
		case "xray.proxy.socks.ServerConfig":
			raw["protocol"] = "socks"
		case "xray.proxy.http.ServerConfig":
			raw["protocol"] = "http"
		default:
			lower := strings.ToLower(ps.GetType())
			switch {
			case strings.Contains(lower, "vless"):
				raw["protocol"] = "vless"
			case strings.Contains(lower, "vmess"):
				raw["protocol"] = "vmess"
			case strings.Contains(lower, "trojan"):
				raw["protocol"] = "trojan"
			case strings.Contains(lower, "shadowsocks"):
				raw["protocol"] = "shadowsocks"
			case strings.Contains(lower, "socks"):
				raw["protocol"] = "socks"
			case strings.Contains(lower, "http"):
				raw["protocol"] = "http"
			}
		}
		if len(settings) > 0 {
			raw["settings"] = settings
		}
	}

	return json.Marshal(raw)
}

func ensureNativeJSONListenLoopback(nativeJSON []byte) ([]byte, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return nil, err
	}
	if listen, _ := raw["listen"].(string); strings.TrimSpace(listen) == "127.0.0.1" {
		return nativeJSON, nil
	}
	raw["listen"] = "127.0.0.1"
	return json.MarshalIndent(raw, "", "  ")
}

// nativeJSONHasTLSSettings returns true if the native xray inbound JSON contains
// streamSettings.tlsSettings (regardless of whether serverName is set).
// Used to guard cert-handling in Restore for inbounds that have stale cert_source metadata.
func nativeJSONHasTLSSettings(nativeJSON []byte) bool {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return false
	}
	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return false
	}
	_, hasTLS := ss["tlsSettings"]
	return hasTLS
}

// extractTLSServerName parses streamSettings.tlsSettings.serverName from native xray inbound JSON.
// Returns "" if not found or on parse error.
func extractTLSServerName(nativeJSON []byte) string {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return ""
	}
	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return ""
	}
	tls, ok := ss["tlsSettings"].(map[string]interface{})
	if !ok {
		return ""
	}
	sn, _ := tls["serverName"].(string)
	return sn
}

// extractPEMFromNativeJSON extracts certificate and key PEM strings from xray native inbound JSON.
// Supports inline string arrays (certificate/key), plain PEM strings, and certificateFile/keyFile paths.
func extractPEMFromNativeJSON(nativeJSON []byte) (certPEM, keyPEM string, err error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return "", "", fmt.Errorf("extractPEMFromNativeJSON: unmarshal: %w", err)
	}

	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("extractPEMFromNativeJSON: streamSettings not found")
	}
	tls, ok := ss["tlsSettings"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("extractPEMFromNativeJSON: tlsSettings not found")
	}
	certs, _ := tls["certificates"].([]interface{})
	if len(certs) == 0 {
		return "", "", fmt.Errorf("extractPEMFromNativeJSON: certificates empty")
	}
	cert0, ok := certs[0].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("extractPEMFromNativeJSON: certificates[0] invalid")
	}

	readField := func(inlineField, fileField string) (string, error) {
		switch val := cert0[inlineField].(type) {
		case string:
			if strings.TrimSpace(val) != "" {
				return val, nil
			}
		case []string:
			if len(val) > 0 {
				return strings.Join(val, "\n"), nil
			}
		case []interface{}:
			if len(val) > 0 {
				lines := make([]string, 0, len(val))
				for _, v := range val {
					s, ok := v.(string)
					if !ok {
						return "", fmt.Errorf("extractPEMFromNativeJSON: %s contains non-string element", inlineField)
					}
					lines = append(lines, s)
				}
				return strings.Join(lines, "\n"), nil
			}
		}
		if path, ok := cert0[fileField].(string); ok && path != "" {
			data, readErr := os.ReadFile(path)
			if readErr == nil && len(data) > 0 {
				return string(data), nil
			}
		}
		return "", fmt.Errorf("extractPEMFromNativeJSON: %s not found or empty", inlineField)
	}

	certPEM, err = readField("certificate", "certificateFile")
	if err != nil {
		return "", "", err
	}
	keyPEM, err = readField("key", "keyFile")
	if err != nil {
		return "", "", err
	}
	return certPEM, keyPEM, nil
}

// embedPEMIntoNativeJSON persists inline PEM certificate/key line arrays into
// streamSettings.tlsSettings.certificates[0] and clears temporary file paths.
func embedPEMIntoNativeJSON(nativeJSON []byte, certPEM, keyPEM string) ([]byte, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return nil, fmt.Errorf("embedPEMIntoNativeJSON: unmarshal: %w", err)
	}
	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("embedPEMIntoNativeJSON: streamSettings not found")
	}
	tls, ok := ss["tlsSettings"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("embedPEMIntoNativeJSON: tlsSettings not found")
	}
	certEntry := map[string]interface{}{
		"certificate": strings.Split(strings.TrimRight(certPEM, "\r\n"), "\n"),
		"key":         strings.Split(strings.TrimRight(keyPEM, "\r\n"), "\n"),
	}
	if certs, _ := tls["certificates"].([]interface{}); len(certs) > 0 {
		if existing, ok := certs[0].(map[string]interface{}); ok {
			if ocsp, exists := existing["ocspStapling"]; exists {
				certEntry["ocspStapling"] = ocsp
			}
			certs[0] = certEntry
		} else {
			tls["certificates"] = []interface{}{certEntry}
		}
	} else {
		tls["certificates"] = []interface{}{certEntry}
	}
	return json.MarshalIndent(raw, "", "  ")
}

// isCertExpired parses a PEM-encoded certificate and returns true if it has expired.
func isCertExpired(certPEM string) (bool, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return false, fmt.Errorf("isCertExpired: failed to decode PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false, fmt.Errorf("isCertExpired: parse certificate: %w", err)
	}
	return time.Now().After(cert.NotAfter), nil
}

// updateTLSCertPaths updates certificateFile and keyFile in streamSettings.tlsSettings.certificates[0]
// of the native xray inbound JSON and returns the updated (pretty-printed) JSON.
func updateTLSCertPaths(nativeJSON []byte, certFile, keyFile string) ([]byte, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return nil, fmt.Errorf("updateTLSCertPaths: unmarshal: %w", err)
	}

	ss, ok := raw["streamSettings"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("updateTLSCertPaths: streamSettings not found")
	}
	tls, ok := ss["tlsSettings"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("updateTLSCertPaths: tlsSettings not found")
	}

	certs, _ := tls["certificates"].([]interface{})
	if len(certs) == 0 {
		// Create a new certificate entry
		tls["certificates"] = []interface{}{
			map[string]interface{}{
				"certificateFile": certFile,
				"keyFile":         keyFile,
			},
		}
	} else {
		// Update the first certificate entry
		cert0, ok := certs[0].(map[string]interface{})
		if !ok {
			cert0 = make(map[string]interface{})
			certs[0] = cert0
		}
		cert0["certificateFile"] = certFile
		cert0["keyFile"] = keyFile
		delete(cert0, "certificate")
		delete(cert0, "key")
	}

	return json.MarshalIndent(raw, "", "  ")
}

// Verify interface compliance.
var _ container.Container = (*Executor)(nil)
var _ container.RuntimeAPI = (*Executor)(nil)
var _ container.ChainCapable = (*Executor)(nil)
var _ container.InboundGroupUpdater = (*Executor)(nil)
var _ container.InboundMetaProvider = (*Executor)(nil)
var _ inbound.Inbound = (*XrayInbound)(nil)
var _ inbound.TransportSecurityProvider = (*XrayInbound)(nil)

// init registers the xray container to the global registry.
// This allows users to get xray containers via container.GetContainer(contracts.ContainerXray).
func init() {
	// Register a factory function that creates xray executors
	// Users can use container.NewContainer(contracts.ContainerXray) to create new instances
	// Or use container.GetContainer(contracts.ContainerXray) to get the singleton
	container.RegisterContainerFunc(contracts.ContainerXray, func() container.Container {
		// Create a default executor - caller should call Init with proper config
		executor, err := NewExecutor(ExecutorConfig{
			BinaryPath:     "/usr/local/bin/xray",
			ConfigFilePath: "/tmp/xray-default.json",
			ContainerType:  contracts.ContainerXray,
			GRPCAPIAddress: "127.0.0.1:62789",
		})
		if err != nil {
			// This should not happen in normal usage as we provide valid defaults
			panic(fmt.Sprintf("failed to create default xray executor: %v", err))
		}
		return executor
	})
}

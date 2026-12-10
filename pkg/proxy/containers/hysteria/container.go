package hysteria

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/tools/process"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
)

const defaultInboundTag = "hysteria-default"

// CertReader provides certificate file path lookup.
type CertReader interface {
	GetCertFiles(domain string) (certFile, keyFile string, ok bool)
}

// HysteriaContainer implements the Container interface for hysteria2.
type HysteriaContainer struct {
	*container.BaseContainer
	cfg      HysteriaConfig
	httpPort int // v2raymg HTTP server port, used for auth callback
	inbound  *HysteriaInbound
	runner   *process.Runner
	userMgr  *usermanager.UserManager
	// userEventCh is created once in NewHysteriaContainer and never closed
	// or reassigned afterwards (immutable after construction), so all
	// goroutines may read the field without locking and sends can never
	// panic on a closed channel. Draining is done by the per-generation
	// user event handler goroutine; while the container is stopped, events
	// accumulate in the buffer (oldest beyond capacity are dropped by
	// forwardUserEvents) and are consumed again after the next Start.
	userEventCh   chan usermanager.UserEvent
	userMgrSubCh  <-chan usermanager.UserEvent
	forwardStopCh chan struct{}
	forwardWg     sync.WaitGroup
	closeOnce     sync.Once
	storeMgr      *store.StoreManager
	certReader    CertReader
	certMgr       certIssuer // triggers cert issuance if not found
	// mu guards addedUsers, inboundEnabled, groups, and remark against
	// concurrent access between the user-event handler goroutine, reconcile loop,
	// and runtime metadata/group updates. Held only around map/field reads/writes —
	// never while calling userMgr or store methods.
	mu sync.Mutex
	// addedUsers tracks users for whom a forward UDP rule has been allocated.
	addedUsers map[string]struct{}
	// inboundEnabled controls whether per-user forward rules are active.
	// FastAddInbound sets it true; RemoveInboundConfig sets it false.
	inboundEnabled bool
	// groups restricts user visibility on the default inbound (overrides node groups when non-empty).
	groups []string
	// remark is an optional human-readable suffix for subscription node names.
	remark string
	// persistMu serializes inbound state + store mutations (FastAddInbound,
	// RemoveInboundConfig, SetInboundGroups, startup restore/save).
	persistMu sync.Mutex
	// reconcileMu serializes reconcileUsers sweeps so concurrent group updates
	// converge deterministically to the latest groups.
	reconcileMu     sync.Mutex
	reconcileStopCh chan struct{}
	reconcileWg     sync.WaitGroup
	// lifecycleMu guards swaps of the session field (run/stop hooks only).
	// It is never held while cancelling or waiting on a session.
	lifecycleMu sync.Mutex
	// session is the current Start/Stop generation; nil while stopped.
	session *lifecycleSession
	// procMu serializes startProcess/stopProcess across generations so an
	// interleaved Start/Stop can never leak an untracked process.
	procMu             sync.Mutex
	startFailed        atomic.Bool
	startFailedCleaned atomic.Bool
	scratchMu          sync.Mutex
	scratchDir         string
}

var (
	_ container.Container           = (*HysteriaContainer)(nil)
	_ container.ChainCapable        = (*HysteriaContainer)(nil)
	_ container.InboundGroupUpdater = (*HysteriaContainer)(nil)
	_ container.InboundMetaProvider = (*HysteriaContainer)(nil)
)

// lifecycleSession bundles the stop signal and goroutine tracking for one
// Start/Stop generation. The run hook installs a fresh session; the stop hook
// cancels it and waits for all session goroutines (cert wait, user event
// handler) to exit before killing the process. Goroutines capture ctx by
// value and never read hc.session, so generation swaps cannot race with them.
type lifecycleSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// hysteriaHooks implements container.Hooks for HysteriaContainer.
type hysteriaHooks struct {
	c *HysteriaContainer
}

func (h *hysteriaHooks) GetRunFunc() (func() error, func() error) {
	run := func() error {
		// Restore persisted inbound config before starting
		h.c.persistMu.Lock()
		if err := h.c.restoreInboundConfig(); err != nil {
			slog.Error("hysteria: restore inbound config failed; keeping inbound disabled (fail-closed)", "err", err)
		} else if err := h.c.saveInboundConfig(); err != nil {
			slog.Warn("hysteria: save inbound config failed", "err", err)
		}
		h.c.persistMu.Unlock()

		// Install a fresh lifecycle session for this generation. A stale
		// session can survive an interleaved Start/Stop (BaseContainer
		// allows Stopping→Starting); cancel it so its goroutines
		// self-terminate — they hold ctx by value, no waiting needed.
		s := &lifecycleSession{}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		h.c.lifecycleMu.Lock()
		if old := h.c.session; old != nil {
			old.cancel()
		}
		h.c.session = s
		h.c.lifecycleMu.Unlock()

		h.c.startFailed.Store(false)
		h.c.startFailedCleaned.Store(false)

		// Start user event handler and periodic reconcile loop
		h.c.startUserEventHandler(s)
		h.c.startReconcileLoop()

		// Wait for the certificate and start the process in background
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			h.c.waitForCertAndStart(s)
		}()

		// NOTE: if this hook ever gains an error return path, it must
		// s.cancel() and s.wg.Wait() before returning that error.
		return nil
	}
	stop := func() error {
		// Stop reconcile loop first
		h.c.stopReconcileLoop()
		// Cancel this generation and wait for its goroutines to fully
		// exit BEFORE killing the process: once wg.Wait returns, no
		// session goroutine can call startProcess anymore, so the
		// stopProcess below cannot leave an orphan behind.
		h.c.lifecycleMu.Lock()
		s := h.c.session
		h.c.session = nil
		h.c.lifecycleMu.Unlock()
		if s != nil {
			s.cancel()
			s.wg.Wait()
		}
		// Stop the hysteria process
		return h.c.stopProcess()
	}
	return run, stop
}

// HysteriaOption configures optional dependencies for HysteriaContainer.
type HysteriaOption func(*HysteriaContainer)

// WithStoreMgr sets the store manager for inbound persistence.
func WithStoreMgr(sm *store.StoreManager) HysteriaOption {
	return func(hc *HysteriaContainer) {
		hc.storeMgr = sm
	}
}

// WithUserManager sets the user manager for user event handling.
func WithUserManager(um *usermanager.UserManager) HysteriaOption {
	return func(hc *HysteriaContainer) {
		hc.userMgr = um
	}
}

// WithCertReader sets the certificate reader for TLS.
func WithCertReader(cr CertReader) HysteriaOption {
	return func(hc *HysteriaContainer) {
		hc.certReader = cr
	}
}

// WithCertManager sets the certificate manager for TLS cert lookup and issuance.
func WithCertManager(ce certIssuer) HysteriaOption {
	return func(hc *HysteriaContainer) {
		hc.certMgr = ce
	}
}

// WithHTTPPort sets the v2raymg HTTP server port for auth callbacks.
func WithHTTPPort(port int) HysteriaOption {
	return func(hc *HysteriaContainer) {
		hc.httpPort = port
	}
}

var (
	downloadHysteriaBinary     = downloadHysteria
	startHysteriaAfterUpdate   = func(hc *HysteriaContainer) error { return hc.Start() }
	waitHysteriaAfterUpdate    = waitHysteriaReady
	hysteriaUpdateReadyTimeout = 10 * time.Second
	certPollInterval           = 30 * time.Second
)

// NewHysteriaContainer creates a new HysteriaContainer from the given config.
func NewHysteriaContainer(cfg HysteriaConfig, opts ...HysteriaOption) (*HysteriaContainer, error) {
	hc := &HysteriaContainer{
		cfg:            cfg,
		addedUsers:     make(map[string]struct{}),
		inboundEnabled: true,
	}
	for _, opt := range opts {
		opt(hc)
	}
	if hc.cfg.Domain == "" && hc.cfg.Host != "" {
		hc.cfg.Domain = hc.cfg.Host
	}
	hc.BaseContainer = container.NewBaseContainer(contracts.ContainerHysteria, &hysteriaHooks{c: hc})

	// The port is fixed by container config (never drawn), so this container
	// does not claim it itself. It is claimed by the startup pre-claim pass in
	// cmd/server.go, together with every persisted inbound port, BEFORE any
	// container is constructed or started — that ordering is what stops an
	// earlier container's user forward ports from taking it. Claiming again
	// here would collide with our own earlier claim and be indistinguishable
	// from a real conflict.
	hc.inbound = hc.buildInboundLocked()

	// Subscribe to user events via pub/sub channel
	if hc.userMgr != nil {
		hc.userEventCh = make(chan usermanager.UserEvent, 100)
		hc.forwardStopCh = make(chan struct{})
		sub := hc.userMgr.Subscribe()
		hc.userMgrSubCh = sub
		hc.forwardWg.Add(1)
		go hc.forwardUserEvents(sub)
	}

	return hc, nil
}

// Close tears down the user-event subscription and the forwardUserEvents
// goroutine started at construction. Safe to call multiple times and
// concurrently, and safe when UserManager is nil.
func (hc *HysteriaContainer) Close() {
	hc.closeOnce.Do(func() {
		hc.mu.Lock()
		stopCh := hc.forwardStopCh
		sub := hc.userMgrSubCh
		hc.userMgrSubCh = nil
		hc.mu.Unlock()

		if stopCh != nil {
			close(stopCh)
		}
		if hc.userMgr != nil && sub != nil {
			hc.userMgr.Unsubscribe(sub)
		}
		hc.forwardWg.Wait()

		hc.scratchMu.Lock()
		scratchDir := hc.scratchDir
		hc.scratchDir = ""
		hc.scratchMu.Unlock()
		if scratchDir != "" {
			_ = os.RemoveAll(scratchDir)
		}
	})
}

// CertScratchDir returns an exclusive temporary directory for per-call
// certificate scratch files so FastAddInbound cleanup never touches shared
// /tmp files or sibling container certs.
func (hc *HysteriaContainer) CertScratchDir() string {
	hc.scratchMu.Lock()
	defer hc.scratchMu.Unlock()
	if hc.scratchDir == "" {
		dir, err := os.MkdirTemp("", "v2raymg-hy-scratch-*")
		if err != nil {
			return ""
		}
		hc.scratchDir = dir
	}
	return hc.scratchDir
}

// processUp reports whether the hysteria subprocess is actually running right
// now — started and not yet exited. This is distinct from BaseContainer's
// state, which flips to Running the instant the run hook returns, before
// waitForCertAndStart has launched the process (the cert wait runs in the
// background) and regardless of whether cert issuance or startProcess later
// fails. runner is set only on a successful startProcess and its IsRunning()
// reflects the process reaper, so a crash after start also reads as not-up.
func (hc *HysteriaContainer) processUp() bool {
	hc.procMu.Lock()
	defer hc.procMu.Unlock()
	return hc.runner != nil && hc.runner.IsRunning()
}

// IsRunning reports the real process state rather than merely that Start()
// returned. BaseContainer.IsRunning() alone would report Running throughout the
// (potentially minutes-long) certificate wait and even after a failed start, so
// health checks and failover would be misled. Both locks are taken and released
// in sequence, never held together, so there is no ordering hazard with
// startProcess/stopProcess.
func (hc *HysteriaContainer) IsRunning() bool {
	return hc.BaseContainer.IsRunning() && hc.processUp()
}

func (hc *HysteriaContainer) runnerState() (up bool, exited bool) {
	hc.procMu.Lock()
	defer hc.procMu.Unlock()
	if hc.runner == nil {
		return false, false
	}
	if hc.runner.IsRunning() {
		return true, false
	}
	return false, true
}

// State downgrades a BaseContainer "Running" to "Starting" while the process is
// not actually up yet (certificate wait, or a start that has not — or will not —
// succeed), so status reporting reflects the truth. Stopped/Stopping/Starting
// pass through unchanged; the load-bearing signal for callers is that
// IsRunning() is false and State() is not Running until the process is live.
func (hc *HysteriaContainer) State() container.ContainerState {
	if st := hc.BaseContainer.State(); st != container.ContainerStateRunning {
		return st
	}
	up, exited := hc.runnerState()
	if up {
		return container.ContainerStateRunning
	}
	if hc.startFailedCleaned.Load() || exited {
		return container.ContainerStateStopped
	}
	return container.ContainerStateStarting
}

// markTerminalStartFailed records a terminal startup failure (unless the owning
// lifecycle session was already cancelled) and tears down any active per-user
// UDP forward rules so no forwarding ports remain open for a failed listener.
func (hc *HysteriaContainer) markTerminalStartFailed(ctx context.Context) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	hc.mu.Lock()
	hc.startFailed.Store(true)
	hc.mu.Unlock()
	hc.releaseAllForwardRules()
	hc.startFailedCleaned.Store(true)
}

// waitForCertAndStart polls for certificate availability.
// If the certificate does not exist, triggers issuance via certMgr.Issue() in a
// background goroutine, then continues polling until the cert is ready.
// If cert_file and key_file are set in config (direct path), skip polling and start immediately.
//
// ctx is the owning lifecycle session's context: the goroutine exits promptly
// once cancelled, and re-checks ctx before every startProcess call so a
// concurrent Stop cannot be raced into leaving an orphan process behind
// (the stop hook additionally waits for this goroutine before stopProcess).
func (hc *HysteriaContainer) waitForCertAndStart(s *lifecycleSession) {
	ctx := s.ctx
	// Direct cert path configured — no polling needed, start immediately
	if hc.cfg.CertFile != "" && hc.cfg.KeyFile != "" {
		slog.Info("hysteria: using direct cert path, starting process",
			"cert", hc.cfg.CertFile, "key", hc.cfg.KeyFile)
		if ctx.Err() != nil {
			return
		}
		if err := hc.startProcess(ctx); err != nil {
			slog.Error("hysteria: start process failed", "err", err)
			hc.markTerminalStartFailed(ctx)
		}
		return
	}

	if hc.certReader == nil && hc.certMgr == nil {
		slog.Error("hysteria: no certificate source: certReader/certMgr not configured and cert_file/key_file not set")
		hc.markTerminalStartFailed(ctx)
		return
	}

	hasCert := func() bool {
		if hc.certReader != nil {
			_, _, ok := hc.certReader.GetCertFiles(hc.cfg.Domain)
			return ok
		}
		if hc.certMgr != nil {
			_, _, ok := hc.certMgr.GetCertFiles(hc.cfg.Domain)
			return ok
		}
		return false
	}

	// Try immediately first
	if hasCert() {
		if ctx.Err() != nil {
			return
		}
		if err := hc.startProcess(ctx); err != nil {
			slog.Error("hysteria: start process failed", "err", err)
			hc.markTerminalStartFailed(ctx)
		}
		return
	}

	// Cert not found — trigger issuance in background (only if certMgr available)
	slog.Info("hysteria: certificate not found, triggering issuance", "domain", hc.cfg.Domain)
	if hc.certMgr != nil {
		s.wg.Add(1)
		go func(issueCtx context.Context) {
			defer s.wg.Done()
			if _, err := hc.certMgr.Issue(issueCtx, []string{hc.cfg.Domain}); err != nil {
				slog.Warn("hysteria: certificate issuance failed", "domain", hc.cfg.Domain, "err", err)
			} else {
				slog.Info("hysteria: certificate issuance completed", "domain", hc.cfg.Domain)
			}
		}(ctx)
	} else {
		slog.Warn("hysteria: certMgr not available, cannot trigger issuance; waiting for cert to appear", "domain", hc.cfg.Domain)
	}

	slog.Info("hysteria: waiting for certificate", "domain", hc.cfg.Domain, "interval", certPollInterval.String())

	ticker := time.NewTicker(certPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if hasCert() {
				if ctx.Err() != nil {
					return
				}
				slog.Info("hysteria: certificate ready, starting process", "domain", hc.cfg.Domain)
				if err := hc.startProcess(ctx); err != nil {
					slog.Error("hysteria: start process failed", "err", err)
					hc.markTerminalStartFailed(ctx)
				}
				return
			}
			slog.Info("hysteria: still waiting for certificate", "domain", hc.cfg.Domain)
		}
	}
}

// buildInboundLocked creates a HysteriaInbound reflecting the current container
// config, httpPort, and inbound access metadata. Caller must hold hc.mu (or
// be in single-threaded construction).
func (hc *HysteriaContainer) buildInboundLocked() *HysteriaInbound {
	return NewHysteriaInboundFromConfig(
		hc.cfg,
		hc.httpPort,
		WithInboundEnabled(hc.inboundEnabled),
		WithInboundGroups(hc.groups),
		WithInboundRemark(hc.remark),
	)
}

// Init initializes the container with the given configuration.
func (hc *HysteriaContainer) Init(config any) error {
	cfg, ok := config.(*HysteriaConfig)
	if !ok || cfg == nil {
		return fmt.Errorf("hysteria: invalid config type, expected *HysteriaConfig")
	}
	c := *cfg
	if c.Domain == "" && c.Host != "" {
		c.Domain = c.Host
	}

	hc.mu.Lock()
	hc.cfg = c
	hc.inbound = hc.buildInboundLocked()
	hc.mu.Unlock()

	return nil
}

// Reload is a no-op for hysteria.
func (hc *HysteriaContainer) Reload() error {
	return nil
}

// Version returns the configured version string.
func (hc *HysteriaContainer) Version() string {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.cfg.Version
}

// ConfigFile returns the config file path.
func (hc *HysteriaContainer) ConfigFile() string {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.cfg.ConfigFilePath
}

func waitHysteriaReady(ctx context.Context, hc *HysteriaContainer) error {
	timeout := hysteriaUpdateReadyTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hc.mu.Lock()
	statsPort := hc.cfg.TrafficStatsPort
	statsSecret := hc.cfg.TrafficStatsSecret
	hc.mu.Unlock()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	confirmedAlive := false

	for {
		if hc.startFailedCleaned.Load() {
			return fmt.Errorf("hysteria: process startup failed")
		}
		up, exited := hc.runnerState()
		if exited {
			return fmt.Errorf("hysteria: process exited before becoming ready")
		}
		if up {
			if statsPort <= 0 {
				if confirmedAlive {
					return nil
				}
				confirmedAlive = true
			} else {
				req, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
					fmt.Sprintf("http://127.0.0.1:%d/traffic", statsPort), nil)
				if err == nil {
					if statsSecret != "" {
						req.Header.Set("Authorization", statsSecret)
					}
					resp, err := client.Do(req)
					if err == nil {
						resp.Body.Close()
						if resp.StatusCode == http.StatusOK {
							return nil
						}
					}
				}
			}
		}

		select {
		case <-probeCtx.Done():
			return fmt.Errorf("hysteria: readiness wait timed out: %w", probeCtx.Err())
		case <-ticker.C:
		}
	}
}

// Update downloads a new version, restarts the process, waits for readiness, and returns the result.
// Supports atomic swap with rollback and old-process restart on failure.
func (hc *HysteriaContainer) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	hc.mu.Lock()
	fromVersion := hc.cfg.Version
	binaryPath := hc.cfg.BinaryPath
	hc.mu.Unlock()

	targetVersion := req.TargetTag
	if targetVersion == "" {
		targetVersion = fromVersion
	}

	if req.DryRun {
		return &container.UpdateResult{
			FromVersion: fromVersion,
			ToVersion:   targetVersion,
		}, nil
	}

	// Download new version to a temp path
	tmpBinary := binaryPath + ".new"
	defer os.Remove(tmpBinary)
	if err := downloadHysteriaBinary(ctx, targetVersion, tmpBinary); err != nil {
		return nil, fmt.Errorf("hysteria: download update: %w", err)
	}

	shouldRestart := req.RestartPolicy != container.RestartPolicyNever
	if shouldRestart {
		// Stop current process
		if err := hc.Stop(); err != nil {
			return nil, fmt.Errorf("hysteria: stop for update: %w", err)
		}
	}

	// Backup current binary for rollback
	backupPath := binaryPath + ".bak"
	hasBackup := false
	if _, err := os.Stat(binaryPath); err == nil {
		if err := os.Rename(binaryPath, backupPath); err != nil {
			if shouldRestart {
				_ = hc.Start()
			}
			return nil, fmt.Errorf("hysteria: backup binary for rollback: %w", err)
		}
		hasBackup = true
	}

	// Atomic swap: move new binary into place
	if err := os.Rename(tmpBinary, binaryPath); err != nil {
		if hasBackup {
			_ = os.Rename(backupPath, binaryPath)
		}
		if shouldRestart {
			_ = hc.Start()
		}
		return nil, fmt.Errorf("hysteria: replace binary: %w", err)
	}

	hc.mu.Lock()
	prevVersion := hc.cfg.Version
	prevExplicitVersion := hc.cfg.explicitVersion
	prevInboundVersion := ""
	if hc.inbound != nil {
		prevInboundVersion = hc.inbound.Version()
		hc.inbound.SetVersion(targetVersion)
	}
	hc.cfg.Version = targetVersion
	hc.cfg.explicitVersion = true
	hc.mu.Unlock()

	hc.persistMu.Lock()
	if err := hc.saveInboundConfig(); err != nil {
		slog.Warn("hysteria: save inbound config after version update failed", "err", err)
	}
	hc.persistMu.Unlock()

	if !shouldRestart {
		if hasBackup {
			os.Remove(backupPath)
		}
		return &container.UpdateResult{
			FromVersion: fromVersion,
			ToVersion:   targetVersion,
			Restarted:   false,
		}, nil
	}

	rollbackAndRestartOld := func() {
		_ = hc.Stop()
		hc.mu.Lock()
		hc.cfg.Version = prevVersion
		hc.cfg.explicitVersion = prevExplicitVersion
		if hc.inbound != nil {
			hc.inbound.SetVersion(prevInboundVersion)
		}
		hc.mu.Unlock()
		hc.persistMu.Lock()
		if err := hc.saveInboundConfig(); err != nil {
			slog.Warn("hysteria: save inbound config during rollback failed", "err", err)
		}
		hc.persistMu.Unlock()
		if hasBackup {
			_ = os.Rename(backupPath, binaryPath)
		}
		_ = hc.Start()
	}

	// Start new process and synchronously verify readiness before removing backup.
	if err := startHysteriaAfterUpdate(hc); err != nil {
		rollbackAndRestartOld()
		return nil, fmt.Errorf("hysteria: start after update: %w", err)
	}
	if err := waitHysteriaAfterUpdate(ctx, hc); err != nil {
		rollbackAndRestartOld()
		return nil, fmt.Errorf("hysteria: new binary failed readiness check: %w", err)
	}

	if hasBackup {
		os.Remove(backupPath)
	}

	return &container.UpdateResult{
		FromVersion: fromVersion,
		ToVersion:   targetVersion,
		Restarted:   true,
	}, nil
}

// SupportsChainOutbound reports whether HysteriaContainer supports per-inbound chained outbounds.
// Mode A single-process containers do not support chained outbounds.
func (hc *HysteriaContainer) SupportsChainOutbound() bool {
	return false
}

// ValidateChainURI rejects chained outbound URIs because Mode A hysteria does
// not support per-inbound chained outbounds.
func (hc *HysteriaContainer) ValidateChainURI(rawURI string) error {
	return fmt.Errorf("hysteria: Mode A container does not support chained outbounds; use mihomo container if Hysteria2 chained inbound is needed")
}

// RemoveInboundConfig disables the default inbound: tears down all per-user
// forward rules and persists the disabled state. The hysteria process keeps running.
func (hc *HysteriaContainer) RemoveInboundConfig(tag string) error {
	if tag != defaultInboundTag {
		return fmt.Errorf("hysteria: inbound %q not found", tag)
	}
	hc.persistMu.Lock()
	defer hc.persistMu.Unlock()

	hc.mu.Lock()
	hc.inboundEnabled = false
	if hc.inbound != nil {
		hc.inbound.SetEnabled(false)
	}
	hc.mu.Unlock()
	hc.releaseAllForwardRules()
	if err := hc.saveInboundConfig(); err != nil {
		slog.Warn("hysteria: save inbound config on disable failed", "err", err)
	}
	return nil
}

// releaseAllForwardRules tears down all per-user UDP forward rules and clears addedUsers.
func (hc *HysteriaContainer) releaseAllForwardRules() {
	if hc.userMgr == nil {
		hc.mu.Lock()
		hc.addedUsers = make(map[string]struct{})
		hc.mu.Unlock()
		return
	}
	hc.reconcileMu.Lock()
	defer hc.reconcileMu.Unlock()

	hc.mu.Lock()
	targetPort := uint32(hc.cfg.Port)
	users := make([]string, 0, len(hc.addedUsers))
	for u := range hc.addedUsers {
		users = append(users, u)
	}
	hc.addedUsers = make(map[string]struct{})
	hc.mu.Unlock()

	for _, username := range users {
		port, ok := hc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
		if !ok {
			continue
		}
		if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: username,
			BindPort: port,
		}); err != nil {
			slog.Error("hysteria: release port on disable failed", "user", username, "err", err)
		}
	}
	hc.mu.Lock()
	hc.addedUsers = make(map[string]struct{})
	hc.mu.Unlock()
}

// GetInboundConfig returns the default inbound if the tag matches and the inbound is enabled.
func (hc *HysteriaContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	if tag != defaultInboundTag {
		return nil, fmt.Errorf("hysteria: inbound %q not found", tag)
	}
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	inb := hc.inbound
	hc.mu.Unlock()
	if !enabled || inb == nil {
		return nil, fmt.Errorf("hysteria: inbound %q is disabled", tag)
	}
	return inb, nil
}

// ListInboundConfigs returns the single default inbound, or empty if disabled.
func (hc *HysteriaContainer) ListInboundConfigs() []inbound.Inbound {
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	inb := hc.inbound
	hc.mu.Unlock()
	if !enabled || inb == nil {
		return nil
	}
	return []inbound.Inbound{inb}
}

// GetInboundMeta returns chain and visibility metadata for the default inbound
// when tag matches and the inbound is enabled.
func (hc *HysteriaContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	if tag != defaultInboundTag {
		return contracts.InboundMeta{}, false
	}
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	groups := cloneStringSlice(hc.groups)
	remark := hc.remark
	hc.mu.Unlock()
	if !enabled {
		return contracts.InboundMeta{}, false
	}
	return contracts.InboundMeta{
		InboundType: contracts.InboundTypeDirect,
		Groups:      groups,
		Remark:      remark,
	}, true
}

// SetInboundGroups updates the default inbound's visibility groups at runtime
// without restarting the hysteria process, persists the change (rolling back on
// store error), and immediately reconciles user forward rules.
func (hc *HysteriaContainer) SetInboundGroups(tag string, groups []string) error {
	if tag != defaultInboundTag {
		return fmt.Errorf("hysteria: inbound %q not found", tag)
	}
	normalized, err := contracts.NormalizeGroups(groups)
	if err != nil {
		return err
	}

	hc.persistMu.Lock()
	hc.mu.Lock()
	if !hc.inboundEnabled {
		hc.mu.Unlock()
		hc.persistMu.Unlock()
		return fmt.Errorf("hysteria: inbound %q is disabled", tag)
	}
	prevGroups := cloneStringSlice(hc.groups)
	hc.groups = cloneStringSlice(normalized)
	if hc.inbound != nil {
		hc.inbound.SetGroups(normalized)
	}
	hc.mu.Unlock()

	if err := hc.saveInboundConfig(); err != nil {
		hc.mu.Lock()
		hc.groups = prevGroups
		if hc.inbound != nil {
			hc.inbound.SetGroups(prevGroups)
		}
		hc.mu.Unlock()
		hc.persistMu.Unlock()
		return fmt.Errorf("hysteria: persist groups for %q: %w", tag, err)
	}
	hc.persistMu.Unlock()

	hc.reconcileUsers()
	return nil
}

func isPathWithinDir(baseDir, target string) bool {
	baseDir = strings.TrimSpace(baseDir)
	target = strings.TrimSpace(target)
	if baseDir == "" || target == "" {
		return false
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// cleanupScratchCerts removes temporary self_signed/pem scratch cert files ONLY
// when they live inside this container's exclusive CertScratchDir and are not
// referenced by the container's own TLS cert/key config.
func (hc *HysteriaContainer) cleanupScratchCerts(params map[string]any) {
	if len(params) == 0 {
		return
	}
	src, _ := params["cert_source"].(string)
	src = strings.ToLower(strings.TrimSpace(src))
	if src != "self_signed" && src != "pem" {
		return
	}

	hc.scratchMu.Lock()
	scratchDir := strings.TrimSpace(hc.scratchDir)
	hc.scratchMu.Unlock()
	if scratchDir == "" || filepath.Clean(scratchDir) == filepath.Clean(os.TempDir()) {
		return
	}

	hc.mu.Lock()
	cfgCert := strings.TrimSpace(hc.cfg.CertFile)
	cfgKey := strings.TrimSpace(hc.cfg.KeyFile)
	hc.mu.Unlock()
	if cfgCert != "" {
		cfgCert = filepath.Clean(cfgCert)
	}
	if cfgKey != "" {
		cfgKey = filepath.Clean(cfgKey)
	}

	seen := make(map[string]struct{}, 2)
	for _, k := range []string{"cert_file", "certificateFile", "key_file", "keyFile"} {
		p, _ := params[k].(string)
		p = strings.TrimSpace(p)
		if p == "" || !isPathWithinDir(scratchDir, p) {
			continue
		}
		clean := filepath.Clean(p)
		if clean == cfgCert || clean == cfgKey {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		_ = os.Remove(clean)
	}
}

// FastAddInbound enables the default inbound: validates that chain mode is not
// requested, normalizes optional groups and remark, persists the state
// (rolling back on store error), and reconciles forward rules for all current users.
func (hc *HysteriaContainer) FastAddInbound(tag string, params map[string]any) error {
	// Mode A hysteria uses its container-level certificate config rather than per-inbound
	// cert params; remove any scratch cert files generated inside hc.CertScratchDir()
	// whether validation fails or ignores them.
	defer hc.cleanupScratchCerts(params)
	meta, err := parseFastAddMetaParams(params, hc.ValidateChainURI)
	if err != nil {
		return err
	}
	if tag != defaultInboundTag {
		return fmt.Errorf("hysteria: only the default inbound %q is supported", defaultInboundTag)
	}

	hc.persistMu.Lock()
	hc.mu.Lock()
	prevEnabled := hc.inboundEnabled
	prevGroups := cloneStringSlice(hc.groups)
	prevRemark := hc.remark
	hc.inboundEnabled = true
	hc.groups = cloneStringSlice(meta.groups)
	hc.remark = meta.remark
	if hc.inbound == nil {
		hc.inbound = hc.buildInboundLocked()
	} else {
		hc.inbound.SetEnabled(true)
		hc.inbound.SetGroups(meta.groups)
		hc.inbound.SetRemark(meta.remark)
	}
	hc.mu.Unlock()

	if err := hc.saveInboundConfig(); err != nil {
		hc.mu.Lock()
		hc.inboundEnabled = prevEnabled
		hc.groups = prevGroups
		hc.remark = prevRemark
		if hc.inbound != nil {
			hc.inbound.SetEnabled(prevEnabled)
			hc.inbound.SetGroups(prevGroups)
			hc.inbound.SetRemark(prevRemark)
		}
		hc.mu.Unlock()
		hc.persistMu.Unlock()
		return fmt.Errorf("hysteria: save inbound config on enable: %w", err)
	}
	hc.persistMu.Unlock()

	hc.reconcileUsers()
	return nil
}

// UserEventChannel returns the container's channel for receiving user events.
func (hc *HysteriaContainer) UserEventChannel() <-chan usermanager.UserEvent {
	return hc.userEventCh
}

// forwardUserEvents forwards events from UserManager to local channel.
func (hc *HysteriaContainer) forwardUserEvents(source <-chan usermanager.UserEvent) {
	defer hc.forwardWg.Done()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return
			}
			if hc.userEventCh != nil {
				select {
				case hc.userEventCh <- event:
				default:
				}
			}
		case <-hc.forwardStopCh:
			return
		}
	}
}

// startUserEventHandler starts a goroutine to process user events from the
// channel. The goroutine belongs to the given lifecycle session: it exits on
// session cancel and is restarted by the next generation's run hook, so user
// event handling survives Stop→Start cycles (e.g. the Update() restart path).
func (hc *HysteriaContainer) startUserEventHandler(s *lifecycleSession) {
	if hc.userEventCh == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-s.ctx.Done():
				return
			case event := <-hc.userEventCh:
				hc.handleUserEvent(event)
			}
		}
	}()
}

// handleUserEvent processes a single user event.
//
// Per-user UDP forward model (mirrors snell's TCP flow, see
// pkg/proxy/containers/snell/container.go:handleUserEvent):
//   - UserEventAdd / UserEventUpdate: evaluate per-inbound access via
//     CanUserAccessInbound; allocate a public UDP port via GetBindPort if
//     allowed, or tear down any existing rule if denied.
//   - UserEventRemove: tear down the forward rule and release the port.
func (hc *HysteriaContainer) handleUserEvent(event usermanager.UserEvent) {
	if hc.userMgr == nil {
		return
	}
	switch event.Type {
	case usermanager.UserEventAdd, usermanager.UserEventUpdate:
		hc.mu.Lock()
		enabled := hc.inboundEnabled
		groups := cloneStringSlice(hc.groups)
		hc.mu.Unlock()

		if !enabled || !hc.userMgr.CanUserAccessInbound(event.User, groups) {
			hc.revokeUserForwardRule(event.Username, "access denied")
			return
		}
		hc.ensureUserForwardRule(event.Username, event.User, groups)

	case usermanager.UserEventRemove, usermanager.UserEventExpire:
		hc.revokeUserForwardRule(event.Username, "remove")
	}
}

func (hc *HysteriaContainer) ensureUserForwardRule(username string, user *contracts.User, checkedGroups []string) {
	if hc.startFailed.Load() {
		return
	}
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	_, exists := hc.addedUsers[username]
	targetPort := uint32(hc.cfg.Port)
	hc.mu.Unlock()
	if !enabled || exists {
		return
	}
	// GetBindPort is idempotent, so a concurrent Add winning the race
	// after both threads saw !exists is still correct.
	port, err := hc.userMgr.GetBindPort(usermanager.GetBindPortRequest{
		Username:      username,
		ContainerType: contracts.ContainerHysteria,
		InboundTag:    defaultInboundTag,
		TargetPort:    targetPort,
		Protocol:      contracts.ProtocolHysteria2,
		Network:       "udp",
	})
	if err != nil {
		slog.Error("hysteria: allocate port failed", "user", username, "err", err)
		return
	}

	// Re-check under mu in case RemoveInboundConfig, SetInboundGroups,
	// or a terminal start failure raced while GetBindPort was running unlocked.
	hc.mu.Lock()
	failedAfter := hc.startFailed.Load()
	enabledAfter := hc.inboundEnabled
	groupsAfter := cloneStringSlice(hc.groups)
	if !failedAfter && enabledAfter && stringSlicesEqual(checkedGroups, groupsAfter) {
		hc.addedUsers[username] = struct{}{}
		hc.mu.Unlock()
		return
	}
	hc.mu.Unlock()

	if failedAfter || !enabledAfter || !hc.userMgr.CanUserAccessInbound(user, groupsAfter) {
		if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: username,
			BindPort: port,
		}); err != nil {
			slog.Error("hysteria: release port after concurrent access change failed", "user", username, "err", err)
		}
		return
	}

	hc.mu.Lock()
	failedNow := hc.startFailed.Load()
	if !failedNow && hc.inboundEnabled {
		hc.addedUsers[username] = struct{}{}
		hc.mu.Unlock()
		return
	}
	hc.mu.Unlock()
	if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
		Username: username,
		BindPort: port,
	}); err != nil {
		slog.Error("hysteria: release port after concurrent start failure failed", "user", username, "err", err)
	}
}

func (hc *HysteriaContainer) revokeUserForwardRule(username, reason string) {
	hc.mu.Lock()
	targetPort := uint32(hc.cfg.Port)
	delete(hc.addedUsers, username)
	hc.mu.Unlock()
	port, ok := hc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
	if !ok {
		return
	}
	if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
		Username: username,
		BindPort: port,
	}); err != nil {
		slog.Error("hysteria: release port failed", "user", username, "reason", reason, "err", err)
	}
}

// saveInboundConfig persists the hysteria inbound config to store via ToNative().
func (hc *HysteriaContainer) saveInboundConfig() error {
	if hc.storeMgr == nil {
		return nil
	}

	hc.mu.Lock()
	inb := hc.inbound
	if inb == nil {
		inb = hc.buildInboundLocked()
		hc.inbound = inb
	}
	groups := cloneStringSlice(hc.groups)
	remark := hc.remark
	hc.mu.Unlock()

	nativeJSON, err := inb.ToNative()
	if err != nil {
		return fmt.Errorf("hysteria: marshal inbound config: %w", err)
	}

	rec := &store.InboundRecord{
		Tag:           defaultInboundTag,
		ContainerType: string(contracts.ContainerHysteria),
		CertSource:    "none",
		NativeJSON:    nativeJSON,
		InboundType:   string(contracts.InboundTypeDirect),
		Groups:        groups,
		Remark:        remark,
	}
	return hc.storeMgr.InboundStore().Save(rec)
}

// restoreInboundConfig restores the inbound config from store via FromNative().
// Fails closed (disables the inbound and returns an error) whenever the
// persisted record cannot be loaded, decoded, or its groups are invalid.
func (hc *HysteriaContainer) restoreInboundConfig() error {
	if hc.storeMgr == nil {
		return nil
	}

	rec, err := hc.storeMgr.InboundStore().Get(defaultInboundTag)
	if err != nil {
		hc.mu.Lock()
		hc.inboundEnabled = false
		if hc.inbound != nil {
			hc.inbound.SetEnabled(false)
		}
		hc.mu.Unlock()
		return fmt.Errorf("hysteria: load inbound record %q: %w", defaultInboundTag, err)
	}
	if rec == nil || rec.ContainerType != string(contracts.ContainerHysteria) {
		return nil
	}

	restored, err := FromNative(rec.NativeJSON)
	if err != nil {
		hc.mu.Lock()
		hc.inboundEnabled = false
		if hc.inbound != nil {
			hc.inbound.SetEnabled(false)
		}
		hc.mu.Unlock()
		return fmt.Errorf("hysteria: unmarshal stored inbound config: %w", err)
	}

	groups, groupErr := contracts.NormalizeGroups(rec.Groups)
	if groupErr != nil {
		hc.mu.Lock()
		hc.inboundEnabled = false
		if hc.inbound != nil {
			hc.inbound.SetEnabled(false)
		}
		hc.mu.Unlock()
		return fmt.Errorf("hysteria: normalize restored groups: %w", groupErr)
	}

	hc.mu.Lock()
	// Only keep config fields that were explicitly specified; Decode defaults
	// must not overwrite persisted values restored from StoreManager.
	if !hc.cfg.isExplicitPort() && restored.Port() > 0 {
		hc.cfg.Port = int(restored.Port())
	}
	if !hc.cfg.isExplicitListen() && restored.ConfiguredListen() != "" {
		hc.cfg.Listen = restored.ConfiguredListen()
	}
	if hc.cfg.Domain == "" && restored.Domain() != "" {
		hc.cfg.Domain = restored.Domain()
	}
	if hc.cfg.Host == "" && restored.Host() != "" {
		hc.cfg.Host = restored.Host()
	}
	if hc.cfg.Domain == "" && hc.cfg.Host != "" {
		hc.cfg.Domain = hc.cfg.Host
	}
	if hc.cfg.CertFile == "" && restored.CertFile() != "" {
		hc.cfg.CertFile = restored.CertFile()
	}
	if hc.cfg.KeyFile == "" && restored.KeyFile() != "" {
		hc.cfg.KeyFile = restored.KeyFile()
	}
	if !hc.cfg.isExplicitVersion() && restored.Version() != "" {
		hc.cfg.Version = restored.Version()
	}
	if hc.httpPort == 0 && restored.AuthCallbackPort() > 0 {
		hc.httpPort = restored.AuthCallbackPort()
	}
	hc.inboundEnabled = restored.Enabled()
	hc.groups = groups
	hc.remark = rec.Remark
	hc.inbound = hc.buildInboundLocked()
	hc.mu.Unlock()
	return nil
}

// GetUserSubscriptions returns subscription specs for the given user.
// Returns nil when the inbound is disabled or the user is not authorized.
//
// The port exposed to the client is the per-user public UDP port allocated
// by the forward layer (NOT hc.cfg.Port, which is now a loopback internal
// port hysteria listens on). If the user has no forward rule yet, we return
// nil, nil so the caller skips this container for this user.
func (hc *HysteriaContainer) GetUserSubscriptions(req contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	if hc.userMgr == nil {
		return nil, nil
	}
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	groups := cloneStringSlice(hc.groups)
	remark := hc.remark
	targetPort := uint32(hc.cfg.Port)
	certFile := hc.cfg.CertFile
	domain := hc.cfg.Domain
	cfgHost := hc.cfg.Host
	hc.mu.Unlock()
	if !enabled {
		return nil, nil
	}
	if !hc.userMgr.CanUserAccessInboundByUsername(req.User.Username, groups) {
		return nil, nil
	}
	port, ok := hc.userMgr.GetUserPortByDst(req.User.Username, targetPort)
	if !ok {
		return nil, nil
	}

	nodeName := req.NodeName
	if remark != "" {
		if nodeName != "" {
			nodeName = nodeName + "-" + remark
		} else {
			nodeName = remark
		}
	} else if nodeName == "" {
		nodeName = "hysteria2"
	}

	// hysteria2://password@host:port/?[params]#nodeName
	// Standard URI scheme: https://v2.hysteria.network/zh/docs/developers/URI-Scheme/
	sni := strings.TrimSpace(domain)
	if sni == "" {
		sni = strings.TrimSpace(cfgHost)
	}
	uri := buildHysteria2URI(req.User.AuthToken, req.Host, port, certFile, sni, nodeName)

	spec := contracts.SubscriptionSpec{
		Protocol:   contracts.ProtocolHysteria2,
		Host:       req.Host,
		Port:       port,
		Password:   req.User.AuthToken,
		NodeName:   nodeName,
		InboundTag: defaultInboundTag,
		Username:   req.User.Username,
		URI:        uri,
	}
	return []contracts.SubscriptionSpec{spec}, nil
}

// Restore rebuilds forward rules for all existing users after restart.
func (hc *HysteriaContainer) Restore(ctx context.Context) error {
	hc.persistMu.Lock()
	err := hc.restoreInboundConfig()
	hc.persistMu.Unlock()
	if err != nil {
		slog.Error("hysteria: restore inbound config failed; keeping inbound disabled (fail-closed)", "err", err)
	}
	hc.reconcileUsers()
	return err
}

// reconcileUsers syncs all active users from UserManager to ensure forward rules
// exist only for users passing CanUserAccessInbound (inbound groups override
// node default groups when non-empty).
// GetBindPort is idempotent: if the relay already exists it returns the port;
// if PortMappings has a stale record (relay dead after restart) it recreates the relay.
//
// Concurrency: may run concurrently with handleUserEvent (event handler
// goroutine). All hc.addedUsers reads/writes happen under hc.mu; userMgr
// calls (GetBindPort / ReleaseBindPort / ListAllUsers /
// GetUserPortByDstForCleanup) are invoked without hc.mu held.
func (hc *HysteriaContainer) reconcileUsers() {
	if hc.userMgr == nil || hc.startFailed.Load() {
		return
	}

	hc.reconcileMu.Lock()
	defer hc.reconcileMu.Unlock()

	if hc.startFailed.Load() {
		return
	}

	users := hc.userMgr.ListAllUsers()

	// Snapshot tracked usernames, enabled flag, groups, and targetPort under the lock.
	hc.mu.Lock()
	enabled := hc.inboundEnabled
	groups := cloneStringSlice(hc.groups)
	targetPort := uint32(hc.cfg.Port)
	tracked := make([]string, 0, len(hc.addedUsers))
	for username := range hc.addedUsers {
		tracked = append(tracked, username)
	}
	hc.mu.Unlock()

	// Build a set of permitted usernames using per-inbound CanUserAccessInbound
	// (explicit inbound groups override node default groups).
	allowedSet := make(map[string]struct{}, len(users))
	if enabled {
		for _, u := range users {
			if hc.userMgr.CanUserAccessInbound(u, groups) {
				allowedSet[u.Username] = struct{}{}
			}
		}
	}

	// Remove users that are tracked but no longer permitted (group/tag change,
	// expiration/deletion, or inbound disabled).
	for _, username := range tracked {
		if _, allowed := allowedSet[username]; allowed {
			continue
		}
		hc.mu.Lock()
		delete(hc.addedUsers, username)
		hc.mu.Unlock()
		port, ok := hc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
		if ok {
			if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
				Username: username,
				BindPort: port,
			}); err != nil {
				slog.Warn("hysteria: reconcile release port failed", "user", username, "err", err)
			}
		}
	}

	// Defense-in-depth: revoke any active forward rules in ForwardManager that
	// belong to this inbound for users not in allowedSet (e.g. out-of-band rules).
	if fm := hc.userMgr.GetForwardManager(); fm != nil {
		for _, r := range fm.GetAllRules() {
			if r == nil || r.ContainerType != contracts.ContainerHysteria || r.InboundTag != defaultInboundTag {
				continue
			}
			if _, allowed := allowedSet[r.Username]; allowed {
				continue
			}
			hc.mu.Lock()
			delete(hc.addedUsers, r.Username)
			hc.mu.Unlock()
			if r.ListenPort != 0 {
				if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
					Username: r.Username,
					BindPort: r.ListenPort,
				}); err != nil {
					slog.Warn("hysteria: reconcile release active rule failed", "user", r.Username, "err", err)
				}
			}
		}
	}

	// Add users that are permitted but not yet tracked (only when inbound is enabled).
	if enabled {
		for _, user := range users {
			if hc.startFailed.Load() {
				break
			}
			if _, allowed := allowedSet[user.Username]; !allowed {
				continue
			}
			hc.mu.Lock()
			_, exists := hc.addedUsers[user.Username]
			hc.mu.Unlock()
			if exists {
				continue
			}
			port, err := hc.userMgr.GetBindPort(usermanager.GetBindPortRequest{
				Username:      user.Username,
				ContainerType: contracts.ContainerHysteria,
				InboundTag:    defaultInboundTag,
				TargetPort:    targetPort,
				Protocol:      contracts.ProtocolHysteria2,
				Network:       "udp",
			})
			if err != nil {
				slog.Warn("hysteria: reconcile forward rule failed", "user", user.Username, "err", err)
				continue
			}
			hc.mu.Lock()
			failedAfter := hc.startFailed.Load()
			enabledAfter := hc.inboundEnabled
			groupsAfter := cloneStringSlice(hc.groups)
			if !failedAfter && enabledAfter && stringSlicesEqual(groups, groupsAfter) {
				hc.addedUsers[user.Username] = struct{}{}
				hc.mu.Unlock()
				continue
			}
			hc.mu.Unlock()

			if failedAfter || !enabledAfter || !hc.userMgr.CanUserAccessInbound(user, groupsAfter) {
				if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
					Username: user.Username,
					BindPort: port,
				}); err != nil {
					slog.Warn("hysteria: reconcile release port after concurrent access change failed", "user", user.Username, "err", err)
				}
				if failedAfter {
					break
				}
				continue
			}
			hc.mu.Lock()
			failedNow := hc.startFailed.Load()
			if !failedNow && hc.inboundEnabled {
				hc.addedUsers[user.Username] = struct{}{}
				hc.mu.Unlock()
			} else {
				hc.mu.Unlock()
				if err := hc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
					Username: user.Username,
					BindPort: port,
				}); err != nil {
					slog.Warn("hysteria: reconcile release port after concurrent start failure failed", "user", user.Username, "err", err)
				}
				if failedNow {
					break
				}
			}
		}
	}
}

// startReconcileLoop starts the periodic user reconciliation goroutine.
func (hc *HysteriaContainer) startReconcileLoop() {
	if hc.userMgr == nil {
		return
	}

	stopCh := make(chan struct{})
	hc.reconcileStopCh = stopCh
	hc.reconcileWg.Add(1)

	go func(stopCh <-chan struct{}) {
		defer hc.reconcileWg.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				hc.reconcileUsers()
			case <-stopCh:
				return
			}
		}
	}(stopCh)
}

// stopReconcileLoop stops the periodic user reconciliation goroutine gracefully.
func (hc *HysteriaContainer) stopReconcileLoop() {
	if hc.reconcileStopCh != nil {
		close(hc.reconcileStopCh)
		hc.reconcileWg.Wait()
		hc.reconcileStopCh = nil
	}
}

type fastAddMetaParams struct {
	groups []string
	remark string
}

func parseFastAddMetaParams(params map[string]any, validateChain func(string) error) (fastAddMetaParams, error) {
	var out fastAddMetaParams
	if len(params) == 0 {
		return out, nil
	}

	var chainURI string
	if rawURI, ok := params["chain_uri"]; ok && rawURI != nil {
		s, ok := rawURI.(string)
		if !ok {
			return out, fmt.Errorf("hysteria: invalid chain_uri type %T: expected string", rawURI)
		}
		chainURI = strings.TrimSpace(s)
	}

	if rawType, ok := params["inbound_type"]; ok && rawType != nil {
		s, ok := rawType.(string)
		if !ok {
			return out, fmt.Errorf("hysteria: invalid inbound_type type %T: expected string", rawType)
		}
		inbType, err := contracts.NormalizeInboundType(s)
		if err != nil {
			return out, err
		}
		if inbType == contracts.InboundTypeChain {
			return out, validateChain(chainURI)
		}
	}

	if chainURI != "" {
		return out, validateChain(chainURI)
	}

	if rawGroups, ok := params["groups"]; ok && rawGroups != nil {
		groups, err := parseStringSliceParam(rawGroups)
		if err != nil {
			return out, fmt.Errorf("hysteria: invalid groups: %w", err)
		}
		normalized, err := contracts.NormalizeGroups(groups)
		if err != nil {
			return out, err
		}
		out.groups = normalized
	}

	if rawRemark, ok := params["remark"]; ok && rawRemark != nil {
		s, ok := rawRemark.(string)
		if !ok {
			return out, fmt.Errorf("hysteria: invalid remark type %T: expected string", rawRemark)
		}
		out.remark = strings.TrimSpace(s)
	}

	return out, nil
}

func parseStringSliceParam(raw any) ([]string, error) {
	switch v := raw.(type) {
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d has type %T, expected string", i, item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unexpected type %T, expected []string", raw)
	}
}

func cloneStringSlice(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

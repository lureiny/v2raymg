package snell

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/lureiny/v2raymg/pkg/proxy/tools/process"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
)

const defaultInboundTag = "snell-default"

// SnellContainer implements the Container interface for snell-server.
type SnellContainer struct {
	*container.BaseContainer
	cfg     SnellConfig
	psk     string
	inbound *SnellInbound
	runner  *process.Runner

	// UserManager integration
	userMgr *usermanager.UserManager
	// userEventCh is created once in NewSnellContainer and never closed or
	// reassigned afterwards (immutable after construction), so forwardUserEvents
	// can read the field lock-free and sends can never panic on a closed
	// channel. Draining is done by the per-generation user event handler
	// goroutine; while the container is stopped, events accumulate in the
	// buffer (oldest beyond capacity dropped by forwardUserEvents' select
	// default) and are consumed again after the next Start.
	userEventCh   chan usermanager.UserEvent
	userMgrSubCh  <-chan usermanager.UserEvent
	forwardStopCh chan struct{}
	forwardWg     sync.WaitGroup
	closeOnce     sync.Once

	// storeMgr provides unified access to persistence stores.
	storeMgr *store.StoreManager

	// mu guards addedUsers, inboundEnabled, groups, and remark against
	// concurrent access between the user-event handler goroutine, reconcile loop,
	// and runtime metadata/group updates. Held only around map/field reads/writes —
	// never while calling userMgr or store methods.
	mu sync.Mutex
	// addedUsers tracks users that have been successfully wired up.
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
	reconcileMu sync.Mutex

	// Reconcile loop for periodic user sync
	reconcileStopCh chan struct{}
	reconcileWg     sync.WaitGroup
	// lifecycleMu guards swaps of the session field (run/stop hooks only).
	// It is never held while cancelling or waiting on a session.
	lifecycleMu sync.Mutex
	// session is the current Start/Stop generation; nil while stopped.
	session *lifecycleSession
	// procMu serializes startProcess/stopProcess so an interleaved Start/Stop
	// can never leak an untracked process (defense-in-depth; BaseContainer's
	// opMu already serializes the hooks that call them).
	procMu sync.Mutex
}

var (
	_ container.Container           = (*SnellContainer)(nil)
	_ container.ChainCapable        = (*SnellContainer)(nil)
	_ container.InboundGroupUpdater = (*SnellContainer)(nil)
	_ container.InboundMetaProvider = (*SnellContainer)(nil)
)

// lifecycleSession bundles the stop signal and goroutine tracking for one
// Start/Stop generation, mirroring the hysteria container. The run hook installs
// a fresh session; the stop hook cancels it and waits for its goroutines (the
// user event handler) to exit before stopping the process. Goroutines capture
// ctx by value and never read sc.session, so generation swaps cannot race.
type lifecycleSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// snellHooks implements container.Hooks for SnellContainer.
type snellHooks struct {
	c *SnellContainer
}

func (h *snellHooks) GetRunFunc() (func() error, func() error) {
	run := func() error {
		// Restore persisted inbound config before starting
		h.c.persistMu.Lock()
		if err := h.c.restoreInboundConfig(); err != nil {
			slog.Error("snell: restore inbound config failed; keeping inbound disabled (fail-closed)", "err", err)
		} else if err := h.c.saveInboundConfig(); err != nil {
			slog.Warn("snell: save inbound config failed", "err", err)
		}
		h.c.persistMu.Unlock()

		// Install a fresh lifecycle session for this generation, cancelling any
		// stale one (defensive: BaseContainer's opMu makes this a no-op in
		// practice, since the previous Stop has already nil'd session).
		s := &lifecycleSession{}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		h.c.lifecycleMu.Lock()
		if old := h.c.session; old != nil {
			old.cancel()
		}
		h.c.session = s
		h.c.lifecycleMu.Unlock()

		// Start user event handler and reconcile loop
		h.c.startUserEventHandler(s)
		h.c.startReconcileLoop()

		// Start the snell-server process synchronously. Unlike hysteria (whose
		// run returns nil and starts the process in a background goroutine),
		// snell starts here, so on failure we must tear this session and the
		// reconcile loop down before returning the error — otherwise their
		// goroutines would leak.
		if err := h.c.startProcess(s.ctx); err != nil {
			h.c.stopReconcileLoop()
			h.c.lifecycleMu.Lock()
			if h.c.session == s {
				h.c.session = nil
			}
			h.c.lifecycleMu.Unlock()
			s.cancel()
			s.wg.Wait()
			return err
		}
		return nil
	}
	stop := func() error {
		// Stop reconcile loop first
		h.c.stopReconcileLoop()
		// Cancel this generation and wait for its goroutines (the user event
		// handler) to exit before stopping the process. userEventCh is never
		// closed, so forwardUserEvents can never panic on a closed channel.
		h.c.lifecycleMu.Lock()
		s := h.c.session
		h.c.session = nil
		h.c.lifecycleMu.Unlock()
		if s != nil {
			s.cancel()
			s.wg.Wait()
		}
		// Stop the snell-server process
		return h.c.stopProcess()
	}
	return run, stop
}

// NewSnellContainer creates a new SnellContainer from the given config.
func NewSnellContainer(cfg SnellConfig, opts ...SnellOption) (*SnellContainer, error) {
	sc := &SnellContainer{
		cfg:            cfg,
		psk:            cfg.PSK,
		addedUsers:     make(map[string]struct{}),
		inboundEnabled: true,
	}
	for _, opt := range opts {
		opt(sc)
	}
	sc.BaseContainer = container.NewBaseContainer(contracts.ContainerSnell, &snellHooks{c: sc})

	// The port is fixed by container config (never drawn), so this container
	// does not claim it itself. It is claimed by the startup pre-claim pass in
	// cmd/server.go, together with every persisted inbound port, BEFORE any
	// container is constructed or started — that ordering is what stops an
	// earlier container's user forward ports from taking it. Snell's default
	// (16160) sits inside the forward pool, unlike hysteria's deliberately
	// sub-pool 9443, so this is not hypothetical.
	sc.inbound = NewSnellInboundFromConfig(cfg)

	// Subscribe to user events via pub/sub channel
	if sc.userMgr != nil {
		sc.userEventCh = make(chan usermanager.UserEvent, 100)
		sc.forwardStopCh = make(chan struct{})
		sub := sc.userMgr.Subscribe()
		sc.userMgrSubCh = sub
		sc.forwardWg.Add(1)
		go sc.forwardUserEvents(sub)
	}

	return sc, nil
}

// Close tears down the user-event subscription and the forwardUserEvents
// goroutine started at construction. Safe to call multiple times and
// concurrently, and safe when UserManager is nil.
func (sc *SnellContainer) Close() {
	sc.closeOnce.Do(func() {
		sc.mu.Lock()
		stopCh := sc.forwardStopCh
		sub := sc.userMgrSubCh
		sc.userMgrSubCh = nil
		sc.mu.Unlock()

		if stopCh != nil {
			close(stopCh)
		}
		if sc.userMgr != nil && sub != nil {
			sc.userMgr.Unsubscribe(sub)
		}
		sc.forwardWg.Wait()
	})
}

// SnellOption configures optional dependencies for SnellContainer.
type SnellOption func(*SnellContainer)

// WithStoreMgr sets the store manager for inbound persistence.
func WithStoreMgr(sm *store.StoreManager) SnellOption {
	return func(sc *SnellContainer) {
		sc.storeMgr = sm
	}
}

// WithUserManager sets the user manager for user event handling.
func WithUserManager(um *usermanager.UserManager) SnellOption {
	return func(sc *SnellContainer) {
		sc.userMgr = um
	}
}

// Init initializes the container with the given configuration.
// This is called when re-configuring a container after creation.
// Note: startup logic (event handler, reconcile loop, inbound restore) is in
// the hooks run function, which is invoked by Start().
func (sc *SnellContainer) Init(config any) error {
	cfg, ok := config.(*SnellConfig)
	if !ok || cfg == nil {
		return fmt.Errorf("snell: invalid config type, expected *SnellConfig")
	}
	inb := NewSnellInboundFromConfig(*cfg)

	sc.mu.Lock()
	inb.SetEnabled(sc.inboundEnabled)
	inb.SetMeta(sc.groups, sc.remark)
	if sc.inbound != nil {
		inb.SetIPv6(sc.inbound.IPv6())
	}
	sc.cfg = *cfg
	sc.psk = cfg.PSK
	sc.inbound = inb
	sc.mu.Unlock()

	return nil
}

// Reload is a no-op for snell.
func (sc *SnellContainer) Reload() error {
	return nil
}

// Version returns the configured version string.
func (sc *SnellContainer) Version() string {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.cfg.Version
}

// ConfigFile returns the config file path.
func (sc *SnellContainer) ConfigFile() string {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.cfg.ConfigFilePath
}

var downloadSnellForUpdate = downloadSnellServer

// processUp reports whether the managed snell-server child process is currently live.
func (sc *SnellContainer) processUp() bool {
	sc.procMu.Lock()
	runner := sc.runner
	sc.procMu.Unlock()
	return runner != nil && runner.IsRunning()
}

// IsRunning reports whether SnellContainer is marked running AND its child process is alive.
func (sc *SnellContainer) IsRunning() bool {
	return sc.BaseContainer.IsRunning() && sc.processUp()
}

// State reports ContainerStateStopped if BaseContainer believes it is Running
// after the snell-server subprocess has exited unexpectedly.
func (sc *SnellContainer) State() container.ContainerState {
	st := sc.BaseContainer.State()
	if st == container.ContainerStateRunning && !sc.processUp() {
		return container.ContainerStateStopped
	}
	return st
}

// Start reconciles stale BaseContainer Running state when the child process has exited
// before starting a fresh snell-server process.
func (sc *SnellContainer) Start() error {
	if sc.BaseContainer.State() == container.ContainerStateRunning && !sc.processUp() {
		if err := sc.BaseContainer.Stop(); err != nil {
			return err
		}
	}
	return sc.BaseContainer.Start()
}

// Update downloads a new version, optionally restarts the process, and returns the result.
// Supports atomic swap with rollback on failure.
func (sc *SnellContainer) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	sc.mu.Lock()
	fromVersion := sc.cfg.Version
	binaryPath := sc.cfg.BinaryPath
	sc.mu.Unlock()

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
	if err := downloadSnellForUpdate(ctx, targetVersion, tmpBinary); err != nil {
		return nil, fmt.Errorf("snell: download update: %w", err)
	}

	shouldRestart := req.RestartPolicy != container.RestartPolicyNever
	if shouldRestart {
		// Stop current process
		if err := sc.Stop(); err != nil {
			return nil, fmt.Errorf("snell: stop for update: %w", err)
		}
	}

	// Backup current binary for rollback
	backupPath := binaryPath + ".bak"
	hasBackup := false
	if _, err := os.Stat(binaryPath); err == nil {
		if err := os.Rename(binaryPath, backupPath); err != nil {
			if shouldRestart {
				// Try to restart with old binary (it's still in place since rename failed)
				_ = sc.Start()
			}
			return nil, fmt.Errorf("snell: backup binary for rollback: %w", err)
		}
		hasBackup = true
	}

	// Atomic swap: move new binary into place
	if err := os.Rename(tmpBinary, binaryPath); err != nil {
		if hasBackup {
			_ = os.Rename(backupPath, binaryPath)
		}
		if shouldRestart {
			_ = sc.Start()
		}
		return nil, fmt.Errorf("snell: replace binary: %w", err)
	}

	sc.mu.Lock()
	sc.cfg.Version = targetVersion
	if sc.inbound != nil {
		sc.inbound.SetVersion(targetVersion)
	}
	sc.mu.Unlock()

	sc.persistMu.Lock()
	if err := sc.saveInboundConfig(); err != nil {
		slog.Warn("snell: save inbound config on update failed", "err", err)
	}
	sc.persistMu.Unlock()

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

	// Start new process
	if err := sc.Start(); err != nil {
		sc.mu.Lock()
		sc.cfg.Version = fromVersion
		if sc.inbound != nil {
			sc.inbound.SetVersion(fromVersion)
		}
		sc.mu.Unlock()
		sc.persistMu.Lock()
		_ = sc.saveInboundConfig()
		sc.persistMu.Unlock()
		// Rollback: restore old binary and restart
		if hasBackup {
			_ = os.Rename(backupPath, binaryPath)
			_ = sc.Start()
		}
		return nil, fmt.Errorf("snell: start after update: %w", err)
	}

	// Success — clean up backup
	if hasBackup {
		os.Remove(backupPath)
	}

	return &container.UpdateResult{
		FromVersion: fromVersion,
		ToVersion:   targetVersion,
		Restarted:   true,
	}, nil
}

// generateConfigFile writes the snell-server INI config to cfg.ConfigFilePath.
func (sc *SnellContainer) generateConfigFile() error {
	sc.mu.Lock()
	port := sc.cfg.Port
	psk := sc.psk
	cfgPath := sc.cfg.ConfigFilePath
	version := sc.cfg.Version
	obfs := sc.cfg.Obfs
	ipv6 := false
	if sc.inbound != nil {
		ipv6 = sc.inbound.IPv6()
		if version == "" {
			version = sc.inbound.Version()
		}
		if obfs == "" && !sc.cfg.explicitObfs {
			obfs = sc.inbound.Obfs()
		}
	}
	sc.mu.Unlock()

	obfsLine := ""
	if effObfs, _ := effectiveSnellObfs(parseSnellVersionNumber(version), obfs, ""); effObfs != "" {
		obfsLine = fmt.Sprintf("obfs = %s\n", effObfs)
	}
	content := fmt.Sprintf("[snell-server]\nlisten = 127.0.0.1:%d\npsk = %s\nipv6 = %t\n%s",
		port, psk, ipv6, obfsLine)

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0755); err != nil {
		return fmt.Errorf("snell: create config dir: %w", err)
	}
	if err := os.WriteFile(cfgPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("snell: write config: %w", err)
	}
	return nil
}

// SupportsChainOutbound reports whether SnellContainer supports per-inbound chained outbounds.
// Mode A single-process containers do not support chained outbounds.
func (sc *SnellContainer) SupportsChainOutbound() bool {
	return false
}

// ValidateChainURI rejects chained outbound URIs because Mode A snell does
// not support per-inbound chained outbounds.
func (sc *SnellContainer) ValidateChainURI(rawURI string) error {
	return fmt.Errorf("snell: Mode A container does not support chained outbounds (official snell-server has no upstream proxy outbound)")
}

// RemoveInboundConfig disables the default inbound: tears down all per-user
// forward rules and persists the disabled state. The snell process keeps running.
func (sc *SnellContainer) RemoveInboundConfig(tag string) error {
	if tag != defaultInboundTag {
		return fmt.Errorf("snell: inbound %q not found", tag)
	}
	sc.persistMu.Lock()
	defer sc.persistMu.Unlock()

	sc.mu.Lock()
	sc.inboundEnabled = false
	if sc.inbound != nil {
		sc.inbound.SetEnabled(false)
	}
	sc.mu.Unlock()
	sc.releaseAllForwardRules()
	if err := sc.saveInboundConfig(); err != nil {
		slog.Warn("snell: save inbound config on disable failed", "err", err)
	}
	return nil
}

// releaseAllForwardRules tears down all per-user forward rules and clears addedUsers.
func (sc *SnellContainer) releaseAllForwardRules() {
	if sc.userMgr == nil {
		return
	}
	sc.mu.Lock()
	targetPort := uint32(sc.cfg.Port)
	users := make([]string, 0, len(sc.addedUsers))
	for u := range sc.addedUsers {
		users = append(users, u)
	}
	sc.mu.Unlock()

	for _, username := range users {
		port, ok := sc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
		if !ok {
			continue
		}
		if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: username,
			BindPort: port,
		}); err != nil {
			slog.Error("snell: release port on disable failed", "user", username, "err", err)
		}
	}
	sc.mu.Lock()
	sc.addedUsers = make(map[string]struct{})
	sc.mu.Unlock()
}

// GetInboundConfig returns the default inbound if the tag matches and the inbound is enabled.
func (sc *SnellContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	if tag != defaultInboundTag {
		return nil, fmt.Errorf("snell: inbound %q not found", tag)
	}
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	inb := sc.inbound
	sc.mu.Unlock()
	if !enabled || inb == nil {
		return nil, fmt.Errorf("snell: inbound %q is disabled", tag)
	}
	return inb, nil
}

// ListInboundConfigs returns the single default inbound, or empty if disabled.
func (sc *SnellContainer) ListInboundConfigs() []inbound.Inbound {
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	inb := sc.inbound
	sc.mu.Unlock()
	if !enabled || inb == nil {
		return nil
	}
	return []inbound.Inbound{inb}
}

// GetInboundMeta returns chain and visibility metadata for the default inbound
// when tag matches and the inbound is enabled.
func (sc *SnellContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	if tag != defaultInboundTag {
		return contracts.InboundMeta{}, false
	}
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	groups := cloneStringSlice(sc.groups)
	remark := sc.remark
	sc.mu.Unlock()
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
// without restarting the snell process, persists the change (rolling back on
// store error), and immediately reconciles user forward rules.
func (sc *SnellContainer) SetInboundGroups(tag string, groups []string) error {
	if tag != defaultInboundTag {
		return fmt.Errorf("snell: inbound %q not found", tag)
	}
	normalized, err := contracts.NormalizeGroups(groups)
	if err != nil {
		return err
	}

	sc.persistMu.Lock()
	sc.mu.Lock()
	if !sc.inboundEnabled {
		sc.mu.Unlock()
		sc.persistMu.Unlock()
		return fmt.Errorf("snell: inbound %q is disabled", tag)
	}
	prevGroups := cloneStringSlice(sc.groups)
	sc.groups = cloneStringSlice(normalized)
	if sc.inbound != nil {
		sc.inbound.SetGroups(normalized)
	}
	sc.mu.Unlock()

	if err := sc.saveInboundConfig(); err != nil {
		sc.mu.Lock()
		sc.groups = prevGroups
		if sc.inbound != nil {
			sc.inbound.SetGroups(prevGroups)
		}
		sc.mu.Unlock()
		sc.persistMu.Unlock()
		return fmt.Errorf("snell: persist groups for %q: %w", tag, err)
	}
	sc.persistMu.Unlock()

	sc.reconcileUsers()
	return nil
}

// FastAddInbound enables the default inbound: validates that chain mode is not
// requested, normalizes optional groups and remark, persists the state
// (rolling back on store error), and reconciles forward rules for all current users.
func (sc *SnellContainer) FastAddInbound(tag string, params map[string]any) error {
	meta, err := parseFastAddMetaParams(params, sc.ValidateChainURI)
	if err != nil {
		return err
	}
	if tag != defaultInboundTag {
		return fmt.Errorf("snell: only the default inbound %q is supported", defaultInboundTag)
	}

	sc.persistMu.Lock()
	sc.mu.Lock()
	prevEnabled := sc.inboundEnabled
	prevGroups := cloneStringSlice(sc.groups)
	prevRemark := sc.remark
	sc.inboundEnabled = true
	sc.groups = cloneStringSlice(meta.groups)
	sc.remark = meta.remark
	if sc.inbound != nil {
		sc.inbound.SetEnabled(true)
		sc.inbound.SetMeta(meta.groups, meta.remark)
	}
	sc.mu.Unlock()

	if err := sc.saveInboundConfig(); err != nil {
		sc.mu.Lock()
		sc.inboundEnabled = prevEnabled
		sc.groups = prevGroups
		sc.remark = prevRemark
		if sc.inbound != nil {
			sc.inbound.SetEnabled(prevEnabled)
			sc.inbound.SetMeta(prevGroups, prevRemark)
		}
		sc.mu.Unlock()
		sc.persistMu.Unlock()
		return fmt.Errorf("snell: save inbound config on enable: %w", err)
	}
	sc.persistMu.Unlock()

	sc.reconcileUsers()
	return nil
}

// UserEventChannel returns the container's channel for receiving user events.
func (sc *SnellContainer) UserEventChannel() <-chan usermanager.UserEvent {
	return sc.userEventCh
}

// forwardUserEvents forwards events from UserManager to local channel.
func (sc *SnellContainer) forwardUserEvents(source <-chan usermanager.UserEvent) {
	defer sc.forwardWg.Done()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return
			}
			if sc.userEventCh != nil {
				select {
				case sc.userEventCh <- event:
				default:
				}
			}
		case <-sc.forwardStopCh:
			return
		}
	}
}

// startUserEventHandler starts a goroutine to process user events from the
// channel. The goroutine belongs to the given lifecycle session: it exits on
// session cancel and is restarted by the next generation's run hook, so user
// event handling survives Stop→Start cycles (e.g. the Update() restart path).
func (sc *SnellContainer) startUserEventHandler(s *lifecycleSession) {
	if sc.userEventCh == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-s.ctx.Done():
				return
			case event := <-sc.userEventCh:
				sc.handleUserEvent(event)
			}
		}
	}()
}

// handleUserEvent processes a single user event.
//
// Concurrency: addedUsers is guarded by sc.mu. The lock is held only around
// map/field reads/writes so that userMgr.GetBindPort / ReleaseBindPort (which
// take their own locks and may be slow) run without it. GetBindPort is
// idempotent, so a TOCTOU race where two callers both see !exists and both
// invoke GetBindPort is still correct.
func (sc *SnellContainer) handleUserEvent(event usermanager.UserEvent) {
	if sc.userMgr == nil {
		return
	}
	switch event.Type {
	case usermanager.UserEventAdd, usermanager.UserEventUpdate:
		sc.mu.Lock()
		enabled := sc.inboundEnabled
		groups := cloneStringSlice(sc.groups)
		sc.mu.Unlock()

		if !enabled || !sc.userMgr.CanUserAccessInbound(event.User, groups) {
			sc.revokeUserForwardRule(event.Username, "access denied")
			return
		}
		sc.ensureUserForwardRule(event.Username, event.User, groups)

	case usermanager.UserEventRemove, usermanager.UserEventExpire:
		sc.revokeUserForwardRule(event.Username, "remove")
	}
}

func (sc *SnellContainer) ensureUserForwardRule(username string, user *contracts.User, checkedGroups []string) {
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	_, exists := sc.addedUsers[username]
	targetPort := uint32(sc.cfg.Port)
	sc.mu.Unlock()
	if !enabled || exists {
		return
	}
	port, err := sc.userMgr.GetBindPort(usermanager.GetBindPortRequest{
		Username:      username,
		ContainerType: contracts.ContainerSnell,
		InboundTag:    defaultInboundTag,
		TargetPort:    targetPort,
		Protocol:      contracts.ProtocolSnell,
	})
	if err != nil {
		slog.Error("snell: allocate port failed", "user", username, "err", err)
		return
	}

	// Re-check under mu in case RemoveInboundConfig or SetInboundGroups
	// narrowed access while GetBindPort was running unlocked.
	sc.mu.Lock()
	enabledAfter := sc.inboundEnabled
	groupsAfter := cloneStringSlice(sc.groups)
	if enabledAfter && stringSlicesEqual(checkedGroups, groupsAfter) {
		sc.addedUsers[username] = struct{}{}
		sc.mu.Unlock()
		return
	}
	sc.mu.Unlock()

	if !enabledAfter || !sc.userMgr.CanUserAccessInbound(user, groupsAfter) {
		if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: username,
			BindPort: port,
		}); err != nil {
			slog.Error("snell: release port after concurrent access change failed", "user", username, "err", err)
		}
		return
	}

	sc.mu.Lock()
	if sc.inboundEnabled {
		sc.addedUsers[username] = struct{}{}
	}
	sc.mu.Unlock()
}

func (sc *SnellContainer) revokeUserForwardRule(username, reason string) {
	sc.mu.Lock()
	targetPort := uint32(sc.cfg.Port)
	delete(sc.addedUsers, username)
	sc.mu.Unlock()
	port, ok := sc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
	if !ok {
		return
	}
	if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
		Username: username,
		BindPort: port,
	}); err != nil {
		slog.Error("snell: release port failed", "user", username, "reason", reason, "err", err)
	}
}

// saveInboundConfig persists the SnellInbound config to store via inb.ToNative().
func (sc *SnellContainer) saveInboundConfig() error {
	if sc.storeMgr == nil {
		return nil
	}

	sc.mu.Lock()
	inb := sc.inbound
	if inb == nil {
		inb = NewSnellInboundFromConfig(sc.cfg)
		inb.SetPSK(sc.psk)
		inb.SetEnabled(sc.inboundEnabled)
		inb.SetMeta(sc.groups, sc.remark)
		sc.inbound = inb
	}
	groups := cloneStringSlice(sc.groups)
	remark := sc.remark
	sc.mu.Unlock()

	nativeJSON, err := inb.ToNative()
	if err != nil {
		return fmt.Errorf("snell: marshal inbound config: %w", err)
	}

	rec := &store.InboundRecord{
		Tag:           defaultInboundTag,
		ContainerType: string(contracts.ContainerSnell),
		CertSource:    "none",
		NativeJSON:    nativeJSON,
		InboundType:   string(contracts.InboundTypeDirect),
		Groups:        groups,
		Remark:        remark,
	}
	return sc.storeMgr.InboundStore().Save(rec)
}

func (sc *SnellContainer) setInboundDisabledLocked() {
	sc.mu.Lock()
	sc.inboundEnabled = false
	if sc.inbound != nil {
		sc.inbound.SetEnabled(false)
	}
	sc.mu.Unlock()
}

// restoreInboundConfig restores the inbound config from store via FromNative.
// Fails closed (disables the inbound and returns an error) whenever the
// persisted record cannot be loaded, decoded, or its groups are invalid.
func (sc *SnellContainer) restoreInboundConfig() error {
	if sc.storeMgr == nil {
		return nil
	}

	rec, err := sc.storeMgr.InboundStore().Get(defaultInboundTag)
	if err != nil {
		sc.setInboundDisabledLocked()
		return fmt.Errorf("snell: load inbound record %q: %w", defaultInboundTag, err)
	}
	if rec == nil || rec.ContainerType != string(contracts.ContainerSnell) {
		return nil
	}

	restored, err := FromNative(rec.NativeJSON)
	if err != nil {
		sc.setInboundDisabledLocked()
		return err
	}
	if restored.Tag() != defaultInboundTag {
		sc.setInboundDisabledLocked()
		return fmt.Errorf("snell: stored inbound tag %q does not match %q", restored.Tag(), defaultInboundTag)
	}

	groups, groupErr := contracts.NormalizeGroups(rec.Groups)
	if groupErr != nil {
		sc.setInboundDisabledLocked()
		return fmt.Errorf("snell: normalize restored groups: %w", groupErr)
	}

	sc.mu.Lock()
	if sc.cfg.explicitPort && sc.cfg.Port > 0 {
		restored.SetPort(uint32(sc.cfg.Port))
	} else if restored.Port() > 0 {
		sc.cfg.Port = int(restored.Port())
	} else if sc.cfg.Port > 0 {
		restored.SetPort(uint32(sc.cfg.Port))
	}
	if sc.cfg.explicitPSK && sc.cfg.PSK != "" {
		sc.psk = sc.cfg.PSK
		restored.SetPSK(sc.cfg.PSK)
	} else if psk := restored.PSK(); psk != "" {
		sc.cfg.PSK = psk
		sc.psk = psk
	} else if sc.psk != "" {
		restored.SetPSK(sc.psk)
	}
	if sc.cfg.explicitVersion && sc.cfg.Version != "" {
		restored.SetVersion(sc.cfg.Version)
	} else if ver := restored.Version(); ver != "" {
		sc.cfg.Version = ver
	} else if sc.cfg.Version != "" {
		restored.SetVersion(sc.cfg.Version)
	}
	if sc.cfg.explicitListen && sc.cfg.Listen != "" {
		restored.SetConfiguredListen(sc.cfg.Listen)
	} else if cl := restored.ConfiguredListen(); cl != "" {
		sc.cfg.Listen = cl
	} else if sc.cfg.Listen != "" {
		restored.SetConfiguredListen(sc.cfg.Listen)
	}
	if sc.cfg.explicitObfs {
		restored.SetObfs(sc.cfg.Obfs)
		if sc.cfg.Obfs == "" && !sc.cfg.explicitObfsHost {
			sc.cfg.ObfsHost = ""
			restored.SetObfsHost("")
		}
	} else if obfs := restored.Obfs(); obfs != "" {
		sc.cfg.Obfs = obfs
	} else if sc.cfg.Obfs != "" {
		restored.SetObfs(sc.cfg.Obfs)
	}
	if sc.cfg.explicitObfsHost {
		restored.SetObfsHost(sc.cfg.ObfsHost)
	} else if obfsHost := restored.ObfsHost(); obfsHost != "" {
		sc.cfg.ObfsHost = obfsHost
	} else if sc.cfg.ObfsHost != "" {
		restored.SetObfsHost(sc.cfg.ObfsHost)
	}
	sc.inboundEnabled = restored.Enabled()
	sc.groups = groups
	sc.remark = rec.Remark
	restored.SetMeta(groups, rec.Remark)
	sc.inbound = restored
	sc.mu.Unlock()
	return nil
}

// GetUserSubscriptions returns a subscription spec with the snell PSK.
// Returns nil when the inbound is disabled or the user is not authorized.
func (sc *SnellContainer) GetUserSubscriptions(req contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	if sc.userMgr == nil {
		return nil, nil
	}
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	groups := cloneStringSlice(sc.groups)
	remark := sc.remark
	targetPort := uint32(sc.cfg.Port)
	psk := sc.psk
	version := sc.cfg.Version
	obfs := sc.cfg.Obfs
	obfsHost := sc.cfg.ObfsHost
	if sc.inbound != nil {
		if version == "" {
			version = sc.inbound.Version()
		}
		if obfs == "" && !sc.cfg.explicitObfs {
			obfs = sc.inbound.Obfs()
		}
		if obfsHost == "" && !sc.cfg.explicitObfsHost {
			obfsHost = sc.inbound.ObfsHost()
		}
	}
	sc.mu.Unlock()
	if !enabled {
		return nil, nil
	}
	if !sc.userMgr.CanUserAccessInboundByUsername(req.User.Username, groups) {
		return nil, nil
	}
	port, ok := sc.userMgr.GetUserPortByDst(req.User.Username, targetPort)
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
		nodeName = "snell"
	}

	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Host), "["), "]")
	verNum := parseSnellVersionNumber(version)
	effObfs, effObfsHost := effectiveSnellObfs(verNum, obfs, obfsHost)
	uri := (&codec.SnellNode{
		NodeName: nodeName,
		Host:     host,
		Port:     port,
		PSK:      psk,
		Version:  verNum,
		Obfs:     effObfs,
		ObfsHost: effObfsHost,
	}).Encode()

	ext := map[string]any{
		"version": verNum,
	}
	if effObfs != "" {
		ext["obfs"] = effObfs
	}
	if effObfsHost != "" {
		ext["obfs_host"] = effObfsHost
	}

	spec := contracts.SubscriptionSpec{
		Protocol:   contracts.ProtocolSnell,
		Host:       host,
		Port:       port,
		Password:   psk,
		NodeName:   nodeName,
		InboundTag: defaultInboundTag,
		Username:   req.User.Username,
		URI:        uri,
		Extensions: ext,
	}
	return []contracts.SubscriptionSpec{spec}, nil
}

// Restore rebuilds forward rules for all existing users after restart.
func (sc *SnellContainer) Restore(ctx context.Context) error {
	sc.persistMu.Lock()
	err := sc.restoreInboundConfig()
	sc.persistMu.Unlock()
	if err != nil {
		slog.Error("snell: restore inbound config failed; keeping inbound disabled (fail-closed)", "err", err)
	}
	sc.reconcileUsers()
	return err
}

// reconcileUsers syncs all active users from UserManager to ensure forward rules
// exist only for users passing CanUserAccessInbound (inbound groups override
// node default groups when non-empty).
// GetBindPort is idempotent: if the relay already exists it returns the port;
// if PortMappings has a stale record (relay dead after restart) it recreates the relay.
//
// Concurrency: may run concurrently with handleUserEvent. All sc.addedUsers
// reads/writes happen under sc.mu; userMgr calls run without sc.mu held.
func (sc *SnellContainer) reconcileUsers() {
	if sc.userMgr == nil {
		return
	}

	sc.reconcileMu.Lock()
	defer sc.reconcileMu.Unlock()

	users := sc.userMgr.ListAllUsers()

	// Snapshot tracked usernames, enabled flag, groups, and targetPort under the lock.
	sc.mu.Lock()
	enabled := sc.inboundEnabled
	groups := cloneStringSlice(sc.groups)
	targetPort := uint32(sc.cfg.Port)
	tracked := make([]string, 0, len(sc.addedUsers))
	for username := range sc.addedUsers {
		tracked = append(tracked, username)
	}
	sc.mu.Unlock()

	// Build a set of permitted usernames using per-inbound CanUserAccessInbound
	// (explicit inbound groups override node default groups).
	allowedSet := make(map[string]struct{}, len(users))
	if enabled {
		for _, u := range users {
			if sc.userMgr.CanUserAccessInbound(u, groups) {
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
		sc.mu.Lock()
		delete(sc.addedUsers, username)
		sc.mu.Unlock()
		port, ok := sc.userMgr.GetUserPortByDstForCleanup(username, targetPort)
		if ok {
			if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
				Username: username,
				BindPort: port,
			}); err != nil {
				slog.Warn("snell: reconcile release port failed", "user", username, "err", err)
			}
		}
	}

	// Defense-in-depth: revoke any active forward rules in ForwardManager that
	// belong to this inbound for users not in allowedSet (e.g. out-of-band rules).
	if fm := sc.userMgr.GetForwardManager(); fm != nil {
		for _, r := range fm.GetAllRules() {
			if r == nil || r.ContainerType != contracts.ContainerSnell || r.InboundTag != defaultInboundTag {
				continue
			}
			if _, allowed := allowedSet[r.Username]; allowed {
				continue
			}
			sc.mu.Lock()
			delete(sc.addedUsers, r.Username)
			sc.mu.Unlock()
			if r.ListenPort != 0 {
				if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
					Username: r.Username,
					BindPort: r.ListenPort,
				}); err != nil {
					slog.Warn("snell: reconcile release active rule failed", "user", r.Username, "err", err)
				}
			}
		}
	}

	// Add users that are permitted but not yet tracked (only when inbound is enabled).
	if enabled {
		for _, user := range users {
			if _, allowed := allowedSet[user.Username]; !allowed {
				continue
			}
			sc.mu.Lock()
			_, exists := sc.addedUsers[user.Username]
			sc.mu.Unlock()
			if exists {
				continue
			}
			port, err := sc.userMgr.GetBindPort(usermanager.GetBindPortRequest{
				Username:      user.Username,
				ContainerType: contracts.ContainerSnell,
				InboundTag:    defaultInboundTag,
				TargetPort:    targetPort,
				Protocol:      contracts.ProtocolSnell,
			})
			if err != nil {
				slog.Warn("snell: reconcile forward rule failed", "user", user.Username, "err", err)
				continue
			}
			sc.mu.Lock()
			enabledAfter := sc.inboundEnabled
			groupsAfter := cloneStringSlice(sc.groups)
			if enabledAfter && stringSlicesEqual(groups, groupsAfter) {
				sc.addedUsers[user.Username] = struct{}{}
				sc.mu.Unlock()
				continue
			}
			sc.mu.Unlock()

			if !enabledAfter || !sc.userMgr.CanUserAccessInbound(user, groupsAfter) {
				if err := sc.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
					Username: user.Username,
					BindPort: port,
				}); err != nil {
					slog.Warn("snell: reconcile release port after concurrent access change failed", "user", user.Username, "err", err)
				}
				continue
			}
			sc.mu.Lock()
			if sc.inboundEnabled {
				sc.addedUsers[user.Username] = struct{}{}
			}
			sc.mu.Unlock()
		}
	}
}

// startReconcileLoop starts the periodic user reconciliation goroutine.
func (sc *SnellContainer) startReconcileLoop() {
	if sc.userMgr == nil {
		return
	}

	stopCh := make(chan struct{})
	sc.reconcileStopCh = stopCh
	sc.reconcileWg.Add(1)

	go func(stopCh <-chan struct{}) {
		defer sc.reconcileWg.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				sc.reconcileUsers()
			case <-stopCh:
				return
			}
		}
	}(stopCh)
}

// stopReconcileLoop stops the periodic user reconciliation goroutine gracefully.
func (sc *SnellContainer) stopReconcileLoop() {
	if sc.reconcileStopCh != nil {
		close(sc.reconcileStopCh)
		sc.reconcileWg.Wait()
		sc.reconcileStopCh = nil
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
			return out, fmt.Errorf("snell: invalid chain_uri type %T: expected string", rawURI)
		}
		chainURI = strings.TrimSpace(s)
	}

	if rawType, ok := params["inbound_type"]; ok && rawType != nil {
		s, ok := rawType.(string)
		if !ok {
			return out, fmt.Errorf("snell: invalid inbound_type type %T: expected string", rawType)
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
			return out, fmt.Errorf("snell: invalid groups: %w", err)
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
			return out, fmt.Errorf("snell: invalid remark type %T: expected string", rawRemark)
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

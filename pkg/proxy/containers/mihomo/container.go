package mihomo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/proxy/tools/process"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/store"
)

// pushConfigTimeout bounds how long a REST PUT /configs may take. On
// localhost even a 1k-listener yaml should land in well under a second;
// 10 seconds leaves head-room for warm-up and slow disks without hiding a
// truly broken mihomo.
const pushConfigTimeout = 10 * time.Second

// reconcileInterval is the period of the background reconcile loop. 30s
// matches xray/snell; long enough that drift detection stays cheap, short
// enough that a missed UserEvent (channel full, transient error) converges
// within a user-noticeable window.
const reconcileInterval = 30 * time.Second

// MihomoContainer implements the Container interface for mihomo.
//
// Concurrency model:
//   - mu (RWMutex) guards runner / restClient / cachedVersion. Only held
//     around field assignments, never across I/O.
//   - inboundsMu (Mutex) guards the inbounds map AND serialises REST pushes
//     into mihomo. Held across PutConfigs so callers see "mutate then push"
//     as one atomic step — at the cost of Get/List briefly blocking on any
//     in-flight push. Acceptable because push is localhost-fast and reads
//     are not on a hot path.
//   - Per-inbound addedUsers (in MihomoInbound.addedUsersMu) is independent
//     of both locks above. See xray/exec_runner.go for the same model.
type MihomoContainer struct {
	*container.BaseContainer
	cfg MihomoConfig

	mu            sync.RWMutex
	runner        *process.Runner
	restClient    *RESTClient
	cachedVersion string

	inboundsMu     sync.Mutex
	inbounds       map[string]*MihomoInbound
	outbounds      map[string]contracts.OutboundSpec
	routingRules   map[string]contracts.RoutingRuleSpec
	remoteResolved map[string]*routing.ParsedRuleSet

	storeMgr *store.StoreManager

	// portClaimer is the shared port authority. Ports for mihomo's own
	// 127.0.0.1 listeners are claimed here; the public relay in front of a
	// listener is separate and goes through UserManager.GetBindPort ->
	// forward.AddRule. nil in unit tests, which then skip claiming.
	portClaimer container.PortClaimer

	// updater handles the download → verify → swap → restart flow used by
	// both Update() and the Start-time auto-download path. nil when
	// AutoDownload=false and no explicit updater was injected — in that case
	// Update() returns ErrNotSupported and a missing binary at Start fails.
	updater *Updater

	// User event + reconcile plumbing. All populated by WithUserManager at
	// construction time; nil if no user manager is provided (unit tests
	// that exercise only inbound CRUD).
	userMgr       *usermanager.UserManager
	userEventCh   chan usermanager.UserEvent
	userMgrSubCh  <-chan usermanager.UserEvent // kept for Unsubscribe on Close
	forwardStopCh chan struct{}                // closed on Close to drain forwardUserEvents

	reconcileStopCh chan struct{}
	reconcileWg     sync.WaitGroup

	// userEventHandlerStarted makes startUserEventHandler idempotent so a
	// Start() retry (BaseContainer reverts to Stopped on run-hook failure
	// without calling the stop hook) doesn't spawn a second consumer on
	// userEventCh. Guarded by mu; written only by startUserEventHandler.
	userEventHandlerStarted bool

	// closeOnce makes Close safe to call from multiple goroutines
	// concurrently — the naive "select + close" is not actually idempotent
	// against concurrent callers (two callers can both observe default
	// and race to close, panicking on the second call).
	closeOnce sync.Once
	closeWg   sync.WaitGroup
	closed    bool

	lifecycleMu sync.Mutex
	session     *mihomoSession

	// safePathRoots feeds mihomo's SAFE_PATHS env var at process start.
	// mihomo refuses config paths that aren't under $PWD (the -d DataDir)
	// or under one of these extra roots. Use WithSafePathRoots to include
	// e.g. the certmgr storage directory so trojan cert paths resolved
	// via domain → certmgr don't get rejected at config parse time.
	// DataDir itself is always trusted by mihomo without needing to be
	// listed here.
	safePathRoots []string
}

var (
	_ container.ChainCapable        = (*MihomoContainer)(nil)
	_ container.InboundGroupUpdater = (*MihomoContainer)(nil)
	_ container.InboundMetaProvider = (*MihomoContainer)(nil)
	_ container.OutboundManager     = (*MihomoContainer)(nil)
	_ container.RoutingRuleManager  = (*MihomoContainer)(nil)
	_ container.StateProvider       = (*MihomoContainer)(nil)
)

// MihomoOption configures optional dependencies at construction time.
type MihomoOption func(*MihomoContainer)

// WithStoreMgr wires the inbound store so FastAddInbound/RemoveInboundConfig
// persist their effect across restarts. When omitted, state is kept in
// memory only — OK for tests, never OK in production.
func WithStoreMgr(sm *store.StoreManager) MihomoOption {
	return func(c *MihomoContainer) { c.storeMgr = sm }
}

// WithPortClaimer wires the process-wide port authority. Every listener port
// mihomo binds is claimed there, so no forward rule can be handed a port a
// mihomo listener already owns (and vice versa). Unset in unit tests that only
// exercise inbound CRUD, in which case ports are taken at face value.
func WithPortClaimer(pc container.PortClaimer) MihomoOption {
	return func(c *MihomoContainer) { c.portClaimer = pc }
}

// WithUserManager wires the user manager so user-event-driven forward rule
// CRUD works. Subscribes eagerly at construction (not at Start) so that
// events emitted during the pre-Start window are buffered into the
// container's local channel rather than dropped. Matches xray's pattern.
func WithUserManager(um *usermanager.UserManager) MihomoOption {
	return func(c *MihomoContainer) { c.userMgr = um }
}

// WithUpdater injects a pre-built updater, overriding the default constructed
// from MihomoConfig.AutoDownload. Primary use: tests wiring fake release
// clients / downloaders / swappers. Production wiring relies on
// AutoDownload=true and the default constructor.
func WithUpdater(u *Updater) MihomoOption {
	return func(c *MihomoContainer) { c.updater = u }
}

// WithSafePathRoots extends mihomo's SAFE_PATHS whitelist. Pass the
// certmgr storage root (via certmgmtservice.Manager.Path()) so cert
// paths resolved through the domain → certmgr source don't get rejected
// by mihomo's config-time path safety check. Multiple roots are joined
// with the OS PATH separator (":" on Unix) at process start.
// Empty / non-existent paths are filtered out; calling with nothing is
// a no-op (DataDir is always implicitly trusted by mihomo).
func WithSafePathRoots(roots ...string) MihomoOption {
	return func(c *MihomoContainer) {
		for _, r := range roots {
			if r == "" {
				continue
			}
			c.safePathRoots = append(c.safePathRoots, r)
		}
	}
}

// CertScratchDir is where externally-supplied TLS cert material (PEM
// content, self-signed) should be written when it needs to be referenced
// by a mihomo inbound. Returns the DataDir: mihomo trusts DataDir paths
// without needing SAFE_PATHS entries, and the directory is guaranteed to
// exist after Start. Satisfies the pkg/rpc/server CertScratchDirProvider
// interface that the FastAdd RPC handler uses to pick a write location
// for PEM/self-signed material at normalisation time.
func (c *MihomoContainer) CertScratchDir() string { return c.cfg.DataDir }

type mihomoHooks struct {
	c *MihomoContainer
}

// GetRunFunc returns the run/stop hooks invoked by BaseContainer.Start/Stop.
// The run sequence:
//  1. Start the user-event handler goroutine FIRST so events buffered in
//     userEventCh get drained promptly; no-op when userMgr wasn't provided.
//  2. Start the periodic reconcile loop (same no-op rule).
//  3. Bring the mihomo process up.
//  4. Replay persisted inbounds via REST.
//  5. One-shot reconcileUsers to wire forward rules for any users that
//     existed before Start.
//
// Failures past step 3 tear down the process so the container doesn't sit
// half-configured. The event handler / reconcile loop are intentionally not
// torn down on intermediate failure: the goroutines are cheap, and a later
// Start() retry doesn't need to re-subscribe.
type mihomoSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (h *mihomoHooks) GetRunFunc() (func() error, func() error) {
	run := func() error {
		s := &mihomoSession{}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		h.c.lifecycleMu.Lock()
		if old := h.c.session; old != nil {
			old.cancel()
		}
		h.c.session = s
		h.c.lifecycleMu.Unlock()

		h.c.startUserEventHandlerWithSession(s)
		h.c.startReconcileLoopWithSession(s)

		cleanupSession := func() {
			h.c.stopReconcileLoop()
			h.c.lifecycleMu.Lock()
			if h.c.session == s {
				h.c.session = nil
			}
			h.c.lifecycleMu.Unlock()
			s.cancel()
			s.wg.Wait()
		}

		if err := h.c.startProcess(); err != nil {
			cleanupSession()
			return err
		}
		if err := h.c.restoreAndPushInboundsWithContext(s.ctx); err != nil {
			cleanupSession()
			_ = h.c.stopProcess()
			return fmt.Errorf("mihomo: restore inbounds after start: %w", err)
		}
		h.c.reconcileUsers()
		return nil
	}
	stop := func() error {
		h.c.stopReconcileLoop()
		h.c.lifecycleMu.Lock()
		s := h.c.session
		h.c.session = nil
		h.c.lifecycleMu.Unlock()
		if s != nil {
			s.cancel()
			s.wg.Wait()
		}
		return h.c.stopProcess()
	}
	return run, stop
}

// NewMihomoContainer builds a MihomoContainer from the given config and options.
func NewMihomoContainer(cfg MihomoConfig, opts ...MihomoOption) (*MihomoContainer, error) {
	c := &MihomoContainer{
		cfg:            cfg,
		inbounds:       make(map[string]*MihomoInbound),
		outbounds:      make(map[string]contracts.OutboundSpec),
		routingRules:   make(map[string]contracts.RoutingRuleSpec),
		remoteResolved: make(map[string]*routing.ParsedRuleSet),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.BaseContainer = container.NewBaseContainer(contracts.ContainerMihomo, &mihomoHooks{c: c})

	// Build the updater once BaseContainer is wired so we can pass c as the
	// ProcessController without risk of calling Start/Stop on a half-built
	// container. Skipped when WithUpdater already injected one (test paths)
	// or when AutoDownload is explicitly disabled.
	//
	// DownloadDir defaults to cfg.DataDir (already writable by mihomo) rather
	// than filepath.Dir(cfg.BinaryPath). The binary's parent is often
	// /usr/local/bin, which is read-only on hardened / immutable hosts and
	// pollutes a system directory with 30MB .gz scratch files when writable.
	// DataDir is mihomo's own home and always writable.
	if c.updater == nil && cfg.AutoDownload {
		downloadDir := cfg.DataDir
		if downloadDir == "" {
			downloadDir = "/tmp"
		}
		updater, err := NewUpdater(UpdaterConfig{
			BinaryPath:  cfg.BinaryPath,
			DownloadDir: downloadDir,
		})
		if err != nil {
			return nil, fmt.Errorf("mihomo: init updater: %w", err)
		}
		updater.SetProcessController(&mihomoProcessController{c: c})
		c.updater = updater
	}

	// Subscribe to user events eagerly so early events (added between
	// construction and Start) are buffered rather than lost. Buffer size
	// matches xray; the forwardUserEvents goroutine drops when full.
	// forwardStopCh is held so Close() can terminate the goroutine;
	// userMgrSubCh is held so Close() can Unsubscribe from UserManager.
	// (xray leaks this goroutine today — mihomo chooses to provide a
	// clean shutdown path instead.)
	if c.userMgr != nil {
		c.userEventCh = make(chan usermanager.UserEvent, 100)
		c.forwardStopCh = make(chan struct{})
		c.userMgrSubCh = c.userMgr.Subscribe()
		c.closeWg.Add(1)
		go c.forwardUserEvents(c.userMgrSubCh)
	}

	return c, nil
}

// Close tears down the user-event subscription and the forwardUserEvents
// goroutine started at construction. Safe to call multiple times (via
// sync.Once) AND from concurrent goroutines; safe when WithUserManager
// was never passed. Intended for production shutdown AND tests that
// construct MihomoContainer via WithUserManager — without Close, the
// goroutine and UserManager subscription leak for the process lifetime.
//
// Close does NOT stop the reconcile loop or the mihomo process; those are
// the Start/Stop lifecycle's responsibility. Use Stop first if the
// container is running, then Close.
//
// Lock discipline: mu is held only while reading+clearing the channel and
// subscription references. The UserManager.Unsubscribe call runs outside
// the lock — Unsubscribe is lock-only today, but holding mu across an
// external call violates the "never across I/O" invariant documented on
// the MihomoContainer struct and would risk future deadlock if
// UserManager grows a callback into container code.
func (c *MihomoContainer) Close() {
	c.closeOnce.Do(func() {
		// Don't nil forwardStopCh after close — forwardUserEvents reads
		// the field from its own goroutine in a select, and a concurrent
		// nil-write would race the read even though the goroutine is about
		// to return. The sync.Once already prevents double-close, so the
		// field can safely remain set to the (now-closed) channel.
		c.mu.Lock()
		c.closed = true
		stopCh := c.forwardStopCh
		sub := c.userMgrSubCh
		c.userMgrSubCh = nil
		reconcileStopCh := c.reconcileStopCh
		c.reconcileStopCh = nil
		c.mu.Unlock()

		c.lifecycleMu.Lock()
		s := c.session
		c.session = nil
		c.lifecycleMu.Unlock()
		if s != nil {
			s.cancel()
		}

		if reconcileStopCh != nil {
			close(reconcileStopCh)
		}
		if s != nil {
			s.wg.Wait()
		}
		c.reconcileWg.Wait()

		if stopCh != nil {
			close(stopCh)
		}
		if c.userMgr != nil && sub != nil {
			c.userMgr.Unsubscribe(sub)
		}
		c.closeWg.Wait()
	})
}

func (c *MihomoContainer) isClosed() bool {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	return closed
}

func (c *MihomoContainer) ensureSession() *mihomoSession {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.session == nil {
		s := &mihomoSession{}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		c.session = s
	}
	return c.session
}

func (c *MihomoContainer) Init(_ any) error { return nil }

// Reload re-pushes the current in-memory listener set to mihomo without
// restarting the process. This is the cert / shared-credential hot-update
// path: after mutating a MihomoInbound's SharedCred (or any field reflected
// in profilegen), call Reload to send the new yaml. mihomo's
// PatchInboundListeners compares each named listener's Config.Equal;
// listeners whose yaml text changed are Close()d and Listen()ed anew (their
// live TCP connections drop), while untouched listeners keep running.
//
// No-op when the container isn't running (pushConfig short-circuits on a
// nil restClient) — the current state is already the "about to be pushed"
// state, and Start will push it at process-ready time.
func (c *MihomoContainer) Reload() error      { return c.pushConfig() }
func (c *MihomoContainer) ConfigFile() string { return c.cfg.ConfigFilePath }

// SupportsChainOutbound reports that mihomo supports 1:1 per-inbound chained outbounds.
func (c *MihomoContainer) SupportsChainOutbound() bool { return true }

// ValidateChainURI verifies that rawURI parses cleanly and can be rendered as a
// mihomo proxies[] outbound entry.
func (c *MihomoContainer) ValidateChainURI(rawURI string) error {
	spec, err := chain.ParseURI(rawURI)
	if err != nil {
		return err
	}
	if _, err := chain.RenderMihomoProxy("__validate__", spec); err != nil {
		return err
	}
	return nil
}

// GetInboundMeta returns the chain and access-group metadata for tag,
// with a cloned Groups slice and ChainRef. For chain inbounds bound via
// OutboundTag, ChainOutboundURI and ChainRef are enriched dynamically from
// the referenced outbound spec.
func (c *MihomoContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	c.inboundsMu.Lock()
	inb, exists := c.inbounds[tag]
	if !exists {
		c.inboundsMu.Unlock()
		return contracts.InboundMeta{}, false
	}
	meta := c.enrichInboundMetaLocked(inb.Meta())
	c.inboundsMu.Unlock()
	return meta, true
}

func (c *MihomoContainer) enrichInboundMetaLocked(meta contracts.InboundMeta) contracts.InboundMeta {
	if meta.OutboundTag != "" {
		if ob, ok := c.outbounds[meta.OutboundTag]; ok {
			meta.ChainOutboundURI = ob.URI
			meta.ChainRef = ob.ChainRef.Clone()
		}
	}
	return meta
}

// SetInboundGroups updates an inbound's access groups in memory and
// InboundStore without reloading the mihomo process, then runs bidirectional
// user reconciliation so ports are allocated or revoked immediately.
func (c *MihomoContainer) SetInboundGroups(tag string, groups []string) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	normalized, err := contracts.NormalizeGroups(groups)
	if err != nil {
		return fmt.Errorf("mihomo: %w", err)
	}

	c.inboundsMu.Lock()
	inb, exists := c.inbounds[tag]
	if !exists {
		c.inboundsMu.Unlock()
		return fmt.Errorf("mihomo: inbound %q not found", tag)
	}

	prevGroups := inb.GetGroups()
	inb.SetGroups(normalized)
	if err := c.persistInbound(inb); err != nil {
		inb.SetGroups(prevGroups)
		c.inboundsMu.Unlock()
		return fmt.Errorf("mihomo: persist groups for inbound %q: %w", tag, err)
	}
	c.inboundsMu.Unlock()

	c.reconcileUsersForInbound(tag)
	return nil
}

// Restore is the Restorable capability entry point invoked by
// container.ContainerMgr.StartAll after Start() returns. It rebuilds the
// in-memory inbound map from the InboundStore and converges forward rules
// for every visible user.
//
// The Start hook already runs restoreAndPushInbounds + reconcileUsers on
// process-ready (so the container is functional without an external Restore
// call — matching hysteria/snell). Restore therefore serves two purposes:
//
//  1. Fulfils the Restorable contract so ContainerMgr.StartAll drives it
//     after Start, matching the framework expectation and giving operators
//     an explicit RestoreAll entry point.
//  2. Runs a second idempotent pass: restoreAndPushInbounds clears the map
//     and reloads from store (covering the case where store state changed
//     between Start and Restore), and reconcileUsers converges any user
//     drift (e.g. a visibility event that arrived mid-Start).
//
// Both helpers are idempotent by construction: the PUT /configs uses
// name-keyed diff so an unchanged set of listeners is a no-op on the mihomo
// side, and reconcileUsers uses addedUsers tracking + UserManager.GetBindPort
// (idempotent) / ReleaseBindPort (idempotent). Running twice costs one REST
// round-trip + a user-set walk; a third run would be the same.
//
// Post-condition on failure: if restoreAndPushInbounds returns an error, the
// in-memory map has ALREADY been repopulated from the store but mihomo
// didn't accept the configuration. We intentionally do NOT roll the map
// back — the next reconcileDrift tick (every 30s) retries pushConfig against
// the same map state, so a transient REST failure self-heals within one
// tick. Callers that need "either fully applied or fully unchanged" semantics
// should retry Restore until it returns nil.
//
// Concurrency: Restore is designed for quiescent windows (StartAll, or an
// operator-triggered RestoreAll). Under live traffic, a concurrent
// snapshotInbounds that captures a *MihomoInbound pointer before Restore's
// clear+repopulate might continue operating on the pre-Restore object.
// handleUserEvent using that stale pointer is idempotent at the forward
// layer (GetBindPort returns the existing port), so there's no correctness
// issue — just a bounded amount of redundant UserManager calls until the
// next reconcileUsers tick observes the live pointer.
//
// Errors from restoreAndPushInbounds are returned (they typically mean the
// store is unreadable or mihomo rejected the config — both warrant caller
// attention). reconcileUsers's per-user failures are already logged
// internally and never propagated.
func (c *MihomoContainer) Restore(ctx context.Context) error {
	if err := c.restoreAndPushInboundsWithContext(ctx); err != nil {
		return err
	}
	c.reconcileUsers()
	return nil
}

func (c *MihomoContainer) Version() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cachedVersion
}

type mihomoProcessController struct {
	c *MihomoContainer
}

func (p *mihomoProcessController) Start() error { return p.c.Start() }
func (p *mihomoProcessController) Stop() error  { return p.c.Stop() }
func (p *mihomoProcessController) IsRunning() bool {
	return p.c.BaseContainer.State() != container.ContainerStateStopped
}
func (p *mihomoProcessController) WaitReady(ctx context.Context) error {
	return p.c.WaitReady(ctx)
}

func (c *MihomoContainer) isProcessRunning() bool {
	c.mu.RLock()
	runner := c.runner
	c.mu.RUnlock()
	return runner != nil && runner.IsRunning()
}

// IsRunning reports true only when both BaseContainer and the child mihomo process are running.
func (c *MihomoContainer) IsRunning() bool {
	return c.BaseContainer.IsRunning() && c.isProcessRunning()
}

// State reports the container lifecycle state reconciled with actual process liveness.
func (c *MihomoContainer) State() container.ContainerState {
	st := c.BaseContainer.State()
	if st == container.ContainerStateRunning && !c.isProcessRunning() {
		return container.ContainerStateStopped
	}
	return st
}

// WaitReady satisfies the Updater's ProcessController interface. Stage 10a
// A2-3: after the updater's Start() succeeds we still need positive evidence
// the new binary is actually serving — a binary that crashes on startup
// (GOAMD64 mismatch, missing dynamic deps, config parse error) otherwise
// slips past the Start return value and Update silently reports success.
//
// Implementation probes GET /version via the restClient the container built
// during its most recent startProcess. Returns ctx.Err() on timeout. A nil
// restClient means the container was never started through its own hooks
// (the Updater runs the restart, but the container wires restClient inside
// startProcess); in that case WaitReady has no target and returns an error
// so the Updater treats it as a readiness failure and rolls back.
func (c *MihomoContainer) WaitReady(ctx context.Context) error {
	c.mu.RLock()
	rc := c.restClient
	c.mu.RUnlock()
	if rc == nil {
		return fmt.Errorf("mihomo: WaitReady: rest client not initialized")
	}
	if _, err := rc.GetVersion(ctx); err != nil {
		return fmt.Errorf("mihomo: WaitReady: %w", err)
	}
	return nil
}

// Update hands off to the bundled mihomo Updater when one is configured. The
// Updater handles fetch → download → verify → extract → swap → restart with
// rollback on post-swap failure. When the caller asked for a restart and the
// update succeeded, we re-probe GET /version to refresh cachedVersion so that
// subsequent Version() calls return the new build string (the Updater's
// result.ToVersion is the GitHub tag, which is distinct from what mihomo
// reports at runtime — e.g. tag "v1.19.24" vs runtime "1.19.24").
//
// Without an updater (AutoDownload=false and no WithUpdater injection) this
// returns ErrNotSupported, matching the "no updater wired" contract shared
// with xray/snell/hysteria.
func (c *MihomoContainer) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	if c.updater == nil {
		return nil, container.ErrNotSupported
	}
	if strings.TrimSpace(req.TargetTag) == "" && strings.TrimSpace(c.cfg.ReleaseTag) != "" {
		req.TargetTag = c.cfg.ReleaseTag
	}
	// Capture the pre-update runtime version (the GET /version string) so the
	// result carries a complete before/after for callers displaying update
	// outcomes. Updater itself sets ToVersion from the GitHub tag.
	fromVersion := c.Version()

	result, err := c.updater.Update(ctx, req)
	if result != nil {
		result.FromVersion = fromVersion
	}
	if err != nil {
		return result, err
	}
	if result != nil && result.Restarted {
		c.refreshCachedVersionAfterRestart()
	}
	return result, nil
}

// refreshCachedVersionAfterRestart probes mihomo's /version post-restart and
// updates cachedVersion on success. Best-effort — on failure we log and keep
// the prior value rather than blanking cachedVersion, since a transient REST
// blip here doesn't mean the container is broken (Update has already restarted
// the process; the next Reload / reconcileDrift will retry implicitly).
//
// Uses its own bounded context rather than inheriting the caller's. If the
// caller cancelled mid-Update (common pattern with timeouts), the restart has
// already succeeded — we want the version probe to still get a chance instead
// of inheriting the cancellation. readinessTimeout (10s) matches startProcess.
//
// The read of restClient (RLock) and the write of cachedVersion (Lock) are
// separate lock regions with a REST call between them. A concurrent Stop that
// nils restClient between the two regions would still cause us to write the
// freshly-fetched version even though the container is now stopped — benign,
// because Stop intentionally preserves cachedVersion (see process.go
// stopProcess) so Version() keeps showing the last-known build until the next
// Start replaces it.
func (c *MihomoContainer) refreshCachedVersionAfterRestart() {
	c.mu.RLock()
	rc := c.restClient
	c.mu.RUnlock()
	if rc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), readinessTimeout)
	defer cancel()
	v, err := rc.GetVersion(ctx)
	if err != nil {
		log.Warnf("mihomo: post-update version probe failed: %v", err)
		return
	}
	c.mu.Lock()
	c.cachedVersion = v
	c.mu.Unlock()
}

// FastAddInbound creates a new mihomo listener from the given params and
// pushes the updated config to mihomo. Shared credential model: all users
// on this inbound will authenticate with the single credential carried in
// params. Users themselves are onboarded via the forward layer (stage 5).
//
// Persistence order: store first, then map, then REST. If REST fails the
// store record and map entry are both rolled back so a subsequent Start
// replay doesn't resurrect a listener mihomo rejected.
//
// Port claiming: the listen port is resolved through the shared allocator
// BEFORE the inbound is built, because a claim that fails must abort the whole
// add — a listener mihomo cannot bind is worse than a rejected request, since
// mihomo accepts the config and only logs the bind failure, leaving us
// advertising a listener that never came up.
func (c *MihomoContainer) FastAddInbound(tag string, params map[string]any) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if err := contracts.ValidateInboundTag(tag); err != nil {
		return fmt.Errorf("mihomo: %w", err)
	}
	if params == nil {
		return fmt.Errorf("mihomo: params must not be nil")
	}

	committed := false
	var claimed uint32
	defer func() {
		if !committed {
			if claimed != 0 {
				container.ReleaseInboundPort(c.portClaimer, claimed)
			}
			c.cleanupUncommittedCertFiles(params)
		}
	}()

	meta, chainURI, chainRef, listen, listenAddr, err := c.parseFastAddMetadata(tag, params)
	if err != nil {
		return err
	}

	resolved, claimed, err := c.claimPortForParams(params)
	if err != nil {
		return err
	}

	if meta.InboundType == contracts.InboundTypeChain {
		resolved["listen"] = "127.0.0.1"
		resolved["listen_addr"] = "127.0.0.1"
	} else if listen != "" && listenAddr == "" {
		resolved["listen_addr"] = listen
	}

	inb, err := fastAddBuildInbound(tag, resolved)
	if err != nil {
		return err
	}
	if meta.InboundType == contracts.InboundTypeChain && inb.ListenAddr() != "127.0.0.1" {
		return fmt.Errorf("mihomo: chain inbound %q must listen on 127.0.0.1 (got %q)", tag, inb.ListenAddr())
	}
	inb.SetMeta(meta)

	// Wire the user manager onto the inbound before it enters the map so
	// a concurrent user event reading inbounds via handleUserEvent finds
	// it ready for AddUser. No-op when userMgr is nil (unit tests).
	if c.userMgr != nil {
		inb.SetUserManager(c.userMgr)
	}

	if err := c.addInboundWithChainLocked(tag, inb, chainURI, chainRef); err != nil {
		return err
	}
	committed = true

	// Sync existing users to this new inbound AFTER releasing inboundsMu
	// — GetBindPort is UserManager-owned and slow; holding inboundsMu
	// across it would stall concurrent List/Get/user-event snapshots.
	// Any orphan forward rules from a racing RemoveInboundConfig are
	// cleaned up by that Remove's ReleaseAllUserPorts call, and the
	// periodic reconcile loop converges further drift. Matches xray.
	c.reconcileUsersForInbound(tag)
	return nil
}

// cleanupUncommittedCertFiles removes newly generated "pem"/"self_signed"
// cert/key files inside CertScratchDir when FastAddInbound rolls back, while
// preserving caller-supplied certs and files still referenced by surviving inbounds.
func (c *MihomoContainer) cleanupUncommittedCertFiles(params map[string]any) {
	scratchDir := strings.TrimSpace(c.CertScratchDir())
	if scratchDir == "" {
		return
	}
	certSource, _ := optionalParamString(params, "cert_source")
	if !shouldCleanupCertSource(strings.ToLower(strings.TrimSpace(certSource))) {
		return
	}
	certFile, _ := optionalParamString(params, "cert_file")
	keyFile, _ := optionalParamString(params, "key_file")
	candidates := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, raw := range []string{certFile, keyFile} {
		raw = strings.TrimSpace(raw)
		if raw == "" || !isPathWithinDir(scratchDir, raw) {
			continue
		}
		clean := filepath.Clean(raw)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}
	if len(candidates) == 0 {
		return
	}

	stillReferenced := make(map[string]struct{})
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	for _, other := range c.inbounds {
		for _, f := range other.cleanupCertFiles() {
			if f = strings.TrimSpace(f); f != "" {
				stillReferenced[filepath.Clean(f)] = struct{}{}
			}
		}
	}

	for _, p := range candidates {
		if _, shared := stillReferenced[p]; shared {
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("mihomo: cleanup rollback cert file %q: %v", p, err)
		}
	}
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

func (c *MihomoContainer) parseFastAddMetadata(tag string, params map[string]any) (contracts.InboundMeta, string, *contracts.ChainRef, string, string, error) {
	rawType, err := optionalParamString(params, "inbound_type")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	chainURI, err := optionalParamString(params, "chain_uri")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	chainURI = strings.TrimSpace(chainURI)

	outboundTag, err := optionalParamString(params, "outbound_tag")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	outboundTag = strings.TrimSpace(outboundTag)

	if chainURI != "" && outboundTag != "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: chain_uri and outbound_tag are mutually exclusive")
	}

	remark, err := optionalParamString(params, "remark")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	remark = strings.TrimSpace(remark)

	listen, err := optionalParamString(params, "listen")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	listen = strings.TrimSpace(listen)

	listenAddr, err := optionalParamString(params, "listen_addr")
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	listenAddr = strings.TrimSpace(listenAddr)

	rawGroups, err := parseGroupsParam(params["groups"])
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", err
	}
	inboundGroups, err := contracts.NormalizeGroups(rawGroups)
	if err != nil {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: %w", err)
	}

	var inboundType contracts.InboundType
	if strings.TrimSpace(rawType) == "" {
		if chainURI != "" || outboundTag != "" {
			inboundType = contracts.InboundTypeChain
		} else {
			inboundType = contracts.InboundTypeDirect
		}
	} else {
		inboundType, err = contracts.NormalizeInboundType(rawType)
		if err != nil {
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: %w", err)
		}
	}

	if inboundType == contracts.InboundTypeChain && chainURI == "" && outboundTag == "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: chain_uri or outbound_tag is required when inbound_type is %q", contracts.InboundTypeChain)
	}
	if inboundType == contracts.InboundTypeDirect && chainURI != "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: chain_uri must be empty when inbound_type is %q", contracts.InboundTypeDirect)
	}
	if inboundType == contracts.InboundTypeDirect && outboundTag != "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: outbound_tag must be empty when inbound_type is %q", contracts.InboundTypeDirect)
	}

	var chainRef *contracts.ChainRef
	if inboundType == contracts.InboundTypeChain {
		if listen != "" && listen != "127.0.0.1" {
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: chain inbound %q must listen on 127.0.0.1 (got listen=%q)", tag, listen)
		}
		if listenAddr != "" && listenAddr != "127.0.0.1" {
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: chain inbound %q must listen on 127.0.0.1 (got listen_addr=%q)", tag, listenAddr)
		}
		if outboundTag != "" {
			if err := contracts.ValidateOutboundTag(outboundTag); err != nil {
				return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: %w", err)
			}
		} else {
			if err := c.ValidateChainURI(chainURI); err != nil {
				return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("mihomo: validate chain_uri for %q: %w", tag, err)
			}
			if remark == "" {
				if spec, parseErr := chain.ParseURI(chainURI); parseErr == nil {
					remark = strings.TrimSpace(spec.Remark)
				}
			}
			chainRef = extractChainRefParam(params)
		}
	}

	return contracts.InboundMeta{
		InboundType: inboundType,
		Groups:      inboundGroups,
		OutboundTag: outboundTag,
		Remark:      remark,
	}, chainURI, chainRef, listen, listenAddr, nil
}

func optionalParamString(params map[string]any, key string) (string, error) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("mihomo: param %q must be string, got %T", key, v)
	}
	return s, nil
}

func parseGroupsParam(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("mihomo: param \"groups\"[%d] must be string, got %T", i, elem)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("mihomo: param \"groups\" must be []string, got %T", raw)
	}
}

// claimPortForParams resolves params["port"] through the shared port authority
// and returns a copy of params carrying the resolved value, plus the claimed
// port so the caller can release it if the add does not commit.
//
// The port claimed here is for mihomo's own 127.0.0.1 listener. The public
// relay in front of it is a separate concern, created via
// UserManager.GetBindPort -> forward.AddRule when users are bound.
//
// params is copied rather than mutated: it belongs to the caller (the RPC
// handler builds it per request), and writing a resolved port back into it
// would make a failed add visible to whatever the caller does next.
func (c *MihomoContainer) claimPortForParams(params map[string]any) (map[string]any, uint32, error) {
	requested, err := requirePort(params, "port")
	if err != nil {
		return nil, 0, err
	}
	claimed, err := container.ClaimInboundPort(c.portClaimer, requested)
	if err != nil {
		return nil, 0, fmt.Errorf("mihomo: claim listen port for inbound: %w", err)
	}

	resolved := make(map[string]any, len(params))
	for k, v := range params {
		resolved[k] = v
	}
	resolved["port"] = claimed
	return resolved, claimed, nil
}

// addInboundLocked holds inboundsMu across the "persist + push + commit"
// tuple so stage-4 atomicity is preserved. Split out of FastAddInbound so
// the reconcile step can run outside the lock.
func (c *MihomoContainer) addInboundLocked(tag string, inb *MihomoInbound) error {
	return c.addInboundWithChainLocked(tag, inb, "", nil)
}

func (c *MihomoContainer) addInboundWithChainLocked(tag string, inb *MihomoInbound, chainURI string, chainRef *contracts.ChainRef) error {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if _, exists := c.inbounds[tag]; exists {
		return fmt.Errorf("mihomo: inbound %q already exists", tag)
	}

	prevInbounds := c.snapshotInboundsLocked()
	nextInbounds := append(slices.Clone(prevInbounds), inb)
	prevOutbounds := c.snapshotOutboundsLocked()
	nextOutbounds := prevOutbounds

	var newOb *contracts.OutboundSpec
	meta := inb.Meta()
	if meta.InboundType == contracts.InboundTypeChain {
		if obTag := strings.TrimSpace(meta.OutboundTag); obTag != "" {
			ob, ok := c.outbounds[obTag]
			if !ok {
				return fmt.Errorf("mihomo: outbound %q: %w", obTag, contracts.ErrOutboundNotFound)
			}
			if strings.TrimSpace(meta.Remark) == "" {
				meta.Remark = strings.TrimSpace(ob.Remark)
				if meta.Remark == "" {
					if spec, parseErr := chain.ParseURI(ob.URI); parseErr == nil {
						meta.Remark = strings.TrimSpace(spec.Remark)
					}
				}
			}
			meta.OutboundTag = obTag
			meta.ChainOutboundURI = ""
			meta.ChainRef = nil
			inb.SetMeta(meta)
		} else if chainURI != "" {
			obTag := contracts.DeriveChainOutboundTag(tag, func(cand string) bool {
				_, ok := c.outbounds[cand]
				return ok
			})
			now := time.Now().Unix()
			ob := contracts.OutboundSpec{
				Tag:           obTag,
				ContainerType: contracts.ContainerMihomo,
				URI:           chainURI,
				Remark:        meta.Remark,
				ChainRef:      chainRef.Clone(),
				ManagedBy:     contracts.OutboundManagedByChainInbound,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			newOb = &ob
			meta.OutboundTag = obTag
			meta.ChainOutboundURI = ""
			meta.ChainRef = nil
			inb.SetMeta(meta)
			nextOutbounds = append(slices.Clone(prevOutbounds), ob.Clone())
		}
	}

	obStore := c.outboundStore()
	if newOb != nil && obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(*newOb)); err != nil {
			return fmt.Errorf("mihomo: persist chain outbound %q: %w", newOb.Tag, err)
		}
	}

	if err := c.persistInbound(inb); err != nil {
		if newOb != nil && obStore != nil {
			if obErr := obStore.Delete(string(contracts.ContainerMihomo), newOb.Tag); obErr != nil {
				log.Errorf("mihomo: rollback outbound delete for %q failed: %v", newOb.Tag, obErr)
				return fmt.Errorf("mihomo: persist inbound and rollback outbound: %w", errors.Join(err, obErr))
			}
		}
		return fmt.Errorf("mihomo: persist inbound: %w", err)
	}

	if err := c.pushConfigWithSnapshotAndOutbounds(nextInbounds, nextOutbounds); err != nil {
		// Roll back: REST rejected the config, so any newly persisted inbound
		// and auto-created outbound are phantom state. Existing bound outbounds
		// (Path A) are never touched.
		rollbackErrs := make([]error, 0, 2)
		if storeErr := c.deleteInboundRecord(tag); storeErr != nil {
			log.Errorf("mihomo: rollback store delete for %q failed: %v (stale record may resurrect on restart)", tag, storeErr)
			rollbackErrs = append(rollbackErrs, storeErr)
		}
		if newOb != nil && obStore != nil {
			if obErr := obStore.Delete(string(contracts.ContainerMihomo), newOb.Tag); obErr != nil {
				log.Errorf("mihomo: rollback outbound delete for %q failed: %v", newOb.Tag, obErr)
				rollbackErrs = append(rollbackErrs, obErr)
			}
		}
		if len(rollbackErrs) > 0 {
			return fmt.Errorf("mihomo: push config and rollback: %w", errors.Join(append([]error{err}, rollbackErrs...)...))
		}
		return fmt.Errorf("mihomo: push config: %w", err)
	}

	if newOb != nil {
		if c.outbounds == nil {
			c.outbounds = make(map[string]contracts.OutboundSpec)
		}
		c.outbounds[newOb.Tag] = newOb.Clone()
	}
	c.inbounds[tag] = inb
	return nil
}

// RemoveInboundConfig removes an inbound by tag. Four phases, each failing
// in a recoverable way:
//
//  1. Lookup: missing tag returns an error with no side effects.
//  2. Release forward rules (ReleaseAllUserPorts): tears down per-user
//     relays first so no client can connect to a relay that points at a
//     backend we're about to delete. Failure here returns early, the
//     inbound is still fully registered, retry is idempotent.
//  3. REST push without this inbound: failure leaves the forward rules
//     already released but the listener still live on mihomo. A retry
//     re-releases (no-op) and re-pushes (name-keyed diff, no-op when no
//     drift). Acceptable — the listener is localhost-only so the
//     "released but listener live" window is safe.
//  4. Store delete + map delete: on store-delete failure we return an
//     error and leave the map entry so a retry can finish the store
//     delete. On success we drop the map entry.
//
// Ordering matches xray's RemoveInboundConfig exactly (see
// pkg/proxy/containers/xray/exec_runner.go:526-558): release forward →
// store delete → runtime remove → map delete. Earlier mihomo code did
// REST push first and logged release failures; that left orphan rules
// pointing at a dead listener if release failed after REST succeeded,
// and reconcileUsers does not sweep inbound-tag-scoped orphans.
func (c *MihomoContainer) RemoveInboundConfig(tag string) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	inb, exists := c.inbounds[tag]
	if !exists {
		return fmt.Errorf("mihomo: inbound %q not found", tag)
	}

	// Phase 2: Mark removed and release forward rules BEFORE REST push. If this
	// or a later phase fails before map delete, unmark removed so the inbound
	// remains usable until retried.
	inb.removed.Store(true)
	if err := inb.ReleaseAllUserPorts(); err != nil {
		inb.removed.Store(false)
		return fmt.Errorf("mihomo: release forward rules for inbound %q: %w", tag, err)
	}

	// Phase 3: Push the post-delete listener set.
	snapshot := make([]*MihomoInbound, 0, len(c.inbounds)-1)
	for t, v := range c.inbounds {
		if t == tag {
			continue
		}
		snapshot = append(snapshot, v)
	}
	if err := c.pushConfigWithSnapshot(snapshot); err != nil {
		inb.removed.Store(false)
		return fmt.Errorf("mihomo: push config: %w", err)
	}

	// Phase 4: Store delete then map delete.
	if err := c.deleteInboundRecord(tag); err != nil {
		inb.removed.Store(false)
		return fmt.Errorf("mihomo: delete inbound record %q (listener already removed from mihomo; retry to finish): %w", tag, err)
	}

	delete(c.inbounds, tag)

	// Phase 4b: Give the listen port back to the shared allocator. Deliberately
	// after the store delete: a claim outlives everything except the record
	// itself, so releasing before the record is gone would open a window where
	// a forward rule could take a port a still-persisted inbound would reclaim
	// on the next restart.
	container.ReleaseInboundPort(c.portClaimer, inb.Port())

	// Phase 5: Clean up cert material v2raymg itself wrote to the scratch
	// dir. The cert source may live on legacy SharedCred or on the Phase
	// 1+ ProtocolParams TLS block. We never delete externally-managed cert
	// files (CertSource = "file"/"domain"), only the ones we created from
	// caller-supplied PEM content or generated on demand ("pem"/"self_signed").
	// Failures here are logged but non-fatal — the inbound is already fully
	// removed from mihomo and the store; a leftover cert file is a leak, not a
	// correctness issue. Phase ordering puts cleanup after map delete so a
	// retry caused by an earlier phase never touches cert files twice.
	//
	// writePEMToScratch names PEM cert files by content digest, so two inbounds
	// with identical PEM deliberately share one pem-<digest> pair. Deleting a
	// file a surviving inbound still points at would strand that survivor's cert
	// on the next reload (finding CTR-#53). Scan the remaining inbounds and keep
	// any file still referenced — effectively reference-counting by path.
	stillReferenced := make(map[string]struct{})
	for _, other := range c.inbounds { // tag already deleted above
		for _, f := range other.cleanupCertFiles() {
			if f != "" {
				stillReferenced[f] = struct{}{}
			}
		}
	}
	for _, p := range inb.cleanupCertFiles() {
		if p == "" {
			continue
		}
		if _, shared := stillReferenced[p]; shared {
			log.Debugf("mihomo: keep cert file %q while removing inbound %q; still used by another inbound", p, tag)
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("mihomo: cleanup cert file %q for inbound %q: %v", p, tag, err)
		}
	}
	return nil
}

// GetInboundConfig returns a snapshot of the inbound with the given tag.
// The returned *MihomoInbound is the live pointer — callers must not mutate
// its fields; they should treat the return as read-only.
func (c *MihomoContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	inb, exists := c.inbounds[tag]
	if !exists {
		return nil, fmt.Errorf("mihomo: inbound %q not found", tag)
	}
	return inb, nil
}

// ListInboundConfigs returns all inbounds. Order is unspecified.
func (c *MihomoContainer) ListInboundConfigs() []inbound.Inbound {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

// UserEventChannel returns the container's internal user-event channel.
// nil when WithUserManager wasn't passed — documented as "this container
// doesn't subscribe".
func (c *MihomoContainer) UserEventChannel() <-chan usermanager.UserEvent { return c.userEventCh }

// persistInbound writes the inbound to InboundStore. No-op when storeMgr
// isn't configured (test paths).
func (c *MihomoContainer) persistInbound(inb *MihomoInbound) error {
	if c.storeMgr == nil {
		return nil
	}
	native, err := inb.ToNative()
	if err != nil {
		return fmt.Errorf("serialise: %w", err)
	}
	meta := inb.Meta()
	inboundType := string(meta.InboundType)
	if inboundType == "" {
		inboundType = string(contracts.InboundTypeDirect)
	}
	outboundTag := strings.TrimSpace(meta.OutboundTag)
	chainOutboundURI := meta.ChainOutboundURI
	chainRefJSON := marshalChainRefJSON(meta.ChainRef)
	if outboundTag != "" {
		chainOutboundURI = ""
		chainRefJSON = ""
	}
	rec := &store.InboundRecord{
		Tag:              inb.Tag(),
		ContainerType:    string(contracts.ContainerMihomo),
		NativeJSON:       native,
		InboundType:      inboundType,
		Groups:           meta.Groups,
		ChainOutboundURI: chainOutboundURI,
		OutboundTag:      outboundTag,
		Remark:           meta.Remark,
		ChainRefJSON:     chainRefJSON,
	}
	return c.storeMgr.InboundStore().Save(rec)
}

func (c *MihomoContainer) deleteInboundRecord(tag string) error {
	if c.storeMgr == nil {
		return nil
	}
	return c.storeMgr.InboundStore().Delete(tag)
}

// pushConfigLocked builds yaml from the current inbounds map and sends it
// to mihomo. Caller must hold inboundsMu. When the container isn't running
// (restClient nil), this is a no-op — the Start hook replays the aggregate
// state when the process comes up.
func (c *MihomoContainer) pushConfigLocked() error {
	snapshot := make([]*MihomoInbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		snapshot = append(snapshot, inb)
	}
	return c.pushConfigWithSnapshotAndOutbounds(snapshot, c.snapshotOutboundsLocked())
}

// pushConfigWithSnapshot pushes a specific set of inbounds rather than the
// current map state, preserving the current standalone outbounds snapshot.
// Used by RemoveInboundConfig to push the "without tag" view before committing
// the delete locally.
func (c *MihomoContainer) pushConfigWithSnapshot(inbounds []*MihomoInbound) error {
	return c.pushConfigWithSnapshotAndOutbounds(inbounds, c.snapshotOutboundsLocked())
}

func (c *MihomoContainer) pushConfigWithSnapshotAndOutbounds(inbounds []*MihomoInbound, outbounds []contracts.OutboundSpec) error {
	return c.pushConfigWithFullSnapshot(inbounds, outbounds, c.snapshotResolvedRulesLocked())
}

func (c *MihomoContainer) pushConfigWithFullSnapshot(inbounds []*MihomoInbound, outbounds []contracts.OutboundSpec, resolvedRules []routing.ResolvedRule) error {
	c.mu.RLock()
	closed := c.closed
	rc := c.restClient
	c.mu.RUnlock()
	if closed {
		return fmt.Errorf("mihomo: container is closed")
	}
	if rc == nil {
		return nil
	}

	data, err := BuildConfigFull(c.buildBaseConfig(), inbounds, outbounds, resolvedRules)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), pushConfigTimeout)
	defer cancel()
	return rc.PutConfigs(ctx, data, false)
}

// pushConfig is the exported push path (not caller-lock-required). Used by
// Reload to re-push current state without mutation. Acquires inboundsMu
// internally.
func (c *MihomoContainer) pushConfig() error {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	return c.pushConfigLocked()
}

// buildBaseConfig produces the base mihomo config with outbound capabilities
// disabled. The Listeners field is overwritten by BuildConfig from the
// current inbounds set.
func (c *MihomoContainer) buildBaseConfig() mihomoInitialConfig {
	return mihomoInitialConfig{
		MixedPort:          0,
		AllowLan:           false,
		IPv6:               true,
		ExternalController: c.cfg.ExternalController,
		Secret:             c.cfg.Secret,
		LogLevel:           "info",
		Mode:               "rule",
		Proxies:            []any{},
		ProxyGroups:        []any{},
		Rules:              []string{"MATCH,DIRECT"},
		Listeners:          []any{}, // overwritten by BuildConfig
	}
}

// restoreAndPushInbounds is invoked on Start after the process is ready.
// It loads persisted mihomo inbounds into the map and pushes the full set
// via REST. A missing store is treated as "no persisted state" — Start
// still succeeds with an empty listeners array.
//
// The map is cleared before re-populating so a failed Start followed by a
// retry doesn't leak entries from the first attempt — BaseContainer allows
// Start() to be called again after a hook failure and the same
// MihomoContainer instance is reused.
//
// Restore deliberately does NOT claim ports. The invariant is "a port is
// claimed for as long as an inbound record exists": claimed by FastAddInbound
// for new inbounds, and by the startup pre-claim pass in cmd/server.go for
// persisted ones — which has to run before ANY container starts, because a
// container that starts earlier allocates its users' forward ports and would
// otherwise be able to take a port this container is about to restore.
// Claiming again here would either double-claim or, worse, fail on our own
// earlier claim and be indistinguishable from a real conflict. A Stop/Start
// cycle keeps its claims for the same reason: the records never went away.
func (c *MihomoContainer) restoreAndPushInbounds() error {
	return c.restoreAndPushInboundsWithContext(context.Background())
}

func (c *MihomoContainer) restoreAndPushInboundsWithContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var dropped []*MihomoInbound
	dbMihomoTags := make(map[string]struct{})
	keptPorts := make(map[uint32]struct{})
	if c.storeMgr != nil {
		// Prefetch remote routing rule URLs OUTSIDE c.inboundsMu so network I/O
		// never blocks concurrent container operations.
		fetched, err := c.prefetchRemoteRoutingRules(ctx, nil)
		if err != nil {
			return fmt.Errorf("prefetch remote routing rules: %w", err)
		}

		for attempt := 0; ; attempt++ {
			c.inboundsMu.Lock()
			if _, err := c.storeMgr.MigrateLegacyChainInbounds(); err != nil {
				c.inboundsMu.Unlock()
				return fmt.Errorf("migrate legacy chain inbounds: %w", err)
			}
			nextOutbounds, err := c.loadOutboundsFromStore()
			if err != nil {
				c.inboundsMu.Unlock()
				return fmt.Errorf("load outbound records: %w", err)
			}
			records, err := c.storeMgr.InboundStore().Load()
			if err != nil {
				c.inboundsMu.Unlock()
				return fmt.Errorf("load inbound records: %w", err)
			}
			outboundsSnapshot := outboundMapSlice(nextOutbounds)
			prevInbounds := c.inbounds
			nextInbounds := make(map[string]*MihomoInbound, len(records))
			clear(dbMihomoTags)
			clear(keptPorts)
			dropped = nil
			for _, rec := range records {
				if rec.ContainerType != string(contracts.ContainerMihomo) {
					continue
				}
				dbMihomoTags[rec.Tag] = struct{}{}
				inb, err := FromNative(rec.NativeJSON)
				if err != nil {
					// A single corrupt record shouldn't block startup. Log and
					// skip — operator can fix or delete the record.
					log.Warnf("mihomo: skip unrecoverable inbound record %q: %v", rec.Tag, err)
					continue
				}
				inboundType, err := contracts.NormalizeInboundType(rec.InboundType)
				if err != nil {
					log.Warnf("mihomo: skip inbound record %q with invalid inbound_type %q: %v", rec.Tag, rec.InboundType, err)
					continue
				}
				var obTag, chainURI string
				var chainRef *contracts.ChainRef
				if inboundType == contracts.InboundTypeChain {
					obTag = strings.TrimSpace(rec.OutboundTag)
					if obTag != "" {
						if _, ok := nextOutbounds[obTag]; !ok {
							log.Warnf("mihomo: skip chain inbound record %q referencing missing outbound %q (fail-closed)",
								rec.Tag, obTag)
							continue
						}
						chainURI = ""
						chainRef = nil
					} else {
						if err := c.ValidateChainURI(rec.ChainOutboundURI); err != nil {
							log.Warnf("mihomo: skip chain inbound record %q with invalid chain_outbound_uri (%s): %v",
								rec.Tag, chain.RedactURI(rec.ChainOutboundURI), err)
							continue
						}
						chainURI = rec.ChainOutboundURI
						if strings.TrimSpace(rec.ChainRefJSON) != "" {
							var refErr error
							chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
							if refErr != nil {
								log.Warnf("mihomo: invalid chain_ref_json for inbound %q, ignoring: %v", rec.Tag, refErr)
							}
						}
					}
					if inb.ListenAddr() != "127.0.0.1" {
						inb.DefaultInbound.SetListenAddr("127.0.0.1")
						if inb.ProtocolParams != nil {
							inb.ProtocolParams.ListenAddr = "127.0.0.1"
						}
					}
				}
				inboundGroups, err := contracts.NormalizeGroups(rec.Groups)
				if err != nil {
					log.Warnf("mihomo: skip inbound record %q with invalid groups: %v", rec.Tag, err)
					continue
				}
				inb.SetMeta(contracts.InboundMeta{
					InboundType:      inboundType,
					Groups:           inboundGroups,
					ChainOutboundURI: chainURI,
					OutboundTag:      obTag,
					Remark:           rec.Remark,
					ChainRef:         chainRef,
				})
				// Re-attach user manager to restored inbounds so user-event and
				// reconcile paths can call AddUser/RemoveUser/ReleaseAllUserPorts.
				if c.userMgr != nil {
					inb.SetUserManager(c.userMgr)
				}
				// Preserve prior addedUsers snapshot for same-tag same-port inbounds
				// so subsequent reconcileUsers can still revoke rules for users who
				// lost access across the restore.
				if prev, existed := prevInbounds[rec.Tag]; existed && prev.Port() == inb.Port() {
					for _, u := range prev.listAddedUsers() {
						inb.markAddedUser(u)
					}
				}
				nextInbounds[rec.Tag] = inb
				if inb.Port() != 0 {
					keptPorts[inb.Port()] = struct{}{}
				}
			}

			nextRules, nextRemote, nextResolved, missingURLs, err := c.loadRoutingRulesLocked(nextInbounds, nextOutbounds, fetched)
			if err != nil {
				c.inboundsMu.Unlock()
				return fmt.Errorf("load routing rule records: %w", err)
			}
			if len(missingURLs) > 0 && attempt < 2 {
				c.inboundsMu.Unlock()
				extra, fetchErr := c.prefetchRemoteURLs(ctx, missingURLs)
				if fetchErr != nil {
					return fmt.Errorf("prefetch remote routing rules: %w", fetchErr)
				}
				if fetched == nil {
					fetched = extra
				} else {
					for k, v := range extra {
						fetched[k] = v
					}
				}
				continue
			}

			for tag, prev := range prevInbounds {
				if next, kept := nextInbounds[tag]; !kept || next.Port() != prev.Port() {
					dropped = append(dropped, prev)
				}
			}
			snapshot := make([]*MihomoInbound, 0, len(nextInbounds))
			for _, inb := range nextInbounds {
				snapshot = append(snapshot, inb)
			}
			if err := c.pushConfigWithFullSnapshot(snapshot, outboundsSnapshot, nextResolved); err != nil {
				c.inboundsMu.Unlock()
				return err
			}
			c.inbounds = nextInbounds
			c.outbounds = nextOutbounds
			c.routingRules = nextRules
			c.remoteResolved = nextRemote
			c.inboundsMu.Unlock()
			break
		}
	} else {
		// No store configured: push empty set before clearing state so failed
		// REST pushes never leave partial/cleared state behind.
		c.inboundsMu.Lock()
		for _, prev := range c.inbounds {
			dropped = append(dropped, prev)
		}
		if err := c.pushConfigWithFullSnapshot(nil, nil, nil); err != nil {
			c.inboundsMu.Unlock()
			return err
		}
		clear(c.inbounds)
		clear(c.outbounds)
		clear(c.routingRules)
		clear(c.remoteResolved)
		c.inboundsMu.Unlock()
	}

	for _, prev := range dropped {
		prev.removed.Store(true)
		if err := prev.ReleaseAllUserPorts(); err != nil {
			log.Warnf("mihomo: release forward rules for dropped inbound %q on restore failed: %v", prev.Tag(), err)
		}
		if _, stillPersisted := dbMihomoTags[prev.Tag()]; !stillPersisted {
			if _, portUsed := keptPorts[prev.Port()]; !portUsed {
				container.ReleaseInboundPort(c.portClaimer, prev.Port())
			}
		}
	}
	return nil
}

// forwardUserEvents drains events from UserManager's subscription channel
// into the container's local buffered channel. Decouples UserManager's
// broadcast loop from mihomo's handler — if mihomo's handler stalls, only
// the local channel fills up (events dropped non-blocking), not UserManager's
// broadcast.
//
// Terminates when forwardStopCh is closed (via Close) or when source is
// closed (UserManager shutdown). Close is the production/test shutdown path;
// source-close is defensive for deployments where UserManager owns lifecycle.
func (c *MihomoContainer) forwardUserEvents(source <-chan usermanager.UserEvent) {
	defer c.closeWg.Done()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return
			}
			if c.userEventCh != nil {
				select {
				case c.userEventCh <- event:
				default:
					// Channel full — event dropped. Periodic reconcile
					// loop will converge state within reconcileInterval.
				}
			}
		case <-c.forwardStopCh:
			return
		}
	}
}

// startUserEventHandler spawns a goroutine that consumes userEventCh and
// dispatches each event via handleUserEvent. No-op when WithUserManager
// wasn't passed OR when a handler goroutine is already running.
//
// Idempotent on purpose: BaseContainer.Start reverts state to Stopped on
// run-hook failure without invoking the stop hook, so a retry re-enters
// this function. A second goroutine consuming the same channel would
// race — each event fans out to exactly one consumer, but which one is
// non-deterministic, and during a partial-Start an event could land on
// the handler of a container whose inbounds map is in the process of
// being cleared.
//
// The handler goroutine is not terminated by Stop() — it exits when
// userEventCh is closed, which only happens via Close(). That matches
// xray's model (long-lived subscription tied to container lifetime, not
// start/stop cycles).
func (c *MihomoContainer) startUserEventHandler() {
	c.startUserEventHandlerWithSession(c.ensureSession())
}

func (c *MihomoContainer) startUserEventHandlerWithSession(s *mihomoSession) {
	if c.userEventCh == nil || s == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.userEventHandlerStarted {
		c.mu.Unlock()
		return
	}
	c.userEventHandlerStarted = true
	stopCh := c.forwardStopCh
	s.wg.Add(1)
	c.closeWg.Add(1)
	c.mu.Unlock()

	go func(ctx context.Context) {
		defer s.wg.Done()
		defer c.closeWg.Done()
		defer func() {
			c.mu.Lock()
			c.userEventHandlerStarted = false
			c.mu.Unlock()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			default:
			}
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case event, ok := <-c.userEventCh:
				if !ok {
					return
				}
				c.handleUserEvent(event)
			}
		}
	}(s.ctx)
}

// handleUserEvent routes a single user event to every inbound.
//
//   - Add/Update: evaluate CanUserAccessInbound per inbound (inbound groups
//     override node default groups when non-empty); add forward rule if allowed, remove if denied.
//   - Remove: release forward rule on every inbound for this user.
//
// Per-inbound failures are logged (inside syncUserToInbound /
// removeUserFromInbounds) and do not short-circuit the rest of the
// inbounds — a single misbehaving inbound shouldn't block the others.
func (c *MihomoContainer) handleUserEvent(event usermanager.UserEvent) {
	if c.userMgr == nil {
		return
	}
	switch event.Type {
	case usermanager.UserEventAdd, usermanager.UserEventUpdate:
		if event.User == nil {
			return
		}
		c.syncUserToInbound(event.Username, event.User)
	case usermanager.UserEventRemove, usermanager.UserEventExpire:
		c.removeUserFromInbounds(event.Username)
	}
}

// syncUserToInbound evaluates per-inbound access control and wires or
// tears down the user's forward rule accordingly. Snapshots the inbound list
// under inboundsMu so AddUser/RemoveUser — which may block on UserManager —
// run outside any container-level lock.
func (c *MihomoContainer) syncUserToInbound(username string, user *contracts.User) {
	if user == nil || c.userMgr == nil {
		return
	}
	for _, inb := range c.snapshotInbounds() {
		inb.userSyncMu.Lock()
		if inb.removed.Load() {
			inb.userSyncMu.Unlock()
			continue
		}
		if c.userMgr.CanUserAccessInbound(user, inb.GetGroups()) {
			if _, err := inb.AddUser(username, user); err != nil {
				log.Warn("mihomo: add user to inbound failed",
					"user", username, "inbound", inb.Tag(), "err", err)
			} else if !c.userMgr.CanUserAccessInbound(user, inb.GetGroups()) {
				_ = inb.RemoveUser(username)
			}
		} else {
			if err := inb.RemoveUser(username); err != nil {
				log.Warn("mihomo: remove unauthorized user from inbound failed",
					"user", username, "inbound", inb.Tag(), "err", err)
			}
		}
		inb.userSyncMu.Unlock()
	}
}

// removeUserFromInbounds tears down the forward rule for a user on every
// current inbound. Idempotent per inbound; safe to call for users that
// were never added.
func (c *MihomoContainer) removeUserFromInbounds(username string) {
	for _, inb := range c.snapshotInbounds() {
		inb.userSyncMu.Lock()
		if err := inb.RemoveUser(username); err != nil {
			log.Warn("mihomo: remove user from inbound failed",
				"user", username, "inbound", inb.Tag(), "err", err)
		}
		inb.userSyncMu.Unlock()
	}
}

// snapshotInbounds returns a shallow copy of the current inbound slice so
// callers can iterate without holding inboundsMu. Pointers in the returned
// slice remain valid after unlock because MihomoInbound isn't pooled —
// concurrent RemoveInboundConfig may drop the tag from the map, but the
// underlying object (and its addedUsers / userMgr) stays reachable until
// the caller lets go.
func (c *MihomoContainer) snapshotInbounds() []*MihomoInbound {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	out := make([]*MihomoInbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

// reconcileUsers is the "full sweep" path: bring every inbound's forward
// rules in line with UserManager's active users and each inbound's
// access groups (inbound groups override node default groups when non-empty).
//
// Called on Start after the initial restore, and on every reconcile tick.
// Best-effort: per-user failures are logged and skipped.
func (c *MihomoContainer) reconcileUsers() {
	if c.userMgr == nil {
		return
	}
	users := c.userMgr.ListAllUsers()
	active := indexUsersByName(users)

	for _, inb := range c.snapshotInbounds() {
		c.reconcileInboundUsers(inb, users, active)
	}
}

// reconcileUsersForInbound performs bidirectional reconciliation for a single
// inbound: removing tracked users who fail CanUserAccessInbound and adding
// active users who pass CanUserAccessInbound and are not yet tracked.
// Called by FastAddInbound and SetInboundGroups outside inboundsMu.
func (c *MihomoContainer) reconcileUsersForInbound(tag string) {
	if c.userMgr == nil {
		return
	}
	c.inboundsMu.Lock()
	inb, exists := c.inbounds[tag]
	c.inboundsMu.Unlock()
	if !exists {
		return
	}
	users := c.userMgr.ListAllUsers()
	c.reconcileInboundUsers(inb, users, indexUsersByName(users))
}

func indexUsersByName(users []*contracts.User) map[string]*contracts.User {
	active := make(map[string]*contracts.User, len(users))
	for _, u := range users {
		active[u.Username] = u
	}
	return active
}

func (c *MihomoContainer) reconcileInboundUsers(inb *MihomoInbound, users []*contracts.User, active map[string]*contracts.User) {
	inb.userSyncMu.Lock()
	defer inb.userSyncMu.Unlock()
	if inb.removed.Load() {
		return
	}
	inboundGroups := inb.GetGroups()
	for _, username := range inb.listAddedUsers() {
		user, ok := active[username]
		if ok && c.userMgr.CanUserAccessInbound(user, inboundGroups) {
			continue
		}
		if err := inb.RemoveUser(username); err != nil {
			log.Warn("mihomo: reconcile remove stale/unauthorized user failed",
				"user", username, "inbound", inb.Tag(), "err", err)
		}
	}
	for _, user := range users {
		if !c.userMgr.CanUserAccessInbound(user, inboundGroups) {
			continue
		}
		if inb.hasAddedUser(user.Username) {
			continue
		}
		if _, err := inb.AddUser(user.Username, user); err != nil {
			log.Warn("mihomo: reconcile add user failed",
				"user", user.Username, "inbound", inb.Tag(), "err", err)
			continue
		}
		if !c.userMgr.CanUserAccessInbound(user, inb.GetGroups()) {
			_ = inb.RemoveUser(user.Username)
		}
	}
}

// reconcileDrift is the full sweep run on every reconcile tick. It does
// NOT probe mihomo for drift — it enforces our in-memory inbounds map as
// the source of truth, and converges the forward layer with UserManager's
// active users. Two independent concerns:
//
//  1. map → mihomo (enforce): pushConfig() sends the current inbound set.
//     mihomo's PatchInboundListeners (name-keyed diff, dropOld=true) deletes
//     any listener not in the pushed map and re-Listens any whose config
//     text changed. So if a process restart brought mihomo back with no
//     listeners, or an operator added/mutated a listener via /configs
//     directly, the next tick overwrites it. We don't detect the drift —
//     we just re-assert the truth cheaply.
//  2. user → forward rules (converge): reconcileUsers aligns forward rules
//     with UserManager.ListAllUsers. Covers missed UserEvents (channel full
//     during bursts, transient failure) within reconcileInterval.
//
// Concern 1 failing doesn't block concern 2: if mihomo is unreachable we
// still reconcile users so the forward layer (the source-of-truth for
// traffic accounting) stays correct. Concern 2 failures are logged per-user
// inside reconcileUsers and similarly don't halt the tick.
//
// Note: store → map drift is *not* re-checked here. FastAddInbound /
// RemoveInboundConfig keep store and map in lockstep at runtime, and a
// process restart is the only time they can meaningfully diverge — the
// restoreAndPushInbounds call inside Restore covers that window. Repeating
// the store Load on every reconcile tick would be wasted DB work.
func (c *MihomoContainer) reconcileDrift() {
	if err := c.pushConfig(); err != nil {
		log.Warnf("mihomo: reconcile push config failed (continuing with user reconcile): %v", err)
	}
	c.reconcileUsers()
}

// startReconcileLoop spawns the periodic reconcile goroutine. Stopped via
// stopReconcileLoop (close the channel, wait for goroutine). No-op when
// userMgr isn't set — there's nothing to reconcile. Idempotent: a
// non-nil reconcileStopCh means a goroutine is already ticking, so a
// Start() retry after a run-hook failure does not spawn a duplicate.
// stopReconcileLoop nils the channel on exit, so a legitimate Stop+Start
// cycle still boots a fresh loop.
func (c *MihomoContainer) startReconcileLoop() {
	c.startReconcileLoopWithSession(c.ensureSession())
}

func (c *MihomoContainer) startReconcileLoopWithSession(s *mihomoSession) {
	if c.userMgr == nil || s == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.reconcileStopCh != nil {
		c.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	c.reconcileStopCh = stopCh
	s.wg.Add(1)
	c.reconcileWg.Add(1)
	c.mu.Unlock()

	go func(ctx context.Context, stopCh <-chan struct{}) {
		defer s.wg.Done()
		defer c.reconcileWg.Done()
		ticker := time.NewTicker(reconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.reconcileDrift()
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			}
		}
	}(s.ctx, stopCh)
}

// stopReconcileLoop signals the reconcile goroutine to exit and waits for
// it. Idempotent — safe to call when the loop was never started.
func (c *MihomoContainer) stopReconcileLoop() {
	c.mu.Lock()
	stopCh := c.reconcileStopCh
	c.reconcileStopCh = nil
	c.mu.Unlock()

	if stopCh == nil {
		return
	}
	close(stopCh)
	c.reconcileWg.Wait()
}

package singbox

import (
	"bytes"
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

const reconcileInterval = 30 * time.Second

// SingboxContainer implements the Container interface for Mode B sing-box.
//
// Lock ordering (strictly outermost -> innermost):
//
//	BaseContainer.opMu -> inboundsMu -> procMu -> lifecycleMu -> mu
//
// mu is ONLY held for brief in-memory field reads/writes and is never held
// across blocking I/O or while acquiring another lock.
type SingboxContainer struct {
	*container.BaseContainer
	cfg SingboxConfig

	procMu sync.Mutex

	mu                sync.RWMutex
	runner            *process.Runner
	cachedVersion     string
	lastAppliedConfig []byte

	inboundsMu     sync.Mutex
	inbounds       map[string]*SingboxInbound
	outbounds      map[string]contracts.OutboundSpec
	routingRules   map[string]contracts.RoutingRuleSpec
	remoteResolved map[string]*routing.ParsedRuleSet

	storeMgr    *store.StoreManager
	portClaimer container.PortClaimer
	updater     *Updater

	userMgr       *usermanager.UserManager
	userEventCh   chan usermanager.UserEvent
	userMgrSubCh  <-chan usermanager.UserEvent
	forwardStopCh chan struct{}

	reconcileStopCh         chan struct{}
	reconcileWg             sync.WaitGroup
	userEventHandlerStarted bool

	closeOnce sync.Once
	closeWg   sync.WaitGroup
	closed    bool

	lifecycleMu sync.Mutex
	session     *singboxSession
}

var (
	_ container.Container                  = (*SingboxContainer)(nil)
	_ container.ChainCapable               = (*SingboxContainer)(nil)
	_ container.InboundGroupUpdater        = (*SingboxContainer)(nil)
	_ container.InboundMetaProvider        = (*SingboxContainer)(nil)
	_ container.OutboundManager            = (*SingboxContainer)(nil)
	_ container.RoutingRuleManager         = (*SingboxContainer)(nil)
	_ container.ChainRelayEndpointProvider = (*SingboxContainer)(nil)
	_ container.Closable                   = (*SingboxContainer)(nil)
	_ container.StateProvider              = (*SingboxContainer)(nil)
	_ container.Restorable                 = (*SingboxContainer)(nil)
)

// SingboxOption configures optional dependencies on SingboxContainer.
type SingboxOption func(*SingboxContainer)

// WithStoreMgr wires SQLite InboundStore persistence.
func WithStoreMgr(sm *store.StoreManager) SingboxOption {
	return func(c *SingboxContainer) { c.storeMgr = sm }
}

// WithPortClaimer wires the process-wide port authority.
func WithPortClaimer(pc container.PortClaimer) SingboxOption {
	return func(c *SingboxContainer) { c.portClaimer = pc }
}

// WithUserManager wires the UserManager for event-driven forward rules and subscriptions.
func WithUserManager(um *usermanager.UserManager) SingboxOption {
	return func(c *SingboxContainer) { c.userMgr = um }
}

// WithUpdater injects a custom Updater (primarily for tests).
func WithUpdater(u *Updater) SingboxOption {
	return func(c *SingboxContainer) { c.updater = u }
}

// CertScratchDir returns DataDir so FastAddInbound writes PEM/self-signed
// certs to singbox's own writable directory instead of /tmp.
func (c *SingboxContainer) CertScratchDir() string { return c.cfg.DataDir }

type singboxSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type singboxHooks struct {
	c *SingboxContainer
}

func (h *singboxHooks) GetRunFunc() (func() error, func() error) {
	run := func() error {
		s := &singboxSession{}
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

		if err := h.c.startProcess(s.ctx); err != nil {
			cleanupSession()
			return err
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

type singboxProcessController struct {
	c *SingboxContainer
}

func (p *singboxProcessController) Start() error { return p.c.Start() }
func (p *singboxProcessController) Stop() error  { return p.c.Stop() }
func (p *singboxProcessController) IsRunning() bool {
	return p.c.BaseContainer.State() != container.ContainerStateStopped
}
func (p *singboxProcessController) WaitReady(ctx context.Context) error {
	return p.c.WaitReady(ctx)
}

// NewSingboxContainer constructs a SingboxContainer from cfg and options.
func NewSingboxContainer(cfg SingboxConfig, opts ...SingboxOption) (*SingboxContainer, error) {
	if strings.TrimSpace(cfg.LogLevel) == "" {
		cfg.LogLevel = "info"
	}
	c := &SingboxContainer{
		cfg:            cfg,
		inbounds:       make(map[string]*SingboxInbound),
		outbounds:      make(map[string]contracts.OutboundSpec),
		routingRules:   make(map[string]contracts.RoutingRuleSpec),
		remoteResolved: make(map[string]*routing.ParsedRuleSet),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.BaseContainer = container.NewBaseContainer(contracts.ContainerSingbox, &singboxHooks{c: c})

	if c.updater == nil {
		downloadDir := cfg.DataDir
		if downloadDir == "" {
			downloadDir = "/tmp"
		}
		updater, err := NewUpdater(UpdaterConfig{
			BinaryPath:  cfg.BinaryPath,
			DownloadDir: downloadDir,
		})
		if err != nil {
			return nil, fmt.Errorf("singbox: init updater: %w", err)
		}
		updater.SetProcessController(&singboxProcessController{c: c})
		c.updater = updater
	}

	if c.userMgr != nil {
		c.userEventCh = make(chan usermanager.UserEvent, 100)
		c.forwardStopCh = make(chan struct{})
		c.userMgrSubCh = c.userMgr.Subscribe()
		c.closeWg.Add(1)
		go c.forwardUserEvents(c.userMgrSubCh)
	}

	return c, nil
}

// Close idempotently tears down the reconcile loop, session, and user event subscription.
func (c *SingboxContainer) Close() {
	c.closeOnce.Do(func() {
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

func (c *SingboxContainer) isClosed() bool {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	return closed
}

func (c *SingboxContainer) ensureSession() *singboxSession {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.session == nil {
		s := &singboxSession{}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		c.session = s
	}
	return c.session
}

func (c *SingboxContainer) Init(_ any) error { return nil }

// IsRunning reports true only when both BaseContainer and the child sing-box process are running.
func (c *SingboxContainer) IsRunning() bool {
	return c.BaseContainer.IsRunning() && c.isProcessRunning()
}

// State reports the container lifecycle state reconciled with actual process liveness.
func (c *SingboxContainer) State() container.ContainerState {
	st := c.BaseContainer.State()
	if st == container.ContainerStateRunning && !c.isProcessRunning() {
		return container.ContainerStateStopped
	}
	return st
}

// Reload re-renders sing-box.json from the current inbound set, validates with sing-box check,
// and restarts sing-box if running (no-op if stopped).
func (c *SingboxContainer) Reload() error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	cur := c.snapshotInboundsLocked()
	return c.applyConfigLocked(cur, cur)
}

func (c *SingboxContainer) ConfigFile() string { return c.cfg.ConfigFilePath }

func (c *SingboxContainer) SupportsChainOutbound() bool { return true }

// ValidateChainURI verifies rawURI parses and renders cleanly for sing-box outbounds.
func (c *SingboxContainer) ValidateChainURI(rawURI string) error {
	spec, err := chain.ParseURI(rawURI)
	if err != nil {
		return err
	}
	if _, err := chain.RenderSingboxOutbounds("__validate__", spec); err != nil {
		return err
	}
	return nil
}

// GetInboundMeta returns chain and access-group metadata for tag. For chain
// inbounds bound via OutboundTag, ChainOutboundURI and ChainRef are enriched
// dynamically from the referenced outbound spec.
func (c *SingboxContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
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

func (c *SingboxContainer) enrichInboundMetaLocked(meta contracts.InboundMeta) contracts.InboundMeta {
	if meta.OutboundTag != "" {
		if ob, ok := c.outbounds[meta.OutboundTag]; ok {
			meta.ChainOutboundURI = ob.URI
			meta.ChainRef = ob.ChainRef.Clone()
		}
	}
	return meta
}

// SetInboundGroups updates an inbound's access groups in memory and InboundStore
// WITHOUT modifying sing-box.json or restarting sing-box, then reconciles users.
func (c *SingboxContainer) SetInboundGroups(tag string, groups []string) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	normalized, err := contracts.NormalizeGroups(groups)
	if err != nil {
		return fmt.Errorf("singbox: %w", err)
	}

	c.inboundsMu.Lock()
	inb, exists := c.inbounds[tag]
	if !exists {
		c.inboundsMu.Unlock()
		return fmt.Errorf("singbox: inbound %q not found", tag)
	}

	prevGroups := inb.GetGroups()
	inb.SetGroups(normalized)
	if err := c.persistInbound(inb); err != nil {
		inb.SetGroups(prevGroups)
		c.inboundsMu.Unlock()
		return fmt.Errorf("singbox: persist groups for inbound %q: %w", tag, err)
	}
	c.inboundsMu.Unlock()

	c.reconcileUsersForInbound(tag)
	return nil
}

// Restore reloads persisted singbox inbounds, outbounds, and routing rules
// from store (prefetching remote rule lists outside c.inboundsMu), cleans up
// dropped forward rules/ports, and restarts sing-box only when running and
// rendered config differs.
func (c *SingboxContainer) Restore(ctx context.Context) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var dropped []*SingboxInbound
	var dbTags map[string]struct{}
	var keptPorts map[uint32]struct{}

	if c.storeMgr != nil {
		// Prefetch remote routing rule URLs OUTSIDE c.inboundsMu.
		fetched, err := c.prefetchRemoteRoutingRules(ctx, nil)
		if err != nil {
			return fmt.Errorf("singbox: prefetch remote routing rules: %w", err)
		}

		for attempt := 0; ; attempt++ {
			c.inboundsMu.Lock()
			loaded, err := c.loadInboundsFromStoreLocked(fetched)
			if err != nil {
				c.inboundsMu.Unlock()
				return fmt.Errorf("singbox: load inbound records: %w", err)
			}
			if len(loaded.missingRemoteURLs) > 0 && attempt < 2 {
				c.inboundsMu.Unlock()
				extra, fetchErr := c.prefetchRemoteURLs(ctx, loaded.missingRemoteURLs)
				if fetchErr != nil {
					return fmt.Errorf("singbox: prefetch remote routing rules: %w", fetchErr)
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
			data, err := BuildConfigFull(c.cfg, loaded.snapshot, loaded.outboundsSnapshot, loaded.resolvedRules)
			if err != nil {
				c.inboundsMu.Unlock()
				return err
			}
			if c.isProcessRunning() && !bytes.Equal(data, c.getLastAppliedConfig()) {
				prevSnapshot := c.snapshotInboundsLocked()
				if err := c.applyConfigRunningLocked(data, prevSnapshot, loaded.snapshot); err != nil {
					c.inboundsMu.Unlock()
					return err
				}
			}
			c.inbounds = loaded.nextInbounds
			c.outbounds = loaded.nextOutbounds
			c.routingRules = loaded.nextRoutingRules
			c.remoteResolved = loaded.nextRemoteResolved
			dropped = loaded.dropped
			dbTags = loaded.dbTags
			keptPorts = loaded.keptPorts
			c.inboundsMu.Unlock()
			break
		}
	} else {
		c.inboundsMu.Lock()
		snapshot := c.snapshotInboundsLocked()
		data, err := BuildConfigFull(c.cfg, snapshot, c.snapshotOutboundsLocked(), c.snapshotResolvedRulesLocked())
		if err != nil {
			c.inboundsMu.Unlock()
			return err
		}
		if c.isProcessRunning() && !bytes.Equal(data, c.getLastAppliedConfig()) {
			if err := c.applyConfigRunningLocked(data, snapshot, snapshot); err != nil {
				c.inboundsMu.Unlock()
				return err
			}
		}
		c.inboundsMu.Unlock()
	}

	c.cleanupDroppedInbounds(dropped, dbTags, keptPorts)
	c.reconcileUsers()
	return nil
}

func (c *SingboxContainer) Version() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cachedVersion
}

// WaitReady verifies the child sing-box process is alive and its TCP listeners (if any) accept connections.
func (c *SingboxContainer) WaitReady(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.RLock()
	runner := c.runner
	c.mu.RUnlock()
	if runner == nil || !runner.IsRunning() {
		return fmt.Errorf("singbox: WaitReady: process is not running")
	}
	snapshot := c.snapshotInbounds()
	return waitProcessReady(ctx, runner, snapshot)
}

// Update downloads, verifies, swaps, and optionally restarts the sing-box binary.
func (c *SingboxContainer) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	if c.updater == nil {
		return nil, container.ErrNotSupported
	}
	if c.isClosed() {
		return nil, fmt.Errorf("singbox: container is closed")
	}
	if strings.TrimSpace(req.TargetTag) == "" && strings.TrimSpace(c.cfg.ReleaseTag) != "" {
		req.TargetTag = c.cfg.ReleaseTag
	}
	fromVersion := c.Version()

	result, err := c.updater.Update(ctx, req)
	if result != nil {
		result.FromVersion = fromVersion
	}
	if err != nil {
		return result, err
	}
	if result != nil && result.Restarted && !c.isClosed() {
		c.refreshCachedVersionAfterRestart()
	}
	return result, nil
}

func (c *SingboxContainer) refreshCachedVersionAfterRestart() {
	verCtx, cancel := context.WithTimeout(context.Background(), versionProbeTimeout)
	defer cancel()
	v, err := c.probeVersion(verCtx)
	if err != nil {
		log.Warnf("singbox: post-update version probe failed: %v", err)
		return
	}
	if v != "" {
		c.mu.Lock()
		c.cachedVersion = v
		c.mu.Unlock()
	}
}

// FastAddInbound validates, claims a backend port, persists, applies config, and reconciles users.
func (c *SingboxContainer) FastAddInbound(tag string, params map[string]any) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if err := contracts.ValidateInboundTag(tag); err != nil {
		return fmt.Errorf("singbox: %w", err)
	}
	if params == nil {
		return fmt.Errorf("singbox: params must not be nil")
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
		return fmt.Errorf("singbox: chain inbound %q must listen on 127.0.0.1 (got %q)", tag, inb.ListenAddr())
	}
	inb.SetMeta(meta)

	if c.userMgr != nil {
		inb.SetUserManager(c.userMgr)
	}

	if err := c.addInboundWithChainLocked(tag, inb, chainURI, chainRef); err != nil {
		return err
	}
	committed = true

	c.reconcileUsersForInbound(tag)
	return nil
}

// cleanupUncommittedCertFiles removes newly generated "pem"/"self_signed"
// cert/key files inside CertScratchDir when FastAddInbound rolls back, while
// preserving caller-supplied certs and files still referenced by surviving inbounds.
func (c *SingboxContainer) cleanupUncommittedCertFiles(params map[string]any) {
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
			log.Warnf("singbox: cleanup rollback cert file %q: %v", p, err)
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

func (c *SingboxContainer) parseFastAddMetadata(tag string, params map[string]any) (contracts.InboundMeta, string, *contracts.ChainRef, string, string, error) {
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
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: chain_uri and outbound_tag are mutually exclusive")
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
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: %w", err)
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
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: %w", err)
		}
	}

	if inboundType == contracts.InboundTypeChain && chainURI == "" && outboundTag == "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: chain_uri or outbound_tag is required when inbound_type is %q", contracts.InboundTypeChain)
	}
	if inboundType == contracts.InboundTypeDirect && chainURI != "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: chain_uri must be empty when inbound_type is %q", contracts.InboundTypeDirect)
	}
	if inboundType == contracts.InboundTypeDirect && outboundTag != "" {
		return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: outbound_tag must be empty when inbound_type is %q", contracts.InboundTypeDirect)
	}

	var chainRef *contracts.ChainRef
	if inboundType == contracts.InboundTypeChain {
		if listen != "" && listen != "127.0.0.1" {
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: chain inbound %q must listen on 127.0.0.1 (got listen=%q)", tag, listen)
		}
		if listenAddr != "" && listenAddr != "127.0.0.1" {
			return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: chain inbound %q must listen on 127.0.0.1 (got listen_addr=%q)", tag, listenAddr)
		}
		if outboundTag != "" {
			if err := contracts.ValidateOutboundTag(outboundTag); err != nil {
				return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: %w", err)
			}
		} else {
			if err := c.ValidateChainURI(chainURI); err != nil {
				return contracts.InboundMeta{}, "", nil, "", "", fmt.Errorf("singbox: validate chain_uri for %q: %w", tag, err)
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
		return "", fmt.Errorf("singbox: param %q must be string, got %T", key, v)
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
				return nil, fmt.Errorf("singbox: param \"groups\"[%d] must be string, got %T", i, elem)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("singbox: param \"groups\" must be []string, got %T", raw)
	}
}

func (c *SingboxContainer) claimPortForParams(params map[string]any) (map[string]any, uint32, error) {
	requested, err := requirePort(params, "port")
	if err != nil {
		return nil, 0, err
	}
	claimed, err := container.ClaimInboundPort(c.portClaimer, requested)
	if err != nil {
		return nil, 0, fmt.Errorf("singbox: claim listen port for inbound: %w", err)
	}

	resolved := make(map[string]any, len(params))
	for k, v := range params {
		resolved[k] = v
	}
	resolved["port"] = claimed
	return resolved, claimed, nil
}

func (c *SingboxContainer) addInboundLocked(tag string, inb *SingboxInbound) error {
	return c.addInboundWithChainLocked(tag, inb, "", nil)
}

func (c *SingboxContainer) addInboundWithChainLocked(tag string, inb *SingboxInbound, chainURI string, chainRef *contracts.ChainRef) error {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if _, exists := c.inbounds[tag]; exists {
		return fmt.Errorf("singbox: inbound %q already exists", tag)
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
				return fmt.Errorf("singbox: outbound %q: %w", obTag, contracts.ErrOutboundNotFound)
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
				ContainerType: contracts.ContainerSingbox,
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
			return fmt.Errorf("singbox: persist chain outbound %q: %w", newOb.Tag, err)
		}
	}

	if err := c.persistInbound(inb); err != nil {
		if newOb != nil && obStore != nil {
			if obErr := obStore.Delete(string(contracts.ContainerSingbox), newOb.Tag); obErr != nil {
				log.Errorf("singbox: rollback outbound delete for %q failed: %v", newOb.Tag, obErr)
				return fmt.Errorf("singbox: persist inbound and rollback outbound: %w", errors.Join(err, obErr))
			}
		}
		return fmt.Errorf("singbox: persist inbound: %w", err)
	}

	if err := c.applyConfigWithOutboundsLocked(prevInbounds, nextInbounds, nextOutbounds); err != nil {
		rollbackErrs := make([]error, 0, 2)
		if storeErr := c.deleteInboundRecord(tag); storeErr != nil {
			log.Errorf("singbox: rollback store delete for %q failed: %v", tag, storeErr)
			rollbackErrs = append(rollbackErrs, storeErr)
		}
		if newOb != nil && obStore != nil {
			if obErr := obStore.Delete(string(contracts.ContainerSingbox), newOb.Tag); obErr != nil {
				log.Errorf("singbox: rollback outbound delete for %q failed: %v", newOb.Tag, obErr)
				rollbackErrs = append(rollbackErrs, obErr)
			}
		}
		if len(rollbackErrs) > 0 {
			return fmt.Errorf("singbox: apply config and rollback: %w", errors.Join(append([]error{err}, rollbackErrs...)...))
		}
		return fmt.Errorf("singbox: apply config: %w", err)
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

// RemoveInboundConfig removes an inbound by tag, pre-validates the resulting config,
// tears down forward rules, applies the updated sing-box config (restoring forward
// rules if apply fails), deletes the store record, releases its port, and cleans up
// v2raymg-owned cert files if unreferenced.
func (c *SingboxContainer) RemoveInboundConfig(tag string) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}

	needsReconcile := false
	c.inboundsMu.Lock()
	defer func() {
		if needsReconcile {
			c.reconcileUsersForInbound(tag)
		}
	}()
	defer c.inboundsMu.Unlock()

	inb, exists := c.inbounds[tag]
	if !exists {
		return fmt.Errorf("singbox: inbound %q not found", tag)
	}

	prevSnapshot := c.snapshotInboundsLocked()
	nextSnapshot := make([]*SingboxInbound, 0, len(c.inbounds)-1)
	for t, v := range c.inbounds {
		if t == tag {
			continue
		}
		nextSnapshot = append(nextSnapshot, v)
	}

	// Pre-validate resulting config while running BEFORE tearing down user forward rules.
	if c.isProcessRunning() {
		newData, err := BuildConfigFull(c.cfg, nextSnapshot, c.snapshotOutboundsLocked(), c.snapshotResolvedRulesLocked())
		if err != nil {
			return fmt.Errorf("singbox: apply config: %w", err)
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), checkConfigTimeout)
		checkErr := c.checkConfigBytes(checkCtx, newData)
		checkCancel()
		if checkErr != nil {
			return fmt.Errorf("singbox: apply config: %w", checkErr)
		}
	}

	inb.removed.Store(true)
	if err := inb.ReleaseAllUserPorts(); err != nil {
		inb.removed.Store(false)
		needsReconcile = true
		return fmt.Errorf("singbox: release forward rules for inbound %q: %w", tag, err)
	}

	if err := c.applyConfigLocked(prevSnapshot, nextSnapshot); err != nil {
		inb.removed.Store(false)
		needsReconcile = true
		return fmt.Errorf("singbox: apply config: %w", err)
	}

	if err := c.deleteInboundRecord(tag); err != nil {
		inb.removed.Store(false)
		needsReconcile = true
		return fmt.Errorf("singbox: delete inbound record %q: %w", tag, err)
	}

	delete(c.inbounds, tag)
	container.ReleaseInboundPort(c.portClaimer, inb.Port())

	stillReferenced := make(map[string]struct{})
	for _, other := range c.inbounds {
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
			log.Debugf("singbox: keep cert file %q while removing inbound %q; still used by another inbound", p, tag)
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("singbox: cleanup cert file %q for inbound %q: %v", p, tag, err)
		}
	}
	return nil
}

func (c *SingboxContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	inb, exists := c.inbounds[tag]
	if !exists {
		return nil, fmt.Errorf("singbox: inbound %q not found", tag)
	}
	return inb, nil
}

func (c *SingboxContainer) ListInboundConfigs() []inbound.Inbound {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

func (c *SingboxContainer) UserEventChannel() <-chan usermanager.UserEvent { return c.userEventCh }

func (c *SingboxContainer) persistInbound(inb *SingboxInbound) error {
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
		ContainerType:    string(contracts.ContainerSingbox),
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

func (c *SingboxContainer) deleteInboundRecord(tag string) error {
	if c.storeMgr == nil {
		return nil
	}
	return c.storeMgr.InboundStore().Delete(tag)
}

type restoredInboundsState struct {
	nextInbounds       map[string]*SingboxInbound
	snapshot           []*SingboxInbound
	nextOutbounds      map[string]contracts.OutboundSpec
	outboundsSnapshot  []contracts.OutboundSpec
	nextRoutingRules   map[string]contracts.RoutingRuleSpec
	nextRemoteResolved map[string]*routing.ParsedRuleSet
	resolvedRules      []routing.ResolvedRule
	missingRemoteURLs  []string
	dropped            []*SingboxInbound
	dbTags             map[string]struct{}
	keptPorts          map[uint32]struct{}
}

// loadInboundsFromStoreLocked reads persisted singbox records into fresh maps without
// mutating container fields until the caller commits. Caller MUST hold c.inboundsMu.
func (c *SingboxContainer) loadInboundsFromStoreLocked(fetched map[string]remoteRuleFetchResult) (*restoredInboundsState, error) {
	if _, err := c.storeMgr.MigrateLegacyChainInbounds(); err != nil {
		return nil, fmt.Errorf("migrate legacy chain inbounds: %w", err)
	}
	nextOutbounds, err := c.loadOutboundsFromStoreLocked()
	if err != nil {
		return nil, err
	}
	records, err := c.storeMgr.InboundStore().Load()
	if err != nil {
		return nil, err
	}

	prevInbounds := c.inbounds
	nextInbounds := make(map[string]*SingboxInbound, len(records))
	dbTags := make(map[string]struct{})
	keptPorts := make(map[uint32]struct{})

	for _, rec := range records {
		if rec.ContainerType != string(contracts.ContainerSingbox) {
			continue
		}
		dbTags[rec.Tag] = struct{}{}
		inb, err := FromNative(rec.NativeJSON)
		if err != nil {
			log.Warnf("singbox: skip unrecoverable inbound record %q: %v", rec.Tag, err)
			continue
		}
		inboundType, err := contracts.NormalizeInboundType(rec.InboundType)
		if err != nil {
			log.Warnf("singbox: skip inbound record %q with invalid inbound_type %q: %v", rec.Tag, rec.InboundType, err)
			continue
		}
		var obTag, chainURI string
		var chainRef *contracts.ChainRef
		if inboundType == contracts.InboundTypeChain {
			obTag = strings.TrimSpace(rec.OutboundTag)
			if obTag != "" {
				if _, ok := nextOutbounds[obTag]; !ok {
					log.Warnf("singbox: skip chain inbound record %q referencing missing outbound %q (fail-closed)",
						rec.Tag, obTag)
					continue
				}
				chainURI = ""
				chainRef = nil
			} else {
				if err := c.ValidateChainURI(rec.ChainOutboundURI); err != nil {
					log.Warnf("singbox: skip chain inbound record %q with invalid chain_outbound_uri (%s): %v",
						rec.Tag, chain.RedactURI(rec.ChainOutboundURI), err)
					continue
				}
				chainURI = rec.ChainOutboundURI
				if strings.TrimSpace(rec.ChainRefJSON) != "" {
					var refErr error
					chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
					if refErr != nil {
						log.Warnf("singbox: invalid chain_ref_json for inbound %q, ignoring: %v", rec.Tag, refErr)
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
			log.Warnf("singbox: skip inbound record %q with invalid groups: %v", rec.Tag, err)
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
		if c.userMgr != nil {
			inb.SetUserManager(c.userMgr)
		}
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

	var dropped []*SingboxInbound
	for tag, prev := range prevInbounds {
		if next, kept := nextInbounds[tag]; !kept || next.Port() != prev.Port() {
			dropped = append(dropped, prev)
		}
	}

	snapshot := make([]*SingboxInbound, 0, len(nextInbounds))
	for _, inb := range nextInbounds {
		snapshot = append(snapshot, inb)
	}

	nextRoutingRules, nextRemoteResolved, resolvedRules, missingURLs, err := c.loadRoutingRulesLocked(nextInbounds, nextOutbounds, fetched)
	if err != nil {
		return nil, fmt.Errorf("load routing rule records: %w", err)
	}

	return &restoredInboundsState{
		nextInbounds:       nextInbounds,
		snapshot:           snapshot,
		nextOutbounds:      nextOutbounds,
		outboundsSnapshot:  outboundMapSlice(nextOutbounds),
		nextRoutingRules:   nextRoutingRules,
		nextRemoteResolved: nextRemoteResolved,
		resolvedRules:      resolvedRules,
		missingRemoteURLs:  missingURLs,
		dropped:            dropped,
		dbTags:             dbTags,
		keptPorts:          keptPorts,
	}, nil
}

func (c *SingboxContainer) cleanupDroppedInbounds(dropped []*SingboxInbound, dbTags map[string]struct{}, keptPorts map[uint32]struct{}) {
	for _, prev := range dropped {
		prev.removed.Store(true)
		if err := prev.ReleaseAllUserPorts(); err != nil {
			log.Warnf("singbox: release forward rules for dropped inbound %q on restore failed: %v", prev.Tag(), err)
		}
		if _, stillPersisted := dbTags[prev.Tag()]; !stillPersisted {
			if _, portUsed := keptPorts[prev.Port()]; !portUsed {
				container.ReleaseInboundPort(c.portClaimer, prev.Port())
			}
		}
	}
}

func (c *SingboxContainer) snapshotInboundsLocked() []*SingboxInbound {
	out := make([]*SingboxInbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

func (c *SingboxContainer) snapshotInbounds() []*SingboxInbound {
	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()
	return c.snapshotInboundsLocked()
}

func (c *SingboxContainer) forwardUserEvents(source <-chan usermanager.UserEvent) {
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
				}
			}
		case <-c.forwardStopCh:
			return
		}
	}
}

func (c *SingboxContainer) startUserEventHandler() {
	c.startUserEventHandlerWithSession(c.ensureSession())
}

func (c *SingboxContainer) startUserEventHandlerWithSession(s *singboxSession) {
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

func (c *SingboxContainer) handleUserEvent(event usermanager.UserEvent) {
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

func (c *SingboxContainer) syncUserToInbound(username string, user *contracts.User) {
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
				log.Warn("singbox: add user to inbound failed",
					"user", username, "inbound", inb.Tag(), "err", err)
			} else if !c.userMgr.CanUserAccessInbound(user, inb.GetGroups()) {
				_ = inb.RemoveUser(username)
			}
		} else {
			if err := inb.RemoveUser(username); err != nil {
				log.Warn("singbox: remove unauthorized user from inbound failed",
					"user", username, "inbound", inb.Tag(), "err", err)
			}
		}
		inb.userSyncMu.Unlock()
	}
}

func (c *SingboxContainer) removeUserFromInbounds(username string) {
	for _, inb := range c.snapshotInbounds() {
		inb.userSyncMu.Lock()
		if err := inb.RemoveUser(username); err != nil {
			log.Warn("singbox: remove user from inbound failed",
				"user", username, "inbound", inb.Tag(), "err", err)
		}
		inb.userSyncMu.Unlock()
	}
}

func (c *SingboxContainer) reconcileUsers() {
	if c.userMgr == nil {
		return
	}
	users := c.userMgr.ListAllUsers()
	active := indexUsersByName(users)

	for _, inb := range c.snapshotInbounds() {
		c.reconcileInboundUsers(inb, users, active)
	}
}

func (c *SingboxContainer) reconcileUsersForInbound(tag string) {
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

func (c *SingboxContainer) reconcileInboundUsers(inb *SingboxInbound, users []*contracts.User, active map[string]*contracts.User) {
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
			log.Warn("singbox: reconcile remove stale/unauthorized user failed",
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
			log.Warn("singbox: reconcile add user failed",
				"user", user.Username, "inbound", inb.Tag(), "err", err)
			continue
		}
		if !c.userMgr.CanUserAccessInbound(user, inb.GetGroups()) {
			_ = inb.RemoveUser(user.Username)
		}
	}
}

func (c *SingboxContainer) reconcileDrift() {
	c.reconcileUsers()
	c.restartDeadProcessIfNeeded()
}

func (c *SingboxContainer) startReconcileLoop() {
	c.startReconcileLoopWithSession(c.ensureSession())
}

func (c *SingboxContainer) startReconcileLoopWithSession(s *singboxSession) {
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

func (c *SingboxContainer) stopReconcileLoop() {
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

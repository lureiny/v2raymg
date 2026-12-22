// Package container defines the Container interface and core types.
package container

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
)

// ContainerEntry describes a single container's enable configuration.
type ContainerEntry struct {
	Type contracts.ContainerType `yaml:"type"   json:"type"`
	// Deprecated: Configuring or toggling containers in the config file is
	// deprecated and retained temporarily for upgrade migration; runtime state
	// lives in SQLite container_states.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Config holds container-specific configuration as key-value pairs.
	// It is decoded via Factory.NewConfigObj().Decode(Config).
	Config map[string]any `yaml:"config" json:"config"`
}

// ContainerMgrConfig holds the full set of containers to manage.
//
// Deprecated: Configuring or toggling containers in the config file is
// deprecated and retained temporarily for upgrade migration; runtime state
// lives in SQLite container_states.
type ContainerMgrConfig struct {
	Containers []ContainerEntry `yaml:"containers" json:"containers"`
}

// ContainerStateSnapshot describes the current runtime and persisted state of
// a container type.
type ContainerStateSnapshot struct {
	Type          contracts.ContainerType `json:"type"`
	Enabled       bool                    `json:"enabled"`
	State         string                  `json:"state"`
	SupportsChain bool                    `json:"supports_chain"`
	Version       string                  `json:"version"`
	Source        string                  `json:"source"`
}

// Restorable is an optional capability interface for containers that support
// state restoration after restart.
type Restorable interface {
	Restore(ctx context.Context) error
}

// ContainerMgr manages the lifecycle of multiple Container instances.
// It is agnostic to any specific container type — all creation is delegated
// to registered Factory implementations.
type ContainerMgr struct {
	mu            sync.RWMutex
	instances     map[contracts.ContainerType]Container
	buildOpts     BuildOptions // common dependencies provided at construction time
	stateStore    store.ContainerStateStore
	fileTemplates map[contracts.ContainerType]map[string]any
	fileEnabled   map[contracts.ContainerType]bool
	sources       map[contracts.ContainerType]string
	claimedPorts  map[contracts.ContainerType]map[uint32]bool
	relayHook     RelayLifecycleHook
	opMuLock      sync.Mutex
	opMu          map[contracts.ContainerType]*sync.Mutex
}

// NewContainerMgr creates a new ContainerMgr with the given store manager and build options.
func NewContainerMgr(storeMgr *store.StoreManager, opts BuildOptions) *ContainerMgr {
	opts.StoreMgr = storeMgr
	var stateStore store.ContainerStateStore
	if storeMgr != nil {
		stateStore = storeMgr.ContainerStateStore()
	}
	return &ContainerMgr{
		instances:     make(map[contracts.ContainerType]Container),
		buildOpts:     opts,
		stateStore:    stateStore,
		fileTemplates: make(map[contracts.ContainerType]map[string]any),
		fileEnabled:   make(map[contracts.ContainerType]bool),
		sources:       make(map[contracts.ContainerType]string),
		claimedPorts:  make(map[contracts.ContainerType]map[uint32]bool),
		opMu:          make(map[contracts.ContainerType]*sync.Mutex),
	}
}

// SetStateStoreForTest overrides the ContainerStateStore used by ContainerMgr
// for unit testing.
func (m *ContainerMgr) SetStateStoreForTest(s store.ContainerStateStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateStore = s
}

// SetRelayLifecycleHook sets the lifecycle hook notified when containers are
// disabled, enabled, or rolled back so chain relays remain consistent.
func (m *ContainerMgr) SetRelayLifecycleHook(hook RelayLifecycleHook) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.relayHook = hook
}

func (m *ContainerMgr) containerOpLock(ct contracts.ContainerType) *sync.Mutex {
	m.opMuLock.Lock()
	defer m.opMuLock.Unlock()
	if m.opMu == nil {
		m.opMu = make(map[contracts.ContainerType]*sync.Mutex)
	}
	mu, ok := m.opMu[ct]
	if !ok {
		mu = &sync.Mutex{}
		m.opMu[ct] = mu
	}
	return mu
}

// ValidateRuntimeConfigOverride rejects runtime config overrides that attempt
// to set restricted executable or filesystem path keys.
func ValidateRuntimeConfigOverride(cfg map[string]any) error {
	for k, v := range cfg {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "binary_path", "config_file", "config_file_path", "data_dir", "cert_file", "key_file":
			return fmt.Errorf("runtime config override key %q is not allowed", k)
		}
		if nested, ok := v.(map[string]any); ok {
			if err := ValidateRuntimeConfigOverride(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadFromConfig instantiates all enabled containers using upgrade-bootstrap and
// SQLite-precedence semantics. Config entries populate SQLite container_states on
// first boot; when SQLite already has a row that differs from cfg, SQLite wins
// and a warning is logged with top-level diff_keys (never values). Any enabled
// rows in SQLite absent from cfg are also instantiated.
func (m *ContainerMgr) LoadFromConfig(cfg ContainerMgrConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	seenInConfig := make(map[contracts.ContainerType]bool, len(cfg.Containers))
	for _, entry := range cfg.Containers {
		ct := contracts.NormalizeContainerType(string(entry.Type))
		if ct == "" {
			return fmt.Errorf("container type must not be empty")
		}
		if seenInConfig[ct] {
			return fmt.Errorf("duplicate container type %q in config", ct)
		}
		seenInConfig[ct] = true
	}

	var claimedOnLoad []uint32
	rollbackLoadClaims := func() {
		for _, p := range claimedOnLoad {
			ReleaseInboundPort(m.buildOpts.PortClaimer, p)
		}
	}

	for _, entry := range cfg.Containers {
		ct := contracts.NormalizeContainerType(string(entry.Type))

		fileCfgMap, fileCfgJSON, err := canonicalizeConfigMap(entry.Config)
		if err != nil {
			rollbackLoadClaims()
			return fmt.Errorf("canonicalize config for container type %q: %w", ct, err)
		}

		m.fileTemplates[ct] = cloneConfigMap(fileCfgMap)
		m.fileEnabled[ct] = entry.Enabled

		effectiveEnabled := entry.Enabled
		effectiveConfig := cloneConfigMap(fileCfgMap)
		source := "config"

		if m.stateStore != nil {
			rec, err := m.stateStore.Get(string(ct))
			if err != nil {
				rollbackLoadClaims()
				return fmt.Errorf("get container state %q: %w", ct, err)
			}
			if rec == nil {
				// Case A: upgrade bootstrap — seed SQLite from config entry.
				if err := m.stateStore.Upsert(&store.ContainerStateRecord{
					ContainerType: string(ct),
					Enabled:       entry.Enabled,
					ConfigJSON:    fileCfgJSON,
				}); err != nil {
					rollbackLoadClaims()
					return fmt.Errorf("bootstrap container state %q: %w", ct, err)
				}
			} else {
				// Case B: SQLite already has a row — SQLite wins on any diff.
				dbCfgMap, dbCfgJSON, err := canonicalizeConfigJSON(rec.ConfigJSON)
				if err != nil {
					rollbackLoadClaims()
					return fmt.Errorf("invalid config_json in container_states for %q: %w", ct, err)
				}
				if rec.Enabled != entry.Enabled || dbCfgJSON != fileCfgJSON {
					diffKeys := diffTopLevelKeys(fileCfgMap, dbCfgMap)
					log.Warn("container state in SQLite differs from config; SQLite takes precedence",
						"container", string(ct),
						"config_enabled", entry.Enabled,
						"sqlite_enabled", rec.Enabled,
						"diff_keys", strings.Join(diffKeys, ","),
					)
					source = "runtime"
				}
				effectiveEnabled = rec.Enabled
				if len(dbCfgMap) > 0 {
					effectiveConfig = cloneConfigMap(dbCfgMap)
				} else {
					effectiveConfig = cloneConfigMap(fileCfgMap)
				}
			}
		}

		m.sources[ct] = source
		if !effectiveEnabled {
			continue
		}

		instance, newlyClaimed, err := m.instantiateContainer(ct, effectiveConfig)
		claimedOnLoad = append(claimedOnLoad, newlyClaimed...)
		if err != nil {
			rollbackLoadClaims()
			return err
		}
		m.instances[ct] = instance
	}

	if m.stateStore != nil {
		rows, err := m.stateStore.List()
		if err != nil {
			rollbackLoadClaims()
			return fmt.Errorf("list container states: %w", err)
		}
		for _, rec := range rows {
			if rec == nil {
				continue
			}
			ct := contracts.NormalizeContainerType(rec.ContainerType)
			if ct == "" || seenInConfig[ct] {
				continue
			}
			m.sources[ct] = "runtime"
			if !rec.Enabled {
				continue
			}

			dbCfgMap, _, err := canonicalizeConfigJSON(rec.ConfigJSON)
			if err != nil {
				rollbackLoadClaims()
				return fmt.Errorf("invalid config_json in container_states for %q: %w", ct, err)
			}
			resolvedConfig := cloneConfigMap(dbCfgMap)
			if len(dbCfgMap) == 0 {
				if tmpl, ok := m.fileTemplates[ct]; ok {
					resolvedConfig = cloneConfigMap(tmpl)
				} else {
					resolvedConfig = map[string]any{}
				}
			}

			instance, newlyClaimed, err := m.instantiateContainer(ct, resolvedConfig)
			claimedOnLoad = append(claimedOnLoad, newlyClaimed...)
			if err != nil {
				rollbackLoadClaims()
				return err
			}
			m.instances[ct] = instance
		}
	}

	return nil
}

func (m *ContainerMgr) instantiateContainer(ct contracts.ContainerType, cfgMap map[string]any) (Container, []uint32, error) {
	factory, ok := GetFactory(ct)
	if !ok {
		return nil, nil, fmt.Errorf("no factory registered for container type %q", ct)
	}

	cfgObj := factory.NewConfigObj()
	if err := cfgObj.Decode(cloneConfigMap(cfgMap)); err != nil {
		return nil, nil, fmt.Errorf("decode config for container type %q: %w", ct, err)
	}

	opts := m.buildOpts
	opts.Config = cfgObj

	instance, err := factory.New(opts)
	if err != nil {
		return nil, nil, fmt.Errorf("create container type %q: %w", ct, err)
	}

	var newlyClaimed []uint32
	var portsToTrack []uint32
	if pd, ok := cfgObj.(PortDeclarator); ok && m.buildOpts.PortClaimer != nil {
		unreserver, _ := m.buildOpts.PortClaimer.(PortUnreserver)
		checker, hasChecker := m.buildOpts.PortClaimer.(interface{ IsPortAllocated(uint32) bool })
		otherOwned := m.portsOwnedByOtherLocked(ct)
		for _, p := range pd.FixedInboundPorts() {
			if p == 0 {
				continue
			}
			if unreserver != nil && unreserver.IsPortReserved(p) {
				continue
			}
			if otherOwned[p] {
				continue
			}
			if hasChecker && !checker.IsPortAllocated(p) {
				if _, err := ClaimInboundPort(m.buildOpts.PortClaimer, p); err != nil {
					for _, claimed := range newlyClaimed {
						ReleaseInboundPort(m.buildOpts.PortClaimer, claimed)
					}
					if cl, ok := instance.(Closable); ok {
						cl.Close()
					}
					return nil, nil, fmt.Errorf("claim fixed inbound port %d for container %q: %w", p, ct, err)
				}
				newlyClaimed = append(newlyClaimed, p)
				portsToTrack = append(portsToTrack, p)
			} else if hasChecker {
				// Already pre-claimed at startup and not owned by another container/relay.
				portsToTrack = append(portsToTrack, p)
			}
		}
	}
	if len(portsToTrack) > 0 {
		if m.claimedPorts == nil {
			m.claimedPorts = make(map[contracts.ContainerType]map[uint32]bool)
		}
		if m.claimedPorts[ct] == nil {
			m.claimedPorts[ct] = make(map[uint32]bool)
		}
		for _, p := range portsToTrack {
			m.claimedPorts[ct][p] = true
		}
	}
	return instance, newlyClaimed, nil
}

// portsOwnedByOtherLocked returns ports claimed by other containers, persisted
// inbounds of other containers, or persisted chain relays. Caller must hold m.mu.
func (m *ContainerMgr) portsOwnedByOtherLocked(ct contracts.ContainerType) map[uint32]bool {
	owned := make(map[uint32]bool)
	for otherCT, ports := range m.claimedPorts {
		if otherCT == ct {
			continue
		}
		for p, ok := range ports {
			if ok {
				owned[p] = true
			}
		}
	}
	if m.buildOpts.StoreMgr != nil {
		if ibStore := m.buildOpts.StoreMgr.InboundStore(); ibStore != nil {
			if records, err := ibStore.Load(); err == nil {
				ctOwnPersisted := make(map[uint32]bool)
				otherPersisted := make(map[uint32]bool)
				for _, rec := range records {
					if rec == nil {
						continue
					}
					p, ok := ParsePersistedPort(rec)
					if !ok || p == 0 {
						continue
					}
					if contracts.NormalizeContainerType(rec.ContainerType) == ct {
						ctOwnPersisted[p] = true
					} else {
						otherPersisted[p] = true
					}
				}
				for p := range otherPersisted {
					if !ctOwnPersisted[p] {
						owned[p] = true
					}
				}
			}
		}
		if crStore := m.buildOpts.StoreMgr.ChainRelayStore(); crStore != nil {
			if recs, err := crStore.List(); err == nil {
				for _, rec := range recs {
					if rec != nil && rec.BindPort > 0 {
						owned[rec.BindPort] = true
					}
				}
			}
		}
	}
	return owned
}

// EnableContainer dynamically enables, starts, restores, and persists a
// container type at runtime. Calling EnableContainer on an already-enabled
// container without cfgOverride is idempotent and does not restart it; passing
// non-empty cfgOverride while enabled returns an error.
func (m *ContainerMgr) EnableContainer(ctx context.Context, rawType string, cfgOverride map[string]any) (*ContainerStateSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateRuntimeConfigOverride(cfgOverride); err != nil {
		return nil, err
	}

	ct := contracts.NormalizeContainerType(rawType)
	if ct == "" {
		return nil, fmt.Errorf("container type must not be empty")
	}
	factory, ok := GetFactory(ct)
	if !ok {
		return nil, fmt.Errorf("no factory registered for container type %q", ct)
	}

	opMu := m.containerOpLock(ct)
	opMu.Lock()
	defer opMu.Unlock()

	m.mu.RLock()
	existingInst, exists := m.instances[ct]
	existingSource := m.sources[ct]
	fileTmpl := cloneConfigMap(m.fileTemplates[ct])
	stateStore := m.stateStore
	relayHook := m.relayHook
	alreadyClaimed := make(map[uint32]bool, len(m.claimedPorts[ct]))
	for p, ok := range m.claimedPorts[ct] {
		if ok {
			alreadyClaimed[p] = true
		}
	}
	m.mu.RUnlock()

	if exists && existingInst != nil {
		if len(cfgOverride) > 0 {
			return nil, fmt.Errorf("container %q is already enabled; disable it before applying config overrides", ct)
		}
		if existingSource == "" {
			existingSource = "runtime"
		}
		snap := snapshotForInstance(ct, existingInst, existingSource)
		return &snap, nil
	}

	baseMap := map[string]any{}
	if stateStore != nil {
		rec, err := stateStore.Get(string(ct))
		if err != nil {
			return nil, fmt.Errorf("get container state %q: %w", ct, err)
		}
		if rec != nil {
			dbMap, _, err := canonicalizeConfigJSON(rec.ConfigJSON)
			if err != nil {
				return nil, fmt.Errorf("invalid config_json in container_states for %q: %w", ct, err)
			}
			if len(dbMap) > 0 {
				baseMap = dbMap
			} else if len(fileTmpl) > 0 {
				baseMap = fileTmpl
			}
		} else if len(fileTmpl) > 0 {
			baseMap = fileTmpl
		}
	} else if len(fileTmpl) > 0 {
		baseMap = fileTmpl
	}

	for k, v := range cfgOverride {
		baseMap[k] = v
	}

	mergedMap, canonicalJSON, err := canonicalizeConfigMap(baseMap)
	if err != nil {
		return nil, fmt.Errorf("canonicalize config for container type %q: %w", ct, err)
	}

	cfgObj := factory.NewConfigObj()
	if err := cfgObj.Decode(cloneConfigMap(mergedMap)); err != nil {
		return nil, fmt.Errorf("decode config for container type %q: %w", ct, err)
	}

	var newlyReserved []uint32
	var newlyClaimed []uint32
	unreserver, _ := m.buildOpts.PortClaimer.(PortUnreserver)
	releaseNewlyClaimed := func() {
		for _, port := range newlyClaimed {
			ReleaseInboundPort(m.buildOpts.PortClaimer, port)
		}
		if unreserver != nil {
			for _, port := range newlyReserved {
				unreserver.UnreservePort(port)
			}
		}
	}

	if pd, ok := cfgObj.(PortDeclarator); ok && m.buildOpts.PortClaimer != nil {
		if reserver, ok := m.buildOpts.PortClaimer.(PortReserver); ok {
			reservedSet := make(map[uint32]bool)
			for _, port := range pd.ManagementPorts() {
				if port == 0 || reservedSet[port] {
					continue
				}
				wasReserved := unreserver != nil && unreserver.IsPortReserved(port)
				if err := reserver.ReservePort(port); err != nil {
					releaseNewlyClaimed()
					return nil, fmt.Errorf("reserve management port %d for container %q: %w", port, ct, err)
				}
				reservedSet[port] = true
				if unreserver != nil && !wasReserved {
					newlyReserved = append(newlyReserved, port)
				}
			}
		}

		persistedPorts, err := m.persistedInboundPortsForContainer(ct)
		if err != nil {
			releaseNewlyClaimed()
			return nil, fmt.Errorf("load persisted inbound ports for container %q: %w", ct, err)
		}
		claimedSet := make(map[uint32]bool)
		for _, port := range pd.FixedInboundPorts() {
			if port == 0 || persistedPorts[port] || alreadyClaimed[port] || claimedSet[port] {
				continue
			}
			if _, err := ClaimInboundPort(m.buildOpts.PortClaimer, port); err != nil {
				releaseNewlyClaimed()
				return nil, fmt.Errorf("claim fixed inbound port %d for container %q: %w", port, ct, err)
			}
			claimedSet[port] = true
			newlyClaimed = append(newlyClaimed, port)
		}
	}

	opts := m.buildOpts
	opts.Config = cfgObj
	instance, err := factory.New(opts)
	if err != nil {
		releaseNewlyClaimed()
		return nil, fmt.Errorf("create container type %q: %w", ct, err)
	}

	rollbackInstance := func(suspendForwards bool) {
		if stopErr := instance.Stop(); stopErr != nil {
			log.Warn("enable container rollback Stop failed", "container", string(ct), "err", stopErr)
		}
		if suspendForwards && m.buildOpts.UserManager != nil {
			if suspErr := m.buildOpts.UserManager.SuspendContainerForwards(ct); suspErr != nil {
				log.Warn("enable container rollback SuspendContainerForwards failed", "container", string(ct), "err", suspErr)
			}
		}
		if suspendForwards && relayHook != nil {
			if suspErr := relayHook.SuspendContainerRelays(ct); suspErr != nil {
				log.Warn("enable container rollback SuspendContainerRelays failed", "container", string(ct), "err", suspErr)
			}
		}
		if cl, ok := instance.(Closable); ok {
			cl.Close()
		}
		releaseNewlyClaimed()
	}

	if m.buildOpts.UserManager != nil {
		m.buildOpts.UserManager.ResumeContainerForwards(ct)
	}

	if err := instance.Start(); err != nil {
		rollbackInstance(true)
		return nil, fmt.Errorf("start container %q: %w", ct, err)
	}
	if waiter, ok := instance.(interface{ WaitForAPIReady(context.Context) error }); ok {
		if err := waiter.WaitForAPIReady(ctx); err != nil {
			rollbackInstance(true)
			return nil, fmt.Errorf("wait container %q API ready: %w", ct, err)
		}
	}
	if restorable, ok := instance.(Restorable); ok {
		if err := restorable.Restore(ctx); err != nil {
			rollbackInstance(true)
			return nil, fmt.Errorf("restore container %q: %w", ct, err)
		}
	}

	if relayHook != nil {
		var restoreErr error
		if directHook, ok := relayHook.(interface {
			RestoreContainerRelaysWithContainer(contracts.ContainerType, Container) error
		}); ok {
			restoreErr = directHook.RestoreContainerRelaysWithContainer(ct, instance)
		} else {
			restoreErr = relayHook.RestoreContainerRelays(ct)
		}
		if restoreErr != nil {
			log.Warn("enable container RestoreContainerRelays failed", "container", string(ct), "err", restoreErr)
		}
	}

	if stateStore != nil {
		if err := stateStore.Upsert(&store.ContainerStateRecord{
			ContainerType: string(ct),
			Enabled:       true,
			ConfigJSON:    canonicalJSON,
		}); err != nil {
			rollbackInstance(true)
			return nil, fmt.Errorf("persist container state %q: %w", ct, err)
		}
	}

	var stalePorts []uint32
	if pd, ok := cfgObj.(PortDeclarator); ok && len(alreadyClaimed) > 0 {
		newFixed := make(map[uint32]bool)
		for _, p := range pd.FixedInboundPorts() {
			if p > 0 {
				newFixed[p] = true
			}
		}
		currentPersisted, persistErr := m.persistedInboundPortsForContainer(ct)
		if persistErr != nil {
			log.Warn("load persisted inbound ports for stale port cleanup failed", "container", string(ct), "err", persistErr)
		} else {
			for p := range alreadyClaimed {
				if !newFixed[p] && !currentPersisted[p] {
					stalePorts = append(stalePorts, p)
				}
			}
		}
	}

	m.mu.Lock()
	m.instances[ct] = instance
	m.sources[ct] = "runtime"
	if len(newlyClaimed) > 0 {
		if m.claimedPorts == nil {
			m.claimedPorts = make(map[contracts.ContainerType]map[uint32]bool)
		}
		if m.claimedPorts[ct] == nil {
			m.claimedPorts[ct] = make(map[uint32]bool)
		}
		for _, p := range newlyClaimed {
			m.claimedPorts[ct][p] = true
		}
	}
	otherOwned := m.portsOwnedByOtherLocked(ct)
	var releaseStale []uint32
	for _, p := range stalePorts {
		if m.claimedPorts[ct] != nil {
			delete(m.claimedPorts[ct], p)
		}
		if !otherOwned[p] {
			releaseStale = append(releaseStale, p)
		}
	}
	m.mu.Unlock()

	for _, p := range releaseStale {
		ReleaseInboundPort(m.buildOpts.PortClaimer, p)
	}

	snap := snapshotForInstance(ct, instance, "runtime")
	return &snap, nil
}

// DisableContainer persists the disabled state for rawType first (fail-closed),
// removes the live instance, stops it, suspends its active forward rules
// without deleting PortMappings or persisted inbounds, and closes it if Closable.
func (m *ContainerMgr) DisableContainer(ctx context.Context, rawType string) (*ContainerStateSnapshot, error) {
	_ = ctx
	ct := contracts.NormalizeContainerType(rawType)
	if ct == "" {
		return nil, fmt.Errorf("container type must not be empty")
	}

	opMu := m.containerOpLock(ct)
	opMu.Lock()
	defer opMu.Unlock()

	_, factoryRegistered := GetFactory(ct)

	m.mu.RLock()
	_, inInstances := m.instances[ct]
	fileTmpl := cloneConfigMap(m.fileTemplates[ct])
	stateStore := m.stateStore
	m.mu.RUnlock()

	if !factoryRegistered && !inInstances {
		return nil, fmt.Errorf("unknown container type %q", rawType)
	}

	preservedConfigJSON := "{}"
	if stateStore != nil {
		rec, err := stateStore.Get(string(ct))
		if err != nil {
			return nil, fmt.Errorf("get container state %q: %w", ct, err)
		}
		if rec != nil {
			dbMap, canonicalDB, dbErr := canonicalizeConfigJSON(rec.ConfigJSON)
			if dbErr == nil && len(dbMap) > 0 {
				preservedConfigJSON = canonicalDB
			} else if len(fileTmpl) > 0 {
				_, canonical, err := canonicalizeConfigMap(fileTmpl)
				if err != nil {
					return nil, fmt.Errorf("canonicalize template config for %q: %w", ct, err)
				}
				preservedConfigJSON = canonical
			} else {
				preservedConfigJSON = rec.ConfigJSON
			}
		} else if len(fileTmpl) > 0 {
			_, canonical, err := canonicalizeConfigMap(fileTmpl)
			if err != nil {
				return nil, fmt.Errorf("canonicalize template config for %q: %w", ct, err)
			}
			preservedConfigJSON = canonical
		}
	} else if len(fileTmpl) > 0 {
		_, canonical, err := canonicalizeConfigMap(fileTmpl)
		if err != nil {
			return nil, fmt.Errorf("canonicalize template config for %q: %w", ct, err)
		}
		preservedConfigJSON = canonical
	}

	// Fail-closed: persist disabled state before stopping or removing live instance.
	if stateStore != nil {
		if err := stateStore.Upsert(&store.ContainerStateRecord{
			ContainerType: string(ct),
			Enabled:       false,
			ConfigJSON:    preservedConfigJSON,
		}); err != nil {
			return nil, fmt.Errorf("persist disabled state for container %q: %w", ct, err)
		}
	}

	m.mu.Lock()
	inst := m.instances[ct]
	relayHook := m.relayHook
	delete(m.instances, ct)
	m.sources[ct] = "runtime"
	m.mu.Unlock()

	if inst != nil {
		if err := inst.Stop(); err != nil {
			log.Warn("disable container Stop failed", "container", string(ct), "err", err)
		}
		if m.buildOpts.UserManager != nil {
			if err := m.buildOpts.UserManager.SuspendContainerForwards(ct); err != nil {
				log.Warn("disable container SuspendContainerForwards failed", "container", string(ct), "err", err)
			}
		}
		if cl, ok := inst.(Closable); ok {
			cl.Close()
		}
	}
	if relayHook != nil {
		if err := relayHook.SuspendContainerRelays(ct); err != nil {
			log.Warn("disable container SuspendContainerRelays failed", "container", string(ct), "err", err)
		}
	}

	return &ContainerStateSnapshot{
		Type:    ct,
		Enabled: false,
		State:   "disabled",
		Source:  "runtime",
	}, nil
}

// ListContainerStates returns a deterministic list of container states sorted
// by Type. When includeDisabled is true, it includes the union of
// RegisteredTypes(), loaded instances, config templates, and container_states rows.
func (m *ContainerMgr) ListContainerStates(includeDisabled bool) []ContainerStateSnapshot {
	m.mu.RLock()
	stateStore := m.stateStore
	instancesCopy := make(map[contracts.ContainerType]Container, len(m.instances))
	for k, v := range m.instances {
		instancesCopy[k] = v
	}
	sourcesCopy := make(map[contracts.ContainerType]string, len(m.sources))
	for k, v := range m.sources {
		sourcesCopy[k] = v
	}
	templatesCopy := make(map[contracts.ContainerType]bool, len(m.fileTemplates))
	for k := range m.fileTemplates {
		templatesCopy[k] = true
	}
	m.mu.RUnlock()

	dbRecords := make(map[contracts.ContainerType]*store.ContainerStateRecord)
	if includeDisabled && stateStore != nil {
		rows, err := stateStore.List()
		if err != nil {
			log.Warn("list container states from store failed", "err", err)
		} else {
			for _, rec := range rows {
				if rec == nil {
					continue
				}
				ct := contracts.NormalizeContainerType(rec.ContainerType)
				if ct != "" {
					dbRecords[ct] = rec
				}
			}
		}
	}

	typeSet := make(map[contracts.ContainerType]struct{})
	for ct := range instancesCopy {
		typeSet[ct] = struct{}{}
	}
	if includeDisabled {
		for _, ct := range RegisteredTypes() {
			if n := contracts.NormalizeContainerType(string(ct)); n != "" {
				typeSet[n] = struct{}{}
			}
		}
		for ct := range templatesCopy {
			typeSet[ct] = struct{}{}
		}
		for ct := range dbRecords {
			typeSet[ct] = struct{}{}
		}
	}

	orderedTypes := make([]contracts.ContainerType, 0, len(typeSet))
	for ct := range typeSet {
		orderedTypes = append(orderedTypes, ct)
	}
	slices.SortFunc(orderedTypes, func(a, b contracts.ContainerType) int {
		return cmp.Compare(string(a), string(b))
	})

	snapshots := make([]ContainerStateSnapshot, 0, len(orderedTypes))
	for _, ct := range orderedTypes {
		if inst, ok := instancesCopy[ct]; ok && inst != nil {
			src := sourcesCopy[ct]
			if src == "" {
				src = "runtime"
			}
			snapshots = append(snapshots, snapshotForInstance(ct, inst, src))
			continue
		}
		if !includeDisabled {
			continue
		}
		src := sourcesCopy[ct]
		if src == "" {
			if _, inDB := dbRecords[ct]; inDB {
				src = "runtime"
			} else if templatesCopy[ct] {
				src = "config"
			} else {
				src = "default"
			}
		}
		snapshots = append(snapshots, ContainerStateSnapshot{
			Type:    ct,
			Enabled: false,
			State:   "disabled",
			Source:  src,
		})
	}

	return snapshots
}

func (m *ContainerMgr) persistedInboundPortsForContainer(ct contracts.ContainerType) (map[uint32]bool, error) {
	ports := make(map[uint32]bool)
	if m.buildOpts.StoreMgr == nil || m.buildOpts.StoreMgr.InboundStore() == nil {
		return ports, nil
	}
	records, err := m.buildOpts.StoreMgr.InboundStore().Load()
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		if rec == nil || contracts.NormalizeContainerType(rec.ContainerType) != ct {
			continue
		}
		if p, ok := ParsePersistedPort(rec); ok && p > 0 {
			ports[p] = true
		}
	}
	return ports, nil
}

func snapshotForInstance(ct contracts.ContainerType, inst Container, source string) ContainerStateSnapshot {
	state := "stopped"
	if sp, ok := inst.(StateProvider); ok {
		state = sp.State().String()
	} else if inst.IsRunning() {
		state = "running"
	}

	supportsChain := false
	if cc, ok := inst.(ChainCapable); ok {
		supportsChain = cc.SupportsChainOutbound()
	}

	return ContainerStateSnapshot{
		Type:          ct,
		Enabled:       true,
		State:         state,
		SupportsChain: supportsChain,
		Version:       inst.Version(),
		Source:        source,
	}
}

func canonicalizeConfigMap(cfg map[string]any) (map[string]any, string, error) {
	if len(cfg) == 0 {
		return map[string]any{}, "{}", nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, "", err
	}
	return canonicalizeConfigJSON(string(raw))
}

func canonicalizeConfigJSON(rawJSON string) (map[string]any, string, error) {
	if strings.TrimSpace(rawJSON) == "" {
		return map[string]any{}, "{}", nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &m); err != nil {
		return nil, "", err
	}
	if m == nil {
		m = map[string]any{}
	}
	canonicalBytes, err := json.Marshal(m)
	if err != nil {
		return nil, "", err
	}
	return m, string(canonicalBytes), nil
}

func cloneConfigMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	var dst map[string]any
	if err := json.Unmarshal(raw, &dst); err != nil || dst == nil {
		return map[string]any{}
	}
	return dst
}

func diffTopLevelKeys(a, b map[string]any) []string {
	keySet := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		keySet[k] = struct{}{}
	}
	for k := range b {
		keySet[k] = struct{}{}
	}

	diff := make([]string, 0)
	for k := range keySet {
		va, okA := a[k]
		vb, okB := b[k]
		if okA != okB || !reflect.DeepEqual(va, vb) {
			diff = append(diff, k)
		}
	}
	slices.Sort(diff)
	return diff
}

// SetForTest injects a container instance for testing purposes.
func (m *ContainerMgr) SetForTest(kind contracts.ContainerType, c Container) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instances[kind] = c
	if m.sources != nil && m.sources[kind] == "" {
		m.sources[kind] = "runtime"
	}
}

// Get returns the container instance for the given type.
// Returns nil, false if the type is not loaded.
func (m *ContainerMgr) Get(kind contracts.ContainerType) (Container, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.instances[kind]
	return c, ok
}

// WithContainer invokes fn with the live Container instance for ct while
// holding ct's per-container operation lock (serializing against EnableContainer
// and DisableContainer) without holding m.mu across fn.
func (m *ContainerMgr) WithContainer(ct contracts.ContainerType, fn func(Container) error) error {
	if m == nil {
		return fmt.Errorf("container manager is nil")
	}
	if fn == nil {
		return fmt.Errorf("container callback must not be nil")
	}
	norm := contracts.NormalizeContainerType(string(ct))
	if norm == "" {
		return fmt.Errorf("container type must not be empty")
	}

	opMu := m.containerOpLock(norm)
	opMu.Lock()
	defer opMu.Unlock()

	m.mu.RLock()
	c, ok := m.instances[norm]
	m.mu.RUnlock()
	if !ok || c == nil {
		return fmt.Errorf("container %q not found or not enabled", norm)
	}
	return fn(c)
}

func (m *ContainerMgr) snapshotTypes() []contracts.ContainerType {
	m.mu.RLock()
	types := make([]contracts.ContainerType, 0, len(m.instances))
	for k := range m.instances {
		types = append(types, k)
	}
	m.mu.RUnlock()
	slices.SortFunc(types, func(a, b contracts.ContainerType) int {
		return cmp.Compare(string(a), string(b))
	})
	return types
}

// StartAll starts all loaded containers, then automatically restores state
// (forward rules, inbound records, etc.) for containers that implement Restorable.
// All containers are attempted; errors are accumulated and returned as a combined error.
func (m *ContainerMgr) StartAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	types := m.snapshotTypes()

	var errs []error
	for _, kind := range types {
		opMu := m.containerOpLock(kind)
		opMu.Lock()

		m.mu.RLock()
		c, ok := m.instances[kind]
		m.mu.RUnlock()
		if !ok || c == nil {
			opMu.Unlock()
			continue
		}

		if m.buildOpts.UserManager != nil {
			m.buildOpts.UserManager.ResumeContainerForwards(kind)
		}
		if err := c.Start(); err != nil {
			errs = append(errs, fmt.Errorf("start container %q: %w", kind, err))
			opMu.Unlock()
			continue
		}
		// Auto-restore after each successful start
		if r, ok := c.(Restorable); ok {
			if err := r.Restore(ctx); err != nil {
				errs = append(errs, fmt.Errorf("restore container %q: %w", kind, err))
			}
		}
		opMu.Unlock()
	}
	return errors.Join(errs...)
}

// RestoreAll calls Restore on every loaded container that implements Restorable.
// Non-Restorable containers are silently skipped. All Restorable containers are
// attempted; errors are accumulated and returned as a combined error.
func (m *ContainerMgr) RestoreAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	types := m.snapshotTypes()

	var errs []error
	for _, kind := range types {
		opMu := m.containerOpLock(kind)
		opMu.Lock()

		m.mu.RLock()
		c, ok := m.instances[kind]
		m.mu.RUnlock()
		if !ok || c == nil {
			opMu.Unlock()
			continue
		}

		if r, ok := c.(Restorable); ok {
			if err := r.Restore(ctx); err != nil {
				errs = append(errs, fmt.Errorf("restore container %q: %w", kind, err))
			}
		}
		opMu.Unlock()
	}
	return errors.Join(errs...)
}

// StopAll stops all loaded containers and closes any that implement Closable.
// All containers are attempted; errors are accumulated and returned as a combined error.
func (m *ContainerMgr) StopAll() error {
	types := m.snapshotTypes()

	var errs []error
	for _, kind := range types {
		opMu := m.containerOpLock(kind)
		opMu.Lock()

		m.mu.RLock()
		c, ok := m.instances[kind]
		m.mu.RUnlock()
		if !ok || c == nil {
			opMu.Unlock()
			continue
		}

		if err := c.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop container %q: %w", kind, err))
		}
		if cl, ok := c.(Closable); ok {
			cl.Close()
		}
		opMu.Unlock()
	}
	return errors.Join(errs...)
}

// Types returns the types of all currently loaded containers.
func (m *ContainerMgr) Types() []contracts.ContainerType {
	m.mu.RLock()
	defer m.mu.RUnlock()
	types := make([]contracts.ContainerType, 0, len(m.instances))
	for k := range m.instances {
		types = append(types, k)
	}
	return types
}

// TypeStrings returns the types of all currently loaded containers as plain strings.
func (m *ContainerMgr) TypeStrings() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.instances))
	for k := range m.instances {
		out = append(out, string(k))
	}
	return out
}

// StartRoutingRefreshLoop starts a background goroutine that periodically
// refreshes remote routing rules on all loaded containers implementing
// RoutingRuleManager. Defaults interval to 24h when <= 0 and exits cleanly
// when ctx is canceled.
func (m *ContainerMgr) StartRoutingRefreshLoop(ctx context.Context, interval time.Duration) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.refreshRemoteRoutingOnce(ctx)
			}
		}
	}()
}

func (m *ContainerMgr) refreshRemoteRoutingOnce(ctx context.Context) {
	types := m.snapshotTypes()
	for _, ct := range types {
		if ctx.Err() != nil {
			return
		}
		_ = m.WithContainer(ct, func(c Container) error {
			rm, ok := c.(RoutingRuleManager)
			if !ok {
				return nil
			}
			changed, err := rm.RefreshRemoteRoutingRules(ctx, "")
			if err != nil {
				log.Warn("remote routing rule refresh failed", "container", string(ct), "err", err)
			} else if changed {
				log.Info("remote routing rules refreshed", "container", string(ct))
			}
			return nil
		})
	}
}

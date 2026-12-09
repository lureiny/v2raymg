// Package chainrelay manages cluster-internal forward relays that expose a
// node's inbound as a chained proxy downstream for other cluster nodes.
package chainrelay

import (
	"cmp"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/store"
)

// RelayUsernamePrefix identifies internal forward rules created by chainrelay.
// Stats collection skips usernames with this prefix so relay traffic never
// pollutes per-user billing or Prometheus metrics.
const RelayUsernamePrefix = "__relay:"

// RelayUsername returns the synthetic ForwardRule username for relayID.
func RelayUsername(relayID string) string {
	return RelayUsernamePrefix + relayID
}

// ProvisionRequest describes a request to expose a local container inbound as
// a cluster-internal chain relay downstream.
type ProvisionRequest struct {
	ContainerType    string
	InboundTag       string
	Host             string
	Remark           string
	SourceNodeID     string
	SourceNodeName   string
	SourceInboundTag string
}

// ProvisionResult describes a newly provisioned chain relay and its generated
// outbound URI.
type ProvisionResult struct {
	RelayID       string
	OutboundURI   string
	BindPort      uint32
	Protocol      contracts.Protocol
	Network       string
	ContainerType contracts.ContainerType
	InboundTag    string
	Record        *store.ChainRelayRecord
}

type authTokenEntry struct {
	ContainerType contracts.ContainerType
	InboundTag    string
	AuthToken     string
}

// Manager provisions, revokes, restores, suspends, and validates auth tokens for
// cluster-internal chain relays backed by ForwardManager and SQLite.
//
// Lock ordering: ContainerMgr per-container opMu (via WithContainer) -> m.mu -> ForwardManager.
// m.mu is NEVER held across ContainerMgr.WithContainer calls.
type Manager struct {
	store       store.ChainRelayStore
	fm          forward.ForwardManager
	cm          *container.ContainerMgr
	portClaimer container.PortClaimer

	mu              sync.Mutex
	authTokens      map[string]authTokenEntry // key = relayID
	preClaimed      map[uint32]bool           // ports pre-claimed in portClaimer while no rule is active
	syncedFromStore bool
}

var _ container.RelayLifecycleHook = (*Manager)(nil)

// NewManager creates a new chain relay Manager. If portClaimer is nil and fm
// implements container.PortClaimer, fm is used as the port claimer.
func NewManager(
	st store.ChainRelayStore,
	fm forward.ForwardManager,
	cm *container.ContainerMgr,
	portClaimer container.PortClaimer,
) *Manager {
	if portClaimer == nil && fm != nil {
		if pc, ok := fm.(container.PortClaimer); ok {
			portClaimer = pc
		}
	}
	return &Manager{
		store:       st,
		fm:          fm,
		cm:          cm,
		portClaimer: portClaimer,
		authTokens:  make(map[string]authTokenEntry),
		preClaimed:  make(map[uint32]bool),
	}
}

// Provision allocates a forward relay port targeting the specified container
// inbound, constructs the outbound URI, persists the relay record, and caches
// any minted auth token. Never logs outboundURI or authToken.
func (m *Manager) Provision(req ProvisionRequest) (*ProvisionResult, error) {
	if m == nil {
		return nil, fmt.Errorf("chainrelay: manager is nil")
	}
	if m.store == nil {
		return nil, fmt.Errorf("chainrelay: store is nil")
	}
	if m.fm == nil {
		return nil, fmt.Errorf("chainrelay: forward manager is nil")
	}
	if m.cm == nil {
		return nil, fmt.Errorf("chainrelay: container manager is nil")
	}

	ct := contracts.NormalizeContainerType(req.ContainerType)
	if ct == "" {
		return nil, fmt.Errorf("chainrelay: container type must not be empty")
	}
	inboundTag := strings.TrimSpace(req.InboundTag)
	if inboundTag == "" {
		return nil, fmt.Errorf("chainrelay: inbound tag must not be empty")
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		return nil, fmt.Errorf("chainrelay: host must not be empty")
	}

	var result *ProvisionResult
	err := m.cm.WithContainer(ct, func(c container.Container) error {
		provider, ok := c.(container.ChainRelayEndpointProvider)
		if !ok {
			return fmt.Errorf("chainrelay: container %q does not support chain relay downstream", ct)
		}

		spec, err := provider.ResolveRelayTarget(inboundTag)
		if err != nil {
			return err
		}
		if spec == nil || spec.TargetPort == 0 || spec.TargetPort > 65535 {
			return fmt.Errorf("chainrelay: invalid relay target port for %s:%s", ct, inboundTag)
		}

		network := normalizeRelayNetwork(spec.Network)
		relayID := uuid.NewString()
		relayUser := RelayUsername(relayID)
		var authToken string
		if spec.NeedsAuthToken {
			authToken = uuid.NewString()
		}

		added, err := m.fm.AddRule(forward.ForwardRule{
			Username:      relayUser,
			ContainerType: ct,
			InboundTag:    inboundTag,
			Protocol:      spec.Protocol,
			Network:       network,
			TargetAddr:    fmt.Sprintf("127.0.0.1:%d", spec.TargetPort),
			ListenPort:    0,
		})
		if err != nil {
			m.fm.DropUser(relayUser)
			return fmt.Errorf("chainrelay: add forward rule: %w", err)
		}

		rollbackForward := func() {
			_ = m.fm.RemoveRule(added.RuleKey())
			m.fm.DropUser(relayUser)
		}

		outboundURI, err := provider.BuildRelayURI(inboundTag, host, added.ListenPort, authToken, req.Remark)
		if err != nil {
			rollbackForward()
			return fmt.Errorf("chainrelay: build relay URI: %w", err)
		}
		if strings.TrimSpace(outboundURI) == "" {
			rollbackForward()
			return fmt.Errorf("chainrelay: build relay URI returned empty URI")
		}

		rec := &store.ChainRelayRecord{
			RelayID:          relayID,
			ContainerType:    string(ct),
			InboundTag:       inboundTag,
			BindPort:         added.ListenPort,
			Network:          network,
			AuthToken:        authToken,
			SourceNodeID:     req.SourceNodeID,
			SourceNodeName:   req.SourceNodeName,
			SourceInboundTag: req.SourceInboundTag,
			CreatedAt:        time.Now().Unix(),
		}
		m.mu.Lock()
		err = m.store.Create(rec)
		if err == nil && authToken != "" {
			m.authTokens[relayID] = authTokenEntry{
				ContainerType: ct,
				InboundTag:    inboundTag,
				AuthToken:     authToken,
			}
		}
		m.mu.Unlock()
		if err != nil {
			rollbackForward()
			return fmt.Errorf("chainrelay: persist relay record: %w", err)
		}

		log.Info("chain relay provisioned",
			"relay_id", relayID,
			"container", string(ct),
			"inbound_tag", inboundTag,
			"protocol", string(spec.Protocol),
			"network", network,
			"bind_port", added.ListenPort,
			"source_node_id", req.SourceNodeID,
			"source_inbound_tag", req.SourceInboundTag,
		)

		result = &ProvisionResult{
			RelayID:       relayID,
			OutboundURI:   outboundURI,
			BindPort:      added.ListenPort,
			Protocol:      spec.Protocol,
			Network:       network,
			ContainerType: ct,
			InboundTag:    inboundTag,
			Record:        rec,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (m *Manager) revokeLocked(relayID string) (*store.ChainRelayRecord, error) {
	var rec *store.ChainRelayRecord
	if m.store != nil {
		var err error
		rec, err = m.store.Get(relayID)
		if err != nil {
			return nil, err
		}
	}

	relayUser := RelayUsername(relayID)
	var removeErrs []error
	removedPorts := make(map[uint32]bool)
	if m.fm != nil {
		for _, r := range m.fm.GetRulesByUser(relayUser) {
			if r == nil {
				continue
			}
			if err := m.fm.RemoveRule(r.RuleKey()); err != nil {
				removeErrs = append(removeErrs, err)
			} else if r.ListenPort > 0 {
				removedPorts[r.ListenPort] = true
			}
		}
	}
	if rec != nil && rec.BindPort > 0 && m.preClaimed[rec.BindPort] {
		if !removedPorts[rec.BindPort] {
			container.ReleaseInboundPort(m.portClaimer, rec.BindPort)
		}
		delete(m.preClaimed, rec.BindPort)
	}
	delete(m.authTokens, relayID)

	if len(removeErrs) > 0 {
		return nil, errors.Join(removeErrs...)
	}
	if m.fm != nil {
		m.fm.DropUser(relayUser)
	}

	if m.store != nil {
		if err := m.store.Delete(relayID); err != nil {
			return nil, err
		}
	}
	return rec, nil
}

// Revoke removes active forward rules, releases any pre-claimed port, deletes
// the persisted record, and evicts any cached auth token for relayID.
// Idempotent when relayID does not exist.
func (m *Manager) Revoke(relayID string) error {
	if m == nil {
		return nil
	}
	relayID = strings.TrimSpace(relayID)
	if relayID == "" {
		return nil
	}

	m.mu.Lock()
	rec, err := m.revokeLocked(relayID)
	m.mu.Unlock()
	if err != nil {
		return err
	}

	if rec != nil {
		log.Info("chain relay revoked",
			"relay_id", relayID,
			"container", rec.ContainerType,
			"inbound_tag", rec.InboundTag,
			"bind_port", rec.BindPort,
		)
	}
	return nil
}

// RevokeByInbound revokes every persisted chain relay targeting (ct, inboundTag).
func (m *Manager) RevokeByInbound(ct contracts.ContainerType, inboundTag string) error {
	if m == nil || m.store == nil {
		return nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag := strings.TrimSpace(inboundTag)
	if normCT == "" || tag == "" {
		return nil
	}

	m.mu.Lock()
	recs, err := m.store.ListByInbound(string(normCT), tag)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	var (
		revoked []*store.ChainRelayRecord
		errs    []error
	)
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		revRec, revErr := m.revokeLocked(rec.RelayID)
		if revErr != nil {
			errs = append(errs, revErr)
			continue
		}
		if revRec != nil {
			revoked = append(revoked, revRec)
		}
	}
	m.mu.Unlock()

	for _, rec := range revoked {
		log.Info("chain relay revoked",
			"relay_id", rec.RelayID,
			"container", rec.ContainerType,
			"inbound_tag", rec.InboundTag,
			"bind_port", rec.BindPort,
		)
	}
	return errors.Join(errs...)
}

// ListByInbound returns all persisted chain relays targeting (ct, inboundTag).
func (m *Manager) ListByInbound(ct contracts.ContainerType, inboundTag string) ([]*store.ChainRelayRecord, error) {
	if m == nil || m.store == nil {
		return []*store.ChainRelayRecord{}, nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag := strings.TrimSpace(inboundTag)
	if normCT == "" || tag == "" {
		return []*store.ChainRelayRecord{}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.ListByInbound(string(normCT), tag)
}

// PreClaimPersistedPorts loads all persisted chain_relays at startup, populates
// the authTokens cache, and claims each BindPort in portClaimer so no user
// forward rule or container steals a relay's pinned port before RestoreAll runs.
func (m *Manager) PreClaimPersistedPorts() error {
	if m == nil || m.store == nil {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	recs, err := m.store.List()
	if err != nil {
		return err
	}

	refreshedTokens := make(map[string]authTokenEntry)
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		normCT := contracts.NormalizeContainerType(rec.ContainerType)
		if rec.AuthToken != "" {
			refreshedTokens[rec.RelayID] = authTokenEntry{
				ContainerType: normCT,
				InboundTag:    rec.InboundTag,
				AuthToken:     rec.AuthToken,
			}
		}

		if rec.BindPort == 0 || m.portClaimer == nil || m.preClaimed[rec.BindPort] {
			continue
		}
		if m.fm != nil && len(m.fm.GetRulesByUser(RelayUsername(rec.RelayID))) > 0 {
			continue
		}
		if err := m.portClaimer.AllocateSpecificPort(rec.BindPort); err != nil {
			log.Warn("pre-claim chain relay port failed",
				"relay_id", rec.RelayID,
				"container", string(normCT),
				"inbound_tag", rec.InboundTag,
				"port", rec.BindPort,
				"err", err,
			)
			continue
		}
		m.preClaimed[rec.BindPort] = true
	}
	m.authTokens = refreshedTokens
	m.syncedFromStore = true
	return nil
}

// RestoreAll restores persisted chain relays for all currently enabled containers.
// Disabled containers or per-relay failures are logged as warnings and skipped
// without failing startup.
func (m *Manager) RestoreAll() error {
	if m == nil || m.store == nil || m.fm == nil || m.cm == nil {
		return nil
	}
	m.mu.Lock()
	recs, err := m.store.List()
	m.mu.Unlock()
	if err != nil {
		return err
	}

	grouped := make(map[contracts.ContainerType][]*store.ChainRelayRecord)
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		ct := contracts.NormalizeContainerType(rec.ContainerType)
		if ct == "" {
			continue
		}
		grouped[ct] = append(grouped[ct], rec)
	}

	types := make([]contracts.ContainerType, 0, len(grouped))
	for ct := range grouped {
		types = append(types, ct)
	}
	slices.SortFunc(types, func(a, b contracts.ContainerType) int {
		return cmp.Compare(string(a), string(b))
	})

	for _, ct := range types {
		groupRecs := grouped[ct]
		err := m.cm.WithContainer(ct, func(c container.Container) error {
			return m.restoreContainerRelaysWithRecords(ct, c, groupRecs)
		})
		if err != nil {
			log.Warn("restore chain relays skipped for container",
				"container", string(ct),
				"count", len(groupRecs),
				"err", err,
			)
		}
	}
	return nil
}

// RestoreContainerRelays restores all persisted chain relays for container ct
// via ContainerMgr.WithContainer.
func (m *Manager) RestoreContainerRelays(ct contracts.ContainerType) error {
	if m == nil || m.store == nil || m.fm == nil || m.cm == nil {
		return nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	if normCT == "" {
		return fmt.Errorf("chainrelay: container type must not be empty")
	}
	m.mu.Lock()
	recs, err := m.store.ListByContainer(string(normCT))
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return nil
	}

	return m.cm.WithContainer(normCT, func(c container.Container) error {
		return m.restoreContainerRelaysWithRecords(normCT, c, recs)
	})
}

// RestoreContainerRelaysWithContainer restores all persisted chain relays for
// container ct using an already-locked Container instance (invoked by
// ContainerMgr.EnableContainer before instance publication).
func (m *Manager) RestoreContainerRelaysWithContainer(ct contracts.ContainerType, c container.Container) error {
	if m == nil || m.store == nil || m.fm == nil || c == nil {
		return nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	if normCT == "" {
		return fmt.Errorf("chainrelay: container type must not be empty")
	}
	m.mu.Lock()
	recs, err := m.store.ListByContainer(string(normCT))
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return nil
	}
	return m.restoreContainerRelaysWithRecords(normCT, c, recs)
}

func (m *Manager) restoreContainerRelaysWithRecords(
	ct contracts.ContainerType,
	c container.Container,
	recs []*store.ChainRelayRecord,
) error {
	provider, ok := c.(container.ChainRelayEndpointProvider)
	if !ok {
		log.Warn("container does not implement ChainRelayEndpointProvider; skipping relay restore",
			"container", string(ct),
		)
		return nil
	}

	for _, rec := range recs {
		if rec == nil {
			continue
		}

		spec, err := provider.ResolveRelayTarget(rec.InboundTag)
		if err != nil || spec == nil || spec.TargetPort == 0 || spec.TargetPort > 65535 {
			log.Warn("restore chain relay target resolution failed",
				"relay_id", rec.RelayID,
				"container", string(ct),
				"inbound_tag", rec.InboundTag,
				"err", err,
			)
			continue
		}

		m.mu.Lock()
		liveRec, getErr := m.store.Get(rec.RelayID)
		if getErr != nil || liveRec == nil {
			m.mu.Unlock()
			if getErr != nil {
				log.Warn("restore chain relay store re-check failed",
					"relay_id", rec.RelayID,
					"container", string(ct),
					"inbound_tag", rec.InboundTag,
					"err", getErr,
				)
			}
			continue
		}

		if liveRec.AuthToken != "" {
			m.authTokens[liveRec.RelayID] = authTokenEntry{
				ContainerType: ct,
				InboundTag:    liveRec.InboundTag,
				AuthToken:     liveRec.AuthToken,
			}
		}

		if len(m.fm.GetRulesByUser(RelayUsername(liveRec.RelayID))) > 0 {
			m.mu.Unlock()
			continue
		}

		network := normalizeRelayNetwork(liveRec.Network)
		if liveRec.Network == "" && spec.Network != "" {
			network = normalizeRelayNetwork(spec.Network)
		}

		wasPreClaimed := m.preClaimed[liveRec.BindPort]
		if wasPreClaimed {
			container.ReleaseInboundPort(m.portClaimer, liveRec.BindPort)
			delete(m.preClaimed, liveRec.BindPort)
		}
		_, addErr := m.fm.AddRule(forward.ForwardRule{
			Username:      RelayUsername(liveRec.RelayID),
			ContainerType: ct,
			InboundTag:    liveRec.InboundTag,
			Protocol:      spec.Protocol,
			Network:       network,
			TargetAddr:    fmt.Sprintf("127.0.0.1:%d", spec.TargetPort),
			ListenPort:    liveRec.BindPort,
		})
		if addErr != nil && wasPreClaimed && m.portClaimer != nil && liveRec.BindPort > 0 {
			if reErr := m.portClaimer.AllocateSpecificPort(liveRec.BindPort); reErr == nil {
				m.preClaimed[liveRec.BindPort] = true
			}
		}
		m.mu.Unlock()

		if addErr != nil {
			log.Warn("restore chain relay AddRule failed",
				"relay_id", liveRec.RelayID,
				"container", string(ct),
				"inbound_tag", liveRec.InboundTag,
				"port", liveRec.BindPort,
				"err", addErr,
			)
			continue
		}

		log.Info("chain relay restored",
			"relay_id", liveRec.RelayID,
			"container", string(ct),
			"inbound_tag", liveRec.InboundTag,
			"bind_port", liveRec.BindPort,
		)
	}
	return nil
}

// SuspendContainerRelays tears down active forward rules for all persisted
// relays belonging to ct and re-claims their BindPorts in portClaimer so no
// other forward rule steals a relay port while ct is disabled.
func (m *Manager) SuspendContainerRelays(ct contracts.ContainerType) error {
	if m == nil || m.store == nil {
		return nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	if normCT == "" {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	recs, err := m.store.ListByContainer(string(normCT))
	if err != nil {
		return err
	}

	for _, rec := range recs {
		if rec == nil {
			continue
		}
		if m.fm != nil {
			for _, r := range m.fm.GetRulesByUser(RelayUsername(rec.RelayID)) {
				if r == nil {
					continue
				}
				if err := m.fm.RemoveRule(r.RuleKey()); err != nil {
					log.Warn("suspend chain relay RemoveRule failed",
						"relay_id", rec.RelayID,
						"rule_key", r.RuleKey(),
						"err", err,
					)
				}
			}
		}
		if rec.BindPort > 0 && m.portClaimer != nil && !m.preClaimed[rec.BindPort] {
			if err := m.portClaimer.AllocateSpecificPort(rec.BindPort); err != nil {
				log.Warn("suspend chain relay re-claim port failed",
					"relay_id", rec.RelayID,
					"port", rec.BindPort,
					"err", err,
				)
			} else {
				m.preClaimed[rec.BindPort] = true
			}
		}
	}
	return nil
}

// ValidateAuthToken validates token against active chain relays matching
// (ct, inboundTag) using constant-time comparison. Returns (relayID, true)
// on match, or ("", false) otherwise.
func (m *Manager) ValidateAuthToken(ct contracts.ContainerType, inboundTag, token string) (string, bool) {
	if m == nil || token == "" {
		return "", false
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag := strings.TrimSpace(inboundTag)
	if normCT == "" || tag == "" {
		return "", false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.syncedFromStore && m.store != nil {
		recs, err := m.store.List()
		if err != nil {
			return "", false
		}
		for _, rec := range recs {
			if rec == nil || rec.AuthToken == "" {
				continue
			}
			m.authTokens[rec.RelayID] = authTokenEntry{
				ContainerType: contracts.NormalizeContainerType(rec.ContainerType),
				InboundTag:    rec.InboundTag,
				AuthToken:     rec.AuthToken,
			}
		}
		m.syncedFromStore = true
	}

	var matchedID string
	matched := false
	for relayID, entry := range m.authTokens {
		if entry.ContainerType != normCT || entry.InboundTag != tag || entry.AuthToken == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(entry.AuthToken), []byte(token)) == 1 {
			matchedID = relayID
			matched = true
		}
	}
	return matchedID, matched
}

func normalizeRelayNetwork(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(forward.NetworkTCP):
		return string(forward.NetworkTCP)
	case string(forward.NetworkUDP):
		return string(forward.NetworkUDP)
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

package singbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
)

// AddOutbound validates, renders, applies (with sing-box check and restart when
// running), persists, and records a standalone named outbound in memory.
func (c *SingboxContainer) AddOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return fmt.Errorf("singbox: %w", err)
	}
	if err := c.ValidateChainURI(spec.URI); err != nil {
		return fmt.Errorf("singbox: validate outbound uri for %q: %w", spec.Tag, err)
	}

	now := time.Now().Unix()
	candidate := spec.Clone()
	candidate.ContainerType = contracts.ContainerSingbox
	candidate.CreatedAt = now
	candidate.UpdatedAt = now

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if c.outbounds == nil {
		c.outbounds = make(map[string]contracts.OutboundSpec)
	}
	if _, exists := c.outbounds[candidate.Tag]; exists {
		return fmt.Errorf("singbox: outbound %q: %w", candidate.Tag, contracts.ErrOutboundExists)
	}

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	nextOutbounds := append(slices.Clone(prevOutbounds), candidate)

	newData, err := BuildConfigFull(c.cfg, prevInbounds, nextOutbounds, c.snapshotResolvedRulesLocked())
	if err != nil {
		return err
	}

	appliedRunning, prevData, err := c.applyOutboundConfigLocked(newData, prevInbounds)
	if err != nil {
		return fmt.Errorf("singbox: apply outbound %q: %w", candidate.Tag, err)
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(candidate)); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(candidate.Tag, prevData, prevInbounds); rbErr != nil {
					return fmt.Errorf("singbox: persist outbound %q and rollback: %w", candidate.Tag, errors.Join(err, rbErr))
				}
			}
			return fmt.Errorf("singbox: persist outbound %q: %w", candidate.Tag, err)
		}
	}

	c.outbounds[candidate.Tag] = candidate.Clone()
	return nil
}

// UpdateOutbound replaces an existing standalone outbound while preserving
// CreatedAt and ManagedBy. Rolls back live config on store failure.
func (c *SingboxContainer) UpdateOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return fmt.Errorf("singbox: %w", err)
	}
	if err := c.ValidateChainURI(spec.URI); err != nil {
		return fmt.Errorf("singbox: validate outbound uri for %q: %w", spec.Tag, err)
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	old, exists := c.outbounds[spec.Tag]
	if !exists {
		return fmt.Errorf("singbox: outbound %q: %w", spec.Tag, contracts.ErrOutboundNotFound)
	}

	updated := spec.Clone()
	updated.ContainerType = contracts.ContainerSingbox
	updated.CreatedAt = old.CreatedAt
	updated.ManagedBy = old.ManagedBy
	updated.UpdatedAt = time.Now().Unix()

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	nextOutbounds := make([]contracts.OutboundSpec, 0, len(prevOutbounds))
	for _, ob := range prevOutbounds {
		if ob.Tag == updated.Tag {
			nextOutbounds = append(nextOutbounds, updated)
			continue
		}
		nextOutbounds = append(nextOutbounds, ob)
	}

	newData, err := BuildConfigFull(c.cfg, prevInbounds, nextOutbounds, c.snapshotResolvedRulesLocked())
	if err != nil {
		return err
	}

	appliedRunning, prevData, err := c.applyOutboundConfigLocked(newData, prevInbounds)
	if err != nil {
		return fmt.Errorf("singbox: apply updated outbound %q: %w", updated.Tag, err)
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(updated)); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(updated.Tag, prevData, prevInbounds); rbErr != nil {
					return fmt.Errorf("singbox: persist updated outbound %q and rollback: %w", updated.Tag, errors.Join(err, rbErr))
				}
			}
			return fmt.Errorf("singbox: persist updated outbound %q: %w", updated.Tag, err)
		}
	}

	c.outbounds[updated.Tag] = updated.Clone()
	return nil
}

// RemoveOutbound deletes a standalone outbound from live sing-box config, store,
// and memory. Rolls back live config on store failure.
func (c *SingboxContainer) RemoveOutbound(ctx context.Context, tag string) error {
	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("singbox: container is closed")
	}
	if _, exists := c.outbounds[tag]; !exists {
		return fmt.Errorf("singbox: outbound %q: %w", tag, contracts.ErrOutboundNotFound)
	}

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	nextOutbounds := make([]contracts.OutboundSpec, 0, len(prevOutbounds)-1)
	for _, ob := range prevOutbounds {
		if ob.Tag == tag {
			continue
		}
		nextOutbounds = append(nextOutbounds, ob)
	}

	newData, err := BuildConfigFull(c.cfg, prevInbounds, nextOutbounds, c.snapshotResolvedRulesLocked())
	if err != nil {
		return err
	}

	appliedRunning, prevData, err := c.applyOutboundConfigLocked(newData, prevInbounds)
	if err != nil {
		return fmt.Errorf("singbox: apply config after removing outbound %q: %w", tag, err)
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Delete(string(contracts.ContainerSingbox), tag); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(tag, prevData, prevInbounds); rbErr != nil {
					return fmt.Errorf("singbox: delete outbound %q and rollback: %w", tag, errors.Join(err, rbErr))
				}
			}
			return fmt.Errorf("singbox: delete outbound %q: %w", tag, err)
		}
	}

	delete(c.outbounds, tag)
	return nil
}

// GetOutbound returns a deep-cloned OutboundSpec for tag.
func (c *SingboxContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	c.inboundsMu.Lock()
	ob, exists := c.outbounds[tag]
	c.inboundsMu.Unlock()
	if !exists {
		return contracts.OutboundSpec{}, false
	}
	return ob.Clone(), true
}

// ListOutbounds returns all standalone outbounds deep-cloned and sorted by Tag.
func (c *SingboxContainer) ListOutbounds() []contracts.OutboundSpec {
	c.inboundsMu.Lock()
	out := c.snapshotOutboundsLocked()
	c.inboundsMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out
}

func (c *SingboxContainer) outboundStore() store.OutboundStore {
	if c.storeMgr == nil {
		return nil
	}
	return c.storeMgr.OutboundStore()
}

func (c *SingboxContainer) applyOutboundConfigLocked(newData []byte, inboundsSnapshot []*SingboxInbound) (bool, []byte, error) {
	if !c.isProcessRunning() {
		return false, nil, nil
	}
	prevData, readErr := os.ReadFile(c.cfg.ConfigFilePath)
	if readErr != nil || len(prevData) == 0 {
		prevData = c.getLastAppliedConfig()
	}
	if err := c.applyConfigRunningLocked(newData, inboundsSnapshot, inboundsSnapshot); err != nil {
		return false, nil, err
	}
	return true, prevData, nil
}

func (c *SingboxContainer) rollbackOutboundConfigLocked(tag string, prevData []byte, inboundsSnapshot []*SingboxInbound) error {
	if len(prevData) == 0 {
		return nil
	}
	if err := c.applyConfigRunningLocked(prevData, inboundsSnapshot, inboundsSnapshot); err != nil {
		log.Warnf("singbox: rollback config for outbound %q failed: %v", tag, err)
		return err
	}
	return nil
}

func (c *SingboxContainer) snapshotOutboundsLocked() []contracts.OutboundSpec {
	out := make([]contracts.OutboundSpec, 0, len(c.outbounds))
	for _, ob := range c.outbounds {
		out = append(out, ob.Clone())
	}
	return out
}

func outboundMapSlice(m map[string]contracts.OutboundSpec) []contracts.OutboundSpec {
	out := make([]contracts.OutboundSpec, 0, len(m))
	for _, ob := range m {
		out = append(out, ob.Clone())
	}
	return out
}

func (c *SingboxContainer) loadOutboundsFromStoreLocked() (map[string]contracts.OutboundSpec, error) {
	next := make(map[string]contracts.OutboundSpec)
	obStore := c.outboundStore()
	if obStore == nil {
		return next, nil
	}
	records, err := obStore.ListByContainer(string(contracts.ContainerSingbox))
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		if rec == nil {
			continue
		}
		if err := contracts.ValidateOutboundTag(rec.Tag); err != nil {
			log.Warnf("singbox: skip outbound record %q with invalid tag: %v", rec.Tag, err)
			continue
		}
		if err := c.ValidateChainURI(rec.URI); err != nil {
			log.Warnf("singbox: skip outbound record %q with invalid uri (%s): %v",
				rec.Tag, chain.RedactURI(rec.URI), err)
			continue
		}
		var chainRef *contracts.ChainRef
		if strings.TrimSpace(rec.ChainRefJSON) != "" {
			var refErr error
			chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
			if refErr != nil {
				log.Warnf("singbox: invalid chain_ref_json for outbound %q, ignoring: %v", rec.Tag, refErr)
			}
		}
		next[rec.Tag] = contracts.OutboundSpec{
			Tag:           rec.Tag,
			ContainerType: contracts.ContainerSingbox,
			URI:           rec.URI,
			Remark:        rec.Remark,
			ChainRef:      chainRef,
			ManagedBy:     rec.ManagedBy,
			CreatedAt:     rec.CreatedAt,
			UpdatedAt:     rec.UpdatedAt,
		}
	}
	return next, nil
}

func outboundSpecToRecord(spec contracts.OutboundSpec) *store.OutboundRecord {
	return &store.OutboundRecord{
		ContainerType: string(spec.ContainerType),
		Tag:           spec.Tag,
		URI:           spec.URI,
		Remark:        spec.Remark,
		ChainRefJSON:  marshalChainRefJSON(spec.ChainRef),
		ManagedBy:     spec.ManagedBy,
		CreatedAt:     spec.CreatedAt,
		UpdatedAt:     spec.UpdatedAt,
	}
}

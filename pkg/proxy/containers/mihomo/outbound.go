package mihomo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/store"
)

// AddOutbound validates, renders, pushes (when REST client is attached),
// persists, and records a standalone named outbound in memory.
func (c *MihomoContainer) AddOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return fmt.Errorf("mihomo: %w", err)
	}
	if err := c.ValidateChainURI(spec.URI); err != nil {
		return fmt.Errorf("mihomo: validate outbound uri for %q: %w", spec.Tag, err)
	}

	now := time.Now().Unix()
	candidate := spec.Clone()
	candidate.ContainerType = contracts.ContainerMihomo
	candidate.CreatedAt = now
	candidate.UpdatedAt = now

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if c.outbounds == nil {
		c.outbounds = make(map[string]contracts.OutboundSpec)
	}
	if _, exists := c.outbounds[candidate.Tag]; exists {
		return fmt.Errorf("mihomo: outbound %q: %w", candidate.Tag, contracts.ErrOutboundExists)
	}

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	prevResolved := c.snapshotResolvedRulesLocked()
	nextOutbounds := append(slices.Clone(prevOutbounds), candidate)

	newData, err := BuildConfigFull(c.buildBaseConfig(), prevInbounds, nextOutbounds, prevResolved)
	if err != nil {
		return err
	}

	rc := c.currentRESTClient()
	if rc != nil {
		pushCtx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
		err = rc.PutConfigs(pushCtx, newData, false)
		cancel()
		if err != nil {
			return fmt.Errorf("mihomo: push outbound %q: %w", candidate.Tag, err)
		}
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(candidate)); err != nil {
			if rc != nil {
				c.rollbackOutboundPush(candidate.Tag, prevInbounds, prevOutbounds, prevResolved)
			}
			return fmt.Errorf("mihomo: persist outbound %q: %w", candidate.Tag, err)
		}
	}

	c.outbounds[candidate.Tag] = candidate.Clone()
	return nil
}

// UpdateOutbound replaces an existing standalone outbound while preserving
// CreatedAt and ManagedBy. Rolls back live config on store failure.
func (c *MihomoContainer) UpdateOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return fmt.Errorf("mihomo: %w", err)
	}
	if err := c.ValidateChainURI(spec.URI); err != nil {
		return fmt.Errorf("mihomo: validate outbound uri for %q: %w", spec.Tag, err)
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	old, exists := c.outbounds[spec.Tag]
	if !exists {
		return fmt.Errorf("mihomo: outbound %q: %w", spec.Tag, contracts.ErrOutboundNotFound)
	}

	updated := spec.Clone()
	updated.ContainerType = contracts.ContainerMihomo
	updated.CreatedAt = old.CreatedAt
	updated.ManagedBy = old.ManagedBy
	updated.UpdatedAt = time.Now().Unix()

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	prevResolved := c.snapshotResolvedRulesLocked()
	nextOutbounds := make([]contracts.OutboundSpec, 0, len(prevOutbounds))
	for _, ob := range prevOutbounds {
		if ob.Tag == updated.Tag {
			nextOutbounds = append(nextOutbounds, updated)
			continue
		}
		nextOutbounds = append(nextOutbounds, ob)
	}

	newData, err := BuildConfigFull(c.buildBaseConfig(), prevInbounds, nextOutbounds, prevResolved)
	if err != nil {
		return err
	}

	rc := c.currentRESTClient()
	if rc != nil {
		pushCtx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
		err = rc.PutConfigs(pushCtx, newData, false)
		cancel()
		if err != nil {
			return fmt.Errorf("mihomo: push updated outbound %q: %w", updated.Tag, err)
		}
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(updated)); err != nil {
			if rc != nil {
				c.rollbackOutboundPush(updated.Tag, prevInbounds, prevOutbounds, prevResolved)
			}
			return fmt.Errorf("mihomo: persist updated outbound %q: %w", updated.Tag, err)
		}
	}

	c.outbounds[updated.Tag] = updated.Clone()
	return nil
}

// RemoveOutbound deletes a standalone outbound from live mihomo config, store,
// and memory. Rolls back live config on store failure.
func (c *MihomoContainer) RemoveOutbound(ctx context.Context, tag string) error {
	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return fmt.Errorf("mihomo: container is closed")
	}
	if _, exists := c.outbounds[tag]; !exists {
		return fmt.Errorf("mihomo: outbound %q: %w", tag, contracts.ErrOutboundNotFound)
	}

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()
	prevResolved := c.snapshotResolvedRulesLocked()
	nextOutbounds := make([]contracts.OutboundSpec, 0, len(prevOutbounds)-1)
	for _, ob := range prevOutbounds {
		if ob.Tag == tag {
			continue
		}
		nextOutbounds = append(nextOutbounds, ob)
	}

	newData, err := BuildConfigFull(c.buildBaseConfig(), prevInbounds, nextOutbounds, prevResolved)
	if err != nil {
		return err
	}

	rc := c.currentRESTClient()
	if rc != nil {
		pushCtx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
		err = rc.PutConfigs(pushCtx, newData, false)
		cancel()
		if err != nil {
			return fmt.Errorf("mihomo: push config after removing outbound %q: %w", tag, err)
		}
	}

	if obStore := c.outboundStore(); obStore != nil {
		if err := obStore.Delete(string(contracts.ContainerMihomo), tag); err != nil {
			if rc != nil {
				c.rollbackOutboundPush(tag, prevInbounds, prevOutbounds, prevResolved)
			}
			return fmt.Errorf("mihomo: delete outbound %q: %w", tag, err)
		}
	}

	delete(c.outbounds, tag)
	return nil
}

// GetOutbound returns a deep-cloned OutboundSpec for tag.
func (c *MihomoContainer) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	c.inboundsMu.Lock()
	ob, exists := c.outbounds[tag]
	c.inboundsMu.Unlock()
	if !exists {
		return contracts.OutboundSpec{}, false
	}
	return ob.Clone(), true
}

// ListOutbounds returns all standalone outbounds deep-cloned and sorted by Tag.
func (c *MihomoContainer) ListOutbounds() []contracts.OutboundSpec {
	c.inboundsMu.Lock()
	out := c.snapshotOutboundsLocked()
	c.inboundsMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out
}

func (c *MihomoContainer) outboundStore() store.OutboundStore {
	if c.storeMgr == nil {
		return nil
	}
	return c.storeMgr.OutboundStore()
}

func (c *MihomoContainer) currentRESTClient() *RESTClient {
	c.mu.RLock()
	rc := c.restClient
	c.mu.RUnlock()
	return rc
}

func (c *MihomoContainer) snapshotInboundsLocked() []*MihomoInbound {
	out := make([]*MihomoInbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

func (c *MihomoContainer) snapshotOutboundsLocked() []contracts.OutboundSpec {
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

func (c *MihomoContainer) rollbackOutboundPush(tag string, prevInbounds []*MihomoInbound, prevOutbounds []contracts.OutboundSpec, prevResolved []routing.ResolvedRule) {
	rc := c.currentRESTClient()
	if rc == nil {
		return
	}
	prevData, err := BuildConfigFull(c.buildBaseConfig(), prevInbounds, prevOutbounds, prevResolved)
	if err != nil {
		log.Warnf("mihomo: rollback render for outbound %q failed: %v", tag, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushConfigTimeout)
	defer cancel()
	if err := rc.PutConfigs(ctx, prevData, false); err != nil && !errors.Is(err, context.Canceled) {
		log.Warnf("mihomo: rollback push for outbound %q failed: %v", tag, err)
	}
}

func (c *MihomoContainer) loadOutboundsFromStore() (map[string]contracts.OutboundSpec, error) {
	next := make(map[string]contracts.OutboundSpec)
	obStore := c.outboundStore()
	if obStore == nil {
		return next, nil
	}
	records, err := obStore.ListByContainer(string(contracts.ContainerMihomo))
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		if rec == nil {
			continue
		}
		if err := contracts.ValidateOutboundTag(rec.Tag); err != nil {
			log.Warnf("mihomo: skip outbound record %q with invalid tag: %v", rec.Tag, err)
			continue
		}
		if err := c.ValidateChainURI(rec.URI); err != nil {
			log.Warnf("mihomo: skip outbound record %q with invalid uri (%s): %v",
				rec.Tag, chain.RedactURI(rec.URI), err)
			continue
		}
		var chainRef *contracts.ChainRef
		if strings.TrimSpace(rec.ChainRefJSON) != "" {
			var refErr error
			chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
			if refErr != nil {
				log.Warnf("mihomo: invalid chain_ref_json for outbound %q, ignoring: %v", rec.Tag, refErr)
			}
		}
		next[rec.Tag] = contracts.OutboundSpec{
			Tag:           rec.Tag,
			ContainerType: contracts.ContainerMihomo,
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

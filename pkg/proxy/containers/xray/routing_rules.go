package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/store"
)

var _ container.RoutingRuleManager = (*Executor)(nil)

const blockOutboundJSON = `{"tag":"block","protocol":"blackhole","settings":{}}`

func (e *Executor) routingRuleStore() store.RoutingRuleStore {
	if e == nil || e.storeMgr == nil {
		return nil
	}
	return e.storeMgr.RoutingRuleStore()
}

func (e *Executor) remoteRuleFetcher() *routing.RemoteRuleFetcher {
	e.remoteFetcherMu.Lock()
	defer e.remoteFetcherMu.Unlock()
	if e.remoteFetcher != nil {
		return e.remoteFetcher
	}
	cacheDir := ""
	if e.storeMgr != nil {
		cacheDir = e.storeMgr.RoutingCacheDir()
	}
	e.remoteFetcher = routing.NewRemoteRuleFetcher(cacheDir)
	return e.remoteFetcher
}

func (e *Executor) hasRoutingRules() bool {
	if e == nil {
		return false
	}
	e.routingRulesMu.RLock()
	n := len(e.routingRules)
	e.routingRulesMu.RUnlock()
	return n > 0
}

func (e *Executor) hasRemoteResolved(tag string) bool {
	if e == nil {
		return false
	}
	e.routingRulesMu.RLock()
	_, ok := e.remoteResolved[tag]
	e.routingRulesMu.RUnlock()
	return ok
}

func (e *Executor) getRoutingRuleAndRemote(tag string) (spec contracts.RoutingRuleSpec, ok bool, parsed *routing.ParsedRuleSet, hasParsed bool) {
	if e == nil {
		return contracts.RoutingRuleSpec{}, false, nil, false
	}
	e.routingRulesMu.RLock()
	spec, ok = e.routingRules[tag]
	parsed, hasParsed = e.remoteResolved[tag]
	e.routingRulesMu.RUnlock()
	if ok {
		spec = spec.Clone()
	}
	return spec, ok, parsed, hasParsed
}

func (e *Executor) setRoutingRuleAndRemote(spec contracts.RoutingRuleSpec, parsed *routing.ParsedRuleSet, setParsed bool) {
	e.routingRulesMu.Lock()
	if e.routingRules == nil {
		e.routingRules = make(map[string]contracts.RoutingRuleSpec)
	}
	if e.remoteResolved == nil {
		e.remoteResolved = make(map[string]*routing.ParsedRuleSet)
	}
	e.routingRules[spec.Tag] = spec.Clone()
	if setParsed {
		if parsed != nil {
			e.remoteResolved[spec.Tag] = parsed
		} else {
			delete(e.remoteResolved, spec.Tag)
		}
	}
	e.routingRulesMu.Unlock()
}

func (e *Executor) restoreRoutingRuleState(tag string, oldSpec contracts.RoutingRuleSpec, hadOldSpec bool, oldParsed *routing.ParsedRuleSet, hadOldParsed bool) {
	e.routingRulesMu.Lock()
	if e.routingRules == nil {
		e.routingRules = make(map[string]contracts.RoutingRuleSpec)
	}
	if e.remoteResolved == nil {
		e.remoteResolved = make(map[string]*routing.ParsedRuleSet)
	}
	if hadOldSpec {
		e.routingRules[tag] = oldSpec.Clone()
	} else {
		delete(e.routingRules, tag)
	}
	if hadOldParsed {
		e.remoteResolved[tag] = oldParsed
	} else {
		delete(e.remoteResolved, tag)
	}
	e.routingRulesMu.Unlock()
}

func (e *Executor) deleteRoutingRuleAndRemote(tag string) {
	e.routingRulesMu.Lock()
	if e.routingRules != nil {
		delete(e.routingRules, tag)
	}
	if e.remoteResolved != nil {
		delete(e.remoteResolved, tag)
	}
	e.routingRulesMu.Unlock()
}

func (e *Executor) replaceRoutingRulesLocked(rules map[string]contracts.RoutingRuleSpec, remote map[string]*routing.ParsedRuleSet) {
	e.routingRulesMu.Lock()
	e.routingRules = make(map[string]contracts.RoutingRuleSpec, len(rules))
	for tag, spec := range rules {
		e.routingRules[tag] = spec.Clone()
	}
	e.remoteResolved = make(map[string]*routing.ParsedRuleSet, len(remote))
	for tag, set := range remote {
		if set != nil {
			e.remoteResolved[tag] = set
		}
	}
	e.routingRulesMu.Unlock()
}

func (e *Executor) snapshotResolvedRoutingRulesLocked() []routing.ResolvedRule {
	e.routingRulesMu.RLock()
	if len(e.routingRules) == 0 {
		e.routingRulesMu.RUnlock()
		return nil
	}
	out := make([]routing.ResolvedRule, 0, len(e.routingRules))
	for tag, spec := range e.routingRules {
		out = append(out, routing.MergeSpecAndRemote(spec, e.remoteResolved[tag]))
	}
	e.routingRulesMu.RUnlock()
	return out
}

func routingRuleSpecToRecord(spec contracts.RoutingRuleSpec) *store.RoutingRuleRecord {
	return &store.RoutingRuleRecord{
		ContainerType: string(contracts.ContainerXray),
		Tag:           spec.Tag,
		Priority:      spec.Priority,
		Enabled:       spec.Enabled,
		OutboundTag:   spec.OutboundTag,
		Inbounds:      slices.Clone(spec.Inbounds),
		Domain:        slices.Clone(spec.Domain),
		DomainSuffix:  slices.Clone(spec.DomainSuffix),
		DomainKeyword: slices.Clone(spec.DomainKeyword),
		IPCIDR:        slices.Clone(spec.IPCIDR),
		Ports:         slices.Clone(spec.Ports),
		Network:       spec.Network,
		RemoteURL:     spec.RemoteURL,
		Remark:        spec.Remark,
		CreatedAt:     spec.CreatedAt,
		UpdatedAt:     spec.UpdatedAt,
	}
}

func routingRuleRecordToSpec(rec *store.RoutingRuleRecord) contracts.RoutingRuleSpec {
	return contracts.RoutingRuleSpec{
		Tag:           rec.Tag,
		ContainerType: contracts.ContainerXray,
		Priority:      rec.Priority,
		Enabled:       rec.Enabled,
		OutboundTag:   rec.OutboundTag,
		Inbounds:      slices.Clone(rec.Inbounds),
		Domain:        slices.Clone(rec.Domain),
		DomainSuffix:  slices.Clone(rec.DomainSuffix),
		DomainKeyword: slices.Clone(rec.DomainKeyword),
		IPCIDR:        slices.Clone(rec.IPCIDR),
		Ports:         slices.Clone(rec.Ports),
		Network:       rec.Network,
		RemoteURL:     rec.RemoteURL,
		Remark:        rec.Remark,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     rec.UpdatedAt,
	}
}

func applyRemoteMetadata(spec *contracts.RoutingRuleSpec, parsed *routing.ParsedRuleSet, lastErr string) {
	if parsed != nil {
		spec.RemoteHash = parsed.ContentHash
		if parsed.FetchedAt > 0 {
			spec.RemoteUpdatedAt = parsed.FetchedAt
		} else {
			spec.RemoteUpdatedAt = time.Now().Unix()
		}
		spec.RemoteEntryCount = parsed.EntryCount
	} else {
		spec.RemoteHash = ""
		spec.RemoteUpdatedAt = 0
		spec.RemoteEntryCount = 0
	}
	spec.RemoteLastError = lastErr
}

// GetRoutingRule returns a deep-cloned RoutingRuleSpec guarded only by routingRulesMu.RLock().
func (e *Executor) GetRoutingRule(tag string) (contracts.RoutingRuleSpec, bool) {
	if e == nil {
		return contracts.RoutingRuleSpec{}, false
	}
	tag = strings.TrimSpace(tag)
	e.routingRulesMu.RLock()
	spec, ok := e.routingRules[tag]
	e.routingRulesMu.RUnlock()
	if !ok {
		return contracts.RoutingRuleSpec{}, false
	}
	return spec.Clone(), true
}

// ListRoutingRules returns all routing rules sorted by (Priority ASC, Tag ASC),
// guarded only by routingRulesMu.RLock().
func (e *Executor) ListRoutingRules() []contracts.RoutingRuleSpec {
	if e == nil {
		return []contracts.RoutingRuleSpec{}
	}
	e.routingRulesMu.RLock()
	if len(e.routingRules) == 0 {
		e.routingRulesMu.RUnlock()
		return []contracts.RoutingRuleSpec{}
	}
	out := make([]contracts.RoutingRuleSpec, 0, len(e.routingRules))
	for _, spec := range e.routingRules {
		out = append(out, spec.Clone())
	}
	e.routingRulesMu.RUnlock()
	contracts.SortRoutingRules(out)
	return out
}

// validateRoutingRuleRefsLocked checks target outbound and inbound references.
// Caller must hold e.inboundOpMu.
func (e *Executor) validateRoutingRuleRefsLocked(spec contracts.RoutingRuleSpec) error {
	switch spec.OutboundTag {
	case contracts.RoutingTargetDirect, contracts.RoutingTargetBlock:
	default:
		if _, ok := e.getOutboundLocked(spec.OutboundTag); !ok {
			return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, spec.OutboundTag)
		}
	}

	if len(spec.Inbounds) == 0 {
		return nil
	}
	e.inboundsMu.RLock()
	defer e.inboundsMu.RUnlock()
	for _, inTag := range spec.Inbounds {
		inb, ok := e.inbounds[inTag]
		if !ok || inb == nil {
			return fmt.Errorf("inbound %q not found", inTag)
		}
		if inb.GetInboundType() == contracts.InboundTypeChain {
			return fmt.Errorf("chain inbound %q cannot be referenced in routing rule inbounds", inTag)
		}
	}
	return nil
}

// AddRoutingRule validates, fetches any remote list before locking, applies rules
// atomically to running Xray, persists, and updates auto route-only sniffing.
func (e *Executor) AddRoutingRule(ctx context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	if e == nil {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)

	norm, err := contracts.ValidateAndNormalizeRoutingRule(spec)
	if err != nil {
		return contracts.RoutingRuleSpec{}, err
	}
	norm.ContainerType = contracts.ContainerXray

	// Fast unlocked duplicate check to avoid unnecessary remote fetches.
	if _, exists := e.GetRoutingRule(norm.Tag); exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleExists, norm.Tag)
	}

	// Fetch remote rule list strictly outside all locks.
	var parsed *routing.ParsedRuleSet
	if norm.RemoteURL != "" {
		parsed, err = e.remoteRuleFetcher().FetchAndCache(ctx, norm.RemoteURL)
		if err != nil {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("fetch remote routing rule %q: %w", norm.Tag, err)
		}
		applyRemoteMetadata(&norm, parsed, "")
	} else {
		applyRemoteMetadata(&norm, nil, "")
	}

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	if _, exists := e.getRoutingRuleLocked(norm.Tag); exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleExists, norm.Tag)
	}
	if err := e.validateRoutingRuleRefsLocked(norm); err != nil {
		return contracts.RoutingRuleSpec{}, err
	}

	now := time.Now().Unix()
	norm.CreatedAt = now
	norm.UpdatedAt = now

	e.setRoutingRuleAndRemote(norm, parsed, true)

	running := e.IsRunning()
	cli := e.routingCLI()
	if running {
		if err := e.syncRoutingRulesLocked(ctx, cli); err != nil {
			e.deleteRoutingRuleAndRemote(norm.Tag)
			return contracts.RoutingRuleSpec{}, fmt.Errorf("apply xray routing rule %q: %w", norm.Tag, err)
		}
	}

	if rrStore := e.routingRuleStore(); rrStore != nil {
		if err := rrStore.Save(routingRuleSpecToRecord(norm)); err != nil {
			e.deleteRoutingRuleAndRemote(norm.Tag)
			if running {
				if rbErr := e.syncRoutingRulesLocked(ctx, cli); rbErr != nil {
					log.Warn("[AddRoutingRule] rollback syncRoutingRulesLocked failed", "rule", norm.Tag, "err", rbErr)
				}
			}
			return contracts.RoutingRuleSpec{}, fmt.Errorf("persist xray routing rule %q: %w", norm.Tag, err)
		}
	}

	if running {
		if err := e.reconcileAutoSniffLocked(); err != nil {
			log.Warn("[AddRoutingRule] auto route-only sniffing update failed", "rule", norm.Tag, "err", err)
		}
	}

	return norm.Clone(), nil
}

// UpdateRoutingRule validates, fetches any new/missing remote list before locking,
// applies atomically to running Xray, persists, and updates auto route-only sniffing.
func (e *Executor) UpdateRoutingRule(ctx context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	if e == nil {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)

	norm, err := contracts.ValidateAndNormalizeRoutingRule(spec)
	if err != nil {
		return contracts.RoutingRuleSpec{}, err
	}
	norm.ContainerType = contracts.ContainerXray

	var fetched *routing.ParsedRuleSet
	fetchedForURL := ""
	for attempt := 0; attempt < 2; attempt++ {
		oldHint, exists, _, hasParsed := e.getRoutingRuleAndRemote(norm.Tag)
		if !exists {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, norm.Tag)
		}

		// Fetch remote rule list strictly outside all locks when URL changed or cache is missing.
		if norm.RemoteURL != "" && (norm.RemoteURL != oldHint.RemoteURL || !hasParsed) && fetchedForURL != norm.RemoteURL {
			fetched, err = e.remoteRuleFetcher().FetchAndCache(ctx, norm.RemoteURL)
			if err != nil {
				return contracts.RoutingRuleSpec{}, fmt.Errorf("fetch remote routing rule %q: %w", norm.Tag, err)
			}
			fetchedForURL = norm.RemoteURL
		}

		e.inboundOpMu.Lock()
		old, exists, oldParsed, hadOldParsed := e.getRoutingRuleAndRemote(norm.Tag)
		if !exists {
			e.inboundOpMu.Unlock()
			return contracts.RoutingRuleSpec{}, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, norm.Tag)
		}

		var newParsed *routing.ParsedRuleSet
		if norm.RemoteURL != "" {
			if fetchedForURL == norm.RemoteURL && fetched != nil {
				newParsed = fetched
				applyRemoteMetadata(&norm, newParsed, "")
			} else if norm.RemoteURL == old.RemoteURL && hadOldParsed && oldParsed != nil {
				newParsed = oldParsed
				norm.RemoteHash = old.RemoteHash
				norm.RemoteUpdatedAt = old.RemoteUpdatedAt
				norm.RemoteEntryCount = old.RemoteEntryCount
				norm.RemoteLastError = old.RemoteLastError
			} else {
				// Concurrent update changed RemoteURL; release lock and retry fetch outside lock.
				e.inboundOpMu.Unlock()
				continue
			}
		} else {
			applyRemoteMetadata(&norm, nil, "")
		}

		if err := e.validateRoutingRuleRefsLocked(norm); err != nil {
			e.inboundOpMu.Unlock()
			return contracts.RoutingRuleSpec{}, err
		}

		norm.CreatedAt = old.CreatedAt
		norm.UpdatedAt = time.Now().Unix()

		e.setRoutingRuleAndRemote(norm, newParsed, true)

		running := e.IsRunning()
		cli := e.routingCLI()
		if running {
			if err := e.syncRoutingRulesLocked(ctx, cli); err != nil {
				e.restoreRoutingRuleState(norm.Tag, old, true, oldParsed, hadOldParsed)
				e.inboundOpMu.Unlock()
				return contracts.RoutingRuleSpec{}, fmt.Errorf("apply updated xray routing rule %q: %w", norm.Tag, err)
			}
		}

		if rrStore := e.routingRuleStore(); rrStore != nil {
			if err := rrStore.Save(routingRuleSpecToRecord(norm)); err != nil {
				e.restoreRoutingRuleState(norm.Tag, old, true, oldParsed, hadOldParsed)
				if running {
					if rbErr := e.syncRoutingRulesLocked(ctx, cli); rbErr != nil {
						log.Warn("[UpdateRoutingRule] rollback syncRoutingRulesLocked failed", "rule", norm.Tag, "err", rbErr)
					}
				}
				e.inboundOpMu.Unlock()
				return contracts.RoutingRuleSpec{}, fmt.Errorf("persist updated xray routing rule %q: %w", norm.Tag, err)
			}
		}

		if running {
			if err := e.reconcileAutoSniffLocked(); err != nil {
				log.Warn("[UpdateRoutingRule] auto route-only sniffing update failed", "rule", norm.Tag, "err", err)
			}
		}

		result := norm.Clone()
		e.inboundOpMu.Unlock()
		return result, nil
	}

	return contracts.RoutingRuleSpec{}, fmt.Errorf("update xray routing rule %q conflicted with concurrent remote URL change", norm.Tag)
}

// RemoveRoutingRule removes a routing rule from live Xray, persistence, and memory,
// rolling back live rules and memory if persistence deletion fails.
func (e *Executor) RemoveRoutingRule(ctx context.Context, tag string) error {
	if e == nil {
		return fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)
	tag = strings.TrimSpace(tag)

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	old, exists, oldParsed, hadOldParsed := e.getRoutingRuleAndRemote(tag)
	if !exists {
		return fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, tag)
	}

	e.deleteRoutingRuleAndRemote(tag)

	running := e.IsRunning()
	cli := e.routingCLI()
	if running {
		if err := e.syncRoutingRulesLocked(ctx, cli); err != nil {
			e.restoreRoutingRuleState(tag, old, true, oldParsed, hadOldParsed)
			return fmt.Errorf("remove xray routing rule %q: %w", tag, err)
		}
	}

	if rrStore := e.routingRuleStore(); rrStore != nil {
		if err := rrStore.Delete(string(contracts.ContainerXray), tag); err != nil {
			e.restoreRoutingRuleState(tag, old, true, oldParsed, hadOldParsed)
			if running {
				if rbErr := e.syncRoutingRulesLocked(ctx, cli); rbErr != nil {
					log.Warn("[RemoveRoutingRule] rollback syncRoutingRulesLocked failed", "rule", tag, "err", rbErr)
				}
			}
			return fmt.Errorf("delete persisted xray routing rule %q: %w", tag, err)
		}
	}

	if running {
		if err := e.reconcileAutoSniffLocked(); err != nil {
			log.Warn("[RemoveRoutingRule] auto route-only sniffing update failed", "rule", tag, "err", err)
		}
	}
	return nil
}

// RefreshRemoteRoutingRules re-fetches remote rule list(s) outside locks.
// When tag is empty, all rules with a non-empty RemoteURL are refreshed.
// Returns (true, nil) only when at least one rule's parsed content hash changed.
func (e *Executor) RefreshRemoteRoutingRules(ctx context.Context, tag string) (bool, error) {
	if e == nil {
		return false, fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)
	tag = strings.TrimSpace(tag)

	var targets []contracts.RoutingRuleSpec
	e.routingRulesMu.RLock()
	if tag != "" {
		spec, ok := e.routingRules[tag]
		if !ok {
			e.routingRulesMu.RUnlock()
			return false, fmt.Errorf("%w: %s", contracts.ErrRoutingRuleNotFound, tag)
		}
		if spec.RemoteURL != "" {
			targets = []contracts.RoutingRuleSpec{spec.Clone()}
		}
	} else {
		for _, spec := range e.routingRules {
			if spec.RemoteURL != "" {
				targets = append(targets, spec.Clone())
			}
		}
	}
	e.routingRulesMu.RUnlock()

	if len(targets) == 0 {
		return false, nil
	}
	contracts.SortRoutingRules(targets)

	type fetchResult struct {
		tag    string
		url    string
		parsed *routing.ParsedRuleSet
		err    error
	}
	fetcher := e.remoteRuleFetcher()
	results := make([]fetchResult, 0, len(targets))
	for _, t := range targets {
		parsed, err := fetcher.FetchAndCache(ctx, t.RemoteURL)
		results = append(results, fetchResult{
			tag:    t.Tag,
			url:    t.RemoteURL,
			parsed: parsed,
			err:    err,
		})
	}

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	type ruleSnapshot struct {
		tag          string
		oldSpec      contracts.RoutingRuleSpec
		oldParsed    *routing.ParsedRuleSet
		hadOldParsed bool
	}
	var snapshots []ruleSnapshot
	var refreshErrs []error
	anyHashChanged := false
	enabledHashChanged := false

	for _, res := range results {
		cur, exists, oldParsed, hadOldParsed := e.getRoutingRuleAndRemote(res.tag)
		if !exists || cur.RemoteURL != res.url {
			continue
		}
		if res.err != nil {
			cur.RemoteLastError = res.err.Error()
			e.setRoutingRuleAndRemote(cur, nil, false)
			refreshErrs = append(refreshErrs, fmt.Errorf("refresh remote routing rule %q: %w", res.tag, res.err))
			continue
		}

		changed := !hadOldParsed || oldParsed == nil || cur.RemoteHash != res.parsed.ContentHash
		if changed {
			snapshots = append(snapshots, ruleSnapshot{
				tag:          res.tag,
				oldSpec:      cur.Clone(),
				oldParsed:    oldParsed,
				hadOldParsed: hadOldParsed,
			})
			anyHashChanged = true
			if cur.Enabled {
				enabledHashChanged = true
			}
		}

		applyRemoteMetadata(&cur, res.parsed, "")
		e.setRoutingRuleAndRemote(cur, res.parsed, true)
	}

	if enabledHashChanged && e.IsRunning() {
		if err := e.syncRoutingRulesLocked(ctx, e.routingCLI()); err != nil {
			for _, snap := range snapshots {
				e.restoreRoutingRuleState(snap.tag, snap.oldSpec, true, snap.oldParsed, snap.hadOldParsed)
			}
			refreshErrs = append(refreshErrs, fmt.Errorf("apply refreshed xray routing rules: %w", err))
			return false, errors.Join(refreshErrs...)
		}
		if err := e.reconcileAutoSniffLocked(); err != nil {
			log.Warn("[RefreshRemoteRoutingRules] auto route-only sniffing update failed", "err", err)
		}
	}

	return anyHashChanged, errors.Join(refreshErrs...)
}

func (e *Executor) getRoutingRuleLocked(tag string) (contracts.RoutingRuleSpec, bool) {
	return e.GetRoutingRule(tag)
}

func (e *Executor) ensureBlockOutboundLocked(ctx context.Context, cli *routingCLIClient) error {
	if err := cli.AddOutbound(ctx, []byte(blockOutboundJSON)); err != nil && !isOutboundAlreadyExistsErr(err) {
		return fmt.Errorf("ensure xray block outbound: %w", err)
	}
	return nil
}

func anyEnabledTargetsBlock(resolved []routing.ResolvedRule) bool {
	for _, r := range resolved {
		if r.Spec.Enabled && strings.EqualFold(r.Spec.OutboundTag, contracts.RoutingTargetBlock) {
			return true
		}
	}
	return false
}

// collectChainRulesLocked snapshots pinned chain rules from all live InboundTypeChain
// inbounds currently registered in e.inbounds. Caller must hold e.inboundOpMu.
func (e *Executor) collectChainRulesLocked() []routing.XrayChainRule {
	e.inboundsMu.RLock()
	var chainInbounds []*XrayInbound
	for _, inb := range e.inbounds {
		if inb != nil && inb.GetInboundType() == contracts.InboundTypeChain {
			chainInbounds = append(chainInbounds, inb)
		}
	}
	e.inboundsMu.RUnlock()

	if len(chainInbounds) == 0 {
		return nil
	}
	out := make([]routing.XrayChainRule, 0, len(chainInbounds))
	for _, inb := range chainInbounds {
		tag := inb.Tag()
		outTag := chainOutboundTag(tag)
		if obTag := inb.GetOutboundTag(); obTag != "" {
			outTag = chain.OutboundKernelTag(obTag)
		}
		out = append(out, routing.XrayChainRule{
			RuleTag:     chainRuleTag(tag),
			InboundTag:  tag,
			OutboundTag: outTag,
		})
	}
	return out
}

// collectPlannedChainRulesLocked returns pinned chain rules for persisted chain
// inbound records with restored standalone outbounds so Restore can install all
// chain rules above custom routing rules before adding any inbound.
// Caller must hold e.inboundOpMu.
func (e *Executor) collectPlannedChainRulesLocked(records []*InboundRecord) []routing.XrayChainRule {
	var planned []routing.XrayChainRule
	for _, rec := range records {
		if rec == nil || rec.ContainerType != string(contracts.ContainerXray) || rec.Tag == APIInboundTag {
			continue
		}
		it, err := contracts.NormalizeInboundType(rec.InboundType)
		if err != nil || it != contracts.InboundTypeChain {
			continue
		}
		if _, err := contracts.NormalizeGroups(rec.Groups); err != nil {
			continue
		}
		obTag := strings.TrimSpace(rec.OutboundTag)
		if obTag == "" {
			continue
		}
		if _, ok := e.getOutboundLocked(obTag); !ok {
			continue
		}
		planned = append(planned, routing.XrayChainRule{
			RuleTag:     chainRuleTag(rec.Tag),
			InboundTag:  rec.Tag,
			OutboundTag: chain.OutboundKernelTag(obTag),
		})
	}
	return planned
}

// syncRoutingRulesLocked renders __api__ -> sorted __chain_rule__:* -> sorted __route__:*
// and pushes them atomically via ReplaceRules. Caller must hold e.inboundOpMu.
func (e *Executor) syncRoutingRulesLocked(ctx context.Context, cli *routingCLIClient, extraChainRules ...routing.XrayChainRule) error {
	chainRuleMap := make(map[string]routing.XrayChainRule)
	for _, cr := range e.collectChainRulesLocked() {
		chainRuleMap[cr.RuleTag] = cr
	}
	for _, cr := range extraChainRules {
		if cr.RuleTag == "" {
			continue
		}
		chainRuleMap[cr.RuleTag] = cr
	}
	chainRules := make([]routing.XrayChainRule, 0, len(chainRuleMap))
	for _, cr := range chainRuleMap {
		chainRules = append(chainRules, cr)
	}

	resolved := e.snapshotResolvedRoutingRulesLocked()
	if e.IsRunning() && anyEnabledTargetsBlock(resolved) {
		if err := e.ensureBlockOutboundLocked(ctx, cli); err != nil {
			return err
		}
	}

	rendered := routing.RenderXrayRoutingRules(chainRules, resolved)
	return cli.ReplaceRules(ctx, rendered)
}

func (e *Executor) loadAndFetchRoutingRulesForRestore(ctx context.Context) (map[string]contracts.RoutingRuleSpec, map[string]*routing.ParsedRuleSet, bool, []error) {
	rrStore := e.routingRuleStore()
	if rrStore == nil {
		return nil, nil, false, nil
	}

	records, err := rrStore.ListByContainer(string(contracts.ContainerXray))
	if err != nil {
		log.Error("[Restore] failed to load routing rules from store", "err", err)
		return nil, nil, false, []error{fmt.Errorf("restore: load routing rules: %w", err)}
	}

	loadedRules := make(map[string]contracts.RoutingRuleSpec, len(records))
	loadedRemote := make(map[string]*routing.ParsedRuleSet)
	var errs []error
	fetcher := e.remoteRuleFetcher()

	for _, rec := range records {
		if rec == nil {
			continue
		}
		spec, normErr := contracts.ValidateAndNormalizeRoutingRule(routingRuleRecordToSpec(rec))
		if normErr != nil {
			log.Error("[Restore] invalid persisted routing rule, skipping without deleting", "rule", rec.Tag, "err", normErr)
			errs = append(errs, fmt.Errorf("restore routing rule %s: invalid spec: %w", rec.Tag, normErr))
			continue
		}
		spec.ContainerType = contracts.ContainerXray
		spec.CreatedAt = rec.CreatedAt
		spec.UpdatedAt = rec.UpdatedAt

		if spec.RemoteURL != "" {
			parsed, fromCache, warnErr, loadErr := fetcher.LoadOrFetch(ctx, spec.RemoteURL)
			if loadErr != nil {
				log.Error("[Restore] remote routing rule fetch and cache both failed, skipping without deleting",
					"rule", spec.Tag, "err", loadErr)
				errs = append(errs, fmt.Errorf("restore routing rule %s: %w", spec.Tag, loadErr))
				continue
			}
			if fromCache {
				log.Warn("[Restore] remote routing rule fetch failed, using cached copy",
					"rule", spec.Tag, "err", warnErr)
				applyRemoteMetadata(&spec, parsed, warnErr.Error())
			} else {
				applyRemoteMetadata(&spec, parsed, "")
			}
			loadedRemote[spec.Tag] = parsed
		}

		loadedRules[spec.Tag] = spec
	}

	return loadedRules, loadedRemote, true, errs
}

func (e *Executor) filterRoutingRulesByOutboundsLocked(
	rules map[string]contracts.RoutingRuleSpec,
	remote map[string]*routing.ParsedRuleSet,
) (map[string]contracts.RoutingRuleSpec, map[string]*routing.ParsedRuleSet, []error) {
	keptRules := make(map[string]contracts.RoutingRuleSpec, len(rules))
	keptRemote := make(map[string]*routing.ParsedRuleSet, len(remote))
	var errs []error

	tags := make([]string, 0, len(rules))
	for tag := range rules {
		tags = append(tags, tag)
	}
	sort.Strings(tags)

	for _, tag := range tags {
		spec := rules[tag]
		if spec.OutboundTag != contracts.RoutingTargetDirect && spec.OutboundTag != contracts.RoutingTargetBlock {
			if _, ok := e.getOutboundLocked(spec.OutboundTag); !ok {
				log.Error("[Restore] routing rule references missing outbound, skipping without deleting",
					"rule", tag, "outbound", spec.OutboundTag)
				errs = append(errs, fmt.Errorf("restore routing rule %s: %w: %s", tag, contracts.ErrOutboundNotFound, spec.OutboundTag))
				continue
			}
		}
		keptRules[tag] = spec
		if set, ok := remote[tag]; ok && set != nil {
			keptRemote[tag] = set
		}
	}
	return keptRules, keptRemote, errs
}

// injectRouteOnlySniffing injects route-only sniffing into nativeJSON when
// sniffing.enabled is not already true.
func injectRouteOnlySniffing(nativeJSON []byte) ([]byte, bool, error) {
	var raw map[string]any
	if err := json.Unmarshal(nativeJSON, &raw); err != nil {
		return nil, false, err
	}
	if raw == nil {
		return nativeJSON, false, nil
	}
	if sniffing, ok := raw["sniffing"].(map[string]any); ok {
		if enabled, _ := sniffing["enabled"].(bool); enabled {
			return nativeJSON, false, nil
		}
	}
	raw["sniffing"] = map[string]any{
		"enabled":      true,
		"destOverride": []string{"http", "tls", "quic"},
		"routeOnly":    true,
	}
	modified, err := json.Marshal(raw)
	if err != nil {
		return nil, false, err
	}
	return modified, true, nil
}

func buildRuntimeInboundJSON(inb *XrayInbound) ([]byte, error) {
	base, err := inb.ToNative()
	if err != nil {
		return nil, err
	}
	if len(inb.tempCertFiles) == 2 && inb.tempCertFiles[0] != "" && inb.tempCertFiles[1] != "" && nativeJSONHasTLSSettings(base) {
		if updated, updateErr := updateTLSCertPaths(base, inb.tempCertFiles[0], inb.tempCertFiles[1]); updateErr == nil {
			base = updated
		}
	}
	return base, nil
}

func (e *Executor) reconcileAutoSniffLocked() error {
	needsSniff := routing.AnyEnabledHasDomainMatchers(e.snapshotResolvedRoutingRulesLocked())
	return e.applyAutoSniffLocked(needsSniff, false)
}

func (e *Executor) applyAutoSniffLocked(needsSniff bool, forceCheck bool) error {
	if !forceCheck && needsSniff == e.autoSniffActive {
		return nil
	}

	e.inboundsMu.RLock()
	targets := make([]*XrayInbound, 0, len(e.inbounds))
	for tag, inb := range e.inbounds {
		if inb == nil || tag == APIInboundTag || inb.GetInboundType() == contracts.InboundTypeChain {
			continue
		}
		targets = append(targets, inb)
	}
	e.inboundsMu.RUnlock()

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].Tag() < targets[j].Tag()
	})

	api := NewXrayAPI(e.grpcAPIAddress, e.config.Debug)
	var errs []error
	for _, inb := range targets {
		if inb.removed.Load() {
			continue
		}
		tag := inb.Tag()
		if needsSniff {
			if inb.autoSniffInjected.Load() {
				continue
			}
			baseJSON, err := buildRuntimeInboundJSON(inb)
			if err != nil {
				log.Error("[AutoSniff] failed to build runtime inbound JSON", "tag", tag, "err", err)
				errs = append(errs, fmt.Errorf("auto-sniff build %s: %w", tag, err))
				continue
			}
			sniffedJSON, injected, err := injectRouteOnlySniffing(baseJSON)
			if err != nil {
				log.Error("[AutoSniff] failed to inject sniffing", "tag", tag, "err", err)
				errs = append(errs, fmt.Errorf("auto-sniff inject %s: %w", tag, err))
				continue
			}
			if !injected {
				continue
			}
			if err := api.RemoveInbound(tag); err != nil && !isOutboundNotFoundErr(err) {
				log.Error("[AutoSniff] failed to remove inbound before enabling sniffing", "tag", tag, "err", err)
				errs = append(errs, fmt.Errorf("auto-sniff remove %s: %w", tag, err))
				continue
			}
			if err := api.AddInbound(sniffedJSON); err != nil {
				log.Error("[AutoSniff] failed to re-add inbound with route-only sniffing; attempting rollback", "tag", tag, "err", err)
				if rbErr := api.AddInbound(baseJSON); rbErr != nil {
					log.Error("[AutoSniff] rollback AddInbound failed", "tag", tag, "err", rbErr)
				}
				errs = append(errs, fmt.Errorf("auto-sniff add %s: %w", tag, err))
				continue
			}
			inb.autoSniffInjected.Store(true)
		} else {
			if !inb.autoSniffInjected.Load() {
				continue
			}
			baseJSON, err := buildRuntimeInboundJSON(inb)
			if err != nil {
				log.Error("[AutoSniff] failed to build original runtime inbound JSON", "tag", tag, "err", err)
				errs = append(errs, fmt.Errorf("auto-sniff revert build %s: %w", tag, err))
				continue
			}
			if err := api.RemoveInbound(tag); err != nil && !isOutboundNotFoundErr(err) {
				log.Error("[AutoSniff] failed to remove inbound before reverting sniffing", "tag", tag, "err", err)
				errs = append(errs, fmt.Errorf("auto-sniff revert remove %s: %w", tag, err))
				continue
			}
			if err := api.AddInbound(baseJSON); err != nil {
				log.Error("[AutoSniff] failed to re-add original inbound; attempting rollback", "tag", tag, "err", err)
				if sniffedJSON, injected, sniffErr := injectRouteOnlySniffing(baseJSON); sniffErr == nil && injected {
					if rbErr := api.AddInbound(sniffedJSON); rbErr != nil {
						log.Error("[AutoSniff] rollback re-add sniffed inbound failed", "tag", tag, "err", rbErr)
					}
				}
				errs = append(errs, fmt.Errorf("auto-sniff revert add %s: %w", tag, err))
				continue
			}
			inb.autoSniffInjected.Store(false)
		}
	}

	if len(errs) == 0 {
		e.autoSniffActive = needsSniff
	}
	return errors.Join(errs...)
}

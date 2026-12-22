package singbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
	"github.com/lureiny/v2raymg/pkg/store"
)

type remoteRuleFetchResult struct {
	set       *routing.ParsedRuleSet
	fromCache bool
	warnErr   error
	err       error
}

// AddRoutingRule validates, optionally fetches remote rule lists outside
// c.inboundsMu, pre-checks and applies sing-box config (when running and the
// rendered bytes changed), persists to SQLite, and commits the rule in memory.
// Live config is rolled back if persistence fails.
func (c *SingboxContainer) AddRoutingRule(ctx context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	if c.isClosed() {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return contracts.RoutingRuleSpec{}, err
		}
	} else {
		ctx = context.Background()
	}

	normalized, err := contracts.ValidateAndNormalizeRoutingRule(spec)
	if err != nil {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: %w", err)
	}
	normalized.ContainerType = contracts.ContainerSingbox
	clearRemoteStatus(&normalized)

	c.inboundsMu.Lock()
	if c.isClosed() {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	if _, exists := c.routingRules[normalized.Tag]; exists {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q: %w", normalized.Tag, contracts.ErrRoutingRuleExists)
	}
	if err := validateRoutingRuleRefsLocked(normalized, c.inbounds, c.outbounds); err != nil {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, err
	}
	c.inboundsMu.Unlock()

	var fetched *routing.ParsedRuleSet
	if normalized.RemoteURL != "" {
		parsed, fetchErr := c.remoteFetcher().FetchAndCache(ctx, normalized.RemoteURL)
		if fetchErr != nil {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q fetch remote rule list: %w", normalized.Tag, fetchErr)
		}
		fetched = parsed
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	if c.routingRules == nil {
		c.routingRules = make(map[string]contracts.RoutingRuleSpec)
	}
	if c.remoteResolved == nil {
		c.remoteResolved = make(map[string]*routing.ParsedRuleSet)
	}
	if _, exists := c.routingRules[normalized.Tag]; exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q: %w", normalized.Tag, contracts.ErrRoutingRuleExists)
	}
	if err := validateRoutingRuleRefsLocked(normalized, c.inbounds, c.outbounds); err != nil {
		return contracts.RoutingRuleSpec{}, err
	}

	now := time.Now().Unix()
	normalized.CreatedAt = now
	normalized.UpdatedAt = now
	applyRemoteStatus(&normalized, fetched, nil)

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()

	nextRules := cloneRoutingRuleMap(c.routingRules)
	nextRemote := maps.Clone(c.remoteResolved)
	nextRules[normalized.Tag] = normalized.Clone()
	if fetched != nil {
		nextRemote[normalized.Tag] = fetched
	} else {
		delete(nextRemote, normalized.Tag)
	}
	nextResolved := buildResolvedRules(nextRules, nextRemote)

	newData, err := BuildConfigFull(c.cfg, prevInbounds, prevOutbounds, nextResolved)
	if err != nil {
		return contracts.RoutingRuleSpec{}, err
	}

	appliedRunning := false
	var prevData []byte
	if c.isProcessRunning() && !bytes.Equal(newData, c.getLastAppliedConfig()) {
		appliedRunning, prevData, err = c.applyOutboundConfigLocked(newData, prevInbounds)
		if err != nil {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: apply routing rule %q: %w", normalized.Tag, err)
		}
	}

	if rrStore := c.routingRuleStore(); rrStore != nil {
		if err := rrStore.Save(routingRuleSpecToRecord(normalized)); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(normalized.Tag, prevData, prevInbounds); rbErr != nil {
					return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: persist routing rule %q and rollback: %w", normalized.Tag, errors.Join(err, rbErr))
				}
			}
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: persist routing rule %q: %w", normalized.Tag, err)
		}
	}

	c.routingRules[normalized.Tag] = normalized.Clone()
	if fetched != nil {
		c.remoteResolved[normalized.Tag] = fetched
	} else {
		delete(c.remoteResolved, normalized.Tag)
	}
	return normalized.Clone(), nil
}

// UpdateRoutingRule updates an existing routing rule while preserving CreatedAt.
// RemoteURL is re-fetched outside c.inboundsMu only when it changed or has no
// resolved cache in memory. Rolls back live config on store failure.
func (c *SingboxContainer) UpdateRoutingRule(ctx context.Context, spec contracts.RoutingRuleSpec) (contracts.RoutingRuleSpec, error) {
	if c.isClosed() {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return contracts.RoutingRuleSpec{}, err
		}
	} else {
		ctx = context.Background()
	}

	normalized, err := contracts.ValidateAndNormalizeRoutingRule(spec)
	if err != nil {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: %w", err)
	}
	normalized.ContainerType = contracts.ContainerSingbox
	clearRemoteStatus(&normalized)

	c.inboundsMu.Lock()
	if c.isClosed() {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	old, exists := c.routingRules[normalized.Tag]
	if !exists {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q: %w", normalized.Tag, contracts.ErrRoutingRuleNotFound)
	}
	if err := validateRoutingRuleRefsLocked(normalized, c.inbounds, c.outbounds); err != nil {
		c.inboundsMu.Unlock()
		return contracts.RoutingRuleSpec{}, err
	}
	needFetch := normalized.RemoteURL != "" && (normalized.RemoteURL != old.RemoteURL || c.remoteResolved[normalized.Tag] == nil)
	c.inboundsMu.Unlock()

	var fetched *routing.ParsedRuleSet
	if needFetch {
		parsed, fetchErr := c.remoteFetcher().FetchAndCache(ctx, normalized.RemoteURL)
		if fetchErr != nil {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q fetch remote rule list: %w", normalized.Tag, fetchErr)
		}
		fetched = parsed
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: container is closed")
	}
	old, exists = c.routingRules[normalized.Tag]
	if !exists {
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q: %w", normalized.Tag, contracts.ErrRoutingRuleNotFound)
	}
	if err := validateRoutingRuleRefsLocked(normalized, c.inbounds, c.outbounds); err != nil {
		return contracts.RoutingRuleSpec{}, err
	}

	var resolvedSet *routing.ParsedRuleSet
	var lastErrStr string
	switch {
	case normalized.RemoteURL == "":
		resolvedSet = nil
		lastErrStr = ""
	case needFetch:
		resolvedSet = fetched
		lastErrStr = ""
	case normalized.RemoteURL == old.RemoteURL && c.remoteResolved[normalized.Tag] != nil:
		resolvedSet = c.remoteResolved[normalized.Tag]
		lastErrStr = old.RemoteLastError
	default:
		return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: routing rule %q changed concurrently; retry update", normalized.Tag)
	}

	updated := normalized.Clone()
	updated.CreatedAt = old.CreatedAt
	updated.UpdatedAt = time.Now().Unix()
	applyRemoteStatus(&updated, resolvedSet, nil)
	updated.RemoteLastError = lastErrStr

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()

	nextRules := cloneRoutingRuleMap(c.routingRules)
	nextRemote := maps.Clone(c.remoteResolved)
	if nextRemote == nil {
		nextRemote = make(map[string]*routing.ParsedRuleSet)
	}
	nextRules[updated.Tag] = updated.Clone()
	if resolvedSet != nil {
		nextRemote[updated.Tag] = resolvedSet
	} else {
		delete(nextRemote, updated.Tag)
	}
	nextResolved := buildResolvedRules(nextRules, nextRemote)

	newData, err := BuildConfigFull(c.cfg, prevInbounds, prevOutbounds, nextResolved)
	if err != nil {
		return contracts.RoutingRuleSpec{}, err
	}

	appliedRunning := false
	var prevData []byte
	if c.isProcessRunning() && !bytes.Equal(newData, c.getLastAppliedConfig()) {
		appliedRunning, prevData, err = c.applyOutboundConfigLocked(newData, prevInbounds)
		if err != nil {
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: apply updated routing rule %q: %w", updated.Tag, err)
		}
	}

	if rrStore := c.routingRuleStore(); rrStore != nil {
		if err := rrStore.Save(routingRuleSpecToRecord(updated)); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(updated.Tag, prevData, prevInbounds); rbErr != nil {
					return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: persist updated routing rule %q and rollback: %w", updated.Tag, errors.Join(err, rbErr))
				}
			}
			return contracts.RoutingRuleSpec{}, fmt.Errorf("singbox: persist updated routing rule %q: %w", updated.Tag, err)
		}
	}

	if c.remoteResolved == nil {
		c.remoteResolved = make(map[string]*routing.ParsedRuleSet)
	}
	c.routingRules[updated.Tag] = updated.Clone()
	if resolvedSet != nil {
		c.remoteResolved[updated.Tag] = resolvedSet
	} else {
		delete(c.remoteResolved, updated.Tag)
	}
	return updated.Clone(), nil
}

// RemoveRoutingRule deletes a routing rule from live sing-box config, SQLite,
// and memory. Rolls back live config on store failure.
func (c *SingboxContainer) RemoveRoutingRule(ctx context.Context, tag string) error {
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
	if _, exists := c.routingRules[tag]; !exists {
		return fmt.Errorf("singbox: routing rule %q: %w", tag, contracts.ErrRoutingRuleNotFound)
	}

	prevInbounds := c.snapshotInboundsLocked()
	prevOutbounds := c.snapshotOutboundsLocked()

	nextRules := cloneRoutingRuleMap(c.routingRules)
	nextRemote := maps.Clone(c.remoteResolved)
	delete(nextRules, tag)
	delete(nextRemote, tag)
	nextResolved := buildResolvedRules(nextRules, nextRemote)

	newData, err := BuildConfigFull(c.cfg, prevInbounds, prevOutbounds, nextResolved)
	if err != nil {
		return err
	}

	appliedRunning := false
	var prevData []byte
	if c.isProcessRunning() && !bytes.Equal(newData, c.getLastAppliedConfig()) {
		appliedRunning, prevData, err = c.applyOutboundConfigLocked(newData, prevInbounds)
		if err != nil {
			return fmt.Errorf("singbox: apply config after removing routing rule %q: %w", tag, err)
		}
	}

	if rrStore := c.routingRuleStore(); rrStore != nil {
		if err := rrStore.Delete(string(contracts.ContainerSingbox), tag); err != nil {
			if appliedRunning {
				if rbErr := c.rollbackOutboundConfigLocked(tag, prevData, prevInbounds); rbErr != nil {
					return fmt.Errorf("singbox: delete routing rule %q and rollback: %w", tag, errors.Join(err, rbErr))
				}
			}
			return fmt.Errorf("singbox: delete routing rule %q: %w", tag, err)
		}
	}

	delete(c.routingRules, tag)
	delete(c.remoteResolved, tag)
	return nil
}

// GetRoutingRule returns a deep-cloned RoutingRuleSpec for tag.
func (c *SingboxContainer) GetRoutingRule(tag string) (contracts.RoutingRuleSpec, bool) {
	c.inboundsMu.Lock()
	rule, exists := c.routingRules[tag]
	c.inboundsMu.Unlock()
	if !exists {
		return contracts.RoutingRuleSpec{}, false
	}
	return rule.Clone(), true
}

// ListRoutingRules returns all routing rules deep-cloned and sorted by
// ascending Priority, tie-breaking by ascending Tag.
func (c *SingboxContainer) ListRoutingRules() []contracts.RoutingRuleSpec {
	c.inboundsMu.Lock()
	out := make([]contracts.RoutingRuleSpec, 0, len(c.routingRules))
	for _, r := range c.routingRules {
		out = append(out, r.Clone())
	}
	c.inboundsMu.Unlock()
	contracts.SortRoutingRules(out)
	return out
}

// RefreshRemoteRoutingRules refreshes remote_url rule lists outside c.inboundsMu.
// When tag is non-empty, only that rule is refreshed (returning
// ErrRoutingRuleNotFound if absent). When tag is empty, all rules with a
// non-empty RemoteURL are refreshed.
//
// sing-box is checked/written/restarted ONLY when at least one enabled rule's
// ContentHash changed; disabled rules have their cached ParsedRuleSet and
// runtime metadata updated in memory without restarting sing-box. Returns
// changed=true if any rule's ContentHash changed.
func (c *SingboxContainer) RefreshRemoteRoutingRules(ctx context.Context, tag string) (bool, error) {
	if c.isClosed() {
		return false, fmt.Errorf("singbox: container is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	} else {
		ctx = context.Background()
	}

	type refreshTarget struct {
		tag       string
		remoteURL string
	}
	var targets []refreshTarget

	c.inboundsMu.Lock()
	if c.isClosed() {
		c.inboundsMu.Unlock()
		return false, fmt.Errorf("singbox: container is closed")
	}
	if tag != "" {
		rule, exists := c.routingRules[tag]
		if !exists {
			c.inboundsMu.Unlock()
			return false, fmt.Errorf("singbox: routing rule %q: %w", tag, contracts.ErrRoutingRuleNotFound)
		}
		if strings.TrimSpace(rule.RemoteURL) != "" {
			targets = append(targets, refreshTarget{tag: rule.Tag, remoteURL: rule.RemoteURL})
		}
	} else {
		rules := make([]contracts.RoutingRuleSpec, 0, len(c.routingRules))
		for _, r := range c.routingRules {
			if strings.TrimSpace(r.RemoteURL) != "" {
				rules = append(rules, r.Clone())
			}
		}
		contracts.SortRoutingRules(rules)
		for _, r := range rules {
			targets = append(targets, refreshTarget{tag: r.Tag, remoteURL: r.RemoteURL})
		}
	}
	c.inboundsMu.Unlock()

	if len(targets) == 0 {
		return false, nil
	}

	type refreshResult struct {
		tag       string
		remoteURL string
		parsed    *routing.ParsedRuleSet
		err       error
	}
	fetcher := c.remoteFetcher()
	results := make([]refreshResult, 0, len(targets))
	fetchedByURL := make(map[string]struct {
		parsed *routing.ParsedRuleSet
		err    error
	}, len(targets))
	for _, tgt := range targets {
		entry, seen := fetchedByURL[tgt.remoteURL]
		if !seen {
			entry.parsed, entry.err = fetcher.FetchAndCache(ctx, tgt.remoteURL)
			fetchedByURL[tgt.remoteURL] = entry
		}
		results = append(results, refreshResult{
			tag:       tgt.tag,
			remoteURL: tgt.remoteURL,
			parsed:    entry.parsed,
			err:       entry.err,
		})
	}

	c.inboundsMu.Lock()
	defer c.inboundsMu.Unlock()

	if c.isClosed() {
		return false, fmt.Errorf("singbox: container is closed")
	}

	nextRules := cloneRoutingRuleMap(c.routingRules)
	nextRemote := maps.Clone(c.remoteResolved)
	if nextRemote == nil {
		nextRemote = make(map[string]*routing.ParsedRuleSet)
	}

	anyHashChanged := false
	enabledHashChanged := false
	var errs []error
	for _, res := range results {
		cur, exists := nextRules[res.tag]
		if !exists || cur.RemoteURL != res.remoteURL {
			continue
		}
		if res.err != nil {
			cur.RemoteLastError = res.err.Error()
			nextRules[res.tag] = cur
			errs = append(errs, fmt.Errorf("singbox: refresh routing rule %q: %w", res.tag, res.err))
			continue
		}

		prevHash := ""
		if prev := nextRemote[res.tag]; prev != nil {
			prevHash = prev.ContentHash
		}
		applyRemoteStatus(&cur, res.parsed, nil)
		nextRules[res.tag] = cur
		nextRemote[res.tag] = res.parsed

		if res.parsed.ContentHash != prevHash {
			anyHashChanged = true
			if cur.Enabled {
				enabledHashChanged = true
			}
		}
	}

	if enabledHashChanged {
		prevInbounds := c.snapshotInboundsLocked()
		nextResolved := buildResolvedRules(nextRules, nextRemote)
		newData, err := BuildConfigFull(c.cfg, prevInbounds, c.snapshotOutboundsLocked(), nextResolved)
		if err != nil {
			return false, errors.Join(append(errs, fmt.Errorf("singbox: render config after remote rule refresh: %w", err))...)
		}
		if c.isProcessRunning() && !bytes.Equal(newData, c.getLastAppliedConfig()) {
			if err := c.applyConfigRunningLocked(newData, prevInbounds, prevInbounds); err != nil {
				return false, errors.Join(append(errs, fmt.Errorf("singbox: apply config after remote rule refresh: %w", err))...)
			}
		}
	}

	c.routingRules = nextRules
	c.remoteResolved = nextRemote
	return anyHashChanged, errors.Join(errs...)
}

func (c *SingboxContainer) remoteFetcher() *routing.RemoteRuleFetcher {
	cacheDir := ""
	if c.storeMgr != nil {
		cacheDir = c.storeMgr.RoutingCacheDir()
	}
	return routing.NewRemoteRuleFetcher(cacheDir)
}

func (c *SingboxContainer) routingRuleStore() store.RoutingRuleStore {
	if c.storeMgr == nil {
		return nil
	}
	return c.storeMgr.RoutingRuleStore()
}

func (c *SingboxContainer) snapshotResolvedRulesLocked() []routing.ResolvedRule {
	return buildResolvedRules(c.routingRules, c.remoteResolved)
}

func (c *SingboxContainer) prefetchRemoteRoutingRules(ctx context.Context, already map[string]remoteRuleFetchResult) (map[string]remoteRuleFetchResult, error) {
	rrStore := c.routingRuleStore()
	if rrStore == nil {
		return already, nil
	}
	records, err := rrStore.ListByContainer(string(contracts.ContainerSingbox))
	if err != nil {
		return nil, err
	}
	var urls []string
	seen := make(map[string]struct{})
	for _, rec := range records {
		if rec == nil || strings.TrimSpace(rec.RemoteURL) == "" {
			continue
		}
		spec, err := contracts.ValidateAndNormalizeRoutingRule(routingRuleRecordToSpec(rec))
		if err != nil || spec.RemoteURL == "" {
			continue
		}
		if already != nil {
			if _, ok := already[spec.RemoteURL]; ok {
				continue
			}
		}
		if _, dup := seen[spec.RemoteURL]; dup {
			continue
		}
		seen[spec.RemoteURL] = struct{}{}
		urls = append(urls, spec.RemoteURL)
	}
	if len(urls) == 0 {
		return already, nil
	}
	fetched, err := c.prefetchRemoteURLs(ctx, urls)
	if err != nil {
		return nil, err
	}
	if already == nil {
		return fetched, nil
	}
	for k, v := range fetched {
		already[k] = v
	}
	return already, nil
}

func (c *SingboxContainer) prefetchRemoteURLs(ctx context.Context, urls []string) (map[string]remoteRuleFetchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fetcher := c.remoteFetcher()
	out := make(map[string]remoteRuleFetchResult, len(urls))
	for _, rawURL := range urls {
		set, fromCache, warnErr, err := fetcher.LoadOrFetch(ctx, rawURL)
		out[rawURL] = remoteRuleFetchResult{
			set:       set,
			fromCache: fromCache,
			warnErr:   warnErr,
			err:       err,
		}
	}
	return out, nil
}

func (c *SingboxContainer) loadRoutingRulesLocked(
	nextInbounds map[string]*SingboxInbound,
	nextOutbounds map[string]contracts.OutboundSpec,
	fetched map[string]remoteRuleFetchResult,
) (map[string]contracts.RoutingRuleSpec, map[string]*routing.ParsedRuleSet, []routing.ResolvedRule, []string, error) {
	nextRules := make(map[string]contracts.RoutingRuleSpec)
	nextRemote := make(map[string]*routing.ParsedRuleSet)
	rrStore := c.routingRuleStore()
	if rrStore == nil {
		return nextRules, nextRemote, nil, nil, nil
	}
	records, err := rrStore.ListByContainer(string(contracts.ContainerSingbox))
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var missingURLs []string
	missingSeen := make(map[string]struct{})
	for _, rec := range records {
		if rec == nil {
			continue
		}
		if rec.ContainerType != "" && rec.ContainerType != string(contracts.ContainerSingbox) {
			continue
		}
		spec, err := contracts.ValidateAndNormalizeRoutingRule(routingRuleRecordToSpec(rec))
		if err != nil {
			log.Warnf("singbox: skip invalid routing rule record %q: %v", rec.Tag, err)
			continue
		}
		spec.ContainerType = contracts.ContainerSingbox
		filteredInbounds, err := filterRoutingRuleRefsOnRestoreLocked(spec, nextInbounds, nextOutbounds)
		if err != nil {
			log.Warnf("singbox: skip routing rule record %q: %v", spec.Tag, err)
			continue
		}
		spec.Inbounds = filteredInbounds
		if spec.RemoteURL != "" {
			res, ok := fetched[spec.RemoteURL]
			if !ok {
				if _, dup := missingSeen[spec.RemoteURL]; !dup {
					missingSeen[spec.RemoteURL] = struct{}{}
					missingURLs = append(missingURLs, spec.RemoteURL)
				}
				continue
			}
			if res.err != nil {
				log.Errorf("singbox: skip routing rule %q: remote rule list unavailable (%s): %v", spec.Tag, spec.RemoteURL, res.err)
				continue
			}
			if res.fromCache {
				log.Warnf("singbox: routing rule %q using cached remote rule list (%s): %v", spec.Tag, spec.RemoteURL, res.warnErr)
			}
			applyRemoteStatus(&spec, res.set, res.warnErr)
			if res.set != nil {
				nextRemote[spec.Tag] = res.set
			}
		}
		nextRules[spec.Tag] = spec
	}
	if len(missingURLs) > 0 {
		return nextRules, nextRemote, buildResolvedRules(nextRules, nextRemote), missingURLs, nil
	}
	return nextRules, nextRemote, buildResolvedRules(nextRules, nextRemote), nil, nil
}

func filterRoutingRuleRefsOnRestoreLocked[I interface{ GetInboundType() contracts.InboundType }](
	spec contracts.RoutingRuleSpec,
	inbounds map[string]I,
	outbounds map[string]contracts.OutboundSpec,
) ([]string, error) {
	target := strings.ToLower(spec.OutboundTag)
	if target != contracts.RoutingTargetDirect && target != contracts.RoutingTargetBlock {
		if _, ok := outbounds[spec.OutboundTag]; !ok {
			return nil, fmt.Errorf("singbox: routing rule %q target outbound %q: %w", spec.Tag, spec.OutboundTag, contracts.ErrOutboundNotFound)
		}
	}
	if len(spec.Inbounds) == 0 {
		return nil, nil
	}
	kept := make([]string, 0, len(spec.Inbounds))
	for _, inbTag := range spec.Inbounds {
		inb, ok := inbounds[inbTag]
		if !ok {
			log.Warnf("singbox: routing rule %q dropping missing inbound reference %q on restore", spec.Tag, inbTag)
			continue
		}
		if inb.GetInboundType() == contracts.InboundTypeChain {
			return nil, fmt.Errorf("singbox: routing rule %q must not reference chain inbound %q", spec.Tag, inbTag)
		}
		kept = append(kept, inbTag)
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("singbox: routing rule %q has no remaining valid inbounds", spec.Tag)
	}
	return kept, nil
}

func validateRoutingRuleRefsLocked[I interface{ GetInboundType() contracts.InboundType }](
	spec contracts.RoutingRuleSpec,
	inbounds map[string]I,
	outbounds map[string]contracts.OutboundSpec,
) error {
	target := strings.ToLower(spec.OutboundTag)
	if target != contracts.RoutingTargetDirect && target != contracts.RoutingTargetBlock {
		if _, ok := outbounds[spec.OutboundTag]; !ok {
			return fmt.Errorf("singbox: routing rule %q target outbound %q: %w", spec.Tag, spec.OutboundTag, contracts.ErrOutboundNotFound)
		}
	}
	for _, inbTag := range spec.Inbounds {
		inb, ok := inbounds[inbTag]
		if !ok {
			return fmt.Errorf("singbox: routing rule %q references missing inbound %q", spec.Tag, inbTag)
		}
		if inb.GetInboundType() == contracts.InboundTypeChain {
			return fmt.Errorf("singbox: routing rule %q must not reference chain inbound %q", spec.Tag, inbTag)
		}
	}
	return nil
}

func buildResolvedRules(rules map[string]contracts.RoutingRuleSpec, remote map[string]*routing.ParsedRuleSet) []routing.ResolvedRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]routing.ResolvedRule, 0, len(rules))
	for _, spec := range rules {
		out = append(out, routing.MergeSpecAndRemote(spec, remote[spec.Tag]))
	}
	routing.SortResolvedRules(out)
	return out
}

func cloneRoutingRuleMap(src map[string]contracts.RoutingRuleSpec) map[string]contracts.RoutingRuleSpec {
	out := make(map[string]contracts.RoutingRuleSpec, len(src))
	for k, v := range src {
		out[k] = v.Clone()
	}
	return out
}

func clearRemoteStatus(spec *contracts.RoutingRuleSpec) {
	spec.RemoteHash = ""
	spec.RemoteUpdatedAt = 0
	spec.RemoteEntryCount = 0
	spec.RemoteLastError = ""
}

func applyRemoteStatus(spec *contracts.RoutingRuleSpec, set *routing.ParsedRuleSet, lastErr error) {
	if set != nil {
		spec.RemoteHash = set.ContentHash
		spec.RemoteUpdatedAt = set.FetchedAt
		spec.RemoteEntryCount = set.EntryCount
	}
	if lastErr != nil {
		spec.RemoteLastError = lastErr.Error()
	} else {
		spec.RemoteLastError = ""
	}
}

func routingRuleRecordToSpec(rec *store.RoutingRuleRecord) contracts.RoutingRuleSpec {
	return contracts.RoutingRuleSpec{
		Tag:           rec.Tag,
		ContainerType: contracts.ContainerType(rec.ContainerType),
		Priority:      rec.Priority,
		Enabled:       rec.Enabled,
		OutboundTag:   rec.OutboundTag,
		Inbounds:      rec.Inbounds,
		Domain:        rec.Domain,
		DomainSuffix:  rec.DomainSuffix,
		DomainKeyword: rec.DomainKeyword,
		IPCIDR:        rec.IPCIDR,
		Ports:         rec.Ports,
		Network:       rec.Network,
		RemoteURL:     rec.RemoteURL,
		Remark:        rec.Remark,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     rec.UpdatedAt,
	}
}

func routingRuleSpecToRecord(spec contracts.RoutingRuleSpec) *store.RoutingRuleRecord {
	return &store.RoutingRuleRecord{
		ContainerType: string(spec.ContainerType),
		Tag:           spec.Tag,
		Priority:      spec.Priority,
		Enabled:       spec.Enabled,
		OutboundTag:   spec.OutboundTag,
		Inbounds:      spec.Inbounds,
		Domain:        spec.Domain,
		DomainSuffix:  spec.DomainSuffix,
		DomainKeyword: spec.DomainKeyword,
		IPCIDR:        spec.IPCIDR,
		Ports:         spec.Ports,
		Network:       spec.Network,
		RemoteURL:     spec.RemoteURL,
		Remark:        spec.Remark,
		CreatedAt:     spec.CreatedAt,
		UpdatedAt:     spec.UpdatedAt,
	}
}

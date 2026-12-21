package xray

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/store"
)

var _ container.OutboundManager = (*Executor)(nil)

func (e *Executor) getOutboundSafe(tag string) (contracts.OutboundSpec, bool) {
	if e == nil {
		return contracts.OutboundSpec{}, false
	}
	e.outboundsMu.RLock()
	spec, ok := e.outbounds[tag]
	e.outboundsMu.RUnlock()
	if !ok {
		return contracts.OutboundSpec{}, false
	}
	return spec.Clone(), true
}

// getOutboundLocked reads a cloned outbound under the leaf outboundsMu lock.
// Callers may hold inboundOpMu (and optionally inboundsMu).
func (e *Executor) getOutboundLocked(tag string) (contracts.OutboundSpec, bool) {
	return e.getOutboundSafe(tag)
}

func (e *Executor) setOutboundSafe(spec contracts.OutboundSpec) {
	if e == nil {
		return
	}
	e.outboundsMu.Lock()
	if e.outbounds == nil {
		e.outbounds = make(map[string]contracts.OutboundSpec)
	}
	e.outbounds[spec.Tag] = spec.Clone()
	e.outboundsMu.Unlock()
}

func (e *Executor) deleteOutboundSafe(tag string) {
	if e == nil {
		return
	}
	e.outboundsMu.Lock()
	if e.outbounds != nil {
		delete(e.outbounds, tag)
	}
	e.outboundsMu.Unlock()
}

func (e *Executor) snapshotOutboundsSafe() []contracts.OutboundSpec {
	if e == nil {
		return nil
	}
	e.outboundsMu.RLock()
	if len(e.outbounds) == 0 {
		e.outboundsMu.RUnlock()
		return nil
	}
	out := make([]contracts.OutboundSpec, 0, len(e.outbounds))
	for _, spec := range e.outbounds {
		out = append(out, spec.Clone())
	}
	e.outboundsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Tag < out[j].Tag
	})
	return out
}

func (e *Executor) outboundStore() store.OutboundStore {
	if e == nil || e.storeMgr == nil {
		return nil
	}
	return e.storeMgr.OutboundStore()
}

func normalizeOutboundCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isOutboundAlreadyExistsErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "existing tag") || strings.Contains(msg, "already exists")
}

func isOutboundNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "not exist") ||
		strings.Contains(msg, "no such")
}

var sensitiveQueryKeys = []string{"obfs-password", "psk", "password", "passwd", "auth", "token"}

// sanitizeOutboundCLIError returns an error whose message has raw URIs and
// credentials (passwords, UUIDs, plugin passwords, Reality keys/short IDs)
// redacted so subprocess stdout/stderr echoes never leak to logs or callers.
func sanitizeOutboundCLIError(err error, rawURIs ...string) error {
	if err == nil {
		return nil
	}
	return errors.New(sanitizeOutboundErrorString(err.Error(), rawURIs...))
}

func sanitizeOutboundErrorString(msg string, rawURIs ...string) string {
	if msg == "" {
		return msg
	}
	out := msg
	secretSet := make(map[string]struct{})
	addSecret := func(s string) {
		if s == "" {
			return
		}
		secretSet[s] = struct{}{}
		if esc := url.QueryEscape(s); esc != "" && esc != s {
			secretSet[esc] = struct{}{}
		}
	}

	for _, rawURI := range rawURIs {
		trimmed := strings.TrimSpace(rawURI)
		if trimmed == "" {
			continue
		}
		out = strings.ReplaceAll(out, trimmed, chain.RedactURI(trimmed))

		if u, err := url.Parse(trimmed); err == nil {
			if u.User != nil {
				addSecret(u.User.Username())
				if pass, ok := u.User.Password(); ok {
					addSecret(pass)
				}
			}
			q := u.Query()
			for _, key := range sensitiveQueryKeys {
				addSecret(q.Get(key))
			}
			if pluginVal := q.Get("plugin"); pluginVal != "" {
				for _, part := range strings.Split(pluginVal, ";") {
					k, v, ok := strings.Cut(part, "=")
					if !ok {
						continue
					}
					lk := strings.ToLower(strings.TrimSpace(k))
					for _, sk := range sensitiveQueryKeys {
						if lk == sk {
							addSecret(v)
							break
						}
					}
				}
			}
			if strings.EqualFold(u.Scheme, "vmess") && u.Host != "" {
				addSecret(u.Host)
			}
		}

		if spec, err := chain.ParseURI(trimmed); err == nil && spec != nil {
			addSecret(spec.Password)
			addSecret(spec.UUID)
			addSecret(spec.Username)
			addSecret(spec.ObfsPassword)
			addSecret(spec.RealityPublicKey)
			addSecret(spec.RealityShortID)
			if spec.PluginOpts != nil {
				addSecret(spec.PluginOpts["password"])
				addSecret(spec.PluginOpts["passwd"])
			}
		}
	}

	if len(secretSet) > 0 {
		secrets := make([]string, 0, len(secretSet))
		for s := range secretSet {
			secrets = append(secrets, s)
		}
		sort.Slice(secrets, func(i, j int) bool {
			return len(secrets[i]) > len(secrets[j])
		})
		for _, s := range secrets {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}

	// Also redact any embedded proxy URIs if rawURIs was omitted or paraphrased.
	for _, field := range strings.Fields(out) {
		cand := strings.Trim(field, "\"'()[]{},;")
		idx := strings.Index(cand, "://")
		if idx <= 0 {
			continue
		}
		scheme := strings.ToLower(cand[:idx])
		if strings.ContainsRune(cand, '@') ||
			scheme == "vmess" || scheme == "snell" || scheme == "ss" ||
			strings.Contains(cand, "psk=") || strings.Contains(cand, "password=") ||
			strings.Contains(cand, "passwd=") || strings.Contains(cand, "auth=") ||
			strings.Contains(cand, "obfs-password=") {
			if redacted := chain.RedactURI(cand); redacted != "" && redacted != cand {
				out = strings.ReplaceAll(out, cand, redacted)
			}
		}
	}
	return out
}

func outboundSpecToRecord(spec contracts.OutboundSpec) *store.OutboundRecord {
	return &store.OutboundRecord{
		ContainerType: string(contracts.ContainerXray),
		Tag:           spec.Tag,
		URI:           spec.URI,
		Remark:        spec.Remark,
		ChainRefJSON:  marshalChainRefJSON(spec.ChainRef),
		ManagedBy:     spec.ManagedBy,
		CreatedAt:     spec.CreatedAt,
		UpdatedAt:     spec.UpdatedAt,
	}
}

// AddOutbound validates, applies (when running), persists, and records a standalone named outbound.
func (e *Executor) AddOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if e == nil {
		return fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return err
	}
	if err := e.ValidateChainURI(spec.URI); err != nil {
		return sanitizeOutboundCLIError(err, spec.URI)
	}
	kernelTag := chain.OutboundKernelTag(spec.Tag)
	_, rendered, err := parseAndRenderXrayChainOutbound(kernelTag, spec.URI)
	if err != nil {
		return sanitizeOutboundCLIError(err, spec.URI)
	}

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	if _, exists := e.getOutboundLocked(spec.Tag); exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundExists, spec.Tag)
	}

	now := time.Now().Unix()
	stored := spec.Clone()
	stored.ContainerType = contracts.ContainerXray
	stored.CreatedAt = now
	stored.UpdatedAt = now

	running := e.IsRunning()
	cli := e.routingCLI()
	if running {
		if err := cli.AddOutbound(ctx, rendered); err != nil {
			return fmt.Errorf("add xray outbound %q (%s): %w",
				stored.Tag, chain.RedactURI(stored.URI), sanitizeOutboundCLIError(err, stored.URI))
		}
	}

	if obStore := e.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(stored)); err != nil {
			if running {
				if rbErr := cli.RemoveOutbound(ctx, kernelTag); rbErr != nil {
					log.Warn("[AddOutbound] rollback RemoveOutbound failed",
						"outbound", stored.Tag, "kernelTag", kernelTag,
						"err", sanitizeOutboundCLIError(rbErr, stored.URI))
				}
			}
			return fmt.Errorf("persist xray outbound %q: %w", stored.Tag, err)
		}
	}

	e.setOutboundSafe(stored)
	return nil
}

// UpdateOutbound replaces an existing standalone outbound in live Xray (rmo then ado) and persistence.
// CreatedAt and ManagedBy are preserved from the existing record.
func (e *Executor) UpdateOutbound(ctx context.Context, spec contracts.OutboundSpec) error {
	if e == nil {
		return fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.URI = strings.TrimSpace(spec.URI)
	spec.Remark = strings.TrimSpace(spec.Remark)

	if err := contracts.ValidateOutboundTag(spec.Tag); err != nil {
		return err
	}
	if err := e.ValidateChainURI(spec.URI); err != nil {
		return sanitizeOutboundCLIError(err, spec.URI)
	}
	kernelTag := chain.OutboundKernelTag(spec.Tag)
	_, newRendered, err := parseAndRenderXrayChainOutbound(kernelTag, spec.URI)
	if err != nil {
		return sanitizeOutboundCLIError(err, spec.URI)
	}

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	old, exists := e.getOutboundLocked(spec.Tag)
	if !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, spec.Tag)
	}

	running := e.IsRunning()
	cli := e.routingCLI()
	var oldRendered []byte
	if running {
		_, renderedOld, oldErr := parseAndRenderXrayChainOutbound(kernelTag, old.URI)
		if oldErr != nil {
			log.Warn("[UpdateOutbound] old outbound URI unrenderable; proceeding without old-config rollback",
				"outbound", spec.Tag, "uri", chain.RedactURI(old.URI),
				"err", sanitizeOutboundCLIError(oldErr, old.URI))
		} else {
			oldRendered = renderedOld
		}
	}

	updated := spec.Clone()
	updated.ContainerType = contracts.ContainerXray
	updated.CreatedAt = old.CreatedAt
	updated.ManagedBy = old.ManagedBy
	updated.UpdatedAt = time.Now().Unix()

	if running {
		if err := cli.RemoveOutbound(ctx, kernelTag); err != nil && !isOutboundNotFoundErr(err) {
			return fmt.Errorf("remove existing xray outbound %q before update: %w",
				updated.Tag, sanitizeOutboundCLIError(err, updated.URI, old.URI))
		}
		if err := cli.AddOutbound(ctx, newRendered); err != nil {
			if oldRendered != nil {
				if rbErr := cli.AddOutbound(ctx, oldRendered); rbErr != nil {
					log.Warn("[UpdateOutbound] rollback AddOutbound failed",
						"outbound", updated.Tag, "kernelTag", kernelTag,
						"err", sanitizeOutboundCLIError(rbErr, updated.URI, old.URI))
				}
			}
			return fmt.Errorf("add updated xray outbound %q (%s): %w",
				updated.Tag, chain.RedactURI(updated.URI), sanitizeOutboundCLIError(err, updated.URI, old.URI))
		}
	}

	if obStore := e.outboundStore(); obStore != nil {
		if err := obStore.Save(outboundSpecToRecord(updated)); err != nil {
			if running {
				if rmErr := cli.RemoveOutbound(ctx, kernelTag); rmErr != nil && !isOutboundNotFoundErr(rmErr) {
					log.Warn("[UpdateOutbound] rollback RemoveOutbound failed after store error",
						"outbound", updated.Tag, "kernelTag", kernelTag,
						"err", sanitizeOutboundCLIError(rmErr, updated.URI, old.URI))
				}
				if oldRendered != nil {
					if rbErr := cli.AddOutbound(ctx, oldRendered); rbErr != nil {
						log.Warn("[UpdateOutbound] rollback AddOutbound failed after store error",
							"outbound", updated.Tag, "kernelTag", kernelTag,
							"err", sanitizeOutboundCLIError(rbErr, updated.URI, old.URI))
					}
				}
			}
			return fmt.Errorf("persist updated xray outbound %q: %w", updated.Tag, err)
		}
	}

	e.setOutboundSafe(updated)
	return nil
}

// RemoveOutbound deletes a standalone outbound from live Xray (when running), persistence, and memory.
func (e *Executor) RemoveOutbound(ctx context.Context, tag string) error {
	if e == nil {
		return fmt.Errorf("xray: executor is nil")
	}
	ctx = normalizeOutboundCtx(ctx)
	tag = strings.TrimSpace(tag)

	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()

	old, exists := e.getOutboundLocked(tag)
	if !exists {
		return fmt.Errorf("%w: %s", contracts.ErrOutboundNotFound, tag)
	}

	kernelTag := chain.OutboundKernelTag(tag)
	running := e.IsRunning()
	cli := e.routingCLI()
	obStore := e.outboundStore()

	var oldRendered []byte
	if running && obStore != nil {
		_, renderedOld, oldErr := parseAndRenderXrayChainOutbound(kernelTag, old.URI)
		if oldErr != nil {
			log.Warn("[RemoveOutbound] old outbound URI unrenderable; proceeding without rollback",
				"outbound", tag, "uri", chain.RedactURI(old.URI),
				"err", sanitizeOutboundCLIError(oldErr, old.URI))
		} else {
			oldRendered = renderedOld
		}
	}

	if running {
		if err := cli.RemoveOutbound(ctx, kernelTag); err != nil && !isOutboundNotFoundErr(err) {
			return fmt.Errorf("remove xray outbound %q: %w", tag, sanitizeOutboundCLIError(err, old.URI))
		}
	}

	if obStore != nil {
		if err := obStore.Delete(string(contracts.ContainerXray), tag); err != nil {
			if running && oldRendered != nil {
				if rbErr := cli.AddOutbound(ctx, oldRendered); rbErr != nil {
					log.Warn("[RemoveOutbound] rollback AddOutbound failed after store error",
						"outbound", tag, "kernelTag", kernelTag,
						"err", sanitizeOutboundCLIError(rbErr, old.URI))
				}
			}
			return fmt.Errorf("delete persisted xray outbound %q: %w", tag, err)
		}
	}

	e.deleteOutboundSafe(tag)
	return nil
}

// GetOutbound returns a deep-cloned copy of the named standalone outbound if present.
func (e *Executor) GetOutbound(tag string) (contracts.OutboundSpec, bool) {
	if e == nil {
		return contracts.OutboundSpec{}, false
	}
	return e.getOutboundSafe(strings.TrimSpace(tag))
}

// ListOutbounds returns deep-cloned standalone outbounds sorted ascending by Tag.
func (e *Executor) ListOutbounds() []contracts.OutboundSpec {
	if e == nil {
		return []contracts.OutboundSpec{}
	}
	out := e.snapshotOutboundsSafe()
	if len(out) == 0 {
		return []contracts.OutboundSpec{}
	}
	return out
}

func (e *Executor) restoreOutbounds(ctx context.Context) error {
	ctx = normalizeOutboundCtx(ctx)
	e.inboundOpMu.Lock()
	defer e.inboundOpMu.Unlock()
	if e.outboundStore() == nil {
		return e.replayInMemoryOutboundsLocked(ctx, e.routingCLI())
	}
	return e.restoreOutboundsLocked(ctx, e.routingCLI())
}

func (e *Executor) replayOutboundLocked(ctx context.Context, cli *routingCLIClient, tag, kernelTag, rawURI string, rendered []byte) error {
	if err := cli.AddOutbound(ctx, rendered); err != nil {
		if isOutboundAlreadyExistsErr(err) {
			if rmErr := cli.RemoveOutbound(ctx, kernelTag); rmErr != nil && !isOutboundNotFoundErr(rmErr) {
				safeErr := sanitizeOutboundCLIError(rmErr, rawURI)
				log.Error("[Restore] failed to remove existing outbound during hot restore",
					"outbound", tag, "kernelTag", kernelTag, "err", safeErr)
				return fmt.Errorf("restore outbound %s remove existing: %w", tag, safeErr)
			}
			if retryErr := cli.AddOutbound(ctx, rendered); retryErr != nil {
				safeErr := sanitizeOutboundCLIError(retryErr, rawURI)
				log.Error("[Restore] failed to re-add outbound during hot restore",
					"outbound", tag, "uri", chain.RedactURI(rawURI), "err", safeErr)
				return fmt.Errorf("restore outbound %s re-add: %w", tag, safeErr)
			}
			return nil
		}
		safeErr := sanitizeOutboundCLIError(err, rawURI)
		log.Error("[Restore] failed to replay outbound",
			"outbound", tag, "uri", chain.RedactURI(rawURI), "err", safeErr)
		return fmt.Errorf("restore outbound %s: %w", tag, safeErr)
	}
	return nil
}

// replayInMemoryOutboundsLocked replays in-memory standalone outbounds on Start()
// when no persistent OutboundStore is attached. Caller must hold e.inboundOpMu.
func (e *Executor) replayInMemoryOutboundsLocked(ctx context.Context, cli *routingCLIClient) error {
	snapshot := e.snapshotOutboundsSafe()
	if len(snapshot) == 0 {
		return nil
	}

	var replayErrs []error
	for _, spec := range snapshot {
		tag := spec.Tag
		if err := contracts.ValidateOutboundTag(tag); err != nil {
			log.Error("[Start] invalid in-memory outbound tag, skipping outbound",
				"outbound", tag, "err", err)
			continue
		}
		kernelTag := chain.OutboundKernelTag(tag)
		_, rendered, renderErr := parseAndRenderXrayChainOutbound(kernelTag, spec.URI)
		if renderErr != nil {
			log.Error("[Start] failed to render in-memory outbound, skipping",
				"outbound", tag, "uri", chain.RedactURI(spec.URI),
				"err", sanitizeOutboundCLIError(renderErr, spec.URI))
			continue
		}
		if err := e.replayOutboundLocked(ctx, cli, tag, kernelTag, spec.URI, rendered); err != nil {
			replayErrs = append(replayErrs, err)
		}
	}
	return errors.Join(replayErrs...)
}

// restoreOutboundsLocked replays persisted xray outbounds and evicts stale in-memory
// entries dropped from DB. Caller must hold e.inboundOpMu.
func (e *Executor) restoreOutboundsLocked(ctx context.Context, cli *routingCLIClient) error {
	obStore := e.outboundStore()
	if obStore == nil {
		return nil
	}

	records, err := obStore.ListByContainer(string(contracts.ContainerXray))
	if err != nil {
		return fmt.Errorf("restore: load outbounds: %w", err)
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].Tag < records[j].Tag
	})

	dbTags := make(map[string]struct{}, len(records))
	var restoreErrs []error

	for _, rec := range records {
		if rec == nil {
			continue
		}
		tag := strings.TrimSpace(rec.Tag)
		uri := strings.TrimSpace(rec.URI)
		remark := strings.TrimSpace(rec.Remark)
		dbTags[tag] = struct{}{}

		if err := contracts.ValidateOutboundTag(tag); err != nil {
			log.Error("[Restore] invalid outbound tag, skipping outbound",
				"outbound", tag, "err", err)
			continue
		}
		kernelTag := chain.OutboundKernelTag(tag)
		_, rendered, renderErr := parseAndRenderXrayChainOutbound(kernelTag, uri)
		if renderErr != nil {
			log.Error("[Restore] failed to render outbound, skipping",
				"outbound", tag, "uri", chain.RedactURI(uri),
				"err", sanitizeOutboundCLIError(renderErr, uri))
			continue
		}

		var chainRef *contracts.ChainRef
		if strings.TrimSpace(rec.ChainRefJSON) != "" {
			var refErr error
			chainRef, refErr = unmarshalChainRefJSON(rec.ChainRefJSON)
			if refErr != nil {
				log.Warn("[Restore] invalid outbound chain_ref_json, ignoring",
					"outbound", tag, "err", refErr)
			}
		}

		if err := e.replayOutboundLocked(ctx, cli, tag, kernelTag, uri, rendered); err != nil {
			restoreErrs = append(restoreErrs, err)
			continue
		}

		e.setOutboundSafe(contracts.OutboundSpec{
			Tag:           tag,
			ContainerType: contracts.ContainerXray,
			URI:           uri,
			Remark:        remark,
			ChainRef:      chainRef.Clone(),
			ManagedBy:     rec.ManagedBy,
			CreatedAt:     rec.CreatedAt,
			UpdatedAt:     rec.UpdatedAt,
		})
	}

	var stale []contracts.OutboundSpec
	for _, spec := range e.snapshotOutboundsSafe() {
		if _, ok := dbTags[spec.Tag]; !ok {
			stale = append(stale, spec)
		}
	}
	for _, spec := range stale {
		tag := spec.Tag
		kernelTag := chain.OutboundKernelTag(tag)
		if rmErr := cli.RemoveOutbound(ctx, kernelTag); rmErr != nil && !isOutboundNotFoundErr(rmErr) {
			log.Warn("[Restore] failed to remove stale outbound from xray",
				"outbound", tag, "kernelTag", kernelTag,
				"err", sanitizeOutboundCLIError(rmErr, spec.URI))
		}
		e.deleteOutboundSafe(tag)
	}

	return errors.Join(restoreErrs...)
}

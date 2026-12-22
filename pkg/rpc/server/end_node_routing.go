package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const (
	routingErrCodeInternal int32 = 600
	routingErrCodeInvalid  int32 = 601
	routingErrCodeConflict int32 = 602
	routingErrCodeNotFound int32 = 604
)

func (s *EndNodeServer) AddRoutingRule(ctx context.Context, req *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
	return s.upsertRoutingRule(ctx, req, false)
}

func (s *EndNodeServer) UpdateRoutingRule(ctx context.Context, req *proto.RoutingRuleOpReq) (*proto.RoutingRuleOpRsp, error) {
	return s.upsertRoutingRule(ctx, req, true)
}

func (s *EndNodeServer) upsertRoutingRule(ctx context.Context, req *proto.RoutingRuleOpReq, isUpdate bool) (*proto.RoutingRuleOpRsp, error) {
	rsp := &proto.RoutingRuleOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = routingErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = routingErrCodeInvalid
		rsp.Msg = "container is required"
		return rsp, nil
	}

	spec, err := contracts.ValidateAndNormalizeRoutingRule(routingRuleSpecFromProto(req, ct))
	if err != nil {
		rsp.Code = routingErrCodeInvalid
		rsp.Msg = err.Error()
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
		stored  contracts.RoutingRuleSpec
	)
	err = s.containerMgr.WithContainer(ct, func(c container.Container) error {
		rm, ok := c.(container.RoutingRuleManager)
		if !ok {
			errCode = routingErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support routing rules", ct)
			return fmt.Errorf("%s", errMsg)
		}
		if code, msg := validateRoutingRuleRefsForContainer(c, ct, spec); code != 0 {
			errCode = code
			errMsg = msg
			return fmt.Errorf("%s", msg)
		}
		var opErr error
		if isUpdate {
			stored, opErr = rm.UpdateRoutingRule(ctx, spec)
		} else {
			stored, opErr = rm.AddRoutingRule(ctx, spec)
		}
		if opErr != nil {
			errCode, errMsg = classifyRoutingRuleErr(opErr)
			return opErr
		}
		if stored.ContainerType == "" {
			stored.ContainerType = ct
		}
		return nil
	})
	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = routingErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	rsp.Rule = routingRuleInfoFromSpec(stored)
	opName := "AddRoutingRule"
	if isUpdate {
		opName = "UpdateRoutingRule"
	}
	log.Info(opName+" success", "container", string(ct), "tag", spec.Tag, "outbound_tag", spec.OutboundTag)
	return rsp, nil
}

func (s *EndNodeServer) DeleteRoutingRule(ctx context.Context, req *proto.DeleteRoutingRuleReq) (*proto.RoutingRuleOpRsp, error) {
	rsp := &proto.RoutingRuleOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = routingErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = routingErrCodeInvalid
		rsp.Msg = "container is required"
		return rsp, nil
	}
	tag := strings.TrimSpace(req.GetTag())
	if err := contracts.ValidateRoutingRuleTag(tag); err != nil {
		rsp.Code = routingErrCodeInvalid
		rsp.Msg = err.Error()
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		rm, ok := c.(container.RoutingRuleManager)
		if !ok {
			errCode = routingErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support routing rules", ct)
			return fmt.Errorf("%s", errMsg)
		}
		if rmErr := rm.RemoveRoutingRule(ctx, tag); rmErr != nil {
			errCode, errMsg = classifyRoutingRuleErr(rmErr)
			return rmErr
		}
		return nil
	})
	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = routingErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	log.Info("DeleteRoutingRule success", "container", string(ct), "tag", tag)
	return rsp, nil
}

func (s *EndNodeServer) ListRoutingRules(ctx context.Context, req *proto.ListRoutingRulesReq) (*proto.ListRoutingRulesRsp, error) {
	rsp := &proto.ListRoutingRulesRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = routingErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	out := make([]*proto.RoutingRuleInfo, 0)

	if rawCT == "" || strings.EqualFold(rawCT, "all") {
		types := s.containerMgr.Types()
		slices.SortFunc(types, func(a, b contracts.ContainerType) int {
			return cmp.Compare(string(a), string(b))
		})
		for _, ct := range types {
			_ = s.containerMgr.WithContainer(ct, func(c container.Container) error {
				rm, ok := c.(container.RoutingRuleManager)
				if !ok {
					return nil
				}
				for _, spec := range rm.ListRoutingRules() {
					if spec.ContainerType == "" {
						spec.ContainerType = ct
					}
					out = append(out, routingRuleInfoFromSpec(spec))
				}
				return nil
			})
		}
	} else {
		ct := contracts.NormalizeContainerType(rawCT)
		if ct == "" {
			rsp.Code = routingErrCodeInvalid
			rsp.Msg = fmt.Sprintf("invalid container %q", rawCT)
			return rsp, nil
		}
		var (
			errCode int32
			errMsg  string
		)
		err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
			rm, ok := c.(container.RoutingRuleManager)
			if !ok {
				errCode = routingErrCodeInvalid
				errMsg = fmt.Sprintf("container %s does not support routing rules", ct)
				return fmt.Errorf("%s", errMsg)
			}
			for _, spec := range rm.ListRoutingRules() {
				if spec.ContainerType == "" {
					spec.ContainerType = ct
				}
				out = append(out, routingRuleInfoFromSpec(spec))
			}
			return nil
		})
		if err != nil {
			if errCode != 0 {
				rsp.Code = errCode
				rsp.Msg = errMsg
			} else {
				rsp.Code = routingErrCodeInvalid
				rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
			}
			return rsp, nil
		}
	}

	slices.SortFunc(out, func(a, b *proto.RoutingRuleInfo) int {
		if c := cmp.Compare(a.GetContainer(), b.GetContainer()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.GetPriority(), b.GetPriority()); c != 0 {
			return c
		}
		return cmp.Compare(a.GetTag(), b.GetTag())
	})
	rsp.Rules = out
	return rsp, nil
}

func (s *EndNodeServer) RefreshRoutingRules(ctx context.Context, req *proto.RefreshRoutingRulesReq) (*proto.RefreshRoutingRulesRsp, error) {
	rsp := &proto.RefreshRoutingRulesRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = routingErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	tag := strings.TrimSpace(req.GetTag())
	if tag != "" {
		if err := contracts.ValidateRoutingRuleTag(tag); err != nil {
			rsp.Code = routingErrCodeInvalid
			rsp.Msg = err.Error()
			return rsp, nil
		}
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	if rawCT == "" || strings.EqualFold(rawCT, "all") {
		types := s.containerMgr.Types()
		slices.SortFunc(types, func(a, b contracts.ContainerType) int {
			return cmp.Compare(string(a), string(b))
		})
		var (
			anyChanged bool
			foundTag   bool
			firstCode  int32
			errMsgs    []string
		)
		for _, ct := range types {
			s.inboundOpMu.Lock()
			_ = s.containerMgr.WithContainer(ct, func(c container.Container) error {
				rm, ok := c.(container.RoutingRuleManager)
				if !ok {
					return nil
				}
				if tag != "" {
					if _, exists := rm.GetRoutingRule(tag); !exists {
						return nil
					}
					foundTag = true
				}
				changed, rErr := rm.RefreshRemoteRoutingRules(ctx, tag)
				if rErr != nil {
					code, msg := classifyRoutingRuleErr(rErr)
					if firstCode == 0 {
						firstCode = code
					}
					errMsgs = append(errMsgs, fmt.Sprintf("%s: %s", ct, msg))
					return rErr
				}
				if changed {
					anyChanged = true
				}
				return nil
			})
			s.inboundOpMu.Unlock()
		}
		if tag != "" && !foundTag && len(errMsgs) == 0 {
			rsp.Code = routingErrCodeNotFound
			rsp.Msg = fmt.Sprintf("%s: %s", contracts.ErrRoutingRuleNotFound, tag)
			return rsp, nil
		}
		if len(errMsgs) > 0 {
			rsp.Code = firstCode
			rsp.Msg = strings.Join(errMsgs, "; ")
			return rsp, nil
		}
		rsp.Changed = anyChanged
		return rsp, nil
	}

	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = routingErrCodeInvalid
		rsp.Msg = fmt.Sprintf("invalid container %q", rawCT)
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
		changed bool
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		rm, ok := c.(container.RoutingRuleManager)
		if !ok {
			errCode = routingErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support routing rules", ct)
			return fmt.Errorf("%s", errMsg)
		}
		var rErr error
		changed, rErr = rm.RefreshRemoteRoutingRules(ctx, tag)
		if rErr != nil {
			errCode, errMsg = classifyRoutingRuleErr(rErr)
			return rErr
		}
		return nil
	})
	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = routingErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	rsp.Changed = changed
	return rsp, nil
}

// findRoutingRulesReferencingOutbound returns the sorted, deduplicated list of
// routing rule tags in (c, ct) referencing outboundTag across both live container
// state (enabled AND disabled rules) and RoutingRuleStore (when configured).
// Fails closed if RoutingRuleStore returns an error.
func (s *EndNodeServer) findRoutingRulesReferencingOutbound(c container.Container, ct contracts.ContainerType, outboundTag string) ([]string, error) {
	outboundTag = strings.TrimSpace(outboundTag)
	if outboundTag == "" {
		return nil, nil
	}

	seen := make(map[string]struct{})
	addTag := func(raw string) {
		if tag := strings.TrimSpace(raw); tag != "" {
			seen[tag] = struct{}{}
		}
	}

	if c != nil {
		if rm, ok := c.(container.RoutingRuleManager); ok {
			for _, rule := range rm.ListRoutingRules() {
				if strings.TrimSpace(rule.OutboundTag) == outboundTag {
					addTag(rule.Tag)
				}
			}
		}
	}

	if s != nil && s.routingRuleStore != nil {
		recs, err := s.routingRuleStore.ListByOutbound(string(ct), outboundTag)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			if rec != nil {
				addTag(rec.Tag)
			}
		}
	}

	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for tag := range seen {
		out = append(out, tag)
	}
	sort.Strings(out)
	return out, nil
}

func validateRoutingRuleRefsForContainer(c container.Container, ct contracts.ContainerType, spec contracts.RoutingRuleSpec) (int32, string) {
	if spec.OutboundTag != contracts.RoutingTargetDirect && spec.OutboundTag != contracts.RoutingTargetBlock {
		if om, ok := c.(container.OutboundManager); ok {
			if _, exists := om.GetOutbound(spec.OutboundTag); !exists {
				return routingErrCodeNotFound, fmt.Sprintf("%s: outbound %q not found in container %s", contracts.ErrOutboundNotFound, spec.OutboundTag, ct)
			}
		}
	}
	if len(spec.Inbounds) > 0 {
		mp, hasMeta := c.(container.InboundMetaProvider)
		for _, inbTag := range spec.Inbounds {
			if hasMeta {
				if meta, found := mp.GetInboundMeta(inbTag); found {
					if meta.InboundType == contracts.InboundTypeChain {
						return routingErrCodeInvalid, fmt.Sprintf("chain inbound %q cannot be referenced by routing rule %q", inbTag, spec.Tag)
					}
					continue
				}
			}
			inb, err := c.GetInboundConfig(inbTag)
			if err != nil || inb == nil {
				return routingErrCodeNotFound, fmt.Sprintf("inbound %q not found in container %s", inbTag, ct)
			}
		}
	}
	return 0, ""
}

func formatOutboundRefConflict(ct contracts.ContainerType, outboundTag string, inboundRefs, ruleRefs []string, isDeleteInbound bool) string {
	inboundLabel := "active inbound(s)"
	tail := "delete referencing inbound(s) first"
	if isDeleteInbound {
		inboundLabel = "other active inbound(s)"
		tail = "omit delete_outbound or delete referencing inbound(s) first"
	}
	switch {
	case len(inboundRefs) > 0 && len(ruleRefs) > 0:
		if isDeleteInbound {
			tail = "omit delete_outbound or delete referencing inbound(s)/routing rule(s) first"
		} else {
			tail = "delete referencing inbound(s)/routing rule(s) first"
		}
		return fmt.Sprintf("outbound %s:%s is still referenced by %s: %s and routing rule(s): %s; %s",
			ct, outboundTag, inboundLabel, strings.Join(inboundRefs, ", "), strings.Join(ruleRefs, ", "), tail)
	case len(ruleRefs) > 0:
		if isDeleteInbound {
			tail = "omit delete_outbound or delete referencing routing rule(s) first"
		} else {
			tail = "delete referencing routing rule(s) first"
		}
		return fmt.Sprintf("outbound %s:%s is still referenced by routing rule(s): %s; %s",
			ct, outboundTag, strings.Join(ruleRefs, ", "), tail)
	default:
		return fmt.Sprintf("outbound %s:%s is still referenced by %s: %s; %s",
			ct, outboundTag, inboundLabel, strings.Join(inboundRefs, ", "), tail)
	}
}

func classifyRoutingRuleErr(err error) (int32, string) {
	msg := rpcClient.SanitizeChainURIError(err.Error(), "")
	switch {
	case errors.Is(err, contracts.ErrRoutingRuleExists):
		return routingErrCodeConflict, msg
	case errors.Is(err, contracts.ErrRoutingRuleNotFound),
		errors.Is(err, contracts.ErrOutboundNotFound):
		return routingErrCodeNotFound, msg
	case errors.Is(err, contracts.ErrRoutingRuleNotSupported):
		return routingErrCodeInvalid, msg
	}
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "inbound") &&
		(strings.Contains(lower, "not found") || strings.Contains(lower, "missing inbound")):
		return routingErrCodeNotFound, msg
	case strings.Contains(lower, "invalid remote rule url"),
		strings.Contains(lower, "ssrf guard"),
		strings.Contains(lower, "redirect url rejected"),
		strings.Contains(lower, "too many redirects"),
		strings.Contains(lower, "exceeds maximum"),
		strings.Contains(lower, "contains no supported entries"),
		strings.Contains(lower, "chain inbound") &&
			(strings.Contains(lower, "cannot be referenced") || strings.Contains(lower, "must not reference")):
		return routingErrCodeInvalid, msg
	default:
		return routingErrCodeInternal, msg
	}
}

func routingRuleSpecFromProto(req *proto.RoutingRuleOpReq, ct contracts.ContainerType) contracts.RoutingRuleSpec {
	return contracts.RoutingRuleSpec{
		Tag:           req.GetTag(),
		ContainerType: ct,
		Priority:      req.GetPriority(),
		Enabled:       req.GetEnabled(),
		OutboundTag:   req.GetOutboundTag(),
		Inbounds:      slices.Clone(req.GetInbounds()),
		Domain:        slices.Clone(req.GetDomain()),
		DomainSuffix:  slices.Clone(req.GetDomainSuffix()),
		DomainKeyword: slices.Clone(req.GetDomainKeyword()),
		IPCIDR:        slices.Clone(req.GetIpCidr()),
		Ports:         slices.Clone(req.GetPorts()),
		Network:       req.GetNetwork(),
		RemoteURL:     req.GetRemoteUrl(),
		Remark:        req.GetRemark(),
	}
}

func routingRuleInfoFromSpec(spec contracts.RoutingRuleSpec) *proto.RoutingRuleInfo {
	return &proto.RoutingRuleInfo{
		Tag:              spec.Tag,
		Container:        string(spec.ContainerType),
		Priority:         spec.Priority,
		Enabled:          spec.Enabled,
		OutboundTag:      spec.OutboundTag,
		Inbounds:         slices.Clone(spec.Inbounds),
		Domain:           slices.Clone(spec.Domain),
		DomainSuffix:     slices.Clone(spec.DomainSuffix),
		DomainKeyword:    slices.Clone(spec.DomainKeyword),
		IpCidr:           slices.Clone(spec.IPCIDR),
		Ports:            slices.Clone(spec.Ports),
		Network:          spec.Network,
		RemoteUrl:        spec.RemoteURL,
		Remark:           spec.Remark,
		RemoteHash:       spec.RemoteHash,
		RemoteUpdatedAt:  spec.RemoteUpdatedAt,
		RemoteEntryCount: int32(spec.RemoteEntryCount),
		RemoteLastError:  rpcClient.SanitizeChainURIError(spec.RemoteLastError, ""),
		CreatedAt:        spec.CreatedAt,
		UpdatedAt:        spec.UpdatedAt,
	}
}

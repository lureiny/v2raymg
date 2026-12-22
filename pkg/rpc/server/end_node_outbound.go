package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const (
	outboundErrCodeInternal int32 = 600
	outboundErrCodeInvalid  int32 = 601
	outboundErrCodeConflict int32 = 602
	outboundErrCodeNotFound int32 = 604
)

func (s *EndNodeServer) AddOutbound(ctx context.Context, req *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
	rsp := &proto.OutboundOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = outboundErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = "container is required"
		return rsp, nil
	}
	tag := strings.TrimSpace(req.GetTag())
	if err := contracts.ValidateOutboundTag(tag); err != nil {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = err.Error()
		return rsp, nil
	}
	rawURI := strings.TrimSpace(req.GetUri())
	if rawURI == "" {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = "uri is required"
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
		stored  contracts.OutboundSpec
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		om, ok := c.(container.OutboundManager)
		if !ok {
			errCode = outboundErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support standalone outbounds", ct)
			return fmt.Errorf("%s", errMsg)
		}
		parsed, vErr := s.validateOutboundURIForContainer(c, ct, rawURI)
		if vErr != nil {
			errCode = outboundErrCodeInvalid
			errMsg = vErr.Error()
			return vErr
		}
		remark := strings.TrimSpace(req.GetRemark())
		if remark == "" && parsed != nil {
			remark = parsed.Remark
		}
		spec := contracts.OutboundSpec{
			Tag:           tag,
			ContainerType: ct,
			URI:           rawURI,
			Remark:        remark,
			ChainRef:      protoChainRefToContracts(req.GetChainRef()),
		}
		if addErr := om.AddOutbound(ctx, spec); addErr != nil {
			errCode, errMsg = classifyOutboundErr(addErr, rawURI)
			return addErr
		}
		if got, found := om.GetOutbound(tag); found {
			stored = got
		} else {
			stored = spec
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
			rsp.Code = outboundErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	rsp.Outbound = outboundInfoFromSpec(stored)
	log.Info("AddOutbound success", "container", string(ct), "tag", tag)
	return rsp, nil
}

func (s *EndNodeServer) UpdateOutbound(ctx context.Context, req *proto.OutboundOpReq) (*proto.OutboundOpRsp, error) {
	rsp := &proto.OutboundOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = outboundErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = "container is required"
		return rsp, nil
	}
	tag := strings.TrimSpace(req.GetTag())
	if err := contracts.ValidateOutboundTag(tag); err != nil {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = err.Error()
		return rsp, nil
	}
	rawURI := strings.TrimSpace(req.GetUri())
	if rawURI == "" {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = "uri is required"
		return rsp, nil
	}

	s.inboundOpMu.Lock()

	var (
		errCode      int32
		errMsg       string
		stored       contracts.OutboundSpec
		prevChainRef *contracts.ChainRef
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		om, ok := c.(container.OutboundManager)
		if !ok {
			errCode = outboundErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support standalone outbounds", ct)
			return fmt.Errorf("%s", errMsg)
		}
		parsed, vErr := s.validateOutboundURIForContainer(c, ct, rawURI)
		if vErr != nil {
			errCode = outboundErrCodeInvalid
			errMsg = vErr.Error()
			return vErr
		}
		if prev, found := om.GetOutbound(tag); found && prev.ChainRef != nil && !prev.ChainRef.IsEmpty() {
			prevChainRef = prev.ChainRef.Clone()
		}
		remark := strings.TrimSpace(req.GetRemark())
		if remark == "" && parsed != nil {
			remark = parsed.Remark
		}
		spec := contracts.OutboundSpec{
			Tag:           tag,
			ContainerType: ct,
			URI:           rawURI,
			Remark:        remark,
			ChainRef:      protoChainRefToContracts(req.GetChainRef()),
		}
		if updErr := om.UpdateOutbound(ctx, spec); updErr != nil {
			errCode, errMsg = classifyOutboundErr(updErr, rawURI)
			return updErr
		}
		if got, found := om.GetOutbound(tag); found {
			stored = got
		} else {
			stored = spec
		}
		if stored.ContainerType == "" {
			stored.ContainerType = ct
		}
		return nil
	})
	// Release inboundOpMu (WithContainer already released per-container opMu)
	// BEFORE cascade gRPC I/O so remote relay revocation never deadlocks or blocks mutations.
	s.inboundOpMu.Unlock()

	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = outboundErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	newRelayID := ""
	if stored.ChainRef != nil {
		newRelayID = strings.TrimSpace(stored.ChainRef.RelayID)
	}
	if prevChainRef != nil && strings.TrimSpace(prevChainRef.RelayID) != "" {
		rsp.PreviousChainRef = contractsChainRefToProto(prevChainRef)
		if strings.TrimSpace(prevChainRef.RelayID) != newRelayID {
			s.cascadeRevokeChainRelay(prevChainRef)
		}
	}

	rsp.Outbound = outboundInfoFromSpec(stored)
	log.Info("UpdateOutbound success", "container", string(ct), "tag", tag)
	return rsp, nil
}

func (s *EndNodeServer) DeleteOutbound(ctx context.Context, req *proto.DeleteOutboundReq) (*proto.OutboundOpRsp, error) {
	rsp := &proto.OutboundOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = outboundErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(rawCT)
	if ct == "" {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = "container is required"
		return rsp, nil
	}
	tag := strings.TrimSpace(req.GetTag())
	if err := contracts.ValidateOutboundTag(tag); err != nil {
		rsp.Code = outboundErrCodeInvalid
		rsp.Msg = err.Error()
		return rsp, nil
	}

	s.inboundOpMu.Lock()

	var (
		errCode      int32
		errMsg       string
		prevChainRef *contracts.ChainRef
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		om, ok := c.(container.OutboundManager)
		if !ok {
			errCode = outboundErrCodeInvalid
			errMsg = fmt.Sprintf("container %s does not support standalone outbounds", ct)
			return fmt.Errorf("%s", errMsg)
		}
		refs, refErr := s.findInboundsReferencingOutbound(c, ct, tag, "")
		if refErr != nil {
			errCode = outboundErrCodeInternal
			errMsg = fmt.Sprintf("check inbound references for outbound %s:%s failed: %v", ct, tag, refErr)
			return refErr
		}
		ruleRefs, ruleRefErr := s.findRoutingRulesReferencingOutbound(c, ct, tag)
		if ruleRefErr != nil {
			errCode = outboundErrCodeInternal
			errMsg = fmt.Sprintf("check routing rule references for outbound %s:%s failed: %v", ct, tag, ruleRefErr)
			return ruleRefErr
		}
		if len(refs) > 0 || len(ruleRefs) > 0 {
			errCode = outboundErrCodeConflict
			errMsg = formatOutboundRefConflict(ct, tag, refs, ruleRefs, false)
			return fmt.Errorf("%s", errMsg)
		}
		if prev, found := om.GetOutbound(tag); found && prev.ChainRef != nil && !prev.ChainRef.IsEmpty() {
			prevChainRef = prev.ChainRef.Clone()
		}
		if rmErr := om.RemoveOutbound(ctx, tag); rmErr != nil {
			errCode, errMsg = classifyOutboundErr(rmErr, "")
			return rmErr
		}
		return nil
	})
	// Release inboundOpMu (WithContainer already released per-container opMu)
	// BEFORE cascade gRPC I/O so remote relay revocation never deadlocks or blocks mutations.
	s.inboundOpMu.Unlock()

	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = outboundErrCodeInvalid
			rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
		}
		return rsp, nil
	}

	if prevChainRef != nil && strings.TrimSpace(prevChainRef.RelayID) != "" {
		rsp.PreviousChainRef = contractsChainRefToProto(prevChainRef)
		s.cascadeRevokeChainRelay(prevChainRef)
	}

	log.Info("DeleteOutbound success", "container", string(ct), "tag", tag)
	return rsp, nil
}

func (s *EndNodeServer) ListOutbounds(ctx context.Context, req *proto.ListOutboundsReq) (*proto.ListOutboundsRsp, error) {
	rsp := &proto.ListOutboundsRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		rsp.Code = outboundErrCodeInternal
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	rawCT := strings.TrimSpace(req.GetContainer())
	out := make([]*proto.OutboundInfo, 0)

	if rawCT == "" || strings.EqualFold(rawCT, "all") {
		types := s.containerMgr.Types()
		slices.SortFunc(types, func(a, b contracts.ContainerType) int {
			return cmp.Compare(string(a), string(b))
		})
		for _, ct := range types {
			_ = s.containerMgr.WithContainer(ct, func(c container.Container) error {
				om, ok := c.(container.OutboundManager)
				if !ok {
					return nil
				}
				for _, spec := range om.ListOutbounds() {
					if spec.ContainerType == "" {
						spec.ContainerType = ct
					}
					out = append(out, outboundInfoFromSpec(spec))
				}
				return nil
			})
		}
	} else {
		ct := contracts.NormalizeContainerType(rawCT)
		if ct == "" {
			rsp.Code = outboundErrCodeInvalid
			rsp.Msg = fmt.Sprintf("invalid container %q", rawCT)
			return rsp, nil
		}
		var (
			errCode int32
			errMsg  string
		)
		err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
			om, ok := c.(container.OutboundManager)
			if !ok {
				errCode = outboundErrCodeInvalid
				errMsg = fmt.Sprintf("container %s does not support standalone outbounds", ct)
				return fmt.Errorf("%s", errMsg)
			}
			for _, spec := range om.ListOutbounds() {
				if spec.ContainerType == "" {
					spec.ContainerType = ct
				}
				out = append(out, outboundInfoFromSpec(spec))
			}
			return nil
		})
		if err != nil {
			if errCode != 0 {
				rsp.Code = errCode
				rsp.Msg = errMsg
			} else {
				rsp.Code = outboundErrCodeInvalid
				rsp.Msg = fmt.Sprintf("container %q not found or not enabled", rawCT)
			}
			return rsp, nil
		}
	}

	slices.SortFunc(out, func(a, b *proto.OutboundInfo) int {
		if c := cmp.Compare(a.GetContainer(), b.GetContainer()); c != 0 {
			return c
		}
		return cmp.Compare(a.GetTag(), b.GetTag())
	})
	rsp.Outbounds = out
	return rsp, nil
}

func (s *EndNodeServer) validateOutboundURIForContainer(c container.Container, ct contracts.ContainerType, rawURI string) (*chain.OutboundSpec, error) {
	if cc, ok := c.(container.ChainCapable); ok && !cc.SupportsChainOutbound() {
		return nil, fmt.Errorf("%w: container %s does not support chain outbounds", contracts.ErrOutboundNotSupported, ct)
	}
	parsed, err := chain.ParseAndValidate(rawURI, s.buildChainAddressPolicy())
	if err != nil {
		return nil, fmt.Errorf("invalid uri (%s): %s", chain.RedactURI(rawURI), rpcClient.SanitizeChainURIError(err.Error(), rawURI))
	}
	if cc, ok := c.(container.ChainCapable); ok {
		if err := cc.ValidateChainURI(rawURI); err != nil {
			return nil, fmt.Errorf("container %s rejected uri (%s): %s", ct, chain.RedactURI(rawURI), rpcClient.SanitizeChainURIError(err.Error(), rawURI))
		}
	}
	return parsed, nil
}

func classifyOutboundErr(err error, rawURI string) (int32, string) {
	msg := rpcClient.SanitizeChainURIError(err.Error(), rawURI)
	switch {
	case errors.Is(err, contracts.ErrOutboundExists):
		return outboundErrCodeConflict, msg
	case errors.Is(err, contracts.ErrOutboundNotFound):
		return outboundErrCodeNotFound, msg
	case errors.Is(err, contracts.ErrOutboundNotSupported):
		return outboundErrCodeInvalid, msg
	default:
		return outboundErrCodeInternal, msg
	}
}

func outboundInfoFromSpec(spec contracts.OutboundSpec) *proto.OutboundInfo {
	protocol, target := chain.SummarizeURI(spec.URI)
	return &proto.OutboundInfo{
		Tag:       spec.Tag,
		Container: string(spec.ContainerType),
		Protocol:  protocol,
		Target:    target,
		Remark:    spec.Remark,
		ChainRef:  contractsChainRefToProto(spec.ChainRef),
		ManagedBy: spec.ManagedBy,
		CreatedAt: spec.CreatedAt,
		UpdatedAt: spec.UpdatedAt,
	}
}

func contractsChainRefToProto(ref *contracts.ChainRef) *proto.ChainRef {
	if ref == nil || ref.IsEmpty() {
		return nil
	}
	return &proto.ChainRef{
		ExitNodeId:     ref.ExitNodeID,
		ExitNodeName:   ref.ExitNodeName,
		ExitContainer:  ref.ExitContainer,
		ExitInboundTag: ref.ExitInboundTag,
		RelayId:        ref.RelayID,
	}
}

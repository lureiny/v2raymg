package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/chainrelay"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	rpcClient "github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// ProvisionChainRelay allocates a cluster-internal forward relay targeting a
// local container inbound and returns the generated outbound URI.
// SECURITY: never log outbound_uri or auth_token.
func (s *EndNodeServer) ProvisionChainRelay(ctx context.Context, req *proto.ProvisionChainRelayReq) (*proto.ProvisionChainRelayRsp, error) {
	if s == nil || s.chainRelayMgr == nil {
		return &proto.ProvisionChainRelayRsp{
			Code: 1101,
			Msg:  "chain relay manager not initialized",
		}, nil
	}

	containerType := strings.TrimSpace(req.GetContainer())
	if contracts.NormalizeContainerType(containerType) == "" {
		return &proto.ProvisionChainRelayRsp{
			Code: 1101,
			Msg:  "container is required",
		}, nil
	}
	inboundTag := strings.TrimSpace(req.GetInboundTag())
	if inboundTag == "" {
		return &proto.ProvisionChainRelayRsp{
			Code: 1101,
			Msg:  "inbound_tag is required",
		}, nil
	}

	host := firstNonEmpty(
		strings.TrimSpace(req.GetHostOverride()),
		strings.TrimSpace(s.cfg.ProxyHost),
		strings.TrimSpace(s.Host),
	)
	if host == "" || host == "0.0.0.0" || host == "::" {
		return &proto.ProvisionChainRelayRsp{
			Code: 1101,
			Msg:  "relay host is empty or unspecified; configure proxy_host or pass host_override",
		}, nil
	}

	remark := strings.TrimSpace(req.GetRemark())
	if remark == "" {
		nodeName := strings.TrimSpace(s.Name)
		if nodeName != "" {
			remark = fmt.Sprintf("%s-%s", nodeName, inboundTag)
		} else {
			remark = inboundTag
		}
	}

	res, err := s.chainRelayMgr.Provision(chainrelay.ProvisionRequest{
		ContainerType:    containerType,
		InboundTag:       inboundTag,
		Host:             host,
		Remark:           remark,
		SourceNodeID:     strings.TrimSpace(req.GetSourceNodeId()),
		SourceNodeName:   strings.TrimSpace(req.GetSourceNodeName()),
		SourceInboundTag: strings.TrimSpace(req.GetSourceInboundTag()),
	})
	if err != nil {
		return &proto.ProvisionChainRelayRsp{
			Code: 1101,
			Msg:  err.Error(),
		}, nil
	}

	return &proto.ProvisionChainRelayRsp{
		Code:         0,
		RelayId:      res.RelayID,
		OutboundUri:  res.OutboundURI,
		BindPort:     res.BindPort,
		Protocol:     string(res.Protocol),
		ExitNodeId:   s.selfNodeID(),
		ExitNodeName: firstNonEmpty(strings.TrimSpace(s.Name), strings.TrimSpace(localNode.GetName())),
	}, nil
}

// RevokeChainRelay revokes a provisioned cluster-internal chain relay by relay_id.
// Idempotent when relay_id does not exist.
func (s *EndNodeServer) RevokeChainRelay(ctx context.Context, req *proto.RevokeChainRelayReq) (*proto.RevokeChainRelayRsp, error) {
	if s == nil || s.chainRelayMgr == nil {
		return &proto.RevokeChainRelayRsp{
			Code: 1101,
			Msg:  "chain relay manager not initialized",
		}, nil
	}

	relayID := strings.TrimSpace(req.GetRelayId())
	if relayID == "" {
		return &proto.RevokeChainRelayRsp{
			Code: 1101,
			Msg:  "relay_id is required",
		}, nil
	}

	if err := s.chainRelayMgr.Revoke(relayID); err != nil {
		log.Warn("revoke chain relay failed", "relay_id", relayID, "err", err)
		return &proto.RevokeChainRelayRsp{
			Code: 1101,
			Msg:  err.Error(),
		}, nil
	}
	return &proto.RevokeChainRelayRsp{Code: 0}, nil
}

func (s *EndNodeServer) selfNodeID() string {
	if id := strings.TrimSpace(localNode.GetNodeId()); id != "" {
		return id
	}
	if s != nil && s.clusterState != nil {
		for _, n := range s.clusterState.GetAllNode() {
			if n != nil && n.IsSelf() && strings.TrimSpace(n.GetNodeId()) != "" {
				return strings.TrimSpace(n.GetNodeId())
			}
		}
	}
	return ""
}

func (s *EndNodeServer) resolveExitClusterNode(exitNodeID, exitNodeName string) *cluster.Node {
	if s == nil || s.clusterState == nil {
		return nil
	}
	exitNodeID = strings.TrimSpace(exitNodeID)
	exitNodeName = strings.TrimSpace(exitNodeName)
	if exitNodeID != "" {
		if n := s.clusterState.Get(exitNodeID); n != nil {
			return n
		}
		for _, n := range s.clusterState.GetAllNode() {
			if n != nil && strings.TrimSpace(n.GetNodeId()) == exitNodeID {
				return n
			}
		}
		return nil
	}
	if exitNodeName == "" {
		return nil
	}
	for _, n := range s.clusterState.GetAllNode() {
		if n != nil && strings.TrimSpace(n.GetName()) == exitNodeName {
			return n
		}
	}
	return nil
}

func (s *EndNodeServer) cascadeRevokeChainRelay(chainRef *contracts.ChainRef) {
	if s == nil || chainRef == nil {
		return
	}
	relayID := strings.TrimSpace(chainRef.RelayID)
	if relayID == "" {
		return
	}

	exitNode := s.resolveExitClusterNode(chainRef.ExitNodeID, chainRef.ExitNodeName)
	isSelfExit := exitNode != nil && exitNode.IsSelf()
	if !isSelfExit && exitNode == nil {
		selfID := s.selfNodeID()
		if chainRef.ExitNodeID != "" && selfID != "" && chainRef.ExitNodeID == selfID {
			isSelfExit = true
		} else if chainRef.ExitNodeID == "" && chainRef.ExitNodeName != "" && s.Name != "" && chainRef.ExitNodeName == s.Name {
			isSelfExit = true
		}
	}

	if isSelfExit {
		if s.chainRelayMgr == nil {
			log.Warn("cascade revoke chain relay skipped: local chainRelayMgr is nil", "relay_id", relayID)
			return
		}
		if err := s.chainRelayMgr.Revoke(relayID); err != nil {
			log.Warn("cascade revoke local chain relay failed", "relay_id", relayID, "err", err)
		}
		return
	}

	if exitNode == nil {
		log.Warn("cascade revoke chain relay skipped: exit node not found in cluster directory",
			"relay_id", relayID,
			"exit_node_id", chainRef.ExitNodeID,
			"exit_node_name", chainRef.ExitNodeName,
		)
		return
	}
	if !exitNode.RegisteredRemote() {
		log.Warn("cascade revoke chain relay skipped: exit node offline or unregistered",
			"relay_id", relayID,
			"exit_node_id", chainRef.ExitNodeID,
			"exit_node_name", exitNode.GetName(),
		)
		return
	}

	c := rpcClient.NewEndNodeClient([]*cluster.Node{exitNode}, localNode)
	if c == nil {
		log.Warn("cascade revoke chain relay skipped: failed to create rpc client", "relay_id", relayID)
		return
	}
	var clusterToken string
	if s.clusterState != nil {
		clusterToken = s.clusterState.GetClusterToken()
	}

	cascadeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, failedList, rpcErr := c.ReqToMultiEndNodeServer(
		cascadeCtx,
		rpcClient.RevokeChainRelayReqType,
		&proto.RevokeChainRelayReq{RelayId: relayID},
		clusterToken,
	)
	if rpcErr != nil || len(failedList) > 0 {
		log.Warn("cascade revoke chain relay failed",
			"relay_id", relayID,
			"exit_node", exitNode.GetName(),
			"err", rpcErr,
			"failed", failedList,
		)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

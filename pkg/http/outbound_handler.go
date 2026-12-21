package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const (
	listOutboundsHelp  = `GET /api/outbounds?target=<node|all>&container=<""|all|xray|mihomo|singbox> 获取节点独立出站列表（已脱敏，不包含原始 URI）`
	addOutboundHelp    = `POST /api/outbounds 添加独立出站; body: {"target":"","container":"xray|mihomo|singbox","tag":"<tag>","uri":"<uri>","chain_target":{"node":"","node_id":"","container":"","inbound":"","host_override":""},"remark":""}`
	updateOutboundHelp = `PUT /api/outbounds/:tag 更新独立出站; body: {"target":"","container":"xray|mihomo|singbox","uri":"<uri>","chain_target":{"node":"","node_id":"","container":"","inbound":"","host_override":""},"remark":""}`
	deleteOutboundHelp = `DELETE /api/outbounds/:tag?target=<node>&container=<xray|mihomo|singbox> 删除独立出站（若仍被活跃入站引用则返回 409 Conflict）`
)

// OutboundSummary is the redacted representation of a standalone outbound.
// Raw URIs and credentials are never serialized.
type OutboundSummary struct {
	Tag       string              `json:"tag"`
	Container string              `json:"container"`
	Protocol  string              `json:"protocol"`
	Target    string              `json:"target"`
	Remark    string              `json:"remark"`
	ChainRef  *contracts.ChainRef `json:"chain_ref,omitempty"`
	ManagedBy string              `json:"managed_by,omitempty"`
	CreatedAt int64               `json:"created_at"`
	UpdatedAt int64               `json:"updated_at"`
}

// OutboundChainTargetSpec identifies a cluster-internal exit node inbound to
// bind as a standalone outbound (auto-provisioning an isolated chain relay).
type OutboundChainTargetSpec struct {
	Node         string `json:"node,omitempty" jsonschema:"Exit cluster node name or node_id ('all' is not allowed; required when node_id is empty)"`
	NodeID       string `json:"node_id,omitempty" jsonschema:"Optional exact exit cluster node_id to disambiguate duplicate node names"`
	Container    string `json:"container" jsonschema:"Exit container type: 'xray', 'mihomo', 'singbox', 'snell', or 'hysteria' (required)"`
	Inbound      string `json:"inbound" jsonschema:"Target direct inbound tag on the exit node (required)"`
	HostOverride string `json:"host_override,omitempty" jsonschema:"Optional advertised host override for the relay URI written onto the entry node (defaults to exit node's proxy_host)"`
}

// ListOutboundsReq is the request payload for GET /api/outbounds (MCP tool: list_outbounds).
type ListOutboundsReq struct {
	Target    string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target cluster node name or node_id, or 'all' to query all available cluster nodes (defaults to 'all')."`
	Container string `json:"container,omitempty" query:"container" jsonschema:"Optional container filter: '', 'all', 'xray', 'mihomo', or 'singbox'."`
}

// ListOutboundsResp is the response payload for GET /api/outbounds.
type ListOutboundsResp struct {
	Nodes  map[string][]OutboundSummary `json:"nodes"`
	Failed map[string]string            `json:"failed"`
}

// AddOutboundReq is the request payload for POST /api/outbounds (MCP tool: add_outbound).
type AddOutboundReq struct {
	Target      string                   `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted; 'all' is forbidden when chain_target is set)."`
	Container   string                   `json:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
	Tag         string                   `json:"tag" jsonschema:"Unique outbound tag within the container (required; ^[a-zA-Z0-9._-]{1,64}$, no '__' prefix, no reserved names)."`
	URI         string                   `json:"uri,omitempty" jsonschema:"Outbound proxy URI (mutually exclusive with chain_target; never returned in responses)."`
	ChainTarget *OutboundChainTargetSpec `json:"chain_target,omitempty" jsonschema:"Cluster-internal exit node inbound target (provisions an isolated relay; mutually exclusive with uri; forbidden with target='all')."`
	Remark      string                   `json:"remark,omitempty" jsonschema:"Optional human-readable remark."`
}

// UpdateOutboundReq is the request payload for PUT /api/outbounds/:tag (MCP tool: update_outbound).
type UpdateOutboundReq struct {
	Tag         string                   `json:"tag" path:"tag" jsonschema:"Outbound tag to update (required)."`
	Target      string                   `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted; 'all' is forbidden when chain_target is set)."`
	Container   string                   `json:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
	URI         string                   `json:"uri,omitempty" jsonschema:"Replacement outbound proxy URI (mutually exclusive with chain_target; never returned in responses)."`
	ChainTarget *OutboundChainTargetSpec `json:"chain_target,omitempty" jsonschema:"Replacement cluster-internal exit node inbound target (provisions a new relay and revokes the old relay after update; mutually exclusive with uri; forbidden with target='all')."`
	Remark      string                   `json:"remark,omitempty" jsonschema:"Optional human-readable remark."`
}

// DeleteOutboundReq is the request payload for DELETE /api/outbounds/:tag (MCP tool: delete_outbound).
type DeleteOutboundReq struct {
	Tag       string `json:"tag" path:"tag" jsonschema:"Outbound tag to delete (required)."`
	Target    string `json:"target,omitempty" query:"target" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container string `json:"container" query:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
}

func outboundSummaryFromProto(info *proto.OutboundInfo) OutboundSummary {
	if info == nil {
		return OutboundSummary{}
	}
	var chainRef *contracts.ChainRef
	if ref := info.GetChainRef(); ref != nil {
		cr := &contracts.ChainRef{
			ExitNodeID:     ref.GetExitNodeId(),
			ExitNodeName:   ref.GetExitNodeName(),
			ExitContainer:  ref.GetExitContainer(),
			ExitInboundTag: ref.GetExitInboundTag(),
			RelayID:        ref.GetRelayId(),
		}
		if !cr.IsEmpty() {
			chainRef = cr
		}
	}
	return OutboundSummary{
		Tag:       info.GetTag(),
		Container: info.GetContainer(),
		Protocol:  info.GetProtocol(),
		Target:    info.GetTarget(),
		Remark:    info.GetRemark(),
		ChainRef:  chainRef,
		ManagedBy: info.GetManagedBy(),
		CreatedAt: info.GetCreatedAt(),
		UpdatedAt: info.GetUpdatedAt(),
	}
}

func (s *HttpServer) outboundsListEndpoint() Endpoint[ListOutboundsReq, ListOutboundsResp] {
	return Endpoint[ListOutboundsReq, ListOutboundsResp]{
		Method:         http.MethodGet,
		Path:           "/outbounds",
		Scope:          ScopeAdmin,
		Help:           listOutboundsHelp,
		MCPName:        "list_outbounds",
		MCPDescription: "List standalone named outbounds across target cluster node(s) with optional container filter ('', 'all', 'xray', 'mihomo', or 'singbox'). Returns redacted protocol and target metadata only; raw URIs and credentials are never exposed.",
		ReadOnly:       true,
		Execute: func(ctx context.Context, caller Caller, req ListOutboundsReq) (ListOutboundsResp, error) {
			target := strings.TrimSpace(req.Target)
			if target == "" {
				target = "all"
			}
			rawCT := strings.TrimSpace(req.Container)
			containerFilter := ""
			if rawCT != "" && !strings.EqualFold(rawCT, "all") {
				ct := contracts.NormalizeContainerType(rawCT)
				if ct == "" || !ct.IsValid() {
					return ListOutboundsResp{}, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("invalid container %q", rawCT))
				}
				containerFilter = string(ct)
			}

			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return ListOutboundsResp{}, NewEndpointErr(http.StatusBadGateway, "no available node")
			}

			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return ListOutboundsResp{}, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}

			succList, failedList, rpcErr := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.ListOutboundsReqType,
				&proto.ListOutboundsReq{Container: containerFilter},
				s.GetClusterToken(),
			)
			if rpcErr != nil {
				return ListOutboundsResp{}, NewEndpointErr(http.StatusInternalServerError, client.SanitizeChainURIError(rpcErr.Error(), ""))
			}
			if failedList == nil {
				failedList = map[string]string{}
			}
			for k, v := range failedList {
				failedList[k] = client.SanitizeChainURIError(v, "")
			}

			result := make(map[string][]OutboundSummary, len(succList))
			for nodeName, v := range succList {
				rsp, ok := v.(*proto.ListOutboundsRsp)
				if !ok || rsp == nil {
					failedList[nodeName] = "unexpected response type"
					continue
				}
				items := make([]OutboundSummary, 0, len(rsp.GetOutbounds()))
				for _, info := range rsp.GetOutbounds() {
					items = append(items, outboundSummaryFromProto(info))
				}
				result[nodeName] = items
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=listOutbounds|Target=%s", joinFailedList(failedList), target)
			}
			if len(result) == 0 && len(failedList) > 0 {
				errMsg := joinFailedList(failedList)
				status := http.StatusInternalServerError
				if !strings.EqualFold(target, "all") && len(nodes) == 1 {
					status = classifyOutboundRPCError(errMsg)
				}
				return ListOutboundsResp{}, NewEndpointErr(status, errMsg)
			}

			return ListOutboundsResp{
				Nodes:  result,
				Failed: failedList,
			}, nil
		},
	}
}

func (s *HttpServer) outboundAddEndpoint() Endpoint[AddOutboundReq, map[string]any] {
	return Endpoint[AddOutboundReq, map[string]any]{
		Method:         http.MethodPost,
		Path:           "/outbounds",
		Scope:          ScopeAdmin,
		Help:           addOutboundHelp,
		MCPName:        "add_outbound",
		MCPDescription: "Add a standalone named outbound to a container ('xray', 'mihomo', or 'singbox') using either a raw proxy uri or a cluster-internal chain_target (mutually exclusive; target='all' is forbidden with chain_target). Returns redacted outbound metadata only.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req AddOutboundReq) (map[string]any, error) {
			return s.executeOutboundWrite(ctx, false, req.Target, req.Container, req.Tag, req.URI, req.ChainTarget, req.Remark)
		},
	}
}

func (s *HttpServer) outboundUpdateEndpoint() Endpoint[UpdateOutboundReq, map[string]any] {
	return Endpoint[UpdateOutboundReq, map[string]any]{
		Method:         http.MethodPut,
		Path:           "/outbounds/:tag",
		Scope:          ScopeAdmin,
		Help:           updateOutboundHelp,
		MCPName:        "update_outbound",
		MCPDescription: "Update an existing standalone named outbound in a container ('xray', 'mihomo', or 'singbox') using either a raw proxy uri or a cluster-internal chain_target (mutually exclusive; target='all' is forbidden with chain_target). When replacing a chain_target outbound, the new relay is provisioned before update and the old relay is cascade-revoked after update. Returns redacted outbound metadata only.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req UpdateOutboundReq) (map[string]any, error) {
			return s.executeOutboundWrite(ctx, true, req.Target, req.Container, req.Tag, req.URI, req.ChainTarget, req.Remark)
		},
	}
}

func (s *HttpServer) executeOutboundWrite(
	ctx context.Context,
	isUpdate bool,
	rawTarget string,
	rawContainer string,
	rawTag string,
	rawURI string,
	chainTarget *OutboundChainTargetSpec,
	rawRemark string,
) (map[string]any, error) {
	trimmedCT := strings.TrimSpace(rawContainer)
	if trimmedCT == "" {
		return nil, NewEndpointErr(http.StatusBadRequest, "container is required")
	}
	ct := contracts.NormalizeContainerType(trimmedCT)
	if ct == "" || !ct.IsValid() {
		return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("unsupported container: %s", rawContainer))
	}

	tag := strings.TrimSpace(rawTag)
	if err := contracts.ValidateOutboundTag(tag); err != nil {
		return nil, NewEndpointErr(http.StatusBadRequest, err.Error())
	}

	uri := strings.TrimSpace(rawURI)
	hasChainTarget := chainTarget != nil
	if uri != "" && hasChainTarget {
		return nil, NewEndpointErr(http.StatusBadRequest, "uri and chain_target are mutually exclusive")
	}
	if uri == "" && !hasChainTarget {
		return nil, NewEndpointErr(http.StatusBadRequest, "uri or chain_target is required")
	}

	target := resolveTarget(strings.TrimSpace(rawTarget), s.Name)
	if hasChainTarget && strings.EqualFold(target, "all") {
		return nil, NewEndpointErr(http.StatusBadRequest, "target='all' is not allowed when chain_target is set")
	}

	nodes := s.GetTargetNodes(target)
	if len(nodes) == 0 {
		return nil, NewEndpointErr(http.StatusBadGateway, "no available node")
	}
	if s.GetLocalNode() == nil {
		return nil, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
	}

	remark := strings.TrimSpace(rawRemark)
	reqType := client.AddOutboundReqType
	opName := "addOutbound"
	if isUpdate {
		reqType = client.UpdateOutboundReqType
		opName = "updateOutbound"
	}

	if hasChainTarget {
		if len(nodes) > 1 {
			return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("target %q matched multiple nodes; specify node_id instead", target))
		}
		return s.executeOutboundWithChainTarget(ctx, reqType, opName, nodes[0], ct, tag, chainTarget, remark)
	}

	isMulti := strings.EqualFold(target, "all") || len(nodes) > 1
	rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
	succList, failedList, rpcErr := rpcClient.ReqToMultiEndNodeServer(
		ctx,
		reqType,
		&proto.OutboundOpReq{
			Container: string(ct),
			Tag:       tag,
			Uri:       uri,
			Remark:    remark,
		},
		s.GetClusterToken(),
	)
	if rpcErr != nil {
		errMsg := client.SanitizeChainURIError(rpcErr.Error(), uri)
		log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", errMsg, opName, target, string(ct), tag)
		return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
	}
	if failedList == nil {
		failedList = map[string]string{}
	}
	for k, v := range failedList {
		failedList[k] = client.SanitizeChainURIError(v, uri)
	}

	if !isMulti {
		entryNode := nodes[0]
		if len(failedList) != 0 {
			errMsg := joinFailedList(failedList)
			log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", errMsg, opName, target, string(ct), tag)
			return nil, NewEndpointErr(classifyOutboundRPCError(errMsg), errMsg)
		}
		v, ok := succList[entryNode.GetName()]
		rsp, okCast := v.(*proto.OutboundOpRsp)
		if !ok || !okCast || rsp == nil {
			return nil, NewEndpointErr(http.StatusBadGateway, "unexpected outbound response type")
		}
		return map[string]any{
			"code":     0,
			"msg":      "ok",
			"outbound": outboundSummaryFromProto(rsp.GetOutbound()),
		}, nil
	}

	results := make(map[string]OutboundSummary, len(succList))
	for nodeName, v := range succList {
		rsp, ok := v.(*proto.OutboundOpRsp)
		if !ok || rsp == nil {
			failedList[nodeName] = "unexpected response type"
			continue
		}
		results[nodeName] = outboundSummaryFromProto(rsp.GetOutbound())
	}
	if len(failedList) != 0 {
		log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", joinFailedList(failedList), opName, target, string(ct), tag)
	}
	if len(results) == 0 && len(failedList) > 0 {
		return nil, NewEndpointErr(http.StatusInternalServerError, joinFailedList(failedList))
	}
	return map[string]any{
		"code":    0,
		"msg":     "ok",
		"results": results,
		"failed":  failedList,
	}, nil
}

func (s *HttpServer) resolveOutboundExitNode(entryNode *cluster.Node, spec *OutboundChainTargetSpec) (*cluster.Node, contracts.ContainerType, string, string, *EndpointError) {
	rawExitCT := strings.TrimSpace(spec.Container)
	if rawExitCT == "" {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, "chain_target.container is required")
	}
	exitCT := contracts.NormalizeContainerType(rawExitCT)
	if exitCT == "" || !exitCT.IsValid() {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("unsupported chain_target.container: %s", spec.Container))
	}
	exitInbound := strings.TrimSpace(spec.Inbound)
	if exitInbound == "" {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, "chain_target.inbound is required")
	}
	hostOverride := strings.TrimSpace(spec.HostOverride)

	exitNodeName := strings.TrimSpace(spec.Node)
	exitNodeID := strings.TrimSpace(spec.NodeID)
	if exitNodeName == "" && exitNodeID == "" {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, "chain_target.node or chain_target.node_id is required")
	}
	if exitNodeID == "" && strings.EqualFold(exitNodeName, "all") {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, "chain_target.node cannot be 'all'")
	}

	var exitNode *cluster.Node
	if exitNodeID != "" {
		matches := s.GetTargetNodes(exitNodeID)
		for _, n := range matches {
			if n != nil && n.GetNodeId() == exitNodeID {
				exitNode = n
				break
			}
		}
		if exitNode == nil {
			return nil, "", "", "", NewEndpointErr(http.StatusBadGateway, fmt.Sprintf("no available exit node with node_id %q", exitNodeID))
		}
		if exitNodeName != "" && exitNode.GetName() != exitNodeName && exitNode.GetNodeId() != exitNodeName {
			return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("chain_target.node %q does not match node_id %q", exitNodeName, exitNodeID))
		}
	} else {
		exitNodes := s.GetTargetNodes(exitNodeName)
		if len(exitNodes) == 0 {
			return nil, "", "", "", NewEndpointErr(http.StatusBadGateway, fmt.Sprintf("no available exit node %q", exitNodeName))
		}
		if len(exitNodes) > 1 {
			return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("chain_target.node %q matched multiple nodes; specify node_id instead", exitNodeName))
		}
		exitNode = exitNodes[0]
	}

	if isSameClusterNode(entryNode, exitNode) {
		return nil, "", "", "", NewEndpointErr(http.StatusBadRequest, "self-loop chain_target is not allowed")
	}
	if !exitNode.RegisteredRemote() {
		return nil, "", "", "", NewEndpointErr(http.StatusBadGateway, fmt.Sprintf("exit node %q is not available", exitNode.GetName()))
	}
	return exitNode, exitCT, exitInbound, hostOverride, nil
}

func (s *HttpServer) executeOutboundWithChainTarget(
	ctx context.Context,
	reqType client.ReqToEndNodeType,
	opName string,
	entryNode *cluster.Node,
	ct contracts.ContainerType,
	tag string,
	chainTarget *OutboundChainTargetSpec,
	remark string,
) (map[string]any, error) {
	exitNode, exitCT, exitInbound, hostOverride, epErr := s.resolveOutboundExitNode(entryNode, chainTarget)
	if epErr != nil {
		return nil, epErr
	}
	if !entryNode.RegisteredRemote() {
		return nil, NewEndpointErr(http.StatusBadGateway, fmt.Sprintf("entry node %q is not registered/available", entryNode.GetName()))
	}

	exitClient := client.NewEndNodeClient([]*cluster.Node{exitNode}, s.GetLocalNode())
	if exitClient == nil {
		return nil, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
	}

	// Step 1: Provision isolated chain relay on exitNode.
	provSucc, provFailed, provErr := exitClient.ReqToMultiEndNodeServer(
		ctx,
		client.ProvisionChainRelayReqType,
		&proto.ProvisionChainRelayReq{
			Container:        string(exitCT),
			InboundTag:       exitInbound,
			SourceNodeId:     entryNode.GetNodeId(),
			SourceNodeName:   entryNode.GetName(),
			SourceInboundTag: "outbound:" + tag,
			HostOverride:     hostOverride,
			Remark:           remark,
		},
		s.GetClusterToken(),
	)
	if provErr != nil {
		errMsg := client.SanitizeChainURIError(provErr.Error(), "")
		log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s|Outbound=%s", errMsg, exitNode.GetName(), tag)
		return nil, NewEndpointErr(classifyProvisionErrStatus(errMsg), errMsg)
	}
	if len(provFailed) != 0 {
		errMsg := client.SanitizeChainURIError(joinFailedList(provFailed), "")
		log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s|Outbound=%s", errMsg, exitNode.GetName(), tag)
		return nil, NewEndpointErr(classifyProvisionErrStatus(errMsg), errMsg)
	}
	provRsp, ok := provSucc[exitNode.GetName()].(*proto.ProvisionChainRelayRsp)
	if !ok || provRsp == nil || strings.TrimSpace(provRsp.GetRelayId()) == "" || strings.TrimSpace(provRsp.GetOutboundUri()) == "" {
		errMsg := "provision chain relay returned invalid response"
		log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s|Outbound=%s", errMsg, exitNode.GetName(), tag)
		return nil, NewEndpointErr(http.StatusBadGateway, errMsg)
	}

	// Step 2: Add or update standalone outbound on entryNode bound to the new relay.
	// On update, the entry RPC server cascade-revokes the old relay after releasing locks.
	chainRefProto := &proto.ChainRef{
		ExitNodeId:     firstNonEmptyHTTP(provRsp.GetExitNodeId(), exitNode.GetNodeId()),
		ExitNodeName:   firstNonEmptyHTTP(provRsp.GetExitNodeName(), exitNode.GetName()),
		ExitContainer:  string(exitCT),
		ExitInboundTag: exitInbound,
		RelayId:        provRsp.GetRelayId(),
	}
	entryClient := client.NewEndNodeClient([]*cluster.Node{entryNode}, s.GetLocalNode())
	opSucc, opFailed, opErr := entryClient.ReqToMultiEndNodeServer(
		ctx,
		reqType,
		&proto.OutboundOpReq{
			Container: string(ct),
			Tag:       tag,
			Uri:       provRsp.GetOutboundUri(),
			Remark:    remark,
			ChainRef:  chainRefProto,
		},
		s.GetClusterToken(),
	)

	// Step 3: Synchronously roll back the newly provisioned relay if entryNode failed.
	if opErr != nil || len(opFailed) != 0 || len(opSucc) == 0 {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, rbFailed, rbErr := exitClient.ReqToMultiEndNodeServer(
			rbCtx,
			client.RevokeChainRelayReqType,
			&proto.RevokeChainRelayReq{RelayId: provRsp.GetRelayId()},
			s.GetClusterToken(),
		)
		rbCancel()
		if rbErr != nil || len(rbFailed) > 0 {
			log.Warn("rollback chain relay failed after outbound mutation error",
				"op", opName,
				"relay_id", provRsp.GetRelayId(),
				"exit_node", exitNode.GetName(),
				"err", rbErr,
				"failed", rbFailed,
			)
		}

		var step2Err string
		switch {
		case opErr != nil:
			step2Err = client.SanitizeChainURIError(opErr.Error(), provRsp.GetOutboundUri())
		case len(opFailed) != 0:
			step2Err = client.SanitizeChainURIError(joinFailedList(opFailed), provRsp.GetOutboundUri())
		default:
			step2Err = fmt.Sprintf("node: %s > err: entry node failed without response", entryNode.GetName())
		}
		log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", step2Err, opName, entryNode.GetName(), string(ct), tag)
		return nil, NewEndpointErr(classifyOutboundRPCError(step2Err), step2Err)
	}

	rsp, ok := opSucc[entryNode.GetName()].(*proto.OutboundOpRsp)
	if !ok || rsp == nil {
		return nil, NewEndpointErr(http.StatusBadGateway, "unexpected outbound response type")
	}
	return map[string]any{
		"code":     0,
		"msg":      "ok",
		"outbound": outboundSummaryFromProto(rsp.GetOutbound()),
	}, nil
}

func (s *HttpServer) outboundDeleteEndpoint() Endpoint[DeleteOutboundReq, map[string]any] {
	return Endpoint[DeleteOutboundReq, map[string]any]{
		Method:         http.MethodDelete,
		Path:           "/outbounds/:tag",
		Scope:          ScopeAdmin,
		Help:           deleteOutboundHelp,
		OptionalBody:   true,
		MCPName:        "delete_outbound",
		MCPDescription: "Delete a named outbound from a container ('xray', 'mihomo', or 'singbox') on target cluster node(s). Returns 409 conflict if the outbound is still referenced by active inbound(s); otherwise deletes the outbound and cascade-revokes any attached cluster-internal chain relay on the exit node.",
		ReadOnly:       false,
		Destructive:    true,
		Execute: func(ctx context.Context, caller Caller, req DeleteOutboundReq) (map[string]any, error) {
			trimmedCT := strings.TrimSpace(req.Container)
			if trimmedCT == "" {
				return nil, NewEndpointErr(http.StatusBadRequest, "container is required")
			}
			ct := contracts.NormalizeContainerType(trimmedCT)
			if ct == "" || !ct.IsValid() {
				return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("unsupported container: %s", req.Container))
			}

			tag := strings.TrimSpace(req.Tag)
			if err := contracts.ValidateOutboundTag(tag); err != nil {
				return nil, NewEndpointErr(http.StatusBadRequest, err.Error())
			}

			target := resolveTarget(strings.TrimSpace(req.Target), s.Name)
			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(http.StatusBadGateway, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}

			isMulti := strings.EqualFold(target, "all") || len(nodes) > 1
			succList, failedList, rpcErr := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.DeleteOutboundReqType,
				&proto.DeleteOutboundReq{
					Container: string(ct),
					Tag:       tag,
				},
				s.GetClusterToken(),
			)
			if rpcErr != nil {
				errMsg := client.SanitizeChainURIError(rpcErr.Error(), "")
				log.Errorf("Err=%s|OpType=deleteOutbound|Target=%s|Container=%s|Tag=%s", errMsg, target, string(ct), tag)
				return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
			}
			if failedList == nil {
				failedList = map[string]string{}
			}
			for k, v := range failedList {
				failedList[k] = client.SanitizeChainURIError(v, "")
			}

			if !isMulti {
				if len(failedList) != 0 {
					errMsg := joinFailedList(failedList)
					log.Errorf("Err=%s|OpType=deleteOutbound|Target=%s|Container=%s|Tag=%s", errMsg, target, string(ct), tag)
					return nil, NewEndpointErr(classifyOutboundRPCError(errMsg), errMsg)
				}
				return map[string]any{"code": 0, "msg": "ok"}, nil
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=deleteOutbound|Target=%s|Container=%s|Tag=%s", joinFailedList(failedList), target, string(ct), tag)
			}
			if len(succList) == 0 && len(failedList) > 0 {
				return nil, NewEndpointErr(http.StatusInternalServerError, joinFailedList(failedList))
			}
			return map[string]any{
				"code":   0,
				"msg":    "ok",
				"failed": failedList,
			}, nil
		},
	}
}

func classifyOutboundRPCError(errMsg string) int {
	switch {
	case strings.Contains(errMsg, "[code=601]"):
		return http.StatusBadRequest
	case strings.Contains(errMsg, "[code=602]"):
		return http.StatusConflict
	case strings.Contains(errMsg, "[code=604]"):
		return http.StatusNotFound
	case strings.Contains(errMsg, "[code=600]"):
		return http.StatusInternalServerError
	}
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "already exists"),
		strings.Contains(lower, "still referenced by"):
		return http.StatusConflict
	case strings.Contains(lower, "not found"):
		return http.StatusNotFound
	case strings.Contains(lower, "not supported"),
		strings.Contains(lower, "invalid"),
		strings.Contains(lower, "is required"),
		strings.Contains(lower, "reserved"),
		strings.Contains(lower, "loopback"),
		strings.Contains(lower, "not allowed"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

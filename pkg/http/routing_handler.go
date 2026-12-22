package http

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const (
	listRoutingRulesHelp    = `GET /api/routing/rules?target=<node|all>&container=<""|all|xray|mihomo|singbox> 获取节点服务端路由规则列表`
	addRoutingRuleHelp      = `POST /api/routing/rules 添加服务端路由规则; body: {"target":"","container":"xray|mihomo|singbox","tag":"<tag>","priority":100,"enabled":true,"outbound_tag":"direct|block|<tag>","inbounds":[],"domain":[],"domain_suffix":[],"domain_keyword":[],"ip_cidr":[],"ports":[],"network":"","remote_url":"","remark":""}`
	updateRoutingRuleHelp   = `PUT /api/routing/rules/:tag 更新服务端路由规则; body: {"target":"","container":"xray|mihomo|singbox","priority":100,"enabled":true,"outbound_tag":"direct|block|<tag>","inbounds":[],"domain":[],"domain_suffix":[],"domain_keyword":[],"ip_cidr":[],"ports":[],"network":"","remote_url":"","remark":""}`
	deleteRoutingRuleHelp   = `DELETE /api/routing/rules/:tag?target=<node>&container=<xray|mihomo|singbox> 删除服务端路由规则`
	refreshRoutingRulesHelp = `POST /api/routing/rules/refresh 手动刷新远程路由规则列表; body: {"target":"","container":"","tag":""}`
)

// RoutingRuleSummary is the API representation of a server-side routing rule.
// RemoteURL is a source URL (not a proxy secret URI).
type RoutingRuleSummary struct {
	Tag              string   `json:"tag"`
	Container        string   `json:"container"`
	Priority         int32    `json:"priority"`
	Enabled          bool     `json:"enabled"`
	OutboundTag      string   `json:"outbound_tag"`
	Inbounds         []string `json:"inbounds,omitempty"`
	Domain           []string `json:"domain,omitempty"`
	DomainSuffix     []string `json:"domain_suffix,omitempty"`
	DomainKeyword    []string `json:"domain_keyword,omitempty"`
	IPCIDR           []string `json:"ip_cidr,omitempty"`
	Ports            []string `json:"ports,omitempty"`
	Network          string   `json:"network,omitempty"`
	RemoteURL        string   `json:"remote_url,omitempty"`
	Remark           string   `json:"remark,omitempty"`
	RemoteHash       string   `json:"remote_hash,omitempty"`
	RemoteUpdatedAt  int64    `json:"remote_updated_at,omitempty"`
	RemoteEntryCount int32    `json:"remote_entry_count,omitempty"`
	RemoteLastError  string   `json:"remote_last_error,omitempty"`
	CreatedAt        int64    `json:"created_at"`
	UpdatedAt        int64    `json:"updated_at"`
}

// ListRoutingRulesReq is the request payload for GET /api/routing/rules (MCP tool: list_routing_rules).
type ListRoutingRulesReq struct {
	Target    string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target cluster node name or node_id, or 'all' to query all available cluster nodes (defaults to 'all')."`
	Container string `json:"container,omitempty" query:"container" jsonschema:"Optional container filter: '', 'all', 'xray', 'mihomo', or 'singbox'."`
}

// ListRoutingRulesResp is the response payload for GET /api/routing/rules.
type ListRoutingRulesResp struct {
	Nodes  map[string][]RoutingRuleSummary `json:"nodes"`
	Failed map[string]string               `json:"failed"`
}

// AddRoutingRuleReq is the request payload for POST /api/routing/rules (MCP tool: add_routing_rule).
type AddRoutingRuleReq struct {
	Target        string   `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container     string   `json:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
	Tag           string   `json:"tag" jsonschema:"Unique routing rule tag within the container (required; ^[a-zA-Z0-9._-]{1,64}$, no '__' prefix)."`
	Priority      *int32   `json:"priority,omitempty" jsonschema:"Rule evaluation priority (lower runs first; defaults to 100 when omitted; explicit 0 is preserved)."`
	Enabled       *bool    `json:"enabled,omitempty" jsonschema:"Whether the rule is active (defaults to true when omitted; explicit false is preserved)."`
	OutboundTag   string   `json:"outbound_tag" jsonschema:"Routing target: 'direct', 'block', or an existing named outbound tag in the container (required)."`
	Inbounds      []string `json:"inbounds,omitempty" jsonschema:"Optional list of direct inbound tags this rule applies to (chain inbounds are rejected)."`
	Domain        []string `json:"domain,omitempty" jsonschema:"Exact domain matchers."`
	DomainSuffix  []string `json:"domain_suffix,omitempty" jsonschema:"Domain suffix matchers."`
	DomainKeyword []string `json:"domain_keyword,omitempty" jsonschema:"Domain keyword matchers."`
	IPCIDR        []string `json:"ip_cidr,omitempty" jsonschema:"Destination IP or CIDR matchers."`
	Ports         []string `json:"ports,omitempty" jsonschema:"Destination port or range matchers (e.g. '443', '8000-8080')."`
	Network       string   `json:"network,omitempty" jsonschema:"Optional network filter: '', 'tcp', or 'udp'."`
	RemoteURL     string   `json:"remote_url,omitempty" jsonschema:"Optional http/https URL to a plain-text or Clash/YAML rule list (fetched with SSRF protection and cached locally)."`
	Remark        string   `json:"remark,omitempty" jsonschema:"Optional human-readable remark."`
}

// UpdateRoutingRuleReq is the request payload for PUT /api/routing/rules/:tag (MCP tool: update_routing_rule).
type UpdateRoutingRuleReq struct {
	Tag           string   `json:"tag" path:"tag" jsonschema:"Routing rule tag to update (required)."`
	Target        string   `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container     string   `json:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
	Priority      *int32   `json:"priority,omitempty" jsonschema:"Rule evaluation priority (lower runs first; defaults to 100 when omitted; explicit 0 is preserved)."`
	Enabled       *bool    `json:"enabled,omitempty" jsonschema:"Whether the rule is active (defaults to true when omitted; explicit false is preserved)."`
	OutboundTag   string   `json:"outbound_tag" jsonschema:"Routing target: 'direct', 'block', or an existing named outbound tag in the container (required)."`
	Inbounds      []string `json:"inbounds,omitempty" jsonschema:"Optional list of direct inbound tags this rule applies to (chain inbounds are rejected)."`
	Domain        []string `json:"domain,omitempty" jsonschema:"Exact domain matchers."`
	DomainSuffix  []string `json:"domain_suffix,omitempty" jsonschema:"Domain suffix matchers."`
	DomainKeyword []string `json:"domain_keyword,omitempty" jsonschema:"Domain keyword matchers."`
	IPCIDR        []string `json:"ip_cidr,omitempty" jsonschema:"Destination IP or CIDR matchers."`
	Ports         []string `json:"ports,omitempty" jsonschema:"Destination port or range matchers (e.g. '443', '8000-8080')."`
	Network       string   `json:"network,omitempty" jsonschema:"Optional network filter: '', 'tcp', or 'udp'."`
	RemoteURL     string   `json:"remote_url,omitempty" jsonschema:"Optional http/https URL to a plain-text or Clash/YAML rule list (fetched with SSRF protection and cached locally)."`
	Remark        string   `json:"remark,omitempty" jsonschema:"Optional human-readable remark."`
}

// DeleteRoutingRuleReq is the request payload for DELETE /api/routing/rules/:tag (MCP tool: delete_routing_rule).
type DeleteRoutingRuleReq struct {
	Tag       string `json:"tag" path:"tag" jsonschema:"Routing rule tag to delete (required)."`
	Target    string `json:"target,omitempty" query:"target" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container string `json:"container" query:"container" jsonschema:"Target container type: 'xray', 'mihomo', or 'singbox' (required)."`
}

// RefreshRoutingRulesReq is the request payload for POST /api/routing/rules/refresh (MCP tool: refresh_routing_rules).
type RefreshRoutingRulesReq struct {
	Target    string `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container string `json:"container,omitempty" jsonschema:"Optional container filter: '', 'all', 'xray', 'mihomo', or 'singbox'."`
	Tag       string `json:"tag,omitempty" jsonschema:"Optional single routing rule tag to refresh."`
}

func routingRuleSummaryFromProto(info *proto.RoutingRuleInfo) RoutingRuleSummary {
	if info == nil {
		return RoutingRuleSummary{}
	}
	return RoutingRuleSummary{
		Tag:              info.GetTag(),
		Container:        info.GetContainer(),
		Priority:         info.GetPriority(),
		Enabled:          info.GetEnabled(),
		OutboundTag:      info.GetOutboundTag(),
		Inbounds:         slices.Clone(info.GetInbounds()),
		Domain:           slices.Clone(info.GetDomain()),
		DomainSuffix:     slices.Clone(info.GetDomainSuffix()),
		DomainKeyword:    slices.Clone(info.GetDomainKeyword()),
		IPCIDR:           slices.Clone(info.GetIpCidr()),
		Ports:            slices.Clone(info.GetPorts()),
		Network:          info.GetNetwork(),
		RemoteURL:        info.GetRemoteUrl(),
		Remark:           info.GetRemark(),
		RemoteHash:       info.GetRemoteHash(),
		RemoteUpdatedAt:  info.GetRemoteUpdatedAt(),
		RemoteEntryCount: info.GetRemoteEntryCount(),
		RemoteLastError:  client.SanitizeChainURIError(info.GetRemoteLastError(), ""),
		CreatedAt:        info.GetCreatedAt(),
		UpdatedAt:        info.GetUpdatedAt(),
	}
}

func (s *HttpServer) routingRulesListEndpoint() Endpoint[ListRoutingRulesReq, ListRoutingRulesResp] {
	return Endpoint[ListRoutingRulesReq, ListRoutingRulesResp]{
		Method:         http.MethodGet,
		Path:           "/routing/rules",
		Scope:          ScopeAdmin,
		Help:           listRoutingRulesHelp,
		MCPName:        "list_routing_rules",
		MCPDescription: "List server-side routing rules across target cluster node(s) with optional container filter ('', 'all', 'xray', 'mihomo', or 'singbox'). Returns rule definitions plus runtime remote rule list status.",
		ReadOnly:       true,
		Execute: func(ctx context.Context, caller Caller, req ListRoutingRulesReq) (ListRoutingRulesResp, error) {
			target := strings.TrimSpace(req.Target)
			if target == "" {
				target = "all"
			}
			rawCT := strings.TrimSpace(req.Container)
			containerFilter := ""
			if rawCT != "" && !strings.EqualFold(rawCT, "all") {
				ct := contracts.NormalizeContainerType(rawCT)
				if ct == "" || !ct.IsValid() {
					return ListRoutingRulesResp{}, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("invalid container %q", rawCT))
				}
				containerFilter = string(ct)
			}

			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return ListRoutingRulesResp{}, NewEndpointErr(http.StatusBadGateway, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return ListRoutingRulesResp{}, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}

			succList, failedList, rpcErr := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.ListRoutingRulesReqType,
				&proto.ListRoutingRulesReq{Container: containerFilter},
				s.GetClusterToken(),
			)
			if rpcErr != nil {
				return ListRoutingRulesResp{}, NewEndpointErr(http.StatusInternalServerError, client.SanitizeChainURIError(rpcErr.Error(), ""))
			}
			if failedList == nil {
				failedList = map[string]string{}
			}
			for k, v := range failedList {
				failedList[k] = client.SanitizeChainURIError(v, "")
			}

			result := make(map[string][]RoutingRuleSummary, len(succList))
			for nodeName, v := range succList {
				rsp, ok := v.(*proto.ListRoutingRulesRsp)
				if !ok || rsp == nil {
					failedList[nodeName] = "unexpected response type"
					continue
				}
				items := make([]RoutingRuleSummary, 0, len(rsp.GetRules()))
				for _, info := range rsp.GetRules() {
					items = append(items, routingRuleSummaryFromProto(info))
				}
				result[nodeName] = items
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=listRoutingRules|Target=%s", joinFailedList(failedList), target)
			}
			if len(result) == 0 && len(failedList) > 0 {
				errMsg := joinFailedList(failedList)
				status := http.StatusInternalServerError
				if !strings.EqualFold(target, "all") && len(nodes) == 1 {
					status = classifyOutboundRPCError(errMsg)
				}
				return ListRoutingRulesResp{}, NewEndpointErr(status, errMsg)
			}

			return ListRoutingRulesResp{
				Nodes:  result,
				Failed: failedList,
			}, nil
		},
	}
}

func (s *HttpServer) routingRuleAddEndpoint() Endpoint[AddRoutingRuleReq, map[string]any] {
	return Endpoint[AddRoutingRuleReq, map[string]any]{
		Method:         http.MethodPost,
		Path:           "/routing/rules",
		Scope:          ScopeAdmin,
		Help:           addRoutingRuleHelp,
		MCPName:        "add_routing_rule",
		MCPDescription: "Add a server-side routing rule to a container ('xray', 'mihomo', or 'singbox'). 'enabled' defaults to true and 'priority' defaults to 100 when omitted; explicit false and 0 are preserved.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req AddRoutingRuleReq) (map[string]any, error) {
			return s.executeRoutingRuleWrite(ctx, false, routingRuleWriteInput{
				Target:        req.Target,
				Container:     req.Container,
				Tag:           req.Tag,
				Priority:      req.Priority,
				Enabled:       req.Enabled,
				OutboundTag:   req.OutboundTag,
				Inbounds:      req.Inbounds,
				Domain:        req.Domain,
				DomainSuffix:  req.DomainSuffix,
				DomainKeyword: req.DomainKeyword,
				IPCIDR:        req.IPCIDR,
				Ports:         req.Ports,
				Network:       req.Network,
				RemoteURL:     req.RemoteURL,
				Remark:        req.Remark,
			})
		},
	}
}

func (s *HttpServer) routingRuleUpdateEndpoint() Endpoint[UpdateRoutingRuleReq, map[string]any] {
	return Endpoint[UpdateRoutingRuleReq, map[string]any]{
		Method:         http.MethodPut,
		Path:           "/routing/rules/:tag",
		Scope:          ScopeAdmin,
		Help:           updateRoutingRuleHelp,
		MCPName:        "update_routing_rule",
		MCPDescription: "Update an existing server-side routing rule in a container ('xray', 'mihomo', or 'singbox'). 'enabled' defaults to true and 'priority' defaults to 100 when omitted; explicit false and 0 are preserved.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req UpdateRoutingRuleReq) (map[string]any, error) {
			return s.executeRoutingRuleWrite(ctx, true, routingRuleWriteInput{
				Target:        req.Target,
				Container:     req.Container,
				Tag:           req.Tag,
				Priority:      req.Priority,
				Enabled:       req.Enabled,
				OutboundTag:   req.OutboundTag,
				Inbounds:      req.Inbounds,
				Domain:        req.Domain,
				DomainSuffix:  req.DomainSuffix,
				DomainKeyword: req.DomainKeyword,
				IPCIDR:        req.IPCIDR,
				Ports:         req.Ports,
				Network:       req.Network,
				RemoteURL:     req.RemoteURL,
				Remark:        req.Remark,
			})
		},
	}
}

type routingRuleWriteInput struct {
	Target        string
	Container     string
	Tag           string
	Priority      *int32
	Enabled       *bool
	OutboundTag   string
	Inbounds      []string
	Domain        []string
	DomainSuffix  []string
	DomainKeyword []string
	IPCIDR        []string
	Ports         []string
	Network       string
	RemoteURL     string
	Remark        string
}

func (s *HttpServer) executeRoutingRuleWrite(ctx context.Context, isUpdate bool, in routingRuleWriteInput) (map[string]any, error) {
	trimmedCT := strings.TrimSpace(in.Container)
	if trimmedCT == "" {
		return nil, NewEndpointErr(http.StatusBadRequest, "container is required")
	}
	ct := contracts.NormalizeContainerType(trimmedCT)
	if ct == "" || !ct.IsValid() {
		return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("unsupported container: %s", in.Container))
	}

	priority := int32(100)
	if in.Priority != nil {
		priority = *in.Priority
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	spec, err := contracts.ValidateAndNormalizeRoutingRule(contracts.RoutingRuleSpec{
		Tag:           in.Tag,
		ContainerType: ct,
		Priority:      priority,
		Enabled:       enabled,
		OutboundTag:   in.OutboundTag,
		Inbounds:      in.Inbounds,
		Domain:        in.Domain,
		DomainSuffix:  in.DomainSuffix,
		DomainKeyword: in.DomainKeyword,
		IPCIDR:        in.IPCIDR,
		Ports:         in.Ports,
		Network:       in.Network,
		RemoteURL:     in.RemoteURL,
		Remark:        in.Remark,
	})
	if err != nil {
		return nil, NewEndpointErr(http.StatusBadRequest, err.Error())
	}

	target := resolveTarget(strings.TrimSpace(in.Target), s.Name)
	nodes := s.GetTargetNodes(target)
	if len(nodes) == 0 {
		return nil, NewEndpointErr(http.StatusBadGateway, "no available node")
	}
	rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
	if rpcClient == nil {
		return nil, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
	}

	reqType := client.AddRoutingRuleReqType
	opName := "addRoutingRule"
	if isUpdate {
		reqType = client.UpdateRoutingRuleReqType
		opName = "updateRoutingRule"
	}

	isMulti := strings.EqualFold(target, "all") || len(nodes) > 1
	succList, failedList, rpcErr := rpcClient.ReqToMultiEndNodeServer(
		ctx,
		reqType,
		&proto.RoutingRuleOpReq{
			Container:     string(ct),
			Tag:           spec.Tag,
			Priority:      spec.Priority,
			Enabled:       spec.Enabled,
			OutboundTag:   spec.OutboundTag,
			Inbounds:      spec.Inbounds,
			Domain:        spec.Domain,
			DomainSuffix:  spec.DomainSuffix,
			DomainKeyword: spec.DomainKeyword,
			IpCidr:        spec.IPCIDR,
			Ports:         spec.Ports,
			Network:       spec.Network,
			RemoteUrl:     spec.RemoteURL,
			Remark:        spec.Remark,
		},
		s.GetClusterToken(),
	)
	if rpcErr != nil {
		errMsg := client.SanitizeChainURIError(rpcErr.Error(), "")
		log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", errMsg, opName, target, string(ct), spec.Tag)
		return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
	}
	if failedList == nil {
		failedList = map[string]string{}
	}
	for k, v := range failedList {
		failedList[k] = client.SanitizeChainURIError(v, "")
	}

	if !isMulti {
		entryNode := nodes[0]
		if len(failedList) != 0 {
			errMsg := joinFailedList(failedList)
			log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", errMsg, opName, target, string(ct), spec.Tag)
			return nil, NewEndpointErr(classifyOutboundRPCError(errMsg), errMsg)
		}
		v, ok := succList[entryNode.GetName()]
		rsp, okCast := v.(*proto.RoutingRuleOpRsp)
		if !ok || !okCast || rsp == nil {
			return nil, NewEndpointErr(http.StatusBadGateway, "unexpected routing rule response type")
		}
		return map[string]any{
			"code": 0,
			"msg":  "ok",
			"rule": routingRuleSummaryFromProto(rsp.GetRule()),
		}, nil
	}

	results := make(map[string]RoutingRuleSummary, len(succList))
	for nodeName, v := range succList {
		rsp, ok := v.(*proto.RoutingRuleOpRsp)
		if !ok || rsp == nil {
			failedList[nodeName] = "unexpected response type"
			continue
		}
		results[nodeName] = routingRuleSummaryFromProto(rsp.GetRule())
	}
	if len(failedList) != 0 {
		log.Errorf("Err=%s|OpType=%s|Target=%s|Container=%s|Tag=%s", joinFailedList(failedList), opName, target, string(ct), spec.Tag)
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

func (s *HttpServer) routingRuleDeleteEndpoint() Endpoint[DeleteRoutingRuleReq, map[string]any] {
	return Endpoint[DeleteRoutingRuleReq, map[string]any]{
		Method:         http.MethodDelete,
		Path:           "/routing/rules/:tag",
		Scope:          ScopeAdmin,
		Help:           deleteRoutingRuleHelp,
		OptionalBody:   true,
		MCPName:        "delete_routing_rule",
		MCPDescription: "Delete a server-side routing rule from a container ('xray', 'mihomo', or 'singbox') on target cluster node(s).",
		ReadOnly:       false,
		Destructive:    true,
		Execute: func(ctx context.Context, caller Caller, req DeleteRoutingRuleReq) (map[string]any, error) {
			trimmedCT := strings.TrimSpace(req.Container)
			if trimmedCT == "" {
				return nil, NewEndpointErr(http.StatusBadRequest, "container is required")
			}
			ct := contracts.NormalizeContainerType(trimmedCT)
			if ct == "" || !ct.IsValid() {
				return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("unsupported container: %s", req.Container))
			}

			tag := strings.TrimSpace(req.Tag)
			if err := contracts.ValidateRoutingRuleTag(tag); err != nil {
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
				client.DeleteRoutingRuleReqType,
				&proto.DeleteRoutingRuleReq{
					Container: string(ct),
					Tag:       tag,
				},
				s.GetClusterToken(),
			)
			if rpcErr != nil {
				errMsg := client.SanitizeChainURIError(rpcErr.Error(), "")
				log.Errorf("Err=%s|OpType=deleteRoutingRule|Target=%s|Container=%s|Tag=%s", errMsg, target, string(ct), tag)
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
					log.Errorf("Err=%s|OpType=deleteRoutingRule|Target=%s|Container=%s|Tag=%s", errMsg, target, string(ct), tag)
					return nil, NewEndpointErr(classifyOutboundRPCError(errMsg), errMsg)
				}
				return map[string]any{"code": 0, "msg": "ok"}, nil
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=deleteRoutingRule|Target=%s|Container=%s|Tag=%s", joinFailedList(failedList), target, string(ct), tag)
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

func (s *HttpServer) routingRulesRefreshEndpoint() Endpoint[RefreshRoutingRulesReq, map[string]any] {
	return Endpoint[RefreshRoutingRulesReq, map[string]any]{
		Method:         http.MethodPost,
		Path:           "/routing/rules/refresh",
		Scope:          ScopeAdmin,
		Help:           refreshRoutingRulesHelp,
		OptionalBody:   true,
		MCPName:        "refresh_routing_rules",
		MCPDescription: "Manually refresh remote routing rule lists on target cluster node(s), optionally scoped to a single container and/or rule tag.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req RefreshRoutingRulesReq) (map[string]any, error) {
			rawCT := strings.TrimSpace(req.Container)
			containerFilter := ""
			if rawCT != "" && !strings.EqualFold(rawCT, "all") {
				ct := contracts.NormalizeContainerType(rawCT)
				if ct == "" || !ct.IsValid() {
					return nil, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("invalid container %q", rawCT))
				}
				containerFilter = string(ct)
			}

			tag := strings.TrimSpace(req.Tag)
			if tag != "" {
				if err := contracts.ValidateRoutingRuleTag(tag); err != nil {
					return nil, NewEndpointErr(http.StatusBadRequest, err.Error())
				}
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
				client.RefreshRoutingRulesReqType,
				&proto.RefreshRoutingRulesReq{
					Container: containerFilter,
					Tag:       tag,
				},
				s.GetClusterToken(),
			)
			if rpcErr != nil {
				errMsg := client.SanitizeChainURIError(rpcErr.Error(), "")
				log.Errorf("Err=%s|OpType=refreshRoutingRules|Target=%s|Container=%s|Tag=%s", errMsg, target, containerFilter, tag)
				return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
			}
			if failedList == nil {
				failedList = map[string]string{}
			}
			for k, v := range failedList {
				failedList[k] = client.SanitizeChainURIError(v, "")
			}

			if !isMulti {
				entryNode := nodes[0]
				if len(failedList) != 0 {
					errMsg := joinFailedList(failedList)
					log.Errorf("Err=%s|OpType=refreshRoutingRules|Target=%s|Container=%s|Tag=%s", errMsg, target, containerFilter, tag)
					return nil, NewEndpointErr(classifyOutboundRPCError(errMsg), errMsg)
				}
				v, ok := succList[entryNode.GetName()]
				rsp, okCast := v.(*proto.RefreshRoutingRulesRsp)
				if !ok || !okCast || rsp == nil {
					return nil, NewEndpointErr(http.StatusBadGateway, "unexpected refresh routing rules response type")
				}
				return map[string]any{
					"code":    0,
					"msg":     "ok",
					"changed": rsp.GetChanged(),
				}, nil
			}

			results := make(map[string]bool, len(succList))
			for nodeName, v := range succList {
				rsp, ok := v.(*proto.RefreshRoutingRulesRsp)
				if !ok || rsp == nil {
					failedList[nodeName] = "unexpected response type"
					continue
				}
				results[nodeName] = rsp.GetChanged()
			}
			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=refreshRoutingRules|Target=%s|Container=%s|Tag=%s", joinFailedList(failedList), target, containerFilter, tag)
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
		},
	}
}

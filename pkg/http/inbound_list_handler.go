package http

import (
	"context"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const inboundListHelp = `GET /api/inbounds
	列出目标节点的所有 inbound（跨 xray/mihomo/singbox/snell/hysteria container）
	query: target — 目标节点名、node_id 或 "all"（默认 "all"）
	返回: {"node1": [{"container":"xray","name":"tag1","inbound_type":"direct|chain","groups":[...],"remark":"...","outbound_tag":"...","chain_protocol":"...","chain_target":"...","chain_ref":{...}}], ...}`

// InboundListReq is the request payload for GET /api/inbounds and MCP tool list_inbounds.
type InboundListReq struct {
	Target string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target node name, node_id, or 'all' to query every cluster node (defaults to 'all')"`
}

func (s *HttpServer) inboundListEndpoint() Endpoint[InboundListReq, any] {
	return Endpoint[InboundListReq, any]{
		Method:         "GET",
		Path:           "/inbounds",
		Scope:          ScopeAdmin,
		Help:           inboundListHelp,
		MCPName:        "list_inbounds",
		MCPDescription: "List all proxy inbounds across all containers (xray, snell, hysteria, mihomo, singbox) on the target cluster node(s), including outbound_tag bindings and chain_ref topology metadata when present (enriched from the bound outbound). Target defaults to 'all' (every cluster node) or accepts a specific node name or node_id.",
		ReadOnly:       true,
		Execute: func(ctx context.Context, caller Caller, req InboundListReq) (any, error) {
			target := req.Target
			if target == "" {
				target = "all"
			}
			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(500, "local node not initialized")
			}
			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.ListInboundReqType,
				&proto.ListInboundReq{},
				s.GetClusterToken(),
			)
			if len(succList) > 0 {
				return succList, nil
			}
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("Err=%s|OpType=listInbound|Target=%s", errMsg, target)
				return nil, NewEndpointErr(500, errMsg)
			}
			return []interface{}{}, nil
		},
	}
}

// InboundListHandler GET /inbounds — 列出所有 inbound（跨所有 container）
type InboundListHandler struct{ HttpHandlerImp }

func (handler *InboundListHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundListEndpoint())(c)
}

func (handler *InboundListHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundListHandler) getRelativePath() string { return "/inbounds" }

func (handler *InboundListHandler) help() string {
	return inboundListHelp
}

const inboundDeleteByNameHelp = `DELETE /api/inbounds
	按 container 类型 + name 删除 inbound
	body: {"target": "", "container": "xray|snell|hysteria|mihomo|singbox", "name": "<inbound tag>", "force": false, "delete_outbound": false}
	force: 出口入站被活跃上游 chain inbound/outbound 引用时是否强制删除（默认 false 返回 409）
	delete_outbound: 删除绑定了统一 outbound_tag 的 chain inbound 时是否一并删除其 outbound 并级联吊销 exit relay（默认 false 保留 outbound 及其 relay；若该 outbound 仍被其他入站引用则返回 409 且不删除入站或出站）`

// InboundDeleteByNameReq is the request payload for DELETE /api/inbounds and MCP tool delete_inbound.
type InboundDeleteByNameReq struct {
	Target         string `json:"target,omitempty" jsonschema:"Target node name, node_id, or 'all' (defaults to the local node when omitted)"`
	Container      string `json:"container" jsonschema:"Container type owning the inbound: 'xray', 'snell', 'hysteria', 'mihomo', or 'singbox' (required)"`
	Name           string `json:"name" jsonschema:"Inbound tag/name to delete (required)"`
	Force          bool   `json:"force,omitempty" jsonschema:"Force deletion even if active chain inbounds or outbounds reference this exit inbound (revokes downstream relays)"`
	DeleteOutbound bool   `json:"delete_outbound,omitempty" jsonschema:"When deleting a chain inbound bound to outbound_tag, also delete the bound outbound and cascade-revoke its exit relay (default false preserves the outbound and relay; fails with 409 if other active inbounds still reference it)"`
}

func (s *HttpServer) inboundDeleteByNameEndpoint() Endpoint[InboundDeleteByNameReq, map[string]any] {
	return Endpoint[InboundDeleteByNameReq, map[string]any]{
		Method:         "DELETE",
		Path:           "/inbounds",
		Scope:          ScopeAdmin,
		Help:           inboundDeleteByNameHelp,
		MCPName:        "delete_inbound",
		MCPDescription: "Delete an inbound by container type and inbound tag name on the target cluster node(s). Returns 409 conflict if an exit inbound is referenced by active upstream chain inbounds/outbounds unless force=true. For unified chain inbounds bound via outbound_tag, the bound outbound and its exit relay are preserved by default (delete_outbound=false); pass delete_outbound=true to also delete the outbound and cascade-revoke its relay (returns 409 atomically if another active inbound still references that outbound). Target defaults to the local node when omitted.",
		ReadOnly:       false,
		Destructive:    true,
		Execute: func(ctx context.Context, caller Caller, req InboundDeleteByNameReq) (map[string]any, error) {
			if req.Container == "" {
				return nil, NewEndpointErr(400, "container is required")
			}
			if req.Name == "" {
				return nil, NewEndpointErr(400, "name is required")
			}
			req.Target = resolveTarget(req.Target, s.Name)
			nodes := s.GetTargetNodes(req.Target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(500, "local node not initialized")
			}
			_, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.DeleteInboundByNameReqType,
				&proto.DeleteInboundByNameReq{
					Container:      req.Container,
					Name:           req.Name,
					Force:          req.Force,
					DeleteOutbound: req.DeleteOutbound,
				},
				s.GetClusterToken(),
			)
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("Err=%s|OpType=deleteInboundByName|Target=%s|Container=%s|Name=%s", errMsg, req.Target, req.Container, req.Name)
				if strings.Contains(errMsg, "[code=602]") ||
					strings.Contains(errMsg, "referenced by active chain inbound") ||
					strings.Contains(errMsg, "still referenced by") {
					return nil, NewEndpointErr(409, errMsg)
				}
				return nil, NewEndpointErr(500, errMsg)
			}
			return map[string]any{"code": 0, "msg": "ok"}, nil
		},
	}
}

// InboundDeleteByNameHandler DELETE /inbounds — 按 container + name 删除 inbound
type InboundDeleteByNameHandler struct{ HttpHandlerImp }

func (handler *InboundDeleteByNameHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundDeleteByNameEndpoint())(c)
}

func (handler *InboundDeleteByNameHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundDeleteByNameHandler) getRelativePath() string { return "/inbounds" }

func (handler *InboundDeleteByNameHandler) help() string {
	return inboundDeleteByNameHelp
}

const inboundSetGroupsHelp = `PUT /api/inbounds/groups
	更新指定 inbound 允许访问的用户分组列表 (groups；非空覆盖 node.groups，空数组继承 node.groups)
	body: {"target": "", "container": "xray|snell|hysteria|mihomo", "name": "<inbound tag>", "groups": ["vip", "hk"]}`

// SetInboundGroupsReq is the request payload for PUT /api/inbounds/groups and MCP tool set_inbound_groups.
type SetInboundGroupsReq struct {
	Target    string   `json:"target,omitempty" jsonschema:"Target node name, node_id, or 'all' (defaults to the local node when omitted)"`
	Container string   `json:"container" jsonschema:"Container type owning the inbound: 'xray', 'snell', 'hysteria', or 'mihomo' (required)"`
	Name      string   `json:"name" jsonschema:"Inbound tag/name to update (required)"`
	Groups    []string `json:"groups,omitempty" jsonschema:"Allowed user groups matching user.group (non-empty overrides node.groups; empty inherits node.groups, failing closed when node.groups is empty in cluster mode)"`
}

func (s *HttpServer) inboundSetGroupsEndpoint() Endpoint[SetInboundGroupsReq, map[string]any] {
	return Endpoint[SetInboundGroupsReq, map[string]any]{
		Method:         "PUT",
		Path:           "/inbounds/groups",
		Scope:          ScopeAdmin,
		Help:           inboundSetGroupsHelp,
		MCPName:        "set_inbound_groups",
		MCPDescription: "Replace allowed user groups on an existing inbound across target cluster node(s). Non-empty groups override node.groups; an empty groups array inherits node.groups (failing closed in cluster mode when node.groups is empty). Target defaults to the local node when omitted.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req SetInboundGroupsReq) (map[string]any, error) {
			containerType := strings.TrimSpace(req.Container)
			if containerType == "" {
				return nil, NewEndpointErr(400, "container is required")
			}
			name := strings.TrimSpace(req.Name)
			if name == "" {
				return nil, NewEndpointErr(400, "name is required")
			}
			groups, err := contracts.NormalizeGroups(req.Groups)
			if err != nil {
				return nil, NewEndpointErr(400, fmt.Sprintf("invalid groups: %v", err))
			}

			req.Target = resolveTarget(req.Target, s.Name)
			nodes := s.GetTargetNodes(req.Target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(500, "local node not initialized")
			}
			_, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.SetInboundGroupsReqType,
				&proto.SetInboundGroupsReq{
					Container: containerType,
					Name:      name,
					Groups:    groups,
				},
				s.GetClusterToken(),
			)
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("Err=%s|OpType=setInboundGroups|Target=%s|Container=%s|Name=%s", errMsg, req.Target, containerType, name)
				return nil, NewEndpointErr(500, errMsg)
			}
			return map[string]any{"code": 0, "msg": "ok"}, nil
		},
	}
}

// InboundSetGroupsHandler PUT /inbounds/groups — 更新 inbound 的 groups
type InboundSetGroupsHandler struct{ HttpHandlerImp }

func (handler *InboundSetGroupsHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundSetGroupsEndpoint())(c)
}

func (handler *InboundSetGroupsHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundSetGroupsHandler) getRelativePath() string { return "/inbounds/groups" }

func (handler *InboundSetGroupsHandler) help() string {
	return inboundSetGroupsHelp
}

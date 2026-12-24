package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func mapBandwidthSentinel(v *int64) int64 {
	if v == nil {
		return 0
	}
	if *v == 0 {
		return -1
	}
	return *v
}

const nodeBandwidthGetHelp = `GET /api/node/:name/bandwidth
	Header: X-Token or Authorization: Bearer <admin-jwt>
	path: name — 目标节点名或 node_id（不支持 "all"）
	返回: {"upload_bps": 0, "download_bps": 0} (0 = 不限制)`

// NodeBandwidthGetReq is the request payload for GET /node/:name/bandwidth (MCP tool: get_node_bandwidth).
type NodeBandwidthGetReq struct {
	Name string `json:"name" path:"name" jsonschema:"Target cluster node name or node_id ('all' is not supported; use get_node_status for all nodes)."`
}

// NodeBandwidthResp is the response payload for GET /node/:name/bandwidth.
type NodeBandwidthResp struct {
	UploadBps   int64 `json:"upload_bps"`
	DownloadBps int64 `json:"download_bps"`
}

func (s *HttpServer) nodeBandwidthGetEndpoint() Endpoint[NodeBandwidthGetReq, NodeBandwidthResp] {
	return Endpoint[NodeBandwidthGetReq, NodeBandwidthResp]{
		Method:         http.MethodGet,
		Path:           "/node/:name/bandwidth",
		Scope:          ScopeAdmin,
		Help:           nodeBandwidthGetHelp,
		MCPName:        "get_node_bandwidth",
		MCPDescription: "Get node-level aggregate upload and download bandwidth limits (bytes/sec, 0 means unlimited) for a specific cluster node identified by node name or node_id.",
		ReadOnly:       true,
		Execute: func(ctx context.Context, caller Caller, req NodeBandwidthGetReq) (NodeBandwidthResp, error) {
			name := strings.TrimSpace(req.Name)
			if name == "" {
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusBadRequest, "name is required")
			}
			if strings.EqualFold(name, "all") {
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusBadRequest, "target 'all' is not supported; use GET /api/status?target=all or pass a specific node name/node_id")
			}
			nodes := s.GetTargetNodes(name)
			if len(nodes) == 0 {
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusBadGateway, "no available node")
			}
			if len(nodes) > 1 {
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("node name %q matched multiple nodes; pass node_id instead", name))
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}
			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.GetNodeBandwidthReqType,
				&proto.GetNodeBandwidthReq{},
				s.GetClusterToken(),
			)
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("[GetNodeBandwidth] Err=%s|Node=%s", errMsg, name)
				return NodeBandwidthResp{}, NewEndpointErr(http.StatusInternalServerError, errMsg)
			}
			for _, v := range succList {
				if rsp, ok := v.(*proto.GetNodeBandwidthRsp); ok && rsp != nil {
					return NodeBandwidthResp{
						UploadBps:   rsp.GetUploadBps(),
						DownloadBps: rsp.GetDownloadBps(),
					}, nil
				}
			}
			return NodeBandwidthResp{}, NewEndpointErr(http.StatusInternalServerError, "unexpected response from node")
		},
	}
}

// NodeBandwidthGetHandler GET /node/:name/bandwidth
type NodeBandwidthGetHandler struct{ HttpHandlerImp }

func (handler *NodeBandwidthGetHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().nodeBandwidthGetEndpoint())(c)
}

func (handler *NodeBandwidthGetHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *NodeBandwidthGetHandler) getRelativePath() string { return "/node/:name/bandwidth" }

func (handler *NodeBandwidthGetHandler) help() string {
	return nodeBandwidthGetHelp
}

const nodeBandwidthSetHelp = `PUT /api/node/:name/bandwidth
	Header: X-Token or Authorization: Bearer <admin-jwt>
	path: name — 目标节点名、node_id 或 "all"
	Body: {"upload_bps": 1000000, "download_bps": 500000}
	Sets node-level aggregate bandwidth limits (bytes/sec). 0 removes the limit (unlimited); omit to leave unchanged.`

// NodeBandwidthSetReq is the request payload for PUT /node/:name/bandwidth (MCP tool: set_node_bandwidth).
type NodeBandwidthSetReq struct {
	Name        string `json:"name" path:"name" jsonschema:"Target cluster node name, node_id, or 'all'."`
	UploadBps   *int64 `json:"upload_bps,omitempty" jsonschema:"Node-level upload bandwidth limit in bytes/sec (0 removes the limit; omit to leave unchanged)."`
	DownloadBps *int64 `json:"download_bps,omitempty" jsonschema:"Node-level download bandwidth limit in bytes/sec (0 removes the limit; omit to leave unchanged)."`
}

func (s *HttpServer) nodeBandwidthSetEndpoint() Endpoint[NodeBandwidthSetReq, map[string]any] {
	return Endpoint[NodeBandwidthSetReq, map[string]any]{
		Method:         http.MethodPut,
		Path:           "/node/:name/bandwidth",
		Scope:          ScopeAdmin,
		Help:           nodeBandwidthSetHelp,
		MCPName:        "set_node_bandwidth",
		MCPDescription: "Set or remove node-level aggregate upload/download bandwidth limits (bytes/sec) on a target cluster node (or 'all'). Pass 0 to remove a limit, or omit a field to leave it unchanged.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req NodeBandwidthSetReq) (map[string]any, error) {
			name := strings.TrimSpace(req.Name)
			if name == "" {
				return nil, NewEndpointErr(http.StatusBadRequest, "name is required")
			}
			if req.UploadBps == nil && req.DownloadBps == nil {
				return nil, NewEndpointErr(http.StatusBadRequest, "at least one of upload_bps or download_bps required")
			}
			if req.UploadBps != nil && *req.UploadBps < 0 {
				return nil, NewEndpointErr(http.StatusBadRequest, "upload_bps must be >= 0")
			}
			if req.DownloadBps != nil && *req.DownloadBps < 0 {
				return nil, NewEndpointErr(http.StatusBadRequest, "download_bps must be >= 0")
			}

			nodes := s.GetTargetNodes(name)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(http.StatusBadGateway, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}
			_, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.SetNodeBandwidthReqType,
				&proto.SetNodeBandwidthReq{
					UploadBps:   mapBandwidthSentinel(req.UploadBps),
					DownloadBps: mapBandwidthSentinel(req.DownloadBps),
				},
				s.GetClusterToken(),
			)
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("[SetNodeBandwidth] Err=%s|Node=%s", errMsg, name)
				return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
			}
			log.Info("[SetNodeBandwidth] updated", "node", name)
			return map[string]any{"code": 0, "msg": "ok"}, nil
		},
	}
}

// NodeBandwidthSetHandler PUT /node/:name/bandwidth
type NodeBandwidthSetHandler struct{ HttpHandlerImp }

func (handler *NodeBandwidthSetHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().nodeBandwidthSetEndpoint())(c)
}

func (handler *NodeBandwidthSetHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *NodeBandwidthSetHandler) getRelativePath() string { return "/node/:name/bandwidth" }

func (handler *NodeBandwidthSetHandler) help() string {
	return nodeBandwidthSetHelp
}

const inboundBandwidthSetHelp = `PUT /api/inbounds/bandwidth
	Header: X-Token or Authorization: Bearer <admin-jwt>
	Body: {"target": "", "container": "xray|snell|hysteria|mihomo|singbox", "name": "<inbound tag>", "upload_bps": 1000000, "download_bps": 500000}
	Sets per-inbound aggregate bandwidth limits (bytes/sec). 0 removes the limit (unlimited); omit to leave unchanged.`

// SetInboundBandwidthReq is the request payload for PUT /inbounds/bandwidth (MCP tool: set_inbound_bandwidth).
type SetInboundBandwidthReq struct {
	Target      string `json:"target,omitempty" jsonschema:"Target node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Container   string `json:"container" jsonschema:"Container type owning the inbound: 'xray', 'snell', 'hysteria', 'mihomo', or 'singbox' (required)."`
	Name        string `json:"name" jsonschema:"Inbound tag/name to update (required)."`
	UploadBps   *int64 `json:"upload_bps,omitempty" jsonschema:"Inbound-level upload bandwidth limit in bytes/sec (0 removes the limit; omit to leave unchanged)."`
	DownloadBps *int64 `json:"download_bps,omitempty" jsonschema:"Inbound-level download bandwidth limit in bytes/sec (0 removes the limit; omit to leave unchanged)."`
}

func (s *HttpServer) inboundBandwidthSetEndpoint() Endpoint[SetInboundBandwidthReq, map[string]any] {
	return Endpoint[SetInboundBandwidthReq, map[string]any]{
		Method:         http.MethodPut,
		Path:           "/inbounds/bandwidth",
		Scope:          ScopeAdmin,
		Help:           inboundBandwidthSetHelp,
		MCPName:        "set_inbound_bandwidth",
		MCPDescription: "Set or remove per-inbound aggregate upload/download bandwidth limits (bytes/sec) across target cluster node(s). Pass 0 to remove a limit, or omit a field to leave it unchanged.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req SetInboundBandwidthReq) (map[string]any, error) {
			containerType := string(contracts.NormalizeContainerType(req.Container))
			if containerType == "" {
				return nil, NewEndpointErr(http.StatusBadRequest, "container is required")
			}
			name := strings.TrimSpace(req.Name)
			if name == "" {
				return nil, NewEndpointErr(http.StatusBadRequest, "name is required")
			}
			if req.UploadBps == nil && req.DownloadBps == nil {
				return nil, NewEndpointErr(http.StatusBadRequest, "at least one of upload_bps or download_bps required")
			}
			if req.UploadBps != nil && *req.UploadBps < 0 {
				return nil, NewEndpointErr(http.StatusBadRequest, "upload_bps must be >= 0")
			}
			if req.DownloadBps != nil && *req.DownloadBps < 0 {
				return nil, NewEndpointErr(http.StatusBadRequest, "download_bps must be >= 0")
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
			_, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.SetInboundBandwidthReqType,
				&proto.SetInboundBandwidthReq{
					Container:   containerType,
					Name:        name,
					UploadBps:   mapBandwidthSentinel(req.UploadBps),
					DownloadBps: mapBandwidthSentinel(req.DownloadBps),
				},
				s.GetClusterToken(),
			)
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("[SetInboundBandwidth] Err=%s|Target=%s|Container=%s|Name=%s", errMsg, target, containerType, name)
				return nil, NewEndpointErr(http.StatusInternalServerError, errMsg)
			}
			log.Info("[SetInboundBandwidth] updated", "target", target, "container", containerType, "name", name)
			return map[string]any{"code": 0, "msg": "ok"}, nil
		},
	}
}

// InboundBandwidthSetHandler PUT /inbounds/bandwidth
type InboundBandwidthSetHandler struct{ HttpHandlerImp }

func (handler *InboundBandwidthSetHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundBandwidthSetEndpoint())(c)
}

func (handler *InboundBandwidthSetHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundBandwidthSetHandler) getRelativePath() string { return "/inbounds/bandwidth" }

func (handler *InboundBandwidthSetHandler) help() string {
	return inboundBandwidthSetHelp
}

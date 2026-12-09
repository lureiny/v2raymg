package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const containersHelp = `GET /api/containers?target=<node|all>&include_disabled=<true|false> 获取节点 container 类型列表及状态/supports_chain 能力详情`

// ContainersReq is the request payload for GET /containers (MCP tool: list_containers).
type ContainersReq struct {
	Target          string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target cluster node name or node_id, or 'all' to query all available cluster nodes (defaults to 'all')."`
	IncludeDisabled bool   `json:"include_disabled,omitempty" query:"include_disabled" jsonschema:"Include disabled and registered-but-unloaded containers in details (defaults to false)."`
}

// ContainerDetail describes a container type, chain capability, and runtime state.
type ContainerDetail struct {
	Type          string `json:"type"`
	SupportsChain bool   `json:"supports_chain"`
	Enabled       bool   `json:"enabled"`
	State         string `json:"state,omitempty"`
	Version       string `json:"version,omitempty"`
	Source        string `json:"source,omitempty"`
}

// ContainersResp is the response payload for GET /containers.
type ContainersResp struct {
	Nodes   map[string][]string          `json:"nodes"`
	Failed  map[string]string            `json:"failed"`
	Details map[string][]ContainerDetail `json:"details,omitempty"`
}

func containerDetailFromProto(info *proto.ContainerInfo) ContainerDetail {
	return ContainerDetail{
		Type:          info.GetType(),
		SupportsChain: info.GetSupportsChain(),
		Enabled:       info.GetEnabled(),
		State:         info.GetState(),
		Version:       info.GetVersion(),
		Source:        info.GetSource(),
	}
}

func (s *HttpServer) containersEndpoint() Endpoint[ContainersReq, ContainersResp] {
	return Endpoint[ContainersReq, ContainersResp]{
		Method:         http.MethodGet,
		Path:           "/containers",
		Scope:          ScopeAdmin,
		Help:           containersHelp,
		MCPName:        "list_containers",
		MCPDescription: "List proxy container types (such as xray, mihomo, singbox, hysteria, snell) on target cluster nodes. Set include_disabled=true to include disabled or unloaded containers in details.",
		ReadOnly:       true,
		Execute: func(ctx context.Context, caller Caller, req ContainersReq) (ContainersResp, error) {
			target := req.Target
			if target == "" {
				target = "all"
			}
			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return ContainersResp{}, NewEndpointErr(http.StatusBadGateway, "no available node")
			}

			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return ContainersResp{}, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}
			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.GetContainersReqType,
				&proto.GetContainersReq{IncludeDisabled: req.IncludeDisabled},
				s.GetClusterToken(),
			)

			if failedList == nil {
				failedList = map[string]string{}
			}

			result := make(map[string][]string, len(succList))
			var details map[string][]ContainerDetail
			for nodeName, v := range succList {
				switch resp := v.(type) {
				case *proto.GetContainersRsp:
					cs := append([]string(nil), resp.GetContainers()...)
					if len(cs) == 0 && len(resp.GetContainerInfos()) > 0 {
						cs = make([]string, 0, len(resp.GetContainerInfos()))
						for _, info := range resp.GetContainerInfos() {
							if info.GetEnabled() || info.GetState() == "" {
								cs = append(cs, info.GetType())
							}
						}
					}
					if cs == nil {
						cs = []string{}
					}
					result[nodeName] = cs

					enabledSet := make(map[string]bool, len(cs))
					for _, c := range cs {
						enabledSet[c] = true
					}
					if infos := resp.GetContainerInfos(); len(infos) > 0 {
						if details == nil {
							details = make(map[string][]ContainerDetail)
						}
						nodeDetails := make([]ContainerDetail, 0, len(infos))
						for _, info := range infos {
							d := containerDetailFromProto(info)
							// Backward compat for legacy peers/mocks that do not populate enabled/state.
							if !d.Enabled && d.State == "" && enabledSet[d.Type] {
								d.Enabled = true
							}
							nodeDetails = append(nodeDetails, d)
						}
						details[nodeName] = nodeDetails
					}
				case []string:
					result[nodeName] = resp
				default:
					failedList[nodeName] = "unexpected response type"
				}
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=getContainers|Target=%s", joinFailedList(failedList), target)
			}

			return ContainersResp{
				Nodes:   result,
				Failed:  failedList,
				Details: details,
			}, nil
		},
	}
}

type ContainersHandler struct{ HttpHandlerImp }

func (handler *ContainersHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().containersEndpoint())(c)
}

func (handler *ContainersHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *ContainersHandler) getRelativePath() string { return "/containers" }

func (handler *ContainersHandler) help() string {
	return containersHelp
}

const setContainerEnabledHelp = `PUT /api/containers/:type
	动态启用或禁用指定 container（状态持久化至 SQLite container_states）
	path: type — container 类型（xray/mihomo/singbox/hysteria/snell 等）
	body: {"target": "", "enabled": true|false, "config": {...}}`

// SetContainerEnabledReq is the request payload for PUT /containers/:type (MCP tool: set_container_enabled).
type SetContainerEnabledReq struct {
	Type    string         `json:"type" path:"type" jsonschema:"Container type to enable or disable (e.g. 'xray', 'mihomo', 'singbox', 'hysteria', 'snell')."`
	Target  string         `json:"target,omitempty" jsonschema:"Target cluster node name, node_id, or 'all' (defaults to the local node when omitted)."`
	Enabled *bool          `json:"enabled" jsonschema:"Whether the container should be enabled (true) or disabled (false) (required)."`
	Config  map[string]any `json:"config,omitempty" jsonschema:"Optional container config overrides (JSON object); only supported when enabled is true."`
}

// SetContainerEnabledResp is the response payload for PUT /containers/:type.
type SetContainerEnabledResp struct {
	Nodes  map[string]ContainerDetail `json:"nodes"`
	Failed map[string]string          `json:"failed"`
}

func (s *HttpServer) setContainerEnabledEndpoint() Endpoint[SetContainerEnabledReq, SetContainerEnabledResp] {
	return Endpoint[SetContainerEnabledReq, SetContainerEnabledResp]{
		Method:         http.MethodPut,
		Path:           "/containers/:type",
		Scope:          ScopeAdmin,
		Help:           setContainerEnabledHelp,
		MCPName:        "set_container_enabled",
		MCPDescription: "Dynamically enable or disable a proxy container (xray, mihomo, singbox, hysteria, snell, etc.) on target cluster node(s). Disabling stops the container and suspends active forward rules while preserving persisted inbounds and port mappings. Target defaults to the local node when omitted.",
		ReadOnly:       false,
		Destructive:    true,
		Execute: func(ctx context.Context, caller Caller, req SetContainerEnabledReq) (SetContainerEnabledResp, error) {
			containerType := strings.TrimSpace(req.Type)
			if containerType == "" {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusBadRequest, "container type is required")
			}
			if req.Enabled == nil {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusBadRequest, "enabled is required")
			}
			if !*req.Enabled && len(req.Config) > 0 {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusBadRequest, "config is only supported when enabled is true")
			}

			var configJSON string
			if *req.Enabled && len(req.Config) > 0 {
				raw, err := json.Marshal(req.Config)
				if err != nil {
					return SetContainerEnabledResp{}, NewEndpointErr(http.StatusBadRequest, fmt.Sprintf("invalid config: %v", err))
				}
				configJSON = string(raw)
			}

			target := resolveTarget(req.Target, s.Name)
			nodes := s.GetTargetNodes(target)
			if len(nodes) == 0 {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusBadGateway, "no available node")
			}

			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusInternalServerError, "local node not initialized")
			}

			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(
				ctx,
				client.SetContainerEnabledReqType,
				&proto.SetContainerEnabledReq{
					Container:  containerType,
					Enabled:    *req.Enabled,
					ConfigJson: configJSON,
				},
				s.GetClusterToken(),
			)

			if failedList == nil {
				failedList = map[string]string{}
			}
			for _, n := range nodes {
				if n == nil || n.Node == nil {
					continue
				}
				nodeName := n.GetName()
				if nodeName == "" {
					nodeName = net.JoinHostPort(n.GetHost(), strconv.Itoa(int(n.GetPort())))
				}
				if _, ok := succList[n.Name]; ok {
					continue
				}
				if _, ok := failedList[n.Name]; ok {
					continue
				}
				if _, ok := failedList[nodeName]; ok {
					continue
				}
				failedList[nodeName] = "node not registered with cluster yet"
			}
			nodesResp := make(map[string]ContainerDetail, len(succList))
			for nodeName, v := range succList {
				rsp, ok := v.(*proto.SetContainerEnabledRsp)
				if !ok || rsp == nil {
					failedList[nodeName] = "unexpected response type"
					continue
				}
				info := rsp.GetContainerInfo()
				if info == nil {
					failedList[nodeName] = "missing container_info in response"
					continue
				}
				nodesResp[nodeName] = containerDetailFromProto(info)
			}

			if len(failedList) != 0 {
				log.Errorf("Err=%s|OpType=setContainerEnabled|Target=%s|Container=%s|Enabled=%v",
					joinFailedList(failedList), target, containerType, *req.Enabled)
			}
			if len(nodesResp) == 0 && len(failedList) > 0 {
				return SetContainerEnabledResp{}, NewEndpointErr(http.StatusInternalServerError, joinFailedList(failedList))
			}

			return SetContainerEnabledResp{
				Nodes:  nodesResp,
				Failed: failedList,
			}, nil
		},
	}
}

type SetContainerEnabledHandler struct{ HttpHandlerImp }

func (handler *SetContainerEnabledHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().setContainerEnabledEndpoint())(c)
}

func (handler *SetContainerEnabledHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *SetContainerEnabledHandler) getRelativePath() string { return "/containers/:type" }

func (handler *SetContainerEnabledHandler) help() string {
	return setContainerEnabledHelp
}

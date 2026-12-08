package http

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const inboundAddHelp = `POST /api/inbound
	添加inbound（仅支持 xray container）
	body: {"target": "", "bound_raw_string": "", "container": "xray"}
	bound_raw_string: json中inbound配置base64编码后的字符串
	container: 可选，目前仅支持 "xray"（默认）；其他container请使用 POST /api/inbound/fast`

// InboundAddReq is the request payload for POST /api/inbound and MCP tool add_inbound.
type InboundAddReq struct {
	Target         string `json:"target,omitempty" jsonschema:"Target node name, node_id, or 'all' (defaults to the local node when omitted)"`
	BoundRawString string `json:"bound_raw_string" jsonschema:"Base64-encoded xray native JSON inbound configuration"`
	Container      string `json:"container,omitempty" jsonschema:"Container type; optional and only 'xray' is supported by add_inbound (defaults to 'xray'). Use fast_add_inbound for other containers."`
}

func (s *HttpServer) inboundAddEndpoint() Endpoint[InboundAddReq, map[string]any] {
	return Endpoint[InboundAddReq, map[string]any]{
		Method:         "POST",
		Path:           "/inbound",
		Scope:          ScopeAdmin,
		Help:           inboundAddHelp,
		MCPName:        "add_inbound",
		MCPDescription: "Add a raw xray inbound configuration (base64-encoded xray inbound JSON) on the target cluster node(s). Only container 'xray' is supported; use fast_add_inbound for other containers or simplified inbound creation. Target defaults to the local node when omitted.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req InboundAddReq) (map[string]any, error) {
			// Only xray is supported via this raw-JSON path; other containers must use POST /inbound/fast
			if req.Container != "" && req.Container != "xray" {
				return nil, NewEndpointErr(400, fmt.Sprintf("container %q not supported via POST /inbound; use POST /inbound/fast instead", req.Container))
			}
			req.Target = resolveTarget(req.Target, s.Name)
			nodes := s.GetTargetNodes(req.Target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			_, failedList, _ := rpcClient.ReqToMultiEndNodeServer(ctx, client.AddInboundReqType, &proto.InboundOpReq{InboundInfo: req.BoundRawString}, s.GetClusterToken())
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("Err=%s|OpType=addInbound|Target=%s", errMsg, req.Target)
				return nil, NewEndpointErr(500, errMsg)
			}
			return map[string]any{"code": 0, "msg": "ok"}, nil
		},
	}
}

// InboundAddHandler POST /inbound — 添加inbound
type InboundAddHandler struct{ HttpHandlerImp }

func (handler *InboundAddHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundAddEndpoint())(c)
}

func (handler *InboundAddHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundAddHandler) getRelativePath() string { return "/inbound" }

func (handler *InboundAddHandler) help() string {
	return inboundAddHelp
}

const inboundGetHelp = `GET /api/inbound
	获取inbound详细配置（支持所有 container: xray/mihomo/singbox/snell/hysteria 等）
	query: target(默认all), src_tag(可选，留空返回全部inbound数组), container(可选，""或"all"查询全部container；支持hysteria2->hysteria、sing-box->singbox归一化)`

// InboundGetReq is the request payload for GET /api/inbound and MCP tool get_inbound.
type InboundGetReq struct {
	Target    string `json:"target,omitempty" query:"target" default:"all" jsonschema:"Target node name, node_id, or 'all' to query every cluster node (defaults to 'all')"`
	SrcTag    string `json:"src_tag,omitempty" query:"src_tag" jsonschema:"Optional inbound tag to filter by; omit or leave empty to fetch detailed configurations for all inbounds"`
	Container string `json:"container,omitempty" query:"container" jsonschema:"Optional container filter (e.g. 'xray', 'mihomo', 'singbox', 'snell', 'hysteria', or 'all'); omit or pass 'all' to query every container ('hysteria2' normalizes to 'hysteria', 'sing-box' normalizes to 'singbox')"`
}

func (s *HttpServer) inboundGetEndpoint() Endpoint[InboundGetReq, any] {
	return Endpoint[InboundGetReq, any]{
		Method:         "GET",
		Path:           "/inbound",
		Scope:          ScopeAdmin,
		Help:           inboundGetHelp,
		MCPName:        "get_inbound",
		MCPDescription: "Get detailed inbound configuration across all containers (xray, mihomo, singbox, snell, hysteria, etc.) on target cluster node(s). Omit src_tag to list detailed inbound configurations; omit container or pass 'all' to query every container ('hysteria2' normalizes to 'hysteria', 'sing-box' normalizes to 'singbox'). Credentials are redacted in MCP responses.",
		ReadOnly:       true,
		MCPSanitize:    sanitizeInboundGetResponseForMCP,
		Execute: func(ctx context.Context, caller Caller, req InboundGetReq) (any, error) {
			if req.Target == "" {
				req.Target = "all"
			}
			srcTag := strings.TrimSpace(req.SrcTag)
			containerFilter := normalizeInboundContainerFilter(req.Container)

			nodes := s.GetTargetNodes(req.Target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}
			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(500, "local node not initialized")
			}
			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(ctx, client.GetInboundReqType, &proto.GetInboundReq{Tag: srcTag}, s.GetClusterToken())
			filterInboundSuccList(succList, failedList, srcTag, containerFilter)
			if len(succList) > 0 {
				if len(failedList) > 0 {
					log.Errorf("Err=%s|OpType=getInbound|Target=%s", joinFailedList(failedList), req.Target)
				}
				return succList, nil
			}
			if len(failedList) != 0 {
				errMsg := joinFailedList(failedList)
				log.Errorf("Err=%s|OpType=getInbound|Target=%s", errMsg, req.Target)
				return nil, NewEndpointErr(500, errMsg)
			}
			return gin.H{"code": 0, "msg": "ok"}, nil
		},
	}
}

func normalizeInboundContainerFilter(raw string) contracts.ContainerType {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return ""
	}
	return contracts.NormalizeContainerType(trimmed)
}

func filterInboundSuccList(succList map[string]any, failedList map[string]string, srcTag string, containerFilter contracts.ContainerType) {
	if containerFilter == "" {
		return
	}
	if srcTag != "" {
		for nodeName, rawVal := range succList {
			rawJSON, ok := rawVal.(string)
			if !ok {
				delete(succList, nodeName)
				failedList[nodeName] = fmt.Sprintf("inbound %q returned unexpected response type %T", srcTag, rawVal)
				continue
			}
			resolvedCT, ok := extractDetailContainerType(rawJSON)
			if !ok {
				delete(succList, nodeName)
				failedList[nodeName] = fmt.Sprintf("inbound %q returned invalid JSON payload", srcTag)
				continue
			}
			if resolvedCT != containerFilter {
				delete(succList, nodeName)
				failedList[nodeName] = fmt.Sprintf("inbound %q belongs to container %q, not %q", srcTag, resolvedCT, containerFilter)
			}
		}
		return
	}

	for nodeName, rawVal := range succList {
		rawJSON, ok := rawVal.(string)
		if !ok {
			continue
		}
		succList[nodeName] = filterInboundArrayJSON(rawJSON, containerFilter)
	}
}

func extractDetailContainerType(rawJSON string) (contracts.ContainerType, bool) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return "", false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return "", false
	}
	rawCT, _ := obj["container"].(string)
	resolvedCT := contracts.NormalizeContainerType(rawCT)
	if resolvedCT == "" {
		// Pre-v2.10.2 nodes returned raw xray native JSON without a "container" field.
		resolvedCT = contracts.ContainerXray
	}
	return resolvedCT, true
}

func filterInboundArrayJSON(rawJSON string, containerFilter contracts.ContainerType) string {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "null" {
		return "[]"
	}
	if strings.HasPrefix(trimmed, "[") {
		var elems []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &elems); err != nil {
			return "[]"
		}
		filtered := make([]json.RawMessage, 0, len(elems))
		for _, elem := range elems {
			var obj map[string]any
			if err := json.Unmarshal(elem, &obj); err != nil || obj == nil {
				continue
			}
			rawCT, _ := obj["container"].(string)
			resolvedCT := contracts.NormalizeContainerType(rawCT)
			if resolvedCT == "" {
				// Pre-v2.10.2 nodes omitted the "container" field on xray inbound entries.
				resolvedCT = contracts.ContainerXray
			}
			if resolvedCT == containerFilter {
				filtered = append(filtered, elem)
			}
		}
		out, err := json.Marshal(filtered)
		if err != nil {
			return "[]"
		}
		return string(out)
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
			return "[]"
		}
		rawCT, hasContainer := obj["container"].(string)
		resolvedCT := contracts.NormalizeContainerType(rawCT)
		if !hasContainer || resolvedCT == "" {
			if containerFilter == contracts.ContainerXray {
				return rawJSON
			}
			return "[]"
		}
		if resolvedCT == containerFilter {
			return rawJSON
		}
		return "[]"
	}
	return "[]"
}

// sanitizeInboundGetResponseForMCP deep-copies the node response map returned by
// inboundGetEndpoint and passes every node's serialized Detail JSON string
// through inbound.SanitizeDetailJSONForMCP without mutating resp.
func sanitizeInboundGetResponseForMCP(resp any) any {
	if resp == nil {
		return nil
	}
	switch m := resp.(type) {
	case map[string]any:
		if isStatusEnvelopeMap(m) {
			return cloneAnyValue(m)
		}
		return sanitizeInboundNodeMapForMCP(m)
	case gin.H:
		if isStatusEnvelopeMap(m) {
			return cloneAnyValue(m)
		}
		return gin.H(sanitizeInboundNodeMapForMCP(m))
	default:
		return cloneAnyValue(resp)
	}
}

func isStatusEnvelopeMap(m map[string]any) bool {
	if len(m) == 0 || len(m) > 2 {
		return false
	}
	codeVal, hasCode := m["code"]
	msgVal, hasMsg := m["msg"]
	if !hasCode || !hasMsg {
		return false
	}
	if _, isStr := codeVal.(string); isStr {
		return false
	}
	_, msgIsStr := msgVal.(string)
	return msgIsStr
}

func sanitizeInboundNodeMapForMCP(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = inbound.SanitizeDetailJSONForMCP(s)
			continue
		}
		out[k] = cloneAnyValue(v)
	}
	return out
}

// InboundGetHandler GET /inbound — 获取inbound
type InboundGetHandler struct{ HttpHandlerImp }

func (handler *InboundGetHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().inboundGetEndpoint())(c)
}

func (handler *InboundGetHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *InboundGetHandler) getRelativePath() string { return "/inbound" }

func (handler *InboundGetHandler) help() string {
	return inboundGetHelp
}

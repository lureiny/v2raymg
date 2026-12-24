package http

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

const fastAddInboundHelp = `POST /api/inbound/fast
	快速添加指定配置的inbound
	body: {"target":"", "tag":"", "protocol":"vless", "transport":"tcp", "domain":"", "security":"tls", "port":0, "inbound_type":"direct", "chain_uri":"", "chain_target":{"node":"","container":"","inbound":"","host_override":""}, "outbound_tag":"", "groups":[], "remark":"", ...}
	protocol: vless, vmess, trojan, shadowsocks, hysteria2, tuic, anytls (hysteria2/tuic/anytls 仅 container=mihomo 或 singbox)
	transport: tcp, ws, h2(http), grpc, httpupgrade, xhttp, splithttp (也可用 stream 字段, 向后兼容)
	security: tls(默认), reality
	domain: 证书域名 (tls 时使用); 为空则自签
	inbound_type: direct(默认) 或 chain (仅 127.0.0.1 本地链式代理入口; container 需支持 chain outbound)
	chain_uri: inbound_type="chain" 时的上游出站 URI (如 socks5://, ss://, snell://, vless://, trojan://); direct 时禁止填写, 与 chain_target、outbound_tag 互斥 (新建时自动在统一 outbound 池创建 managed_by="chain_inbound" 出站并返回 outbound_tag)
	chain_target: 集群内节点直连入站联动下游 {"node":"<出口节点名或node_id>","container":"xray|mihomo|singbox|snell|hysteria","inbound":"<出口直连inbound tag>","host_override":""}; 自动在出口节点分配隔离 relay 并绑定到统一 outbound (返回 outbound_tag), 与 chain_uri、outbound_tag 互斥, 禁止自环与链式嵌套
	outbound_tag: 绑定目标容器内已有的命名出站 (支持多个 chain inbound 复用同一 outbound); direct 时禁止填写, 与 chain_uri、chain_target 互斥
	groups: 允许访问的用户分组数组 (必须与 user.group 匹配；非空时覆盖节点 groups，空数组表示继承节点 group 限制，集群模式下空节点 groups 为 Fail-Closed)
	remark: 可选备注 (chain 入口留空时默认取 chain_uri 的 fragment 或出口节点-入站名)
	upload_bps, download_bps: 可选单入站聚合带宽上限 (bytes/sec, 0 = 不限制)
	reality_target, reality_server_names, reality_short_ids: Reality 参数
	flow: VLESS flow, 一般为 "xtls-rprx-vision" (配合 reality 使用)
	convenience fields: ws_path, grpc_service_name, http_path, http_host(逗号分隔), httpupgrade_path, xhttp_path, xhttp_mode, alpn, flow, sniffing_enabled
	hysteria2 (container=mihomo/singbox): obfs, obfs_password, up, down, masquerade, ignore_client_bandwidth
	tuic (container=mihomo/singbox): congestion_controller, udp_relay_mode, zero_rtt_handshake, heartbeat_interval(支持 "10s" / 纯毫秒数), disable_sni
	anytls (container=mihomo/singbox): padding_scheme(server-only inline 文本), idle_session_check_interval_seconds(int, 客户端), idle_session_timeout_seconds(int, 客户端), min_idle_session(int, 客户端)
	extra_params: map[string]string, 透传任意参数到 Executor (如 tls_min_version, tls_reject_unknown_sni, uuid, 以及尚未提升为便捷字段的协议参数)`

// ChainTargetSpec specifies a cluster-internal exit node inbound to use as a
// chained proxy downstream (automatically provisioning an isolated chain relay).
type ChainTargetSpec struct {
	Node         string `json:"node" jsonschema:"Exit cluster node name or node_id (required; 'all' is not allowed)"`
	Container    string `json:"container" jsonschema:"Exit container type: 'xray', 'mihomo', 'singbox', 'snell', or 'hysteria' (required)"`
	Inbound      string `json:"inbound" jsonschema:"Target direct inbound tag on the exit node (required)"`
	HostOverride string `json:"host_override,omitempty" jsonschema:"Optional advertised host override for the relay URI written onto the entry node (defaults to exit node's proxy_host)"`
}

// FastAddInboundReq is the request payload for POST /api/inbound/fast and MCP tool fast_add_inbound.
type FastAddInboundReq struct {
	Target             string            `json:"target,omitempty" jsonschema:"Target node name, node_id, or 'all' (defaults to the local node when omitted)"`
	Tag                string            `json:"tag,omitempty" jsonschema:"Inbound tag name; auto-generated when omitted"`
	Protocol           string            `json:"protocol,omitempty" jsonschema:"Proxy protocol: 'vless' (default), 'vmess', 'trojan', 'ss', 'shadowsocks', 'hysteria2', 'tuic', or 'anytls' (hysteria2/tuic/anytls require container 'mihomo' or 'singbox')"`
	Stream             string            `json:"stream,omitempty" jsonschema:"Legacy transport field kept for backwards compatibility ('tcp', 'ws', 'grpc', 'http'); prefer transport"`
	Transport          string            `json:"transport,omitempty" jsonschema:"Transport protocol: 'tcp' (default for pluggable protocols), 'ws', 'grpc', 'httpupgrade', 'xhttp', 'splithttp', 'h2' (or alias 'http'). Leave empty for QUIC-native hysteria2/tuic or TCP-native anytls."`
	Domain             string            `json:"domain,omitempty" jsonschema:"TLS certificate domain; when omitted under TLS security a self-signed certificate is generated"`
	IsXtls             bool              `json:"is_xtls,omitempty" jsonschema:"Deprecated XTLS flag; prefer setting the security field instead"`
	Port               int32             `json:"port,omitempty" jsonschema:"Listening port number; 0 auto-allocates an available port"`
	SelfSigned         bool              `json:"self_signed,omitempty" jsonschema:"Generate and use a self-signed TLS certificate"`
	Container          string            `json:"container,omitempty" jsonschema:"Target container type: 'xray' (default when omitted), 'mihomo', 'singbox', 'hysteria', or 'snell'"`
	Security           string            `json:"security,omitempty" jsonschema:"Security layer: 'tls' (default), 'reality', 'xtls', or 'none'"`
	RealityTarget      string            `json:"reality_target,omitempty" jsonschema:"Reality destination target (host:port) used when security is 'reality'"`
	RealityServerNames []string          `json:"reality_server_names,omitempty" jsonschema:"Allowed Reality SNI server names used when security is 'reality'"`
	RealityShortIDs    []string          `json:"reality_short_ids,omitempty" jsonschema:"Allowed Reality hex short IDs used when security is 'reality'"`
	ExtraParams        map[string]string `json:"extra_params,omitempty" jsonschema:"Additional key-value transport, security, sniffing, or protocol parameters passed through to the container executor (takes precedence over convenience fields)"`
	// Convenience fields that map into extra_params
	WSPath          string `json:"ws_path,omitempty" jsonschema:"WebSocket path (convenience alias for extra_params.ws_path)"`
	GRPCServiceName string `json:"grpc_service_name,omitempty" jsonschema:"gRPC service name (convenience alias for extra_params.grpc_service_name)"`
	HTTPPath        string `json:"http_path,omitempty" jsonschema:"HTTP/2 transport path (convenience alias for extra_params.http_path)"`
	HTTPHost        string `json:"http_host,omitempty" jsonschema:"Comma-separated HTTP/2 host list, e.g. 'host1.com,host2.com' (convenience alias for extra_params.http_host)"`
	HTTPUpgradePath string `json:"httpupgrade_path,omitempty" jsonschema:"HTTPUpgrade transport path (convenience alias for extra_params.httpupgrade_path)"`
	HTTPUpgradeHost string `json:"httpupgrade_host,omitempty" jsonschema:"HTTPUpgrade host header (convenience alias for extra_params.httpupgrade_host)"`
	XHTTPPath       string `json:"xhttp_path,omitempty" jsonschema:"XHTTP/SplitHTTP transport path (convenience alias for extra_params.xhttp_path)"`
	XHTTPMode       string `json:"xhttp_mode,omitempty" jsonschema:"XHTTP transport mode (convenience alias for extra_params.xhttp_mode)"`
	XHTTPHost       string `json:"xhttp_host,omitempty" jsonschema:"Comma-separated XHTTP host list (convenience alias for extra_params.xhttp_host)"`
	ALPN            string `json:"alpn,omitempty" jsonschema:"Comma-separated TLS ALPN protocols, e.g. 'h2,http/1.1' (convenience alias for extra_params.alpn)"`
	Flow            string `json:"flow,omitempty" jsonschema:"VLESS flow control, e.g. 'xtls-rprx-vision' (commonly used with Reality)"`
	SniffingEnabled bool   `json:"sniffing_enabled,omitempty" jsonschema:"Enable traffic sniffing on the inbound"`
	// SkipCertVerify:subscription-side override. true emits
	// skip-cert-verify on the client config regardless of cert source.
	SkipCertVerify bool `json:"skip_cert_verify,omitempty" jsonschema:"Subscription-side override emitting skip-cert-verify on client configs regardless of certificate source"`
	// Shadowsocks plugin convenience fields.
	Plugin         string `json:"plugin,omitempty" jsonschema:"Shadowsocks plugin name: 'obfs', 'v2ray-plugin', or 'shadow-tls'"`
	PluginMode     string `json:"plugin_mode,omitempty" jsonschema:"Shadowsocks plugin mode ('http' or 'tls' for obfs; 'websocket' or 'quic' for v2ray-plugin)"`
	PluginHost     string `json:"plugin_host,omitempty" jsonschema:"Shadowsocks plugin target host for obfs-local or shadow-tls"`
	PluginPath     string `json:"plugin_path,omitempty" jsonschema:"Shadowsocks v2ray-plugin path"`
	PluginTLS      bool   `json:"plugin_tls,omitempty" jsonschema:"Enable TLS for Shadowsocks v2ray-plugin"`
	PluginPassword string `json:"plugin_password,omitempty" jsonschema:"Password for Shadowsocks shadow-tls plugin"`
	PluginVersion  string `json:"plugin_version,omitempty" jsonschema:"Shadowsocks shadow-tls plugin version: '2' or '3'"`
	// Hysteria2 convenience fields. Map onto the protocolparams keys
	// of the same name (obfs/obfs_password/up/down/masquerade/
	// ignore_client_bandwidth).
	Obfs                  string `json:"obfs,omitempty" jsonschema:"Hysteria2 obfuscation mode: 'salamander' or empty"`
	ObfsPassword          string `json:"obfs_password,omitempty" jsonschema:"Hysteria2 obfuscation password (required when obfs is set)"`
	Up                    string `json:"up,omitempty" jsonschema:"Hysteria2 server upload bandwidth cap, e.g. '50 Mbps'"`
	Down                  string `json:"down,omitempty" jsonschema:"Hysteria2 server download bandwidth cap, e.g. '100 Mbps'"`
	Masquerade            string `json:"masquerade,omitempty" jsonschema:"Hysteria2 server-side masquerade decoy URL, reverse proxy, or file path"`
	IgnoreClientBandwidth bool   `json:"ignore_client_bandwidth,omitempty" jsonschema:"Hysteria2 flag to ignore client-advertised upload/download bandwidth limits"`
	// TUIC convenience fields. Map onto the protocolparams keys of the
	// same name. ZeroRTTHandshake / HeartbeatInterval / DisableSNI are
	// client-only knobs (mihomo listener has no field for them — they
	// reach the client via the subscription path); we accept them on
	// the listener-add request anyway so a single FastAdd call can pre-
	// populate the client-side hint.
	CongestionController string `json:"congestion_controller,omitempty" jsonschema:"TUIC congestion control algorithm: 'bbr', 'cubic', or 'new_reno'"`
	UDPRelayMode         string `json:"udp_relay_mode,omitempty" jsonschema:"TUIC UDP relay mode: 'native' or 'quic'"`
	ZeroRTTHandshake     bool   `json:"zero_rtt_handshake,omitempty" jsonschema:"TUIC client-only hint enabling 0-RTT handshake (reduce-rtt)"`
	HeartbeatInterval    string `json:"heartbeat_interval,omitempty" jsonschema:"TUIC client-only heartbeat interval, e.g. '10s' or milliseconds"`
	DisableSNI           bool   `json:"disable_sni,omitempty" jsonschema:"TUIC client-only flag disabling SNI"`
	// AnyTLS convenience fields. PaddingScheme is server-only inline
	// text; IdleSessionCheckIntervalSeconds / IdleSessionTimeoutSeconds /
	// MinIdleSession are client-only knobs that reach the subscriber via
	// Extensions. Empty / zero defers to mihomo runtime defaults.
	PaddingScheme                   string `json:"padding_scheme,omitempty" jsonschema:"AnyTLS server-only inline padding scheme text"`
	IdleSessionCheckIntervalSeconds int    `json:"idle_session_check_interval_seconds,omitempty" jsonschema:"AnyTLS client-only idle session check interval in seconds (0 uses runtime default)"`
	IdleSessionTimeoutSeconds       int    `json:"idle_session_timeout_seconds,omitempty" jsonschema:"AnyTLS client-only idle session timeout in seconds (0 uses runtime default)"`
	MinIdleSession                  int    `json:"min_idle_session,omitempty" jsonschema:"AnyTLS client-only minimum idle session count (0 uses runtime default)"`
	// Chain proxy & inbound group access isolation fields.
	InboundType string           `json:"inbound_type,omitempty" jsonschema:"Inbound exposure mode: 'direct' (default) or 'chain' (loopback-only local relay bound to 127.0.0.1)"`
	ChainURI    string           `json:"chain_uri,omitempty" jsonschema:"Upstream proxy URI for 'chain' inbounds; auto-creates a managed outbound in the unified outbound pool (mutually exclusive with chain_target and outbound_tag; forbidden when 'direct')"`
	ChainTarget *ChainTargetSpec `json:"chain_target,omitempty" jsonschema:"Cluster-internal exit node inbound target for 'chain' inbounds; automatically provisions a relay on the exit node and binds a managed outbound (mutually exclusive with chain_uri and outbound_tag; forbidden when 'direct')"`
	OutboundTag string           `json:"outbound_tag,omitempty" jsonschema:"Existing named outbound tag in the target container to bind to a 'chain' inbound (mutually exclusive with chain_uri and chain_target; forbidden when 'direct')"`
	Groups      []string         `json:"groups,omitempty" jsonschema:"Allowed user groups matching user.group (non-empty overrides node.groups; empty inherits node.groups, failing closed when node.groups is empty in cluster mode)"`
	Remark      string           `json:"remark,omitempty" jsonschema:"Optional human-readable remark (chain inbounds default to the URI fragment if omitted)"`
	UploadBps   int64            `json:"upload_bps,omitempty" jsonschema:"Optional per-inbound aggregate upload bandwidth limit in bytes/sec (0 = unlimited)"`
	DownloadBps int64            `json:"download_bps,omitempty" jsonschema:"Optional per-inbound aggregate download bandwidth limit in bytes/sec (0 = unlimited)"`
}

type FastAddInboundHandler struct{ HttpHandlerImp }

// fastAddValidProtocols is the canonical whitelist for POST /api/inbound/fast's
// protocol field. Must stay in lockstep with getBuilderType below and with
// end_node_inbound.go's InboundBuilderType switch — any protocol listed here
// needs a builder mapping and a downstream case, or the request 500s at the
// RPC layer; any protocol the downstream recognises that is missing here gets
// 400'd by the handler before ever reaching the RPC. Exported at package level
// so tests can assert the three-layer alignment directly (see
// TestFastAddValidProtocolsMatchesGetBuilderType).
var fastAddValidProtocols = map[string]bool{
	"vless":       true,
	"vmess":       true,
	"trojan":      true,
	"ss":          true,
	"shadowsocks": true,
	"hysteria2":   true,
	"tuic":        true,
	"anytls":      true,
}

func getBuilderType(key string) proto.BuilderType {
	switch strings.ToLower(key) {
	case "vless":
		return proto.BuilderType_VLESSSettingBuilderType
	case "vmess":
		return proto.BuilderType_VMESSSettingBuilderType
	case "trojan":
		return proto.BuilderType_TrojanSettingBuilderType
	case "ss", "shadowsocks":
		return proto.BuilderType_SSSettingBuilderType
	case "hysteria2":
		return proto.BuilderType_Hysteria2SettingBuilderType
	case "tuic":
		return proto.BuilderType_TUICSettingBuilderType
	case "anytls":
		return proto.BuilderType_AnyTLSSettingBuilderType
	case "tcp":
		return proto.BuilderType_TCPBuilderType
	case "ws":
		return proto.BuilderType_WSBuilderType
	case "quic":
		return proto.BuilderType_QuicBuilderType
	case "mkcp":
		return proto.BuilderType_MkcpBuilderType
	case "grpc":
		return proto.BuilderType_GrpcBuilderType
	case "http":
		return proto.BuilderType_HttpBuilderType
	default:
		return proto.BuilderType_UnknowBuilderType
	}
}

func (s *HttpServer) fastAddInboundEndpoint() Endpoint[FastAddInboundReq, map[string]any] {
	return Endpoint[FastAddInboundReq, map[string]any]{
		Method:         "POST",
		Path:           "/inbound/fast",
		Scope:          ScopeAdmin,
		Help:           fastAddInboundHelp,
		MCPName:        "fast_add_inbound",
		MCPDescription: "Quickly create and add a proxy inbound on the target cluster node(s) using high-level protocol, transport, security, container, chain proxy (inbound_type with mutually exclusive chain_uri, chain_target, or existing outbound_tag), and inbound groups options (non-empty overrides node.groups; empty inherits node.groups, failing closed when node.groups is empty in cluster mode). Chain inbounds return outbound_tag when bound to the unified outbound pool. Supports protocols vless, vmess, trojan, ss/shadowsocks, hysteria2, tuic, and anytls across xray, mihomo, singbox, hysteria, and snell containers (hysteria2/tuic/anytls require container 'mihomo' or 'singbox'; chain outbounds require a ChainCapable container such as 'xray', 'mihomo', or 'singbox'). Target defaults to the local node when omitted.",
		ReadOnly:       false,
		Destructive:    false,
		Execute: func(ctx context.Context, caller Caller, req FastAddInboundReq) (map[string]any, error) {
			rawType := strings.TrimSpace(req.InboundType)
			chainURI := strings.TrimSpace(req.ChainURI)
			hasChainTarget := req.ChainTarget != nil
			outboundTag := strings.TrimSpace(req.OutboundTag)
			chainSourceCount := 0
			if chainURI != "" {
				chainSourceCount++
			}
			if hasChainTarget {
				chainSourceCount++
			}
			if outboundTag != "" {
				chainSourceCount++
			}
			if chainSourceCount > 1 {
				return nil, NewEndpointErr(400, "chain_uri, chain_target, and outbound_tag are mutually exclusive")
			}
			if outboundTag != "" {
				if err := contracts.ValidateOutboundTag(outboundTag); err != nil {
					return nil, NewEndpointErr(400, fmt.Sprintf("invalid outbound_tag: %v", err))
				}
			}
			var (
				inboundType contracts.InboundType
				err         error
			)
			if rawType == "" && (chainURI != "" || hasChainTarget || outboundTag != "") {
				inboundType = contracts.InboundTypeChain
			} else {
				inboundType, err = contracts.NormalizeInboundType(rawType)
				if err != nil {
					return nil, NewEndpointErr(400, err.Error())
				}
			}
			if inboundType == contracts.InboundTypeChain && chainURI == "" && !hasChainTarget && outboundTag == "" {
				return nil, NewEndpointErr(400, "chain_uri, chain_target, or outbound_tag is required when inbound_type is 'chain'")
			}
			if inboundType == contracts.InboundTypeDirect && chainURI != "" {
				return nil, NewEndpointErr(400, "chain_uri must not be specified when inbound_type is 'direct'")
			}
			if inboundType == contracts.InboundTypeDirect && hasChainTarget {
				return nil, NewEndpointErr(400, "chain_target must not be specified when inbound_type is 'direct'")
			}
			if inboundType == contracts.InboundTypeDirect && outboundTag != "" {
				return nil, NewEndpointErr(400, "outbound_tag must not be specified when inbound_type is 'direct'")
			}

			var (
				exitNodeTarget string
				exitCT         contracts.ContainerType
				exitInbound    string
				hostOverride   string
			)
			if hasChainTarget {
				exitNodeTarget = strings.TrimSpace(req.ChainTarget.Node)
				if exitNodeTarget == "" {
					return nil, NewEndpointErr(400, "chain_target.node is required")
				}
				if strings.EqualFold(exitNodeTarget, "all") {
					return nil, NewEndpointErr(400, "chain_target.node cannot be 'all'")
				}
				rawExitCT := strings.TrimSpace(req.ChainTarget.Container)
				if rawExitCT == "" {
					return nil, NewEndpointErr(400, "chain_target.container is required")
				}
				exitCT = contracts.NormalizeContainerType(rawExitCT)
				if exitCT == "" || !exitCT.IsValid() {
					return nil, NewEndpointErr(400, fmt.Sprintf("unsupported chain_target.container: %s", req.ChainTarget.Container))
				}
				exitInbound = strings.TrimSpace(req.ChainTarget.Inbound)
				if exitInbound == "" {
					return nil, NewEndpointErr(400, "chain_target.inbound is required")
				}
				hostOverride = strings.TrimSpace(req.ChainTarget.HostOverride)
				if trimmedTag := strings.TrimSpace(req.Tag); trimmedTag != "" {
					if err := contracts.ValidateInboundTag(trimmedTag); err != nil {
						return nil, NewEndpointErr(400, fmt.Sprintf("invalid tag %q: %v", trimmedTag, err))
					}
				}
			}

			inboundGroups, err := contracts.NormalizeGroups(req.Groups)
			if err != nil {
				return nil, NewEndpointErr(400, fmt.Sprintf("invalid groups: %v", err))
			}
			if req.UploadBps < 0 {
				return nil, NewEndpointErr(400, "upload_bps must be >= 0")
			}
			if req.DownloadBps < 0 {
				return nil, NewEndpointErr(400, "download_bps must be >= 0")
			}

			req.Target = resolveTarget(req.Target, s.Name)
			if req.Protocol == "" {
				req.Protocol = "vless"
			}
			// Resolve transport: prefer "transport" field, fall back to "stream"
			transport := req.Transport
			if transport == "" {
				transport = req.Stream
			}
			// Only default to tcp for protocols that actually use a pluggable transport.
			// hysteria2 and tuic are QUIC-native; anytls is TCP-native with no
			// selectable transport — passing "tcp" triggers a validation error downstream.
			if transport == "" {
				switch strings.ToLower(req.Protocol) {
				case "hysteria2", "tuic", "anytls":
					// leave transport empty
				default:
					transport = "tcp"
				}
			}

			if !fastAddValidProtocols[strings.ToLower(req.Protocol)] {
				return nil, NewEndpointErr(400, fmt.Sprintf("unsupported protocol: %s", req.Protocol))
			}
			// Normalize transport aliases.
			// "quic" is the native transport for hysteria2/tuic — equivalent to leaving it empty.
			// "tcp" is the native transport for anytls — also equivalent to leaving it empty.
			if transport == "quic" {
				switch strings.ToLower(req.Protocol) {
				case "hysteria2", "tuic":
					transport = ""
				}
			}
			if transport == "tcp" && strings.ToLower(req.Protocol) == "anytls" {
				transport = ""
			}
			if transport == "http" {
				transport = "h2"
			}
			// Validate transport (skip for empty, which signals "protocol-native, no transport layer")
			validTransports := map[string]bool{
				"tcp": true, "ws": true, "grpc": true, "httpupgrade": true,
				"xhttp": true, "splithttp": true, "h2": true,
			}
			if transport != "" && !validTransports[transport] {
				if transport == "h3" {
					return nil, NewEndpointErr(400, fmt.Sprintf("transport %q is not supported; use xhttp or splithttp instead", transport))
				}
				return nil, NewEndpointErr(400, fmt.Sprintf("unsupported transport: %s", transport))
			}

			nodes := s.GetTargetNodes(req.Target)
			if len(nodes) == 0 {
				return nil, NewEndpointErr(502, "no available node")
			}

			var exitNode *cluster.Node
			if hasChainTarget {
				exitNodes := s.GetTargetNodes(exitNodeTarget)
				if len(exitNodes) == 0 {
					return nil, NewEndpointErr(502, fmt.Sprintf("no available exit node %q", exitNodeTarget))
				}
				if len(exitNodes) > 1 {
					return nil, NewEndpointErr(400, fmt.Sprintf("chain_target.node %q matched multiple nodes; specify node_id instead", exitNodeTarget))
				}
				exitNode = exitNodes[0]
				for _, entryNode := range nodes {
					if isSameClusterNode(entryNode, exitNode) {
						return nil, NewEndpointErr(400, "self-loop chain_target is not allowed")
					}
				}
				if !exitNode.RegisteredRemote() {
					return nil, NewEndpointErr(502, fmt.Sprintf("exit node %q is not available", exitNode.GetName()))
				}
				if s.GetLocalNode() == nil {
					return nil, NewEndpointErr(500, "local node not initialized")
				}
			}

			// Build extra_params: merge explicit fields + caller-provided map
			extra := make(map[string]string)
			if req.ExtraParams != nil {
				for k, v := range req.ExtraParams {
					extra[k] = v
				}
			}
			// Map convenience fields into extra_params (don't overwrite explicit ones)
			convFields := map[string]string{
				"ws_path": req.WSPath, "grpc_service_name": req.GRPCServiceName,
				"http_path": req.HTTPPath, "http_host": req.HTTPHost,
				"httpupgrade_path": req.HTTPUpgradePath, "httpupgrade_host": req.HTTPUpgradeHost,
				"xhttp_path": req.XHTTPPath, "xhttp_mode": req.XHTTPMode, "xhttp_host": req.XHTTPHost,
				"alpn": req.ALPN,
				"flow": req.Flow,
				// Shadowsocks plugin
				"plugin": req.Plugin, "plugin_mode": req.PluginMode,
				"plugin_host": req.PluginHost, "plugin_path": req.PluginPath,
				"plugin_password": req.PluginPassword, "plugin_version": req.PluginVersion,
				// Hysteria2
				"obfs": req.Obfs, "obfs_password": req.ObfsPassword,
				"up": req.Up, "down": req.Down,
				"masquerade": req.Masquerade,
				// TUIC
				"congestion_controller": req.CongestionController,
				"udp_relay_mode":        req.UDPRelayMode,
				"heartbeat_interval":    req.HeartbeatInterval,
				// AnyTLS (string fields only — int fields handled below)
				"padding_scheme": req.PaddingScheme,
			}
			for k, v := range convFields {
				if v != "" {
					if _, exists := extra[k]; !exists {
						extra[k] = v
					}
				}
			}
			if req.SniffingEnabled {
				if _, exists := extra["sniffing_enabled"]; !exists {
					extra["sniffing_enabled"] = "true"
				}
			}
			if req.SelfSigned {
				if _, exists := extra["self_signed"]; !exists {
					extra["self_signed"] = "true"
				}
			}
			if req.SkipCertVerify {
				if _, exists := extra["skip_cert_verify"]; !exists {
					extra["skip_cert_verify"] = "true"
				}
			}
			if req.PluginTLS {
				extra["plugin_tls"] = "true"
			}
			if req.IgnoreClientBandwidth {
				extra["ignore_client_bandwidth"] = "true"
			}
			if req.ZeroRTTHandshake {
				if _, exists := extra["zero_rtt_handshake"]; !exists {
					extra["zero_rtt_handshake"] = "true"
				}
			}
			if req.DisableSNI {
				if _, exists := extra["disable_sni"]; !exists {
					extra["disable_sni"] = "true"
				}
			}
			// AnyTLS int convenience fields. Skip zeros so mihomo's runtime fallback
			// (≤5s → 30s, see session/client.go:46-51) can take over.
			if req.IdleSessionCheckIntervalSeconds > 0 {
				if _, exists := extra["idle_session_check_interval_seconds"]; !exists {
					extra["idle_session_check_interval_seconds"] = fmt.Sprintf("%d", req.IdleSessionCheckIntervalSeconds)
				}
			}
			if req.IdleSessionTimeoutSeconds > 0 {
				if _, exists := extra["idle_session_timeout_seconds"]; !exists {
					extra["idle_session_timeout_seconds"] = fmt.Sprintf("%d", req.IdleSessionTimeoutSeconds)
				}
			}
			if req.MinIdleSession > 0 {
				if _, exists := extra["min_idle_session"]; !exists {
					extra["min_idle_session"] = fmt.Sprintf("%d", req.MinIdleSession)
				}
			}

			if hasChainTarget {
				return s.executeFastAddWithChainTarget(ctx, req, inboundType, transport, inboundGroups, extra, nodes, exitNode, exitCT, exitInbound, hostOverride)
			}

			rpcClient := client.NewEndNodeClient(nodes, s.GetLocalNode())
			if rpcClient == nil {
				return nil, NewEndpointErr(500, "local node not initialized")
			}
			succList, failedList, _ := rpcClient.ReqToMultiEndNodeServer(ctx, client.FastAddInboundType, &proto.FastAddInboundReq{
				InboundBuilderType: getBuilderType(req.Protocol),
				StreamBuilderType:  getBuilderType(transport), // legacy field for backward compat
				Transport:          transport,                 // new string field
				Port:               req.Port,
				Domain:             req.Domain,
				IsXtls:             req.IsXtls,
				Tag:                req.Tag,
				ContainerType:      req.Container,
				Security:           req.Security,
				RealityTarget:      req.RealityTarget,
				RealityServerNames: req.RealityServerNames,
				RealityShortIds:    req.RealityShortIDs,
				ExtraParams:        extra,
				InboundType:        string(inboundType),
				ChainUri:           chainURI,
				OutboundTag:        outboundTag,
				Groups:             inboundGroups,
				Remark:             strings.TrimSpace(req.Remark),
				UploadBps:          req.UploadBps,
				DownloadBps:        req.DownloadBps,
			}, s.GetClusterToken())
			if len(failedList) != 0 {
				errMsg := client.SanitizeChainURIError(joinFailedList(failedList), chainURI)
				log.Errorf("Err=%s|Target=%s", errMsg, req.Target)
				if outboundTag != "" {
					return nil, NewEndpointErr(classifyFastAddOutboundTagError(errMsg), errMsg)
				}
				return nil, NewEndpointErr(500, errMsg)
			}
			resp := map[string]any{"code": 0, "msg": "ok"}
			if len(nodes) == 1 {
				if rsp, ok := succList[nodes[0].GetName()].(*proto.FastAddInboundRsp); ok && rsp != nil {
					if boundTag := strings.TrimSpace(rsp.GetOutboundTag()); boundTag != "" {
						resp["outbound_tag"] = boundTag
					}
				}
			}
			return resp, nil
		},
	}
}

func (s *HttpServer) executeFastAddWithChainTarget(
	ctx context.Context,
	req FastAddInboundReq,
	inboundType contracts.InboundType,
	transport string,
	inboundGroups []string,
	extra map[string]string,
	nodes []*cluster.Node,
	exitNode *cluster.Node,
	exitCT contracts.ContainerType,
	exitInbound string,
	hostOverride string,
) (map[string]any, error) {
	exitClient := client.NewEndNodeClient([]*cluster.Node{exitNode}, s.GetLocalNode())
	if exitClient == nil {
		return nil, NewEndpointErr(500, "local node not initialized")
	}

	results := make(map[string]map[string]any, len(nodes))
	failedList := make(map[string]string)

	for _, entryNode := range nodes {
		entryTag := strings.TrimSpace(req.Tag)
		if entryTag == "" {
			var tagErr error
			entryTag, tagErr = generateChainTargetTag(req.Protocol)
			if tagErr != nil {
				return nil, NewEndpointErr(500, fmt.Sprintf("generate inbound tag failed: %v", tagErr))
			}
		}

		if !entryNode.RegisteredRemote() {
			msg := fmt.Sprintf("entry node %q is not registered/available", entryNode.GetName())
			if len(nodes) == 1 {
				return nil, NewEndpointErr(502, msg)
			}
			failedList[entryNode.GetName()] = msg
			continue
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
				SourceInboundTag: entryTag,
				HostOverride:     hostOverride,
				Remark:           strings.TrimSpace(req.Remark),
			},
			s.GetClusterToken(),
		)
		if provErr != nil {
			errMsg := client.SanitizeChainURIError(provErr.Error(), "")
			log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s", errMsg, exitNode.GetName())
			if len(nodes) == 1 {
				return nil, NewEndpointErr(classifyProvisionErrStatus(errMsg), errMsg)
			}
			failedList[entryNode.GetName()] = errMsg
			continue
		}
		if len(provFailed) != 0 {
			errMsg := client.SanitizeChainURIError(joinFailedList(provFailed), "")
			log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s", errMsg, exitNode.GetName())
			if len(nodes) == 1 {
				return nil, NewEndpointErr(classifyProvisionErrStatus(errMsg), errMsg)
			}
			failedList[entryNode.GetName()] = errMsg
			continue
		}
		provRsp, ok := provSucc[exitNode.GetName()].(*proto.ProvisionChainRelayRsp)
		if !ok || provRsp == nil || strings.TrimSpace(provRsp.GetRelayId()) == "" || strings.TrimSpace(provRsp.GetOutboundUri()) == "" {
			errMsg := "provision chain relay returned invalid response"
			log.Errorf("Err=%s|OpType=provisionChainRelay|ExitNode=%s", errMsg, exitNode.GetName())
			if len(nodes) == 1 {
				return nil, NewEndpointErr(http.StatusBadGateway, errMsg)
			}
			failedList[entryNode.GetName()] = errMsg
			continue
		}

		// Step 2: Create chained inbound on entryNode bound 1:1 to the provisioned relay.
		chainRefProto := &proto.ChainRef{
			ExitNodeId:     firstNonEmptyHTTP(provRsp.GetExitNodeId(), exitNode.GetNodeId()),
			ExitNodeName:   firstNonEmptyHTTP(provRsp.GetExitNodeName(), exitNode.GetName()),
			ExitContainer:  string(exitCT),
			ExitInboundTag: exitInbound,
			RelayId:        provRsp.GetRelayId(),
		}
		entryClient := client.NewEndNodeClient([]*cluster.Node{entryNode}, s.GetLocalNode())
		addSucc, addFailed, addErr := entryClient.ReqToMultiEndNodeServer(
			ctx,
			client.FastAddInboundType,
			&proto.FastAddInboundReq{
				InboundBuilderType: getBuilderType(req.Protocol),
				StreamBuilderType:  getBuilderType(transport),
				Transport:          transport,
				Port:               req.Port,
				Domain:             req.Domain,
				IsXtls:             req.IsXtls,
				Tag:                entryTag,
				ContainerType:      req.Container,
				Security:           req.Security,
				RealityTarget:      req.RealityTarget,
				RealityServerNames: req.RealityServerNames,
				RealityShortIds:    req.RealityShortIDs,
				ExtraParams:        extra,
				InboundType:        string(inboundType),
				ChainUri:           provRsp.GetOutboundUri(),
				Groups:             inboundGroups,
				Remark:             strings.TrimSpace(req.Remark),
				ChainRef:           chainRefProto,
				UploadBps:          req.UploadBps,
				DownloadBps:        req.DownloadBps,
			},
			s.GetClusterToken(),
		)

		// Step 3: Roll back exitNode relay synchronously if entryNode failed.
		if addErr != nil || len(addFailed) != 0 || len(addSucc) == 0 {
			rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, rbFailed, rbErr := exitClient.ReqToMultiEndNodeServer(
				rbCtx,
				client.RevokeChainRelayReqType,
				&proto.RevokeChainRelayReq{RelayId: provRsp.GetRelayId()},
				s.GetClusterToken(),
			)
			rbCancel()
			if rbErr != nil || len(rbFailed) > 0 {
				log.Warn("rollback chain relay failed after entry FastAddInbound error",
					"relay_id", provRsp.GetRelayId(),
					"exit_node", exitNode.GetName(),
					"err", rbErr,
					"failed", rbFailed,
				)
			}

			var step2Err string
			switch {
			case addErr != nil:
				step2Err = client.SanitizeChainURIError(addErr.Error(), provRsp.GetOutboundUri())
			case len(addFailed) != 0:
				step2Err = client.SanitizeChainURIError(joinFailedList(addFailed), provRsp.GetOutboundUri())
			default:
				step2Err = fmt.Sprintf("node: %s > err: entry node failed without response", entryNode.GetName())
			}
			log.Errorf("Err=%s|Target=%s", step2Err, entryNode.GetName())
			if len(nodes) == 1 {
				return nil, NewEndpointErr(500, step2Err)
			}
			failedList[entryNode.GetName()] = step2Err
			continue
		}

		chainRefOut := &contracts.ChainRef{
			ExitNodeID:     chainRefProto.GetExitNodeId(),
			ExitNodeName:   chainRefProto.GetExitNodeName(),
			ExitContainer:  chainRefProto.GetExitContainer(),
			ExitInboundTag: chainRefProto.GetExitInboundTag(),
			RelayID:        chainRefProto.GetRelayId(),
		}
		boundTag := ""
		if addRsp, ok := addSucc[entryNode.GetName()].(*proto.FastAddInboundRsp); ok && addRsp != nil {
			boundTag = strings.TrimSpace(addRsp.GetOutboundTag())
		}
		if len(nodes) == 1 {
			out := map[string]any{
				"code":      0,
				"msg":       "ok",
				"tag":       entryTag,
				"chain_ref": chainRefOut,
			}
			if boundTag != "" {
				out["outbound_tag"] = boundTag
			}
			return out, nil
		}
		entryRes := map[string]any{
			"tag":       entryTag,
			"chain_ref": chainRefOut,
		}
		if boundTag != "" {
			entryRes["outbound_tag"] = boundTag
		}
		results[entryNode.GetName()] = entryRes
	}

	if len(failedList) != 0 {
		errMsg := joinFailedList(failedList)
		log.Errorf("Err=%s|Target=%s", errMsg, req.Target)
		return nil, NewEndpointErr(500, errMsg)
	}
	return map[string]any{
		"code":    0,
		"msg":     "ok",
		"results": results,
	}, nil
}

func isSameClusterNode(a, b *cluster.Node) bool {
	if a == nil || b == nil {
		return false
	}
	if a == b {
		return true
	}
	if idA, idB := strings.TrimSpace(a.GetNodeId()), strings.TrimSpace(b.GetNodeId()); idA != "" && idB != "" {
		return idA == idB
	}
	return strings.TrimSpace(a.GetName()) != "" && strings.TrimSpace(a.GetName()) == strings.TrimSpace(b.GetName())
}

func generateChainTargetTag(protocol string) (string, error) {
	var raw [3]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	protoPart := strings.ToLower(strings.TrimSpace(protocol))
	if protoPart == "" {
		protoPart = "vless"
	}
	return fmt.Sprintf("chain-%s-%s", protoPart, hex.EncodeToString(raw[:])), nil
}

func classifyFastAddOutboundTagError(errMsg string) int {
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "outbound") && strings.Contains(lower, "not found"):
		return http.StatusNotFound
	case strings.Contains(lower, "does not support"),
		strings.Contains(lower, "invalid outbound_tag"),
		strings.Contains(lower, "invalid tag"),
		strings.Contains(lower, "invalid groups"),
		strings.Contains(lower, "forbids"),
		strings.Contains(lower, "must not"),
		strings.Contains(lower, "mutually exclusive"),
		strings.Contains(lower, "must be 127.0.0.1"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func classifyProvisionErrStatus(errMsg string) int {
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "nesting"),
		strings.Contains(lower, "disabled"),
		strings.Contains(lower, "not found"),
		strings.Contains(lower, "not enabled"),
		strings.Contains(lower, "does not support"),
		strings.Contains(lower, "is required"),
		strings.Contains(lower, "invalid"):
		return http.StatusBadRequest
	case strings.Contains(lower, "rpc error:"),
		strings.Contains(lower, "connection"),
		strings.Contains(lower, "deadline exceeded"),
		strings.Contains(lower, "unavailable"),
		strings.Contains(lower, "eof"):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func firstNonEmptyHTTP(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (handler *FastAddInboundHandler) handlerFunc(c *gin.Context) {
	endpointHandlerFunc(handler.getHttpServer().fastAddInboundEndpoint())(c)
}

func (handler *FastAddInboundHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *FastAddInboundHandler) getRelativePath() string { return "/inbound/fast" }

func (handler *FastAddInboundHandler) help() string {
	return fastAddInboundHelp
}

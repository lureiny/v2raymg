package appconfig

import (
	"fmt"
	"os"
	"strings"

	certmgmtservice "github.com/lureiny/v2raymg/pkg/certmgmt/service"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"gopkg.in/yaml.v3"
)

// LogConfig holds logging configuration.
type LogConfig struct {
	// Level is the minimum log level: debug, info, warn, error. Default: info.
	Level string `yaml:"level" json:"level"`
	// Format is the output format: text or json. Default: text.
	Format string `yaml:"format" json:"format"`
	// Output is the output target: stdout, stderr, or a file path. Default: stdout.
	Output string `yaml:"output" json:"output"`
	// AddSource includes caller file and line number in log output. Default: false.
	AddSource bool `yaml:"add_source" json:"add_source"`
}

// ApplyToLogger builds a log.Logger from LogConfig.
// Zero values fall back to defaults (info level, text format, stdout).
func (c LogConfig) ApplyToLogger() log.Logger {
	var opts []log.Option

	switch c.Level {
	case "debug":
		opts = append(opts, log.WithLevel(log.LevelDebug))
	case "warn":
		opts = append(opts, log.WithLevel(log.LevelWarn))
	case "error":
		opts = append(opts, log.WithLevel(log.LevelError))
	default:
		opts = append(opts, log.WithLevel(log.LevelInfo))
	}

	switch c.Format {
	case "json":
		opts = append(opts, log.WithFormat(log.FormatJSON))
	default:
		opts = append(opts, log.WithFormat(log.FormatText))
	}

	switch c.Output {
	case "", "stdout":
		opts = append(opts, log.WithOutput(os.Stdout))
	case "stderr":
		opts = append(opts, log.WithOutput(os.Stderr))
	default:
		// treat as file path
		if f, err := os.OpenFile(c.Output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
			opts = append(opts, log.WithOutput(f))
		}
	}

	opts = append(opts, log.WithAddSource(c.AddSource))

	return log.New(opts...)
}

// StoreConfig holds persistence configuration.
type StoreConfig struct {
	// DSN is the SQLite database file path (e.g. "/var/lib/v2raymg/data.db").
	DSN string `yaml:"dsn" json:"dsn"`
}

// SubscriptionConfig holds subscription-related configuration.
type SubscriptionConfig struct {
	// RemoteURLs is a list of remote subscription URLs to fetch and merge.
	// Each URL should return a base64-encoded list of proxy URIs (common format).
	RemoteURLs []string `yaml:"remote_urls" json:"remote_urls"`

	// ClashTemplateURLs is the ordered list of external Clash sub-converter
	// template services queried (with a throwaway node) to obtain a full Clash
	// config skeleton (proxy-groups/rules) that generated proxies are injected
	// into. They are tried in order; the first that responds wins. Each entry
	// must contain a single "%s" placeholder, replaced with the URL-encoded
	// trigger subscription. There is deliberately no built-in default — the
	// recommended public services live in config.example.yaml. When this list is
	// empty (or every URL fails), /sub degrades to a built-in minimal template
	// instead of failing the request.
	ClashTemplateURLs []string `yaml:"clash_template_urls" json:"clash_template_urls"`
	// EnableUserInfoHeader controls whether the /sub response carries the
	// Subscription-Userinfo header (upload/download/total/expire). Default: true.
	// When enabled, upload/download are aggregated from all target nodes; total
	// and expire are read from the access node only (see sub_handler.go for the
	// caveat about per-node config divergence).
	EnableUserInfoHeader bool `yaml:"enable_userinfo_header" json:"enable_userinfo_header"`

	// UserinfoHeaderFormat customises the Subscription-Userinfo header schema.
	// ${var} placeholders are expanded against a fixed variable set; see the
	// http handler (sub_userinfo_format.go) for the catalogue. When empty the
	// handler falls back to its built-in default.
	UserinfoHeaderFormat string `yaml:"userinfo_header_format" json:"userinfo_header_format"`
}

// StaticNodeConfig is one bootstrap address.
//
// There is no name field. A seed says WHERE to dial and nothing else: each node
// is identified by its own persistent id, and it reports its own name in the
// first response, so a label typed here could only ever be an unverified guess
// presented as fact. A `name:` key left over in an existing config is accepted
// and silently dropped — decoding is lenient, so upgrades need no edit.
//
// Two spellings are accepted. The URL form carries the transport, which a bare
// host/port cannot — a seed pointing at a peer behind a TLS-terminating reverse
// proxy has to say so, or the first dial goes out in plaintext and fails:
//
//	static_nodes:
//	  - "grpcs://node2.example.com:443"
//	  - "grpc://node3.internal"          # port defaults to 80
//	  - host: node4.internal             # original form, still exact
//	    port: 9090
type StaticNodeConfig struct {
	Host string `yaml:"host" json:"host"`
	Port int32  `yaml:"port" json:"port"`
	// TLS dials this seed over TLS. Only reachable through the URL form; the
	// mapping form has always meant plaintext and continues to.
	TLS bool `yaml:"tls" json:"tls"`
}

// UnmarshalYAML accepts either a URL scalar or the original mapping.
//
// The mapping branch uses a type alias to shed this method, otherwise decoding
// the mapping would call back into UnmarshalYAML forever.
func (s *StaticNodeConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		addr, err := ParseClusterAddr(raw)
		if err != nil {
			return err
		}
		s.Host, s.Port, s.TLS = addr.Host, addr.Port, addr.TLS
		return nil
	}

	type plain StaticNodeConfig
	var p plain
	if err := value.Decode(&p); err != nil {
		return err
	}
	*s = StaticNodeConfig(p)
	return nil
}

// ReverseProxyConfig tells a node it is running behind a reverse proxy, so it
// advertises the proxy's address to peers instead of its own.
//
// Only the cluster plane is covered for now. The management API is fronted by
// reverse-proxying http_port directly, which needs nothing from this side.
type ReverseProxyConfig struct {
	// GrpcAddr is the address peers should dial to reach this node's gRPC
	// server, as "grpc://host:port" or "grpcs://host:port". Empty means no
	// reverse proxy: the node advertises proxy_host + rpc_port, exactly as
	// before.
	//
	// The node's own server is unaffected — it keeps listening in plaintext on
	// end_node.listen:rpc_port. A grpcs:// value describes TLS terminated by
	// the proxy, not TLS spoken by this process.
	GrpcAddr string `yaml:"grpc_addr" json:"grpc_addr"`
}

// ClusterConfig holds cluster membership and authentication configuration.
type ClusterConfig struct {
	// Token is the shared secret that both authenticates cluster members and keys
	// (via HKDF) all end<->end gRPC traffic. It is the ONLY membership boundary —
	// the former `name` field was a second, cosmetic factor and was removed in
	// 2026-07 along with the center node.
	Token string `yaml:"token" json:"token"`
	// HeartbeatIntervalSec is how often this node heartbeats to every cluster peer.
	// Default 10s when unset (0).
	//
	// It is the clock the whole cluster plane runs on: node liveness
	// (cluster.NodeTimeOut, 60s), directory convergence, and cluster-user sync all
	// advance one step per interval. Raising it cuts steady-state chatter on large
	// clusters at the cost of slower failure detection — do not raise it past
	// NodeTimeOut/2 or peers will expire between beats. Integration tests drop it
	// to 1s so multi-round convergence assertions finish in seconds.
	HeartbeatIntervalSec int `yaml:"heartbeat_interval_sec" json:"heartbeat_interval_sec"`
	// NodeSumSync enables node-directory delta sync on the end<->end heartbeat.
	// When on (the default), a heartbeat carries only a digest of the sender's
	// node set and the full directory is exchanged just once per disagreement,
	// instead of on every tick — the difference between O(N) and O(1) bytes per
	// heartbeat, i.e. O(N^2) and O(N) per node per round.
	//
	// Turning it off restores the previous behaviour on both sides (this node
	// stops sending a digest, and answers every heartbeat with the full map),
	// which is safe to do on one node at a time: a peer that receives no digest
	// is treated as legacy and keeps getting the full directory.
	NodeSumSync bool `yaml:"node_sum_sync" json:"node_sum_sync"`
	// StaticNodes seeds discovery. It is the ONLY bootstrap path since the center
	// node was removed in 2026-07, and it is strictly better than the center was:
	// a static peer is never reclaimed by the node timeout (see Node.isLocal), and
	// registration is bidirectional, so a seed learns the joining node at once
	// rather than on its own next tick. A node with no static peers and an empty
	// persisted directory can never discover anyone.
	StaticNodes []StaticNodeConfig `yaml:"static_nodes" json:"static_nodes"`
}

// NodeConfig holds the node identity and listen configuration.
type NodeConfig struct {
	// Listen is the network interface to bind (e.g. "0.0.0.0" or "127.0.0.1").
	Listen string `yaml:"listen" json:"listen"`
	// RpcPort is the gRPC server port.
	RpcPort int `yaml:"rpc_port" json:"rpc_port"`
	// Name is the unique node name within the cluster.
	Name string `yaml:"name" json:"name"`
	// ProxyHost is the public hostname/IP used in subscription links and metric labels.
	ProxyHost string `yaml:"proxy_host" json:"proxy_host"`
}

// DefaultPingRemoteUpdateInterval is the default reload interval in seconds
// for "remote" ping node sources when UpdateInterval is unset (0).
const DefaultPingRemoteUpdateInterval = 300

// PingNodeSource defines a source for loading ping nodes.
type PingNodeSource struct {
	// Type is the source type: "file" or "remote".
	Type string `yaml:"type" json:"type"`
	// Source is the file path (for "file") or URL (for "remote").
	Source string `yaml:"source" json:"source"`
	// UpdateInterval is the reload interval in seconds for "remote" sources.
	// Default: 300 (5 minutes). Ignored for "file" type.
	UpdateInterval int `yaml:"update_interval" json:"update_interval"`
}

// EffectiveUpdateInterval returns the reload interval in seconds for a remote
// source, defaulting to DefaultPingRemoteUpdateInterval (300s) when unset (0).
func (s PingNodeSource) EffectiveUpdateInterval() int {
	if s.UpdateInterval == 0 {
		return DefaultPingRemoteUpdateInterval
	}
	return s.UpdateInterval
}

// PingConfig holds ping checker configuration.
// Probing is enabled by default at startup (both EnableICMPPing and EnableTCPPing
// default to true) and can be started or stopped dynamically at runtime via
// PUT /api/pingCheck.
type PingConfig struct {
	// EnableICMPPing enables local ICMP ping probing at startup (requires root/privileges).
	// Default: true. Runtime probing can also be started/stopped via PUT /api/pingCheck.
	EnableICMPPing bool `yaml:"enable_icmp_ping" json:"enable_icmp_ping"`
	// ICMPPingInterval is the interval between ICMP pings in seconds. Default: 5.
	ICMPPingInterval int `yaml:"icmp_ping_interval" json:"icmp_ping_interval"`
	// ICMPPingTimeout is the ICMP ping timeout in seconds. Default: 1.
	ICMPPingTimeout int `yaml:"icmp_ping_timeout" json:"icmp_ping_timeout"`
	// EnableTCPPing enables TCP-based latency probing at startup.
	// Default: true. Runtime probing can also be started/stopped via PUT /api/pingCheck.
	EnableTCPPing bool `yaml:"enable_tcp_ping" json:"enable_tcp_ping"`
	// TCPPingInterval is the interval between TCP pings in seconds. Default: 5.
	TCPPingInterval int `yaml:"tcp_ping_interval" json:"tcp_ping_interval"`
	// TCPPingTimeout is the TCP ping timeout in seconds. Default: 1.
	TCPPingTimeout int `yaml:"tcp_ping_timeout" json:"tcp_ping_timeout"`
	// NodeSources defines where to load ping nodes from.
	// Multiple sources are supported; later sources override earlier ones by host.
	// Default: [{type: "file", source: "./config/ping_nodes.yaml"}].
	NodeSources []PingNodeSource `yaml:"node_sources" json:"node_sources"`
}

// MCPConfig holds embedded MCP server settings.
type MCPConfig struct {
	// Enabled controls whether the embedded Streamable HTTP MCP endpoint (/mcp)
	// is mounted on the HTTP management server. Default: false.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ReadOnly restricts the MCP server to read-only tools when true. Default: true.
	ReadOnly bool `yaml:"read_only" json:"read_only"`
}

// EndNodeConfig holds End Node specific configuration.
type EndNodeConfig struct {
	NodeConfig `yaml:",inline"`
	// Cluster holds cluster membership settings.
	Cluster ClusterConfig `yaml:"cluster" json:"cluster"`
	// OnlyGateway enables gateway-only mode: the node forwards traffic but does not
	// expose proxy services itself.
	OnlyGateway bool `yaml:"only_gateway" json:"only_gateway"`
	// Ping holds ping checker configuration.
	Ping PingConfig `yaml:"ping" json:"ping"`
	// ReverseProxy declares that this node sits behind a reverse proxy. See
	// ResolveAdvertise.
	ReverseProxy ReverseProxyConfig `yaml:"reverse_proxy" json:"reverse_proxy"`
	// HttpPort is the HTTP management interface port.
	HttpPort int `yaml:"http_port" json:"http_port"`
	// HttpListen overrides the listen address for the HTTP management server on
	// this node alone, so a cluster can publish the management API on one node
	// and keep it unreachable on the rest.
	//
	// Empty inherits Listen. Resolution and the reasoning live on
	// ResolveHTTPListen — do not restate the rule here, that is how this comment
	// and the code came to disagree for six releases.
	HttpListen string `yaml:"http_listen" json:"http_listen"`
	// HttpToken is the HTTP management interface authentication token.
	HttpToken string `yaml:"http_token" json:"http_token"`
	// JWTSecret is the signing key for JWT tokens issued by POST /login.
	// Should be a random string of at least 32 bytes. Do not commit to version control.
	JWTSecret string `yaml:"jwt_secret" json:"jwt_secret"`
	// JWTExpireHours is the JWT token expiry in hours. Default: 24.
	JWTExpireHours int `yaml:"jwt_expire_hours" json:"jwt_expire_hours"`
	// EnablePrometheus enables the Prometheus metrics endpoint.
	EnablePrometheus bool `yaml:"enable_prometheus" json:"enable_prometheus"`
	// MCP holds embedded MCP server settings.
	MCP MCPConfig `yaml:"mcp" json:"mcp"`
	// MonitorInterfaces is an optional list of network interface names to use for
	// bandwidth speed monitoring (e.g. ["eth0", "ens3"]).
	// When empty, the interface with the default route is detected automatically.
	// If auto-detection fails, all non-loopback interfaces are summed (fallback).
	MonitorInterfaces []string `yaml:"monitor_interfaces" json:"monitor_interfaces"`
	// AllowLoopbackChainTarget controls whether chain_uri targets pointing to
	// loopback addresses (127.0.0.0/8, ::1, localhost) are permitted. Default: false.
	// Local management and allocated ports remain unconditionally blocked even when true.
	AllowLoopbackChainTarget bool `yaml:"allow_loopback_chain_target" json:"allow_loopback_chain_target"`
}

// defaultHTTPListen applies only when BOTH http_listen and listen are empty.
// Binding an empty host would mean every interface, which is the wrong thing to
// do by accident, so an unconfigured node keeps its management API local.
const defaultHTTPListen = "127.0.0.1"

// ResolveHTTPListen returns the address the HTTP management server binds.
//
// http_listen is a per-node override for the management API alone. When it is
// unset the HTTP server inherits end_node.listen, so both listeners share a host
// unless an operator separates them deliberately.
//
// To keep the management API off a node — the usual arrangement, where one node
// in a cluster publishes the API and the rest do not — set http_listen to
// 127.0.0.1 there. Leaving it unset on a node whose listen is 0.0.0.0 publishes
// the management API on that node; the startup path warns when that happens by
// inheritance rather than by explicit choice, since that is the case an operator
// is most likely not to have intended.
func (c *EndNodeConfig) ResolveHTTPListen() string {
	if c.HttpListen != "" {
		return c.HttpListen
	}
	if c.Listen != "" {
		return c.Listen
	}
	return defaultHTTPListen
}

// ResolveAdvertise returns the address peers must dial to reach this node's
// gRPC server — which is not necessarily the address it listens on.
//
// With no reverse_proxy configured this is proxy_host + rpc_port over plaintext,
// byte-for-byte what every release before 2.10 advertised. With one configured,
// it is the proxy's address and scheme, and the node's own listener is left
// alone: the proxy terminates TLS and forwards plaintext h2c to it.
//
// Peers key the directory by node_id (2.8), so a node that starts advertising a
// different address updates its existing entry in place rather than racing a
// stale one — which is what makes changing this safe at runtime.
func (c *EndNodeConfig) ResolveAdvertise() (ClusterAddr, error) {
	if raw := strings.TrimSpace(c.ReverseProxy.GrpcAddr); raw != "" {
		addr, err := ParseClusterAddr(raw)
		if err != nil {
			return ClusterAddr{}, fmt.Errorf("end_node.reverse_proxy.grpc_addr: %w", err)
		}
		return addr, nil
	}
	// An empty proxy_host is not rejected here. Validate already requires one
	// when rpc_port >= 1000, and a single node running with the cluster plane
	// switched off has nothing to advertise to — failing here would refuse to
	// start a configuration that has always been legal.
	return ClusterAddr{TLS: false, Host: c.ProxyHost, Port: int32(c.RpcPort)}, nil
}

// HTTPListenIsInherited reports whether the HTTP listener took its address from
// end_node.listen because http_listen was not set. Distinguishes "the operator
// asked for this" from "the operator did not say", which is the difference
// between an expected exposure and an accidental one.
func (c *EndNodeConfig) HTTPListenIsInherited() bool {
	return c.HttpListen == "" && c.Listen != ""
}

// HTTPIsPubliclyReachable reports whether the resolved HTTP listen address
// accepts connections from outside this host. Used to log the management API's
// exposure at startup: in a cluster where only one node is meant to publish it,
// the useful question is "which nodes are exposed", and that should not require
// reading every node's config to answer.
func (c *EndNodeConfig) HTTPIsPubliclyReachable() bool {
	switch c.ResolveHTTPListen() {
	case "127.0.0.1", "::1", "localhost", "127.0.0.1/8":
		return false
	default:
		// Includes 0.0.0.0, ::, and any specific non-loopback interface IP.
		return true
	}
}

// ClusterUserConfig controls the ClusterUser sync layer and placement controller behaviour.
type ClusterUserConfig struct {
	// Enabled enables the ClusterUser sync layer and placement controller. Default: true.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// SyncIntervalSec is the heartbeat delta-sync period in seconds. Default: 5.
	SyncIntervalSec int `yaml:"sync_interval_sec" json:"sync_interval_sec"`
	// BootstrapFromLocal controls whether the node imports existing usermgr users
	// when cluster_users is empty for the first time. Default: true.
	BootstrapFromLocal bool `yaml:"bootstrap_from_local" json:"bootstrap_from_local"`
	// DefaultGroup is the default group name. Default: "default".
	DefaultGroup string `yaml:"default_group" json:"default_group"`
}

// DefaultClusterUserConfig returns the default values for ClusterUserConfig.
func DefaultClusterUserConfig() ClusterUserConfig {
	return ClusterUserConfig{
		Enabled:            true,
		SyncIntervalSec:    5,
		BootstrapFromLocal: true,
		DefaultGroup:       "default",
	}
}

// AppConfig is the top-level configuration for the v2raymg proxy refactor stack.
// It is loaded from a YAML or JSON file and used to initialize all subsystems.
type AppConfig struct {
	// NodeType is the node role: "center" or "end". Default: "end".
	NodeType     string                       `yaml:"node_type"    json:"node_type"`
	Log          LogConfig                    `yaml:"log"          json:"log"`
	Store        StoreConfig                  `yaml:"store"        json:"store"`
	Forward      forward.PortAllocatorConfig  `yaml:"forward"      json:"forward"`
	CertMgmt     certmgmtservice.Config       `yaml:"cert_mgmt"    json:"cert_mgmt"`
	Containers   container.ContainerMgrConfig `yaml:"containers"   json:"containers"`
	Subscription SubscriptionConfig           `yaml:"subscription" json:"subscription"`
	EndNode      EndNodeConfig                `yaml:"end_node"     json:"end_node"`
	ClusterUser  ClusterUserConfig            `yaml:"cluster_user" json:"cluster_user"`
}

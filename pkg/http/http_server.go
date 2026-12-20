package http

import (
	"context"
	"errors"
	"fmt"
	"net"
	stdhttp "net/http"
	"strconv"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	rpcserver "github.com/lureiny/v2raymg/pkg/rpc/server"
	"github.com/lureiny/v2raymg/pkg/store"
)

// HttpServerConfig holds HTTP server configuration.
type HttpServerConfig struct {
	Listen         string
	Port           int
	Token          string
	Name           string
	JWTSecret      string
	JWTExpireHours int
	// EnableSubUserInfoHeader controls whether /sub responses carry the
	// Subscription-Userinfo header. See SubHandler for the upload/download
	// aggregation behaviour.
	EnableSubUserInfoHeader bool
	// SubUserInfoHeaderFormat is the node-config override of the
	// Subscription-Userinfo header schema. Empty falls back to the built-in
	// DefaultSubUserInfoFormat. Per-request ?sub_userinfo_format= overrides
	// this value.
	SubUserInfoHeaderFormat string
	// EnableMCP controls whether the embedded Streamable HTTP MCP server (/mcp)
	// is enabled.
	EnableMCP bool
	// MCPReadOnly restricts the embedded MCP server to read-only tools when true.
	MCPReadOnly bool
}

// ClusterNodes provides node lookup for routing HTTP requests to cluster members.
type ClusterNodes interface {
	GetNodesWithFilter(f cluster.NodeFilter) []*cluster.Node
	GetClusterToken() string
}

// CertReader provides read access to local certificate files.
// It is a subset of the full CertManager interface, used only by TransferCertHandler.
type CertReader interface {
	// GetCertFiles returns the cert file path and key file path for the given domain.
	// Returns ("", "", false) if not found.
	GetCertFiles(domain string) (certFile, keyFile string, ok bool)
}

// ChainRelayAuthChecker validates auth tokens minted for cluster-internal
// chain relays (e.g. Hysteria2 downstream authentication).
type ChainRelayAuthChecker interface {
	ValidateAuthToken(ct contracts.ContainerType, inboundTag, token string) (string, bool)
}

var GlobalHttpServer = &HttpServer{}

type HttpServer struct {
	RestfulServer           *gin.Engine
	Host                    string
	Port                    int
	Name                    string
	token                   string
	jwtSecret               string
	jwtExpireHours          int
	handlersMap             map[string]HttpHandlerInterface
	certReader              CertReader
	clusterNodes            ClusterNodes
	localNode               *cluster.LocalNode
	userLister              UserLister
	containerMgr            *container.ContainerMgr
	chainRelayAuth          ChainRelayAuthChecker
	oneTimeSubTokenStore    store.OneTimeSubTokenStore
	clusterEnabled          bool
	enableSubUserInfoHeader bool
	subUserInfoHeaderFormat string
	EnableMCP               bool
	MCPReadOnly             bool
	mcpRegistrars           []mcpToolRegistrar

	srvMu   sync.Mutex
	srv     *stdhttp.Server
	stopped bool
}

// Init initializes the HttpServer with config and dependencies.
func (s *HttpServer) Init(cfg HttpServerConfig, localNode *cluster.LocalNode, clusterNodes ClusterNodes, certReader CertReader, userLister UserLister, clusterEnabled bool) {
	s.srvMu.Lock()
	s.srv = nil
	s.stopped = false
	s.srvMu.Unlock()

	s.Host = cfg.Listen
	s.Port = cfg.Port
	s.token = cfg.Token
	s.Name = cfg.Name
	s.jwtSecret = cfg.JWTSecret
	s.jwtExpireHours = cfg.JWTExpireHours
	s.localNode = localNode
	s.clusterNodes = clusterNodes
	s.certReader = certReader
	s.userLister = userLister
	s.clusterEnabled = clusterEnabled
	s.enableSubUserInfoHeader = cfg.EnableSubUserInfoHeader
	s.subUserInfoHeaderFormat = cfg.SubUserInfoHeaderFormat
	s.EnableMCP = cfg.EnableMCP
	s.MCPReadOnly = cfg.MCPReadOnly
	s.registerRoutes()
}

// GetLocalNode returns the local cluster node identity.
func (s *HttpServer) GetLocalNode() *cluster.LocalNode {
	return s.localNode
}

func (s *HttpServer) SetName(name string) {
	s.Name = name
}

// SetContainerMgr injects a local ContainerMgr for HTTP handlers (e.g. AuthHysteria2).
func (s *HttpServer) SetContainerMgr(cm *container.ContainerMgr) {
	s.containerMgr = cm
}

// SetChainRelayAuth injects the chain relay auth checker used by AuthHysteria2.
func (s *HttpServer) SetChainRelayAuth(c ChainRelayAuthChecker) {
	s.chainRelayAuth = c
}

// SetOneTimeSubTokenStore injects the node-local store for one-time subscription tokens.
func (s *HttpServer) SetOneTimeSubTokenStore(st store.OneTimeSubTokenStore) {
	s.oneTimeSubTokenStore = st
}

func (s *HttpServer) getContainerMgr() *container.ContainerMgr {
	if s.containerMgr != nil {
		return s.containerMgr
	}
	if srv := rpcserver.GetEndNodeServer(); srv != nil {
		return srv.ContainerMgr()
	}
	return nil
}

// Listen binds the HTTP listener synchronously so a bind failure can fail-fast
// instead of being swallowed by gin's Engine.Run running in a goroutine (which
// discarded its error, leaving a management-plane-less zombie node).
func (s *HttpServer) Listen() (net.Listener, error) {
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("http listen %s: %w", addr, err)
	}
	return lis, nil
}

// Serve runs the gin engine on an already-bound listener and blocks.
func (s *HttpServer) Serve(lis net.Listener) {
	srv := &stdhttp.Server{
		Handler: s.RestfulServer,
	}
	s.srvMu.Lock()
	if s.stopped {
		s.srvMu.Unlock()
		_ = lis.Close()
		return
	}
	s.srv = srv
	s.srvMu.Unlock()

	log.Info("http server starting", "host", s.Host, "port", s.Port)
	if err := srv.Serve(lis); err != nil && !errors.Is(err, stdhttp.ErrServerClosed) {
		log.Error("http server exited", "err", err)
	}
}

// Shutdown gracefully shuts down the HTTP server without interrupting active
// connections until ctx expires. Safe to call before Serve or multiple times.
func (s *HttpServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.srvMu.Lock()
	s.stopped = true
	srv := s.srv
	s.srvMu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// GetTargetNodes returns the nodes to route an HTTP request to based on the target param.
//
// target matches a node name or, since the directory became identity-keyed, a
// node_id. Names remain the everyday way to address a node and the key of every
// fan-out response, but they are operator-supplied and no longer guaranteed
// unique — two nodes misconfigured with the same one now coexist instead of one
// being refused registration. Accepting the id gives a caller an unambiguous
// handle for exactly that case; /api/node reports it alongside the name.
func (s *HttpServer) GetTargetNodes(target string) []*cluster.Node {
	if target == "" {
		target = s.Name
	}
	if target == "all" {
		return s.clusterNodes.GetNodesWithFilter(func(n *cluster.Node) bool {
			return n.IsSelf() || n.IsValid()
		})
	}
	return s.clusterNodes.GetNodesWithFilter(func(n *cluster.Node) bool {
		if !n.IsValid() && !n.IsSelf() {
			return false
		}
		return n.GetName() == target || (n.GetNodeId() != "" && n.GetNodeId() == target)
	})
}

// GetClusterToken returns the cluster token for gRPC calls.
func (s *HttpServer) GetClusterToken() string {
	return s.clusterNodes.GetClusterToken()
}

func (s *HttpServer) RegisterHandler(handler HttpHandlerInterface, method string) {
	if s.handlersMap == nil {
		s.handlersMap = make(map[string]HttpHandlerInterface)
	}
	relativePath := handler.getRelativePath()
	handler.setHttpServer(s)
	key := method + " " + relativePath
	s.handlersMap[key] = handler
	handlers := handler.getHandlers()
	switch method {
	case "GET":
		s.RestfulServer.GET(relativePath, handlers...)
	case "POST":
		s.RestfulServer.POST(relativePath, handlers...)
	case "PUT":
		s.RestfulServer.PUT(relativePath, handlers...)
	case "DELETE":
		s.RestfulServer.DELETE(relativePath, handlers...)
	}
}

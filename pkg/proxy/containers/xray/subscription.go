package xray

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

// isUserNotFoundError checks if the error indicates user doesn't exist in this inbound.
// Returns true only for "user not found" semantic errors that should be skipped.
// Match pattern: "user %s not found in inbound %s" from XrayInbound.GetSub
func isUserNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	// Must start with "user " to distinguish from credential errors like
	// "default client uuid not found for inbound %s"
	return strings.HasPrefix(errMsg, "user ") && strings.Contains(errMsg, "not found") && strings.Contains(errMsg, "inbound")
}

// Verify Executor implements SubscriptionProvider.
var _ container.SubscriptionProvider = (*Executor)(nil)

// UserPortMapperGetter is the interface to get UserPortMapper for subscription port lookup.
type UserPortMapperGetter interface {
	GetUserPortMapper() usermanager.UserPortMapper
}

// GetUserSubscriptions generates subscription specs for a user across all inbounds.
// Each inbound that has the user in its internal mapping produces one SubscriptionSpec with a populated URI.
// This uses UserManager's port mapping as the authoritative source for forward ports.
func (e *Executor) GetUserSubscriptions(req contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	if req.User.Username == "" {
		return nil, fmt.Errorf("username is required")
	}
	if strings.TrimSpace(req.Host) == "" {
		return nil, fmt.Errorf("host is required")
	}

	e.inboundsMu.RLock()
	defer e.inboundsMu.RUnlock()

	// Collect inbounds into a deterministic tag-sorted slice
	inboundList := make([]*XrayInbound, 0, len(e.inbounds))
	for _, in := range e.inbounds {
		inboundList = append(inboundList, in)
	}
	sort.Slice(inboundList, func(i, j int) bool {
		return inboundList[i].tag < inboundList[j].tag
	})

	var specs []contracts.SubscriptionSpec
	for _, in := range inboundList {
		if e.userMgr != nil && !e.userMgr.CanUserAccessInboundByUsername(req.User.Username, in.GetGroups()) {
			continue
		}
		// Use the inbound's GetSub method which uses the internal mapping
		spec, err := in.GetSub(req)
		if err != nil {
			// Error classification:
			// - "user not found" in this inbound: skip quietly (user may not be on all inbounds)
			// - Unsupported protocol or per-inbound credential/URI failure (e.g. http inbound,
			//   SOCKS5 user without AuthToken): warn and skip instead of failing the container.
			if !isUserNotFoundError(err) {
				log.Warn("[GetUserSubscriptions] skipping inbound due to error",
					"tag", in.tag,
					"protocol", in.protocol,
					"user", req.User.Username,
					"err", err,
				)
			}
			continue
		}
		specs = append(specs, spec)
	}

	return specs, nil
}

// generateSubscriptionSpec builds a SubscriptionSpec for one inbound + one user.
// It uses UserPortMapper to get the forward port - MUST use forward port, no fallback to backend port.
// Returns error if user has no forward port mapping in usermanager.
// The index parameter is used to select the correct bind port when user has multiple forward ports.
func generateSubscriptionSpec(in *XrayInbound, req contracts.SubscriptionRequest, userMgr *usermanager.UserManager, index int, bindPorts []uint32) (contracts.SubscriptionSpec, error) {
	port := req.Port

	// UserManager is REQUIRED for subscription generation
	// This is the "upper layer multi-user" approach via forward port mapping
	if userMgr == nil {
		return contracts.SubscriptionSpec{}, errors.New(errors.ErrUserManagerRequired,
			"usermanager is required to generate subscription; container must have usermanager set")
	}

	// Get the forward port from UserManager
	// Support multiple bind ports: use index to select the correct port
	var forwardPort uint32
	var found bool
	if len(bindPorts) > 0 {
		// Use index to select port, fallback to first port if index out of range
		if index < len(bindPorts) {
			forwardPort = bindPorts[index]
			found = forwardPort != 0
		} else if len(bindPorts) > 0 {
			// Fallback to first port if index out of range
			forwardPort = bindPorts[0]
			found = forwardPort != 0
		}
	} else {
		// Fallback to GetUserPort for backward compatibility
		forwardPort, found = userMgr.GetUserPort(req.User.Username)
	}

	if found && forwardPort != 0 {
		// Use forward port if available
		// Only override if req.Port was not explicitly specified
		if req.Port == 0 {
			port = forwardPort
		}
	} else {
		// No forward port mapping found - this is an error
		// We do NOT fallback to inbound backend port
		return contracts.SubscriptionSpec{}, errors.New(errors.ErrUserForwardPortEmpty,
			fmt.Sprintf("user %s on inbound %s has no forward port mapping", req.User.Username, in.tag))
	}

	password, err := extractCredential(in, req.User)
	if err != nil {
		return contracts.SubscriptionSpec{}, err
	}

	extensions := buildSubscriptionExtensions(in, req.User)

	nodeName := resolveSubscriptionNodeName(req.NodeName, in.tag, in.getEnrichedMeta())

	spec := contracts.SubscriptionSpec{
		Protocol:   in.protocol,
		Host:       stripIPv6Brackets(req.Host),
		Port:       port,
		Password:   password,
		NodeName:   nodeName,
		InboundTag: in.tag,
		Username:   req.User.Username,
		Extensions: extensions,
	}

	uri, err := generateURI(spec)
	if err != nil {
		return contracts.SubscriptionSpec{}, err
	}
	spec.URI = uri

	return spec, nil
}

// extractCredential extracts the user credential for the given protocol.
// For VMess/VLESS, uuid is read from inbound's default client (not from user extensions).
// For Trojan/SS/SOCKS5, password is read from inbound's internal default password (not from user extensions).
// This ensures all users on the same inbound share the same credential source.
func extractCredential(in *XrayInbound, user contracts.UserSpec) (string, error) {
	switch in.protocol {
	case contracts.ProtocolVMess, contracts.ProtocolVLess:
		// UUID MUST come from inbound's default client - user.extensions.uuid is ignored
		uuid := in.defaultClientUUID
		if uuid == "" {
			return "", fmt.Errorf("default client uuid not found for inbound %s", in.tag)
		}
		return uuid, nil
	case contracts.ProtocolTrojan, contracts.ProtocolShadowsocks:
		// Password MUST come from inbound's internal default password
		// This unifies credential source: inbound stores the password from native settings
		password := in.defaultPassword
		if password == "" {
			return "", fmt.Errorf("default password not found for inbound %s", in.tag)
		}
		return password, nil
	case contracts.ProtocolSOCKS5:
		// SOCKS5 supports per-user auth; auth token is used as the SOCKS5 password.
		if user.AuthToken != "" {
			return user.AuthToken, nil
		}
		return "", fmt.Errorf("password not found for user %s", user.Username)
	default:
		return "", fmt.Errorf("unsupported protocol for subscription: %s", in.protocol)
	}
}

// buildSubscriptionExtensions extracts inbound config fields relevant for subscription URI.
func buildSubscriptionExtensions(in *XrayInbound, user contracts.UserSpec) map[string]any {
	ext := make(map[string]any)
	if in.transport != "" {
		ext["transport"] = string(in.transport)
	}
	if in.security != "" {
		ext["security"] = string(in.security)
	}

	// Copy transport/TLS/protocol fields from inbound extra.
	if in.extra != nil {
		copyKeys := []string{
			"ws_path", "ws_host",
			"grpc_service_name", "grpc_mode",
			"httpupgrade_path", "httpupgrade_host",
			"xhttp_path", "xhttp_host", "xhttp_mode",
			"http_path", "http_host",
			"h2_path", "h2_host",
			"mkcp_header_type", "mkcp_seed",
			"quic_security", "quic_key", "quic_header_type",
			"server_name", "sni", "alpn", "utls_fingerprint", "fingerprint",
			"cipher", "scy", "alter_id", "encryption",
			"method", "udp", "ss_plugin", "ss_plugin_opts", "plugin", "plugin_opts",
			"flow", "username",
			// Reality-specific fields for subscription URI
			"reality_public_key", "reality_short_ids", "reality_short_id",
			"reality_server_names", "reality_spider_x",
			// Cert source for SNI logic
			"cert_source",
			// Client cert-verification hint — propagates insecure=1 into the URI
			// so subscribers using self-signed certs don't get TLS failures.
			"skip_cert_verify",
		}
		for _, key := range copyKeys {
			if v, ok := in.extra[key]; ok {
				ext[key] = v
			}
		}
		for k, v := range in.extra {
			if strings.HasPrefix(k, "plugin_") {
				ext[k] = v
			}
		}
	}

	// Normalize canonical alias keys for downstream converters when only aliases exist.
	if extString(ext, "server_name") == "" {
		if sni := extString(ext, "sni"); sni != "" {
			ext["server_name"] = sni
		}
	}
	if extString(ext, "utls_fingerprint") == "" {
		if fp := extString(ext, "fingerprint"); fp != "" {
			ext["utls_fingerprint"] = fp
		}
	}
	if extString(ext, "http_path") == "" {
		if p := extString(ext, "h2_path"); p != "" {
			ext["http_path"] = p
		}
	}
	if _, ok := ext["http_host"]; !ok {
		if h, exists := ext["h2_host"]; exists {
			ext["http_host"] = h
		}
	}
	if _, ok := ext["reality_short_ids"]; !ok {
		if sid := extString(ext, "reality_short_id"); sid != "" {
			ext["reality_short_ids"] = []string{sid}
		}
	}
	if extString(ext, "cipher") == "" {
		if scy := extString(ext, "scy"); scy != "" {
			ext["cipher"] = scy
		}
	}
	if in.protocol == contracts.ProtocolShadowsocks && extString(ext, "method") == "" {
		if c := extString(ext, "cipher"); c != "" {
			ext["method"] = c
		}
	}

	if in.protocol == contracts.ProtocolSOCKS5 {
		if _, ok := ext["username"]; !ok && user.Username != "" {
			ext["username"] = user.Username
		}
	}

	return ext
}

// generateURI dispatches to protocol-specific URI generators.
func generateURI(spec contracts.SubscriptionSpec) (string, error) {
	switch spec.Protocol {
	case contracts.ProtocolVLess:
		return generateVLESSURI(spec)
	case contracts.ProtocolVMess:
		return generateVMessURI(spec)
	case contracts.ProtocolTrojan:
		return generateTrojanURI(spec)
	case contracts.ProtocolShadowsocks:
		return generateShadowsocksURI(spec)
	case contracts.ProtocolSOCKS5:
		return generateSOCKS5URI(spec)
	default:
		return "", fmt.Errorf("unsupported protocol for subscription URI: %s", spec.Protocol)
	}
}

// generateVLESSURI builds a VLESS share link.
// Format: vless://UUID@host:port?type=...&security=...&...#nodename
// Aligned with Xray-core issue #91: https://github.com/XTLS/Xray-core/issues/91
func generateVLESSURI(spec contracts.SubscriptionSpec) (string, error) {
	q := buildShareLinkParams(spec)

	// Add flow if specified, BUT NOT for grpc/xhttp/h3 transports
	// grpc/xhttp/h3 + reality must have empty flow in URI
	// Per Xray-examples: VLESS + gRPC + REALITY should NOT have flow
	transport := normalizeShareTransport(extString(spec.Extensions, "transport"))
	security := extString(spec.Extensions, "security")
	if flow := extString(spec.Extensions, "flow"); flow != "" {
		isGRPCOrXHTTP := transport == "grpc" || transport == "xhttp" || transport == "h3"
		// For grpc/xhttp/h3 + reality, don't output flow
		if !(security == "reality" && isGRPCOrXHTTP) {
			q.Set("flow", flow)
		}
	}

	if enc := extString(spec.Extensions, "encryption"); enc != "" && enc != "none" {
		q.Set("encryption", enc)
	}

	// Add Reality serverNames hint (sid and spx are already added in buildShareLinkParams)
	if security == "reality" {
		if names := extStringOrJoinSlice(spec.Extensions, "reality_server_names"); names != "" {
			q.Set("serverNames", names)
		}
	}

	u := url.URL{
		Scheme:   "vless",
		User:     url.User(spec.Password),
		Host:     formatHostPort(spec.Host, spec.Port),
		RawQuery: q.Encode(),
		Fragment: spec.NodeName,
	}
	return u.String(), nil
}

// generateVMessURI builds a VMess share link.
// Format: vmess://base64(JSON) (v2rayN standard Base64)
func generateVMessURI(spec contracts.SubscriptionSpec) (string, error) {
	transport := extString(spec.Extensions, "transport")
	security := extString(spec.Extensions, "security")

	aid, hasAid := extUint32(spec.Extensions, "alter_id")
	tlsValue := ""
	if security == "tls" || security == "xtls" {
		tlsValue = "tls"
	}

	cfg := map[string]interface{}{
		"v":   "2",
		"ps":  spec.NodeName,
		"add": stripIPv6Brackets(spec.Host),
		// Issue #91: Port must be integer (not string)
		"port": spec.Port,
		"id":   spec.Password,
		"aid":  uint32(0),
		"scy":  firstNonEmpty(extString(spec.Extensions, "cipher"), extString(spec.Extensions, "scy"), "auto"),
		"net":  vmessTransportName(transport),
		// Issue #91: type defaults to "none"
		"type": "none",
		"tls":  tlsValue,
	}
	if hasAid {
		cfg["aid"] = aid
	}

	if security == "tls" || security == "xtls" || security == "reality" {
		if extBool(spec.Extensions, "skip_cert_verify") && (security == "tls" || security == "xtls") {
			cfg["allowInsecure"] = true
		}
		if sni := firstNonEmpty(extString(spec.Extensions, "server_name"), extString(spec.Extensions, "sni")); sni != "" {
			cfg["sni"] = sni
		}
		if alpn := extStringOrJoinSlice(spec.Extensions, "alpn"); alpn != "" {
			cfg["alpn"] = alpn
		}
		if fp := firstNonEmpty(extString(spec.Extensions, "utls_fingerprint"), extString(spec.Extensions, "fingerprint")); fp != "" {
			cfg["fp"] = fp
		}
	}

	switch transport {
	case "ws":
		cfg["host"] = extStringOrJoinSlice(spec.Extensions, "ws_host")
		cfg["path"] = extString(spec.Extensions, "ws_path")
	case "grpc":
		cfg["path"] = extString(spec.Extensions, "grpc_service_name")
		if m := extString(spec.Extensions, "grpc_mode"); m != "" {
			cfg["type"] = m
		}
	case "http", "h2":
		cfg["net"] = "h2"
		cfg["host"] = firstNonEmpty(extStringOrJoinSlice(spec.Extensions, "http_host"), extStringOrJoinSlice(spec.Extensions, "h2_host"))
		cfg["path"] = firstNonEmpty(extString(spec.Extensions, "http_path"), extString(spec.Extensions, "h2_path"))
	case "httpupgrade":
		cfg["net"] = "httpupgrade"
		cfg["path"] = extString(spec.Extensions, "httpupgrade_path")
		cfg["host"] = extStringOrJoinSlice(spec.Extensions, "httpupgrade_host")
	case "xhttp", "splithttp":
		cfg["net"] = "xhttp"
		cfg["path"] = extString(spec.Extensions, "xhttp_path")
		cfg["host"] = extStringOrJoinSlice(spec.Extensions, "xhttp_host")
	case "mkcp":
		cfg["net"] = "kcp"
		if ht := extString(spec.Extensions, "mkcp_header_type"); ht != "" {
			cfg["type"] = ht
		}
		cfg["path"] = extString(spec.Extensions, "mkcp_seed")
	case "quic":
		cfg["host"] = extString(spec.Extensions, "quic_security")
		cfg["path"] = extString(spec.Extensions, "quic_key")
		if ht := extString(spec.Extensions, "quic_header_type"); ht != "" {
			cfg["type"] = ht
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cfg); err != nil {
		return "", fmt.Errorf("failed to marshal vmess config: %w", err)
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))

	return "vmess://" + base64.StdEncoding.EncodeToString(raw), nil
}

// generateTrojanURI builds a Trojan share link.
// Format: trojan://password@host:port?type=...&security=...&...#nodename
func generateTrojanURI(spec contracts.SubscriptionSpec) (string, error) {
	q := buildShareLinkParams(spec)

	// Add flow if specified, BUT NOT for xhttp/h3 transports
	transport := normalizeShareTransport(extString(spec.Extensions, "transport"))
	if flow := extString(spec.Extensions, "flow"); flow != "" {
		isXHTTPFamily := transport == "xhttp" || transport == "h3"
		if !isXHTTPFamily {
			q.Set("flow", flow)
		}
	}

	u := url.URL{
		Scheme:   "trojan",
		User:     url.User(spec.Password),
		Host:     formatHostPort(spec.Host, spec.Port),
		RawQuery: q.Encode(),
		Fragment: spec.NodeName,
	}
	return u.String(), nil
}

// generateShadowsocksURI builds a Shadowsocks SIP002 share link.
// Format: ss://base64url(method:password)@hostname:port[/][?plugin=...][#tag]
// For AEAD-2022 ciphers (method starts with "2022-"), uses plain-text userinfo
// with RFC 3986 percent-encoding per SIP002/SIP022 spec.
func generateShadowsocksURI(spec contracts.SubscriptionSpec) (string, error) {
	method := firstNonEmpty(extString(spec.Extensions, "method"), extString(spec.Extensions, "cipher"), "aes-256-gcm")

	u := url.URL{
		Scheme:   "ss",
		Host:     formatHostPort(spec.Host, spec.Port),
		Fragment: spec.NodeName,
	}

	if strings.HasPrefix(method, "2022-") {
		// AEAD-2022 (SIP022): plain-text userinfo with RFC 3986 userinfo encoding.
		u.User = url.UserPassword(method, spec.Password)
	} else {
		// Stream / AEAD: base64url-encode(method:password)
		userinfo := method + ":" + spec.Password
		u.User = url.User(base64.RawURLEncoding.EncodeToString([]byte(userinfo)))
	}

	// SIP003 plugin support
	plugin := firstNonEmpty(extString(spec.Extensions, "ss_plugin"), extString(spec.Extensions, "plugin"))
	if plugin != "" {
		pluginStr := plugin
		if pluginOpts := firstNonEmpty(formatPluginOpts(spec.Extensions, "ss_plugin_opts"), formatPluginOpts(spec.Extensions, "plugin_opts")); pluginOpts != "" {
			pluginStr += ";" + pluginOpts
		}
		u.Path = "/"
		q := url.Values{}
		q.Set("plugin", pluginStr)
		u.RawQuery = q.Encode()
	}

	return u.String(), nil
}

// generateSOCKS5URI builds a SOCKS5 share link.
// Format: socks://base64(username:password)@host:port#nodename
// If no username is provided in extensions, uses empty username.
func generateSOCKS5URI(spec contracts.SubscriptionSpec) (string, error) {
	username := extString(spec.Extensions, "username")

	// Build userinfo: username:password (base64 encoded)
	userinfo := username + ":" + spec.Password
	encodedUserinfo := base64.StdEncoding.EncodeToString([]byte(userinfo))

	u := url.URL{
		Scheme:   "socks",
		User:     url.User(encodedUserinfo),
		Host:     formatHostPort(spec.Host, spec.Port),
		Fragment: spec.NodeName,
	}
	return u.String(), nil
}

// buildShareLinkParams builds the query parameters for VLESS/Trojan URIs.
// Aligned with Xray-core issue #91: https://github.com/XTLS/Xray-core/issues/91
func buildShareLinkParams(spec contracts.SubscriptionSpec) url.Values {
	q := url.Values{}

	transport := normalizeShareTransport(extString(spec.Extensions, "transport"))
	security := extString(spec.Extensions, "security")

	// Issue #91: Always include type (consistent with existing behavior)
	if transport != "" {
		q.Set("type", transport)
	}
	// Issue #91: Only add security if explicitly set (VLESS defaults to none, Trojan to tls)
	// This removes redundant security=none for VLESS
	if security != "" {
		q.Set("security", security)
	}

	// Transport-specific params
	switch transport {
	case "ws":
		if p := extString(spec.Extensions, "ws_path"); p != "" {
			q.Set("path", p)
		}
		if h := extString(spec.Extensions, "ws_host"); h != "" {
			q.Set("host", h)
		}
	case "grpc":
		if sn := extString(spec.Extensions, "grpc_service_name"); sn != "" {
			q.Set("serviceName", sn)
		}
		if m := extString(spec.Extensions, "grpc_mode"); m != "" {
			q.Set("mode", m)
		}
	case "h2":
		if p := firstNonEmpty(extString(spec.Extensions, "http_path"), extString(spec.Extensions, "h2_path")); p != "" {
			q.Set("path", p)
		}
		if h := firstNonEmpty(extStringOrJoinSlice(spec.Extensions, "http_host"), extStringOrJoinSlice(spec.Extensions, "h2_host")); h != "" {
			q.Set("host", h)
		}
	case "httpupgrade":
		if p := extString(spec.Extensions, "httpupgrade_path"); p != "" {
			q.Set("path", p)
		}
		if h := extString(spec.Extensions, "httpupgrade_host"); h != "" {
			q.Set("host", h)
		}
	case "xhttp":
		if p := extString(spec.Extensions, "xhttp_path"); p != "" {
			q.Set("path", p)
		}
		if h := extStringOrJoinSlice(spec.Extensions, "xhttp_host"); h != "" {
			q.Set("host", h)
		}
		if m := extString(spec.Extensions, "xhttp_mode"); m != "" {
			q.Set("mode", m)
		}
	case "mkcp":
		if ht := extString(spec.Extensions, "mkcp_header_type"); ht != "" {
			q.Set("headerType", ht)
		}
		if seed := extString(spec.Extensions, "mkcp_seed"); seed != "" {
			q.Set("seed", seed)
		}
	case "quic":
		qs := extString(spec.Extensions, "quic_security")
		if qs != "" && qs != "none" {
			q.Set("quicSecurity", qs)
			if key := extString(spec.Extensions, "quic_key"); key != "" {
				q.Set("key", key)
			}
		}
		if ht := extString(spec.Extensions, "quic_header_type"); ht != "" {
			q.Set("headerType", ht)
		}
	}

	// Cert-verification skip: emit insecure=1 so clients built from this URI
	// (mihomo, xray, etc.) know they should accept the self-signed cert.
	// Only applies to TLS (not reality — reality never uses a real CA cert).
	if (security == "tls" || security == "xtls") && extBool(spec.Extensions, "skip_cert_verify") {
		q.Set("insecure", "1")
	}

	// TLS/Reality params (include legacy "xtls" for backward compat with stored data)
	if security == "tls" || security == "xtls" || security == "reality" {
		sni := firstNonEmpty(extString(spec.Extensions, "server_name"), extString(spec.Extensions, "sni"))
		// For Reality, prefer a random pick from reality_server_names so clients
		// use any of the valid camouflage domains, not always the first one.
		if security == "reality" {
			if names := extStringSlice(spec.Extensions, "reality_server_names"); len(names) > 0 {
				sni = names[rand.Intn(len(names))]
			} else if sni == "" {
				if rawNames := extString(spec.Extensions, "reality_server_names"); rawNames != "" {
					for _, part := range strings.Split(rawNames, ",") {
						if trimmed := strings.TrimSpace(part); trimmed != "" {
							sni = trimmed
							break
						}
					}
				}
			}
		}
		// Always output SNI when set: Reality needs it for camouflage domain,
		// and explicit SNI avoids ambiguity for CDN/IP host scenarios.
		if sni != "" {
			q.Set("sni", sni)
		}
		// Issue #91: ALPN comma-separated list
		if alpn := extStringOrJoinSlice(spec.Extensions, "alpn"); alpn != "" {
			q.Set("alpn", alpn)
		}
		// Issue #91: uTLS fingerprint parameter
		if fp := firstNonEmpty(extString(spec.Extensions, "utls_fingerprint"), extString(spec.Extensions, "fingerprint")); fp != "" {
			q.Set("fp", fp)
		}
	}

	// Reality-specific params (issue #91)
	if security == "reality" {
		// Public key for Reality (required for client)
		if pbk := extString(spec.Extensions, "reality_public_key"); pbk != "" {
			q.Set("pbk", pbk)
		}
		// Single first shortId ONLY (Xray share-link spec expects one sid)
		if sid := firstRealityShortID(spec.Extensions); sid != "" {
			q.Set("sid", sid)
		}
		if spx := extString(spec.Extensions, "reality_spider_x"); spx != "" {
			q.Set("spx", spx)
		}
	}

	return q
}

// --- helpers ---

func stripIPv6Brackets(host string) string {
	host = strings.TrimSpace(host)
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

func formatHostPort(host string, port uint32) string {
	return net.JoinHostPort(stripIPv6Brackets(host), strconv.FormatUint(uint64(port), 10))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func normalizeShareTransport(transport string) string {
	switch transport {
	case "splithttp":
		return "xhttp"
	case "http":
		return "h2"
	default:
		return transport
	}
}

func firstRealityShortID(m map[string]any) string {
	for _, key := range []string{"reality_short_ids", "reality_short_id"} {
		if raw := extStringOrJoinSlice(m, key); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func formatPluginOpts(m map[string]any, key string) string {
	if s := extString(m, key); s != "" {
		return s
	}
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	formatPairs := func(pairs map[string]string) string {
		if len(pairs) == 0 {
			return ""
		}
		keys := make([]string, 0, len(pairs))
		for k := range pairs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			if val := pairs[k]; val == "" {
				parts = append(parts, k)
			} else {
				parts = append(parts, k+"="+val)
			}
		}
		return strings.Join(parts, ";")
	}
	switch raw := v.(type) {
	case map[string]string:
		return formatPairs(raw)
	case map[string]any:
		pairs := make(map[string]string, len(raw))
		for k, val := range raw {
			if val == nil {
				pairs[k] = ""
			} else {
				pairs[k] = fmt.Sprint(val)
			}
		}
		return formatPairs(pairs)
	default:
		return ""
	}
}

func extUint32(m map[string]any, key string) (uint32, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch val := v.(type) {
	case uint32:
		return val, val > 0
	case int:
		if val > 0 {
			return uint32(val), true
		}
	case int64:
		if val > 0 {
			return uint32(val), true
		}
	case uint64:
		if val > 0 {
			return uint32(val), true
		}
	case float64:
		if val > 0 {
			return uint32(val), true
		}
	case json.Number:
		if parsed, err := val.Int64(); err == nil && parsed > 0 {
			return uint32(parsed), true
		}
	case string:
		if parsed, err := strconv.ParseUint(strings.TrimSpace(val), 10, 32); err == nil && parsed > 0 {
			return uint32(parsed), true
		}
	}
	return 0, false
}

func extString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func extBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[key]; ok {
		switch b := v.(type) {
		case bool:
			return b
		case string:
			return b == "true" || b == "1"
		case float64:
			return b != 0
		case int:
			return b != 0
		case json.Number:
			if i, err := b.Int64(); err == nil {
				return i != 0
			}
		}
	}
	return false
}

func extStringSlice(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok {
		return nil
	}
	switch raw := v.(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// extStringOrJoinSlice reads a value from extensions that may be stored as
// `string`, `[]string`, or `[]any` (from JSON unmarshaling) and comma-joins slices.
func extStringOrJoinSlice(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case []string:
		return strings.Join(val, ",")
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ",")
	}
	return ""
}

func vmessTransportName(transport string) string {
	switch transport {
	case "", "tcp":
		return "tcp"
	case "http", "h2":
		return "h2" // legacy compat
	case "mkcp":
		return "kcp"
	case "splithttp":
		return "xhttp"
	default:
		return transport
	}
}

// GenerateShadowsocksURITest is an exported wrapper for testing and demo purposes.
// It generates a Shadowsocks SIP002 share link from a SubscriptionSpec.
func GenerateShadowsocksURITest(spec contracts.SubscriptionSpec) (string, error) {
	return generateShadowsocksURI(spec)
}

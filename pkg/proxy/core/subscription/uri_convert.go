package subscription

import (
	"context"
	"errors"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
)

// ConvertURIs converts a list of raw proxy URIs to the subscription format that matches
// the given User-Agent string. This is the pkg equivalent of proxy/sub/converter.ConvertSubUri.
//
// User-Agent matching (case-insensitive contains):
//   - "clash"  → FormatClash
//   - "surge"  → FormatSurge
//   - "qv2ray" → FormatQv2ray
//   - default  → FormatCommon (base64)
func ConvertURIs(userAgent string, uris []string) (string, error) {
	format := detectFormat(userAgent)
	specs := urisToSpecs(uris)
	c := GetConverterOrDefault(format)
	if c == nil {
		return "", nil
	}
	return c.Convert(specs)
}

// ConvertURIsWithOptions converts URIs with custom options (proxy-groups, rules, etc).
// Only Clash format supports custom options; other formats ignore opts.
func ConvertURIsWithOptions(userAgent string, uris []string, opts *ConvertOptions) (string, error) {
	return ConvertURIsWithExternalAndOptions(userAgent, uris, nil, opts)
}

// ConvertURIsWithExternalAndOptions converts cluster-local URIs and external
// ext_sub URIs into the target client format. External entries are marked with
// IsExternal=true so converters preserve their original display names while
// still participating in global duplicate-name deduplication.
func ConvertURIsWithExternalAndOptions(userAgent string, localURIs, extURIs []string, opts *ConvertOptions) (string, error) {
	return ConvertSpecsWithExternalAndOptions(userAgent, URIsToSpecs(localURIs), extURIs, opts)
}

// ConvertSpecsWithExternalAndOptions converts cluster-local SubscriptionSpecs
// (preserving lossless Extensions) and external ext_sub URIs into the target
// client format.
func ConvertSpecsWithExternalAndOptions(userAgent string, localSpecs []contracts.SubscriptionSpec, extURIs []string, opts *ConvertOptions) (string, error) {
	return convertSpecsWithExternalAndOptions(nil, userAgent, localSpecs, extURIs, opts)
}

// ConvertSpecsWithExternalAndOptionsWithContext behaves like
// ConvertSpecsWithExternalAndOptions while propagating ctx to any outbound HTTP
// template fetches performed by the converter.
func ConvertSpecsWithExternalAndOptionsWithContext(ctx context.Context, userAgent string, localSpecs []contracts.SubscriptionSpec, extURIs []string, opts *ConvertOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return convertSpecsWithExternalAndOptions(ctx, userAgent, localSpecs, extURIs, opts)
}

func convertSpecsWithExternalAndOptions(ctx context.Context, userAgent string, localSpecs []contracts.SubscriptionSpec, extURIs []string, opts *ConvertOptions) (string, error) {
	format := detectFormat(userAgent)
	specs := make([]contracts.SubscriptionSpec, 0, len(localSpecs)+len(extURIs))
	specs = append(specs, localSpecs...)
	if len(extURIs) > 0 {
		extSpecs := URIsToSpecs(extURIs)
		for i := range extSpecs {
			extSpecs[i].IsExternal = true
		}
		specs = append(specs, extSpecs...)
	}
	c := GetConverterOrDefault(format)
	if c == nil {
		return "", nil
	}

	if ctx != nil {
		if ccc, ok := c.(interface {
			ConvertWithOptionsContext(context.Context, []contracts.SubscriptionSpec, *ConvertOptions) (string, error)
		}); ok {
			return ccc.ConvertWithOptionsContext(ctx, specs, opts)
		}
	}

	if cc, ok := c.(interface {
		ConvertWithOptions([]contracts.SubscriptionSpec, *ConvertOptions) (string, error)
	}); ok && opts != nil {
		return cc.ConvertWithOptions(specs, opts)
	}

	return c.Convert(specs)
}

// BuildConvertOptions 从 HTTP 参数构建 ConvertOptions。
// 参数解析失败时记录日志但不中断流程。
func BuildConvertOptions(proxyGroups, ruleProviders, rules []string, pgURL, rpURL, rURL string) *ConvertOptions {
	return BuildConvertOptionsWithContext(context.Background(), proxyGroups, ruleProviders, rules, pgURL, rpURL, rURL)
}

// BuildConvertOptionsWithContext 从 HTTP 参数构建 ConvertOptions，支持通过 ctx 取消远端配置拉取。
func BuildConvertOptionsWithContext(ctx context.Context, proxyGroups, ruleProviders, rules []string, pgURL, rpURL, rURL string) *ConvertOptions {
	if ctx == nil {
		ctx = context.Background()
	}
	opts := &ConvertOptions{}

	for _, pg := range proxyGroups {
		config, err := ParseProxyGroupParam(pg)
		if err != nil {
			log.Warn("parse proxy_group param failed", "param", pg, "err", err)
			continue
		}
		opts.ProxyGroups = append(opts.ProxyGroups, *config)
	}

	if pgURL != "" {
		configs, err := FetchProxyGroupsFromURLWithContext(ctx, pgURL)
		if err != nil {
			log.Warn("fetch proxy_groups_url failed", "url", pgURL, "err", err)
		} else {
			opts.ProxyGroups = append(opts.ProxyGroups, configs...)
		}
	}

	for _, rp := range ruleProviders {
		config, err := ParseRuleProviderParam(rp)
		if err != nil {
			log.Warn("parse rule_provider param failed", "param", rp, "err", err)
			continue
		}
		opts.RuleProviders = append(opts.RuleProviders, *config)
	}

	if rpURL != "" {
		configs, err := FetchRuleProvidersFromURLWithContext(ctx, rpURL)
		if err != nil {
			log.Warn("fetch rule_providers_url failed", "url", rpURL, "err", err)
		} else {
			opts.RuleProviders = append(opts.RuleProviders, configs...)
		}
	}

	for _, r := range rules {
		config, err := ParseRuleParam(r)
		if err != nil {
			log.Warn("parse rule param failed", "param", r, "err", err)
			continue
		}
		opts.Rules = append(opts.Rules, *config)
	}

	if rURL != "" {
		configs, err := FetchRulesFromURLWithContext(ctx, rURL)
		if err != nil {
			log.Warn("fetch rules_url failed", "url", rURL, "err", err)
		} else {
			opts.Rules = append(opts.Rules, configs...)
		}
	}

	return opts
}

// DetectFormat selects a ClientFormat based on User-Agent string.
func DetectFormat(userAgent string) ClientFormat {
	return detectFormat(userAgent)
}

func detectFormat(userAgent string) ClientFormat {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, string(FormatClash)):
		return FormatClash
	case strings.Contains(ua, string(FormatSurge)):
		return FormatSurge
	case strings.Contains(ua, string(FormatQv2ray)):
		return FormatQv2ray
	default:
		return FormatCommon
	}
}

// URIsToSpecs decodes each URI via the codec package and projects the typed Node
// into a SubscriptionSpec with Extensions populated for the converter layer.
// Unrecognized or malformed URIs pass through as {URI: raw} with no extensions.
//
// A warn log is emitted when a URI with a known scheme fails to decode
// (e.g. truncated base64, missing required field). Unknown schemes are
// silently treated as raw pass-through, since they may represent
// non-protocol input the caller wants to preserve verbatim.
func URIsToSpecs(uris []string) []contracts.SubscriptionSpec {
	specs := make([]contracts.SubscriptionSpec, 0, len(uris))
	for _, uri := range uris {
		if uri == "" {
			continue
		}
		node, err := codec.Decode(uri)
		if err != nil {
			if !errors.Is(err, codec.ErrUnsupportedScheme) {
				log.Warn("subscription: codec.Decode failed, falling back to raw URI spec",
					"uri", redactURI(uri), "err", err)
			}
			specs = append(specs, contracts.SubscriptionSpec{URI: uri})
			continue
		}
		specs = append(specs, nodeToSpec(node, uri))
	}
	return specs
}

func urisToSpecs(uris []string) []contracts.SubscriptionSpec {
	return URIsToSpecs(uris)
}

// redactURI delegates to chain.RedactURI so subscription logging and chain
// proxy handling share a single fail-closed credential redactor.
func redactURI(uri string) string {
	return chain.RedactURI(uri)
}

// nodeToSpec converts a typed codec.Node into a SubscriptionSpec.
// Extensions use the keys the converter layer expects.
func nodeToSpec(node codec.Node, raw string) contracts.SubscriptionSpec {
	switch n := node.(type) {
	case *codec.VLessNode:
		return vlessNodeToSpec(n, raw)
	case *codec.VMessNode:
		return vmessNodeToSpec(n, raw)
	case *codec.TrojanNode:
		return trojanNodeToSpec(n, raw)
	case *codec.ShadowsocksNode:
		return ssNodeToSpec(n, raw)
	case *codec.Hysteria2Node:
		return hysteria2NodeToSpec(n, raw)
	case *codec.TuicNode:
		return tuicNodeToSpec(n, raw)
	case *codec.AnyTLSNode:
		return anytlsNodeToSpec(n, raw)
	case *codec.SnellNode:
		return snellNodeToSpec(n, raw)
	case *codec.SOCKS5Node:
		return socks5NodeToSpec(n, raw)
	case *codec.HTTPNode:
		return httpNodeToSpec(n, raw)
	default:
		return contracts.SubscriptionSpec{URI: raw}
	}
}

func vlessNodeToSpec(n *codec.VLessNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.Security != "" {
		ext["security"] = n.Security
	}
	if n.Transport != "" {
		ext["transport"] = n.Transport
	}
	if n.Flow != "" {
		ext["flow"] = n.Flow
	}
	if n.Encryption != "" {
		ext["encryption"] = n.Encryption
	}
	if n.Fingerprint != "" {
		ext["utls_fingerprint"] = n.Fingerprint
	}
	if n.RealityPublicKey != "" {
		ext["reality_public_key"] = n.RealityPublicKey
	}
	if n.RealityShortID != "" {
		ext["reality_short_ids"] = n.RealityShortID
	}
	if n.RealitySpiderX != "" {
		ext["reality_spider_x"] = n.RealitySpiderX
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if n.WSPath != "" {
		ext["ws_path"] = n.WSPath
	}
	if n.WSHost != "" {
		ext["ws_host"] = n.WSHost
	}
	if n.GRPCServiceName != "" {
		ext["grpc_service_name"] = n.GRPCServiceName
	}
	if n.H2Path != "" {
		ext["http_path"] = n.H2Path
	}
	if n.H2Host != "" {
		ext["http_host"] = n.H2Host
	}
	if n.HTTPUpgradePath != "" {
		ext["httpupgrade_path"] = n.HTTPUpgradePath
	}
	if n.HTTPUpgradeHost != "" {
		ext["httpupgrade_host"] = n.HTTPUpgradeHost
	}
	if n.XHTTPPath != "" {
		ext["xhttp_path"] = n.XHTTPPath
	}
	if n.XHTTPHost != "" {
		ext["xhttp_host"] = n.XHTTPHost
	}
	if n.XHTTPMode != "" {
		ext["xhttp_mode"] = n.XHTTPMode
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolVLess,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.UUID,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func vmessNodeToSpec(n *codec.VMessNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.Security != "" {
		ext["security"] = n.Security
	}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.Fingerprint != "" {
		ext["utls_fingerprint"] = n.Fingerprint
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if n.Cipher != "" {
		ext["cipher"] = n.Cipher
	}
	if n.AlterId != 0 {
		ext["alter_id"] = n.AlterId
	}
	if n.Transport != "" {
		ext["transport"] = n.Transport
	}
	if n.WSPath != "" {
		ext["ws_path"] = n.WSPath
	}
	if n.WSHost != "" {
		ext["ws_host"] = n.WSHost
	}
	if n.H2Path != "" {
		ext["http_path"] = n.H2Path
	}
	if n.H2Host != "" {
		ext["http_host"] = n.H2Host
	}
	if n.GRPCServiceName != "" {
		ext["grpc_service_name"] = n.GRPCServiceName
	}
	if n.HTTPUpgradePath != "" {
		ext["httpupgrade_path"] = n.HTTPUpgradePath
	}
	if n.HTTPUpgradeHost != "" {
		ext["httpupgrade_host"] = n.HTTPUpgradeHost
	}
	if n.XHTTPPath != "" {
		ext["xhttp_path"] = n.XHTTPPath
	}
	if n.XHTTPHost != "" {
		ext["xhttp_host"] = n.XHTTPHost
	}
	if len(n.ALPN) > 0 {
		ext["alpn"] = n.ALPN
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolVMess,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.UUID,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func trojanNodeToSpec(n *codec.TrojanNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.Security != "" {
		ext["security"] = n.Security
	}
	if n.Transport != "" {
		ext["transport"] = n.Transport
	}
	if n.Flow != "" {
		ext["flow"] = n.Flow
	}
	if n.Fingerprint != "" {
		ext["utls_fingerprint"] = n.Fingerprint
	}
	if n.RealityPublicKey != "" {
		ext["reality_public_key"] = n.RealityPublicKey
	}
	if n.RealityShortID != "" {
		ext["reality_short_ids"] = n.RealityShortID
	}
	if n.RealitySpiderX != "" {
		ext["reality_spider_x"] = n.RealitySpiderX
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if n.WSPath != "" {
		ext["ws_path"] = n.WSPath
	}
	if n.WSHost != "" {
		ext["ws_host"] = n.WSHost
	}
	if n.GRPCServiceName != "" {
		ext["grpc_service_name"] = n.GRPCServiceName
	}
	if n.H2Path != "" {
		ext["http_path"] = n.H2Path
	}
	if n.H2Host != "" {
		ext["http_host"] = n.H2Host
	}
	if n.HTTPUpgradePath != "" {
		ext["httpupgrade_path"] = n.HTTPUpgradePath
	}
	if n.HTTPUpgradeHost != "" {
		ext["httpupgrade_host"] = n.HTTPUpgradeHost
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolTrojan,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func ssNodeToSpec(n *codec.ShadowsocksNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.Method != "" {
		ext["method"] = n.Method
	}
	if n.Plugin != "" {
		ext["plugin"] = n.Plugin
		// Surface plugin opts under stable keys the converters read. SIP003 plugins
		// use either obfs/obfs-host (obfs-local, simple-obfs) or mode/host
		// (v2ray-plugin, gost-plugin) — try both so converters see a single schema.
		if v, ok := n.PluginOpts["mode"]; ok && v != "" {
			ext["plugin_mode"] = v
		} else if v, ok := n.PluginOpts["obfs"]; ok && v != "" {
			ext["plugin_mode"] = v
		}
		if v, ok := n.PluginOpts["host"]; ok && v != "" {
			ext["plugin_host"] = v
		} else if v, ok := n.PluginOpts["obfs-host"]; ok && v != "" {
			ext["plugin_host"] = v
		}
		if v, ok := n.PluginOpts["path"]; ok && v != "" {
			ext["plugin_path"] = v
		}
		if rawTLS, ok := n.PluginOpts["tls"]; ok {
			switch strings.ToLower(strings.TrimSpace(rawTLS)) {
			case "", "1", "true", "yes":
				ext["plugin_tls"] = true
			}
		}
		if v, ok := n.PluginOpts["password"]; ok && v != "" {
			ext["plugin_password"] = v
		} else if v, ok := n.PluginOpts["passwd"]; ok && v != "" {
			ext["plugin_password"] = v
		}
		if v, ok := n.PluginOpts["version"]; ok && v != "" {
			ext["plugin_version"] = v
		}
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolShadowsocks,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func hysteria2NodeToSpec(n *codec.Hysteria2Node, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if n.Obfs != "" {
		ext["obfs"] = n.Obfs
	}
	if n.ObfsPassword != "" {
		ext["obfs_password"] = n.ObfsPassword
	}
	if len(n.ALPN) > 0 {
		ext["alpn"] = n.ALPN
	}
	if n.Ports != "" {
		ext["mport"] = n.Ports
	}
	if n.PinSHA256 != "" {
		ext["pinSHA256"] = n.PinSHA256
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolHysteria2,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func tuicNodeToSpec(n *codec.TuicNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{
		"uuid": n.UUID,
	}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if len(n.ALPN) > 0 {
		ext["alpn"] = n.ALPN
	}
	if n.CongestionControl != "" {
		ext["congestion_controller"] = n.CongestionControl
	}
	if n.UDPRelayMode != "" {
		ext["udp_relay_mode"] = n.UDPRelayMode
	}
	if n.DisableSNI {
		ext["disable_sni"] = true
	}
	if n.ZeroRTTHandshake {
		ext["zero_rtt_handshake"] = true
	}
	if n.HeartbeatInterval != "" {
		ext["heartbeat_interval"] = n.HeartbeatInterval
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolTUIC,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func anytlsNodeToSpec(n *codec.AnyTLSNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	if n.IdleSessionCheckInterval > 0 {
		ext["idle_session_check_interval_seconds"] = n.IdleSessionCheckInterval
	}
	if n.IdleSessionTimeout > 0 {
		ext["idle_session_timeout_seconds"] = n.IdleSessionTimeout
	}
	if n.MinIdleSession > 0 {
		ext["min_idle_session"] = n.MinIdleSession
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolAnyTLS,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func snellNodeToSpec(n *codec.SnellNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.Version != 0 {
		ext["version"] = n.Version
	}
	// Snell obfs is "tls"/"http" (transport obfuscation), semantically distinct
	// from Hysteria2's salamander-style obfs. Only ClashConverter.convertSnell
	// returns nil today (Snell is Surge-only), and Surge's snell line format
	// does not yet accept obfs; both are projected so a future Surge/Clash-Meta
	// Snell converter can consume them without touching this layer.
	if n.Obfs != "" {
		ext["obfs"] = n.Obfs
	}
	if n.ObfsHost != "" {
		ext["obfs_host"] = n.ObfsHost
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolSnell,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.PSK,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func socks5NodeToSpec(n *codec.SOCKS5Node, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.Username != "" {
		ext["username"] = n.Username
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolSOCKS5,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

func httpNodeToSpec(n *codec.HTTPNode, raw string) contracts.SubscriptionSpec {
	ext := map[string]any{}
	if n.Username != "" {
		ext["username"] = n.Username
	}
	if n.TLS {
		ext["security"] = "tls"
	}
	if n.SNI != "" {
		ext["server_name"] = n.SNI
	}
	if n.SkipCertVerify {
		ext["skip_cert_verify"] = true
	}
	return contracts.SubscriptionSpec{
		URI:        raw,
		Protocol:   contracts.ProtocolHTTP,
		Host:       n.Host,
		Port:       n.Port,
		Password:   n.Password,
		NodeName:   n.NodeName,
		Extensions: ext,
	}
}

package singbox

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/core/routing"
)

const chainOutboundPrefix = "__chain_out__:"

func chainOutboundTag(tag string) string {
	return chainOutboundPrefix + tag
}

func shadowTLSInnerSSTag(tag string) string {
	return tag + "__ss"
}

// BuildConfig deterministically renders a complete sing-box v1.14+ JSON configuration
// for the given SingboxConfig and managed inbounds.
func BuildConfig(cfg SingboxConfig, inbounds []*SingboxInbound) ([]byte, error) {
	return BuildConfigFull(cfg, inbounds, nil, nil)
}

// BuildConfigWithOutbounds deterministically renders a complete sing-box v1.14+
// JSON configuration including managed inbounds, chain inbound outbounds/rules,
// and standalone named outbounds emitted in tag order under outbounds[] as
// __out__:<tag> (with companion __out__:<tag>:shadowtls when needed).
func BuildConfigWithOutbounds(cfg SingboxConfig, inbounds []*SingboxInbound, standaloneOutbounds []contracts.OutboundSpec) ([]byte, error) {
	return BuildConfigFull(cfg, inbounds, standaloneOutbounds, nil)
}

// BuildConfigFull deterministically renders a complete sing-box v1.14+ JSON
// configuration including managed inbounds, chain inbound outbounds and rules
// pinned strictly at the top, standalone named outbounds under outbounds[] as
// __out__:<tag>, an automatic sniff action rule inserted right after chain
// rules when any enabled rule has domain matchers, and custom routing rules
// rendered via routing.RenderSingboxRouteRules (expanding shadow-tls direct
// inbounds to [tag, tag+"__ss"]).
func BuildConfigFull(cfg SingboxConfig, inbounds []*SingboxInbound, standaloneOutbounds []contracts.OutboundSpec, resolvedRules []routing.ResolvedRule) ([]byte, error) {
	logLevel := strings.ToLower(strings.TrimSpace(cfg.LogLevel))
	if logLevel == "" {
		logLevel = "info"
	}
	if _, ok := validSingboxLogLevels[logLevel]; !ok {
		return nil, fmt.Errorf("singbox: invalid log_level %q", cfg.LogLevel)
	}

	sorted := append(([]*SingboxInbound)(nil), inbounds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Tag() < sorted[j].Tag() })

	outboundSet := make(map[string]struct{}, len(standaloneOutbounds))
	for _, ob := range standaloneOutbounds {
		outboundSet[ob.Tag] = struct{}{}
	}

	renderedInbounds := make([]map[string]any, 0, len(sorted))
	outbounds := []map[string]any{
		{
			"type": "direct",
			"tag":  "direct",
		},
	}
	chainRules := make([]map[string]any, 0)
	directInboundTags := make(map[string][]string, len(sorted))

	for _, inb := range sorted {
		if inb == nil {
			return nil, fmt.Errorf("singbox: nil inbound in config build")
		}
		if err := inb.Validate(); err != nil {
			return nil, fmt.Errorf("singbox: validate inbound %q: %w", inb.Tag(), err)
		}

		isChain := inb.GetInboundType() == contracts.InboundTypeChain
		if isChain && inb.ListenAddr() != "127.0.0.1" {
			return nil, fmt.Errorf("singbox: chain inbound %q must listen on 127.0.0.1, got %q", inb.Tag(), inb.ListenAddr())
		}

		entries, routeInboundTags, err := buildInboundEntries(inb)
		if err != nil {
			return nil, fmt.Errorf("singbox: build inbound %q: %w", inb.Tag(), err)
		}
		renderedInbounds = append(renderedInbounds, entries...)

		if isChain {
			if obTag := strings.TrimSpace(inb.GetOutboundTag()); obTag != "" {
				if _, ok := outboundSet[obTag]; !ok {
					return nil, fmt.Errorf("singbox: chain inbound %q references missing outbound %q", inb.Tag(), obTag)
				}
				chainRules = append(chainRules, map[string]any{
					"inbound":  routeInboundTags,
					"action":   "route",
					"outbound": chain.OutboundKernelTag(obTag),
				})
			} else {
				rawURI := strings.TrimSpace(inb.GetChainOutboundURI())
				if rawURI == "" {
					return nil, fmt.Errorf("singbox: chain inbound %q has empty chain_outbound_uri", inb.Tag())
				}
				spec, err := chain.ParseURI(rawURI)
				if err != nil {
					return nil, fmt.Errorf("singbox: parse chain uri for %q: %w", inb.Tag(), err)
				}
				outTag := chainOutboundTag(inb.Tag())
				renderedObs, err := chain.RenderSingboxOutbounds(outTag, spec)
				if err != nil {
					return nil, fmt.Errorf("singbox: render chain outbound for %q: %w", inb.Tag(), err)
				}
				outbounds = append(outbounds, renderedObs...)
				chainRules = append(chainRules, map[string]any{
					"inbound":  routeInboundTags,
					"action":   "route",
					"outbound": outTag,
				})
			}
		} else {
			directInboundTags[inb.Tag()] = routeInboundTags
		}
	}

	sortedOutbounds := append(([]contracts.OutboundSpec)(nil), standaloneOutbounds...)
	sort.Slice(sortedOutbounds, func(i, j int) bool { return sortedOutbounds[i].Tag < sortedOutbounds[j].Tag })
	for _, ob := range sortedOutbounds {
		rawURI := strings.TrimSpace(ob.URI)
		if rawURI == "" {
			return nil, fmt.Errorf("singbox: outbound %q has empty uri", ob.Tag)
		}
		spec, err := chain.ParseURI(rawURI)
		if err != nil {
			return nil, fmt.Errorf("singbox: parse outbound uri for %q: %w", ob.Tag, err)
		}
		renderedObs, err := chain.RenderSingboxOutbounds(chain.OutboundKernelTag(ob.Tag), spec)
		if err != nil {
			return nil, fmt.Errorf("singbox: render outbound %q: %w", ob.Tag, err)
		}
		outbounds = append(outbounds, renderedObs...)
	}

	for _, r := range resolvedRules {
		if !r.Spec.Enabled {
			continue
		}
		target := strings.ToLower(r.Spec.OutboundTag)
		if target != contracts.RoutingTargetDirect && target != contracts.RoutingTargetBlock {
			if _, ok := outboundSet[r.Spec.OutboundTag]; !ok {
				return nil, fmt.Errorf("singbox: routing rule %q references missing outbound %q", r.Spec.Tag, r.Spec.OutboundTag)
			}
		}
	}

	needsSniff := routing.AnyEnabledHasDomainMatchers(resolvedRules)
	rules := routing.RenderSingboxRouteRules(chainRules, resolvedRules, directInboundTags, needsSniff)

	root := map[string]any{
		"log": map[string]any{
			"level":     logLevel,
			"timestamp": true,
		},
		"dns": map[string]any{
			"servers": []map[string]any{
				{
					"type": "local",
					"tag":  "local",
				},
			},
		},
		"inbounds":  renderedInbounds,
		"outbounds": outbounds,
		"route": map[string]any{
			"default_domain_resolver": "local",
			"final":                   "direct",
			"rules":                   rules,
		},
	}

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("singbox: marshal config: %w", err)
	}
	return data, nil
}

func buildInboundEntries(inb *SingboxInbound) ([]map[string]any, []string, error) {
	switch inb.Protocol() {
	case contracts.ProtocolVLess:
		entry, err := buildVLESSInbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	case contracts.ProtocolVMess:
		entry, err := buildVMessInbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	case contracts.ProtocolTrojan:
		entry, err := buildTrojanInbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	case contracts.ProtocolShadowsocks:
		return buildSSInbounds(inb)

	case contracts.ProtocolHysteria2:
		entry, err := buildHysteria2Inbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	case contracts.ProtocolTUIC:
		entry, err := buildTUICInbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	case contracts.ProtocolAnyTLS:
		entry, err := buildAnyTLSInbound(inb)
		if err != nil {
			return nil, nil, err
		}
		return []map[string]any{entry}, []string{inb.Tag()}, nil

	default:
		return nil, nil, fmt.Errorf("%w: %q", ErrProtocolNotSupported, inb.Protocol())
	}
}

func baseInboundObject(inb *SingboxInbound, inboundType string) map[string]any {
	return map[string]any{
		"type":        inboundType,
		"tag":         inb.Tag(),
		"listen":      inb.ListenAddr(),
		"listen_port": int(inb.Port()),
	}
}

func buildVLESSInbound(inb *SingboxInbound) (map[string]any, error) {
	v := inb.ProtocolParams.VLESS
	user := map[string]any{
		"name": "default",
		"uuid": v.UUID,
	}
	if v.Flow != "" {
		user["flow"] = v.Flow
	}

	m := baseInboundObject(inb, "vless")
	m["users"] = []map[string]any{user}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, nil)
	if err != nil {
		return nil, err
	}
	if tlsObj != nil {
		m["tls"] = tlsObj
	}

	trObj, err := buildSingboxInboundTransport(inb.ProtocolParams.Transport)
	if err != nil {
		return nil, err
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func buildVMessInbound(inb *SingboxInbound) (map[string]any, error) {
	v := inb.ProtocolParams.VMess
	m := baseInboundObject(inb, "vmess")
	m["users"] = []map[string]any{
		{
			"name":    "default",
			"uuid":    v.UUID,
			"alterId": v.AlterID,
		},
	}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, nil)
	if err != nil {
		return nil, err
	}
	if tlsObj != nil {
		m["tls"] = tlsObj
	}

	trObj, err := buildSingboxInboundTransport(inb.ProtocolParams.Transport)
	if err != nil {
		return nil, err
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func buildTrojanInbound(inb *SingboxInbound) (map[string]any, error) {
	tr := inb.ProtocolParams.Trojan
	m := baseInboundObject(inb, "trojan")
	m["users"] = []map[string]any{
		{
			"name":     "default",
			"password": tr.Password,
		},
	}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, nil)
	if err != nil {
		return nil, err
	}
	if tlsObj == nil {
		return nil, fmt.Errorf("%w: trojan requires tls or reality security", ErrMissingCredential)
	}
	m["tls"] = tlsObj

	trObj, err := buildSingboxInboundTransport(inb.ProtocolParams.Transport)
	if err != nil {
		return nil, err
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func buildSSInbounds(inb *SingboxInbound) ([]map[string]any, []string, error) {
	ss := inb.ProtocolParams.SS
	if err := protocolparams.ValidateSS2022Cipher(ss.Cipher); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrProtocolNotSupported, err)
	}
	if err := protocolparams.ValidateSS2022Password(ss.Cipher, ss.Password); err != nil {
		return nil, nil, fmt.Errorf("singbox: %w", err)
	}
	plugin := strings.TrimSpace(ss.Plugin)
	if plugin == "" {
		m := baseInboundObject(inb, "shadowsocks")
		m["method"] = ss.Cipher
		m["password"] = ss.Password
		if !ss.UDP {
			m["network"] = "tcp"
		}
		return []map[string]any{m}, []string{inb.Tag()}, nil
	}
	if plugin != "shadow-tls" {
		return nil, nil, fmt.Errorf("%w: sing-box shadowsocks inbound does not support SIP003 plugins (%q)", ErrProtocolNotSupported, ss.Plugin)
	}

	hsHost, hsPort, err := parseHostPortTarget(ss.PluginOpts["host"], 443)
	if err != nil {
		return nil, nil, err
	}
	ver := 3
	if verStr := strings.TrimSpace(ss.PluginOpts["version"]); verStr != "" {
		parsed, convErr := strconv.Atoi(verStr)
		if convErr != nil || parsed < 1 || parsed > 3 {
			return nil, nil, fmt.Errorf("%w: invalid shadow-tls version %q", ErrProtocolNotSupported, verStr)
		}
		ver = parsed
	}
	pwd := strings.TrimSpace(ss.PluginOpts["password"])
	if pwd == "" {
		pwd = strings.TrimSpace(ss.PluginOpts["passwd"])
	}

	innerTag := shadowTLSInnerSSTag(inb.Tag())
	stls := baseInboundObject(inb, "shadowtls")
	stls["version"] = ver
	stls["handshake"] = map[string]any{
		"server":      hsHost,
		"server_port": hsPort,
	}
	stls["detour"] = innerTag

	switch ver {
	case 3:
		stls["users"] = []map[string]any{
			{
				"name":     "default",
				"password": pwd,
			},
		}
		stls["strict_mode"] = true
	case 2:
		stls["password"] = pwd
	case 1:
		// ShadowTLS v1 does not use password authentication.
	}

	innerSS := map[string]any{
		"type":     "shadowsocks",
		"tag":      innerTag,
		"listen":   "127.0.0.1",
		"method":   ss.Cipher,
		"password": ss.Password,
		"network":  "tcp",
	}

	return []map[string]any{stls, innerSS}, []string{inb.Tag(), innerTag}, nil
}

func buildHysteria2Inbound(inb *SingboxInbound) (map[string]any, error) {
	hy2 := inb.ProtocolParams.Hysteria2
	m := baseInboundObject(inb, "hysteria2")
	m["users"] = []map[string]any{
		{
			"name":     "default",
			"password": hy2.Password,
		},
	}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, []string{"h3"})
	if err != nil {
		return nil, err
	}
	if tlsObj == nil {
		return nil, fmt.Errorf("%w: hysteria2 requires tls security", ErrMissingCredential)
	}
	m["tls"] = tlsObj

	if hy2.Up != "" {
		upMbps, err := parseBandwidthMbps(hy2.Up)
		if err != nil {
			return nil, err
		}
		m["up_mbps"] = upMbps
	}
	if hy2.Down != "" {
		downMbps, err := parseBandwidthMbps(hy2.Down)
		if err != nil {
			return nil, err
		}
		m["down_mbps"] = downMbps
	}
	if hy2.IgnoreClientBandwidth {
		m["ignore_client_bandwidth"] = true
	}
	if hy2.Obfs != "" {
		m["obfs"] = map[string]any{
			"type":     hy2.Obfs,
			"password": hy2.ObfsPassword,
		}
	}
	if hy2.Masquerade != "" {
		masq, err := parseHysteria2Masquerade(hy2.Masquerade)
		if err != nil {
			return nil, err
		}
		if masq != nil {
			m["masquerade"] = masq
		}
	}
	return m, nil
}

func buildTUICInbound(inb *SingboxInbound) (map[string]any, error) {
	t := inb.ProtocolParams.TUIC
	m := baseInboundObject(inb, "tuic")
	m["users"] = []map[string]any{
		{
			"name":     "default",
			"uuid":     t.UUID,
			"password": t.Password,
		},
	}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, []string{"h3"})
	if err != nil {
		return nil, err
	}
	if tlsObj == nil {
		return nil, fmt.Errorf("%w: tuic requires tls security", ErrMissingCredential)
	}
	m["tls"] = tlsObj

	cc := t.CongestionController
	if cc == "" {
		cc = "bbr"
	}
	m["congestion_control"] = cc

	if t.ZeroRTTHandshake {
		m["zero_rtt_handshake"] = true
	}
	if t.HeartbeatInterval != "" {
		hb, err := formatTUICHeartbeat(t.HeartbeatInterval)
		if err != nil {
			return nil, err
		}
		m["heartbeat"] = hb
	}
	return m, nil
}

func buildAnyTLSInbound(inb *SingboxInbound) (map[string]any, error) {
	a := inb.ProtocolParams.AnyTLS
	m := baseInboundObject(inb, "anytls")
	m["users"] = []map[string]any{
		{
			"name":     "default",
			"password": a.Password,
		},
	}

	tlsObj, err := buildSingboxInboundTLS(inb.ProtocolParams.Security, nil)
	if err != nil {
		return nil, err
	}
	if tlsObj == nil {
		return nil, fmt.Errorf("%w: anytls requires tls security", ErrMissingCredential)
	}
	m["tls"] = tlsObj

	if lines := parsePaddingSchemeLines(a.PaddingScheme); len(lines) > 0 {
		m["padding_scheme"] = lines
	}
	return m, nil
}

func parsePaddingSchemeLines(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	lines := make([]string, 0, len(parts))
	for _, line := range parts {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func buildSingboxInboundTLS(sec *protocolparams.SecuritySpec, defaultALPN []string) (map[string]any, error) {
	if sec == nil || sec.Kind == "" || sec.Kind == contracts.SecurityNone {
		return nil, nil
	}

	switch sec.Kind {
	case contracts.SecurityTLS:
		if sec.TLS == nil {
			return nil, fmt.Errorf("%w: tls spec is nil", ErrMissingCredential)
		}
		tlsObj := map[string]any{
			"enabled": true,
		}
		if sec.TLS.SNI != "" {
			tlsObj["server_name"] = sec.TLS.SNI
		}
		alpn := slices.Clone(sec.TLS.ALPN)
		if len(alpn) == 0 && len(defaultALPN) > 0 {
			alpn = slices.Clone(defaultALPN)
		}
		if len(alpn) > 0 {
			tlsObj["alpn"] = alpn
		}
		if sec.TLS.MinVersion != "" {
			minVer, err := normalizeSingboxTLSVersion(sec.TLS.MinVersion)
			if err != nil {
				return nil, err
			}
			tlsObj["min_version"] = minVer
		}
		if sec.TLS.CertFile != "" && sec.TLS.KeyFile != "" {
			tlsObj["certificate_path"] = sec.TLS.CertFile
			tlsObj["key_path"] = sec.TLS.KeyFile
		}
		return tlsObj, nil

	case contracts.SecurityReality:
		rc := sec.Reality
		if rc == nil {
			return nil, fmt.Errorf("%w: reality spec is nil", ErrMissingCredential)
		}
		host, port, err := parseHostPortTarget(rc.Target, 443)
		if err != nil {
			return nil, err
		}
		realityObj := map[string]any{
			"enabled": true,
			"handshake": map[string]any{
				"server":      host,
				"server_port": port,
			},
		}
		if rc.PrivateKey != "" {
			realityObj["private_key"] = rc.PrivateKey
		}
		if len(rc.ShortIDs) > 0 {
			realityObj["short_id"] = slices.Clone(rc.ShortIDs)
		}
		if rc.MaxTimeDiff != "" {
			mtd, err := formatSingboxDurationSeconds(rc.MaxTimeDiff)
			if err != nil {
				return nil, err
			}
			realityObj["max_time_difference"] = mtd
		}
		// Reality TLS blocks in sing-box MUST NOT contain certificate_path or key_path.
		tlsObj := map[string]any{
			"enabled": true,
			"reality": realityObj,
		}
		if len(rc.ServerNames) > 0 {
			tlsObj["server_name"] = rc.ServerNames[0]
		}
		return tlsObj, nil

	default:
		return nil, fmt.Errorf("%w: unsupported security %q", ErrProtocolNotSupported, sec.Kind)
	}
}

func buildSingboxInboundTransport(t *protocolparams.TransportSpec) (map[string]any, error) {
	if t == nil || t.Kind == "" || t.Kind == contracts.TransportTCP {
		return nil, nil
	}

	switch t.Kind {
	case contracts.TransportWS:
		tr := map[string]any{"type": "ws"}
		if t.WSPath != "" {
			tr["path"] = t.WSPath
		}
		if t.WSHost != "" {
			tr["headers"] = map[string]any{"Host": t.WSHost}
		}
		return tr, nil

	case contracts.TransportGRPC:
		tr := map[string]any{"type": "grpc"}
		if t.GRPCServiceName != "" {
			tr["service_name"] = t.GRPCServiceName
		}
		return tr, nil

	case "h2", contracts.TransportHTTP:
		tr := map[string]any{"type": "http"}
		if len(t.HTTPHost) > 0 {
			tr["host"] = slices.Clone(t.HTTPHost)
		}
		if t.HTTPPath != "" {
			tr["path"] = t.HTTPPath
		}
		return tr, nil

	case contracts.TransportHTTPUpgrade:
		tr := map[string]any{"type": "httpupgrade"}
		if t.HTTPUpgradeHost != "" {
			tr["host"] = t.HTTPUpgradeHost
		}
		if t.HTTPUpgradePath != "" {
			tr["path"] = t.HTTPUpgradePath
		}
		return tr, nil

	default:
		return nil, fmt.Errorf("%w: transport %q not supported by sing-box", ErrProtocolNotSupported, t.Kind)
	}
}

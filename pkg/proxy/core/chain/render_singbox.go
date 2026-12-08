package chain

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

var singboxUTLSFingerprints = map[string]struct{}{
	"chrome":                     {},
	"firefox":                    {},
	"edge":                       {},
	"safari":                     {},
	"360":                        {},
	"qq":                         {},
	"ios":                        {},
	"android":                    {},
	"random":                     {},
	"randomized":                 {},
	"chrome_psk":                 {},
	"chrome_psk_shuffle":         {},
	"chrome_padding_psk_shuffle": {},
	"chrome_pq":                  {},
	"chrome_pq_psk":              {},
}

var singboxVMessCiphers = map[string]struct{}{
	"auto":              {},
	"none":              {},
	"zero":              {},
	"aes-128-cfb":       {},
	"aes-128-gcm":       {},
	"chacha20-poly1305": {},
}

// RenderSingboxOutbounds converts an OutboundSpec into one or more sing-box v1.14+
// outbound JSON objects. The primary outbound always carries `"tag": tag`.
// Normally returns a single-element slice; returns [companionShadowTLS, primaryShadowsocks]
// when rendering Shadowsocks with a `shadow-tls` SIP003 plugin via `detour`.
func RenderSingboxOutbounds(tag string, spec *OutboundSpec) ([]map[string]any, error) {
	if spec == nil {
		return nil, fmt.Errorf("chain: nil outbound spec")
	}
	if strings.TrimSpace(tag) == "" {
		return nil, fmt.Errorf("chain: empty sing-box outbound tag")
	}
	if strings.TrimSpace(spec.Host) == "" {
		return nil, fmt.Errorf("chain: empty target host")
	}
	if spec.Port == 0 || spec.Port > 65535 {
		return nil, fmt.Errorf("chain: port %d out of range [1, 65535]", spec.Port)
	}

	switch spec.Protocol {
	case contracts.ProtocolVLess:
		ob, err := renderSingboxVLESS(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolVMess:
		ob, err := renderSingboxVMess(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolTrojan:
		ob, err := renderSingboxTrojan(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolShadowsocks:
		return renderSingboxShadowsocks(tag, spec)
	case contracts.ProtocolHysteria2:
		ob, err := renderSingboxHysteria2(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolTUIC:
		ob, err := renderSingboxTUIC(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolAnyTLS:
		ob, err := renderSingboxAnyTLS(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolSOCKS5:
		return []map[string]any{renderSingboxSOCKS5(tag, spec)}, nil
	case contracts.ProtocolHTTP:
		ob, err := renderSingboxHTTP(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	case contracts.ProtocolSnell:
		ob, err := renderSingboxSnell(tag, spec)
		if err != nil {
			return nil, err
		}
		return []map[string]any{ob}, nil
	default:
		return nil, fmt.Errorf("singbox does not support chain outbound protocol %q", spec.Protocol)
	}
}

func renderSingboxVLESS(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.UUID == "" {
		return nil, fmt.Errorf("chain: vless requires uuid")
	}
	if spec.Encryption != "" && !strings.EqualFold(spec.Encryption, "none") {
		return nil, fmt.Errorf("singbox does not support VLESS encryption %q; use xray container instead", spec.Encryption)
	}
	if strings.EqualFold(spec.Security, "xtls") {
		return nil, fmt.Errorf("singbox does not support VLESS xtls security; migrate to tls/reality with xtls-rprx-vision")
	}

	tlsObj, err := buildSingboxTLS(spec)
	if err != nil {
		return nil, err
	}
	trObj, err := buildSingboxTransport(spec)
	if err != nil {
		return nil, err
	}

	if spec.Flow != "" {
		if spec.Flow != "xtls-rprx-vision" {
			return nil, fmt.Errorf("singbox does not support VLESS flow %q (only xtls-rprx-vision is supported)", spec.Flow)
		}
		if trObj != nil {
			return nil, fmt.Errorf("singbox VLESS flow %q is only supported over tcp transport", spec.Flow)
		}
		if tlsObj == nil {
			return nil, fmt.Errorf("singbox VLESS flow %q requires tls or reality security", spec.Flow)
		}
	}

	m := map[string]any{
		"type":            "vless",
		"tag":             tag,
		"server":          spec.Host,
		"server_port":     int(spec.Port),
		"uuid":            spec.UUID,
		"packet_encoding": "xudp",
	}
	if spec.Flow != "" {
		m["flow"] = spec.Flow
	}
	if tlsObj != nil {
		m["tls"] = tlsObj
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func renderSingboxVMess(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.UUID == "" {
		return nil, fmt.Errorf("chain: vmess requires uuid")
	}
	if strings.EqualFold(spec.Security, "xtls") {
		return nil, fmt.Errorf("singbox does not support VMess xtls security; migrate to tls")
	}
	if ht := strings.TrimSpace(spec.HeaderType); ht != "" && !strings.EqualFold(ht, "none") {
		return nil, fmt.Errorf("singbox vmess does not support header_type %q (TCP header obfuscation is unsupported)", spec.HeaderType)
	}

	cipher := strings.ToLower(strings.TrimSpace(spec.Method))
	if cipher == "" {
		cipher = "auto"
	}
	if _, ok := singboxVMessCiphers[cipher]; !ok {
		return nil, fmt.Errorf("singbox does not support vmess security cipher %q", spec.Method)
	}

	tlsObj, err := buildSingboxTLS(spec)
	if err != nil {
		return nil, err
	}
	trObj, err := buildSingboxTransport(spec)
	if err != nil {
		return nil, err
	}

	m := map[string]any{
		"type":        "vmess",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"uuid":        spec.UUID,
		"security":    cipher,
		"alter_id":    spec.AlterID,
	}
	if tlsObj != nil {
		m["tls"] = tlsObj
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func renderSingboxTrojan(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.Password == "" {
		return nil, fmt.Errorf("chain: trojan requires password")
	}
	if spec.Flow != "" {
		return nil, fmt.Errorf("singbox does not support flow %q on trojan outbound", spec.Flow)
	}
	if strings.EqualFold(spec.Security, "xtls") {
		return nil, fmt.Errorf("singbox does not support trojan xtls security; migrate to tls/reality")
	}

	tlsObj, err := buildSingboxTLS(spec)
	if err != nil {
		return nil, err
	}
	trObj, err := buildSingboxTransport(spec)
	if err != nil {
		return nil, err
	}

	m := map[string]any{
		"type":        "trojan",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"password":    spec.Password,
	}
	if tlsObj != nil {
		m["tls"] = tlsObj
	}
	if trObj != nil {
		m["transport"] = trObj
	}
	return m, nil
}

func renderSingboxShadowsocks(tag string, spec *OutboundSpec) ([]map[string]any, error) {
	if spec.Method == "" {
		return nil, fmt.Errorf("chain: shadowsocks requires cipher method")
	}
	if spec.Password == "" {
		return nil, fmt.Errorf("chain: shadowsocks requires password")
	}

	plugin := strings.ToLower(strings.TrimSpace(spec.Plugin))
	if plugin == "shadow-tls" {
		return renderSingboxShadowsocksWithShadowTLS(tag, spec)
	}

	m := map[string]any{
		"type":        "shadowsocks",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"method":      spec.Method,
		"password":    spec.Password,
	}

	if plugin != "" {
		normPlugin, optsStr, err := normalizeSingboxSSPlugin(plugin, spec.PluginOpts)
		if err != nil {
			return nil, err
		}
		m["plugin"] = normPlugin
		if optsStr != "" {
			m["plugin_opts"] = optsStr
		}
	}

	return []map[string]any{m}, nil
}

func renderSingboxShadowsocksWithShadowTLS(tag string, spec *OutboundSpec) ([]map[string]any, error) {
	stlsTag := tag + ":shadowtls"
	pwd := firstMapVal(spec.PluginOpts, "password", "passwd")

	var ver int
	if verStr := strings.TrimSpace(spec.PluginOpts["version"]); verStr != "" {
		parsed, err := strconv.Atoi(verStr)
		if err != nil || parsed < 1 || parsed > 3 {
			return nil, fmt.Errorf("singbox shadow-tls version %q is invalid (supported: 1..3)", verStr)
		}
		ver = parsed
	} else if pwd != "" {
		ver = 3
	}

	sni := firstMapVal(spec.PluginOpts, "host")
	if sni == "" {
		sni = spec.SNI
	}

	tlsObj := map[string]any{
		"enabled": true,
	}
	if sni != "" {
		tlsObj["server_name"] = sni
	}
	if spec.SkipCertVerify || isPluginBoolTrue(firstMapVal(spec.PluginOpts, "skip-cert-verify", "insecure")) {
		tlsObj["insecure"] = true
	}
	if fp := firstMapVal(spec.PluginOpts, "fp", "fingerprint"); fp != "" {
		if err := applySingboxUTLS(tlsObj, fp); err != nil {
			return nil, err
		}
	} else if spec.Fingerprint != "" {
		if err := applySingboxUTLS(tlsObj, spec.Fingerprint); err != nil {
			return nil, err
		}
	}

	companion := map[string]any{
		"type":        "shadowtls",
		"tag":         stlsTag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"tls":         tlsObj,
	}
	if ver > 0 {
		companion["version"] = ver
	}
	if pwd != "" {
		companion["password"] = pwd
	}

	primary := map[string]any{
		"type":     "shadowsocks",
		"tag":      tag,
		"detour":   stlsTag,
		"method":   spec.Method,
		"password": spec.Password,
	}

	return []map[string]any{companion, primary}, nil
}

func normalizeSingboxSSPlugin(plugin string, rawOpts map[string]string) (string, string, error) {
	switch plugin {
	case "obfs-local", "simple-obfs", "obfs":
		var parts []string
		if mode := strings.ToLower(strings.TrimSpace(firstMapVal(rawOpts, "obfs", "mode"))); mode != "" {
			if mode != "http" && mode != "tls" {
				return "", "", fmt.Errorf("singbox shadowsocks obfs-local does not support obfs mode %q (supported: http, tls)", mode)
			}
			parts = append(parts, "obfs="+mode)
		}
		if host := strings.TrimSpace(firstMapVal(rawOpts, "obfs-host", "host")); host != "" {
			parts = append(parts, "obfs-host="+host)
		}
		return "obfs-local", strings.Join(parts, ";"), nil

	case "v2ray-plugin":
		var parts []string
		mode := strings.ToLower(strings.TrimSpace(rawOpts["mode"]))
		if mode != "" {
			if mode != "websocket" && mode != "quic" {
				return "", "", fmt.Errorf("singbox shadowsocks v2ray-plugin does not support mode %q (supported: websocket, quic)", rawOpts["mode"])
			}
			parts = append(parts, "mode="+mode)
		}
		tlsEnabled := false
		if v, ok := rawOpts["tls"]; ok && (v == "" || isPluginBoolTrue(v)) {
			tlsEnabled = true
			parts = append(parts, "tls")
		}
		if mode == "quic" && !tlsEnabled {
			return "", "", fmt.Errorf("singbox shadowsocks v2ray-plugin mode \"quic\" requires tls")
		}
		if host := strings.TrimSpace(rawOpts["host"]); host != "" {
			parts = append(parts, "host="+host)
		}
		if path := strings.TrimSpace(rawOpts["path"]); path != "" {
			parts = append(parts, "path="+path)
		}
		if v, ok := rawOpts["insecure"]; ok && (v == "" || isPluginBoolTrue(v)) {
			parts = append(parts, "insecure")
		} else if isPluginBoolTrue(rawOpts["skip-cert-verify"]) {
			parts = append(parts, "insecure")
		}
		if v, ok := rawOpts["mux"]; ok {
			trimmed := strings.TrimSpace(v)
			switch {
			case trimmed == "" || strings.EqualFold(trimmed, "true"):
				parts = append(parts, "mux")
			case strings.EqualFold(trimmed, "false"):
			default:
				n, err := strconv.Atoi(trimmed)
				if err != nil || n < 0 {
					return "", "", fmt.Errorf("singbox shadowsocks v2ray-plugin invalid mux value %q", v)
				}
				parts = append(parts, "mux="+strconv.Itoa(n))
			}
		}
		return "v2ray-plugin", strings.Join(parts, ";"), nil

	default:
		return "", "", fmt.Errorf("singbox does not support shadowsocks plugin %q", plugin)
	}
}

func isPluginBoolTrue(v string) bool {
	s := strings.TrimSpace(strings.ToLower(v))
	return s == "true" || s == "1"
}

func renderSingboxHysteria2(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.Password == "" {
		return nil, fmt.Errorf("chain: hysteria2 requires password")
	}

	m := map[string]any{
		"type":     "hysteria2",
		"tag":      tag,
		"server":   spec.Host,
		"password": spec.Password,
	}

	if portsRaw := strings.TrimSpace(spec.Ports); portsRaw != "" {
		ports, err := parseSingboxPortRanges(portsRaw)
		if err != nil {
			return nil, err
		}
		m["server_ports"] = ports
	} else {
		m["server_port"] = int(spec.Port)
	}

	if obfs := strings.ToLower(strings.TrimSpace(spec.Obfs)); obfs != "" && obfs != "none" {
		switch obfs {
		case "salamander", "gecko":
		default:
			return nil, fmt.Errorf("singbox hysteria2 does not support obfs type %q (supported: salamander, gecko)", spec.Obfs)
		}
		if spec.ObfsPassword == "" {
			return nil, fmt.Errorf("chain: hysteria2 %s obfs requires obfs password", obfs)
		}
		m["obfs"] = map[string]any{
			"type":     obfs,
			"password": spec.ObfsPassword,
		}
	}

	tlsObj := newSingboxBaseTLS(spec)
	if spec.PinSHA256 != "" {
		pin, err := normalizeSingboxSPKIPin(spec.PinSHA256)
		if err != nil {
			return nil, err
		}
		tlsObj["certificate_public_key_sha256"] = pin
	}
	m["tls"] = tlsObj

	return m, nil
}

func parseSingboxPortRanges(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		sepIdx := strings.IndexAny(token, "-:")
		if sepIdx < 0 {
			p, err := parsePortUint16(token)
			if err != nil {
				return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
			}
			pStr := strconv.Itoa(p)
			out = append(out, pStr+":"+pStr)
			continue
		}
		left := strings.TrimSpace(token[:sepIdx])
		right := strings.TrimSpace(token[sepIdx+1:])
		if strings.ContainsAny(right, "-:") {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		start, err := parsePortUint16(left)
		if err != nil {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		end, err := parsePortUint16(right)
		if err != nil || start > end {
			return nil, fmt.Errorf("chain: invalid hysteria2 port range %q", raw)
		}
		out = append(out, strconv.Itoa(start)+":"+strconv.Itoa(end))
	}
	return out, nil
}

func parsePortUint16(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port out of range")
	}
	return p, nil
}

// normalizeSingboxSPKIPin validates that raw is a 32-byte base64-encoded SPKI
// SHA-256 digest (accepting an optional "sha256/" HPKP prefix) and returns it
// in canonical standard base64. Hex / certificate-level pins cannot be converted
// to SPKI hashes and are rejected explicitly so TLS handshakes do not fail
// silently at runtime.
func normalizeSingboxSPKIPin(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= len("sha256/") && strings.EqualFold(s[:len("sha256/")], "sha256/") {
		s = strings.TrimSpace(s[len("sha256/"):])
	}
	if s == "" {
		return "", fmt.Errorf("singbox hysteria2 requires non-empty base64 SPKI SHA-256 in tls.certificate_public_key_sha256")
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(s); err == nil {
			if len(decoded) == 32 {
				return base64.StdEncoding.EncodeToString(decoded), nil
			}
			break
		}
	}
	return "", fmt.Errorf("singbox hysteria2 only supports 32-byte base64 SPKI SHA-256 in tls.certificate_public_key_sha256 (hex/certificate pinSHA256 is unsupported; use mihomo container instead)")
}

func renderSingboxTUIC(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.UUID == "" || spec.Password == "" {
		return nil, fmt.Errorf("chain: tuic requires uuid and password")
	}
	if _, err := uuid.Parse(spec.UUID); err != nil {
		return nil, fmt.Errorf("chain: tuic requires valid uuid")
	}

	m := map[string]any{
		"type":        "tuic",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"uuid":        spec.UUID,
		"password":    spec.Password,
	}

	if cc := strings.ToLower(strings.TrimSpace(spec.CongestionControl)); cc != "" {
		switch cc {
		case "cubic", "new_reno", "bbr":
			m["congestion_control"] = cc
		default:
			return nil, fmt.Errorf("singbox tuic does not support congestion_control %q (supported: cubic, new_reno, bbr)", spec.CongestionControl)
		}
	}
	if mode := strings.ToLower(strings.TrimSpace(spec.UDPRelayMode)); mode != "" {
		switch mode {
		case "native", "quic":
			m["udp_relay_mode"] = mode
		default:
			return nil, fmt.Errorf("singbox tuic does not support udp_relay_mode %q (supported: native, quic)", spec.UDPRelayMode)
		}
	}

	tlsObj := newSingboxBaseTLS(spec)
	if spec.DisableSNI {
		tlsObj["disable_sni"] = true
	}
	m["tls"] = tlsObj

	return m, nil
}

func renderSingboxAnyTLS(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.Password == "" {
		return nil, fmt.Errorf("chain: anytls requires password")
	}

	tlsObj := newSingboxBaseTLS(spec)
	if spec.Fingerprint != "" {
		if err := applySingboxUTLS(tlsObj, spec.Fingerprint); err != nil {
			return nil, err
		}
	}

	return map[string]any{
		"type":        "anytls",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"password":    spec.Password,
		"tls":         tlsObj,
	}, nil
}

func renderSingboxSOCKS5(tag string, spec *OutboundSpec) map[string]any {
	m := map[string]any{
		"type":        "socks",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
		"version":     "5",
	}
	if spec.Username != "" {
		m["username"] = spec.Username
	}
	if spec.Password != "" {
		m["password"] = spec.Password
	}
	return m
}

func renderSingboxHTTP(tag string, spec *OutboundSpec) (map[string]any, error) {
	m := map[string]any{
		"type":        "http",
		"tag":         tag,
		"server":      spec.Host,
		"server_port": int(spec.Port),
	}
	if spec.Username != "" {
		m["username"] = spec.Username
	}
	if spec.Password != "" {
		m["password"] = spec.Password
	}

	sec := strings.ToLower(strings.TrimSpace(spec.Security))
	switch {
	case spec.TLS || sec == "tls":
		tlsObj := newSingboxBaseTLS(spec)
		if spec.Fingerprint != "" {
			if err := applySingboxUTLS(tlsObj, spec.Fingerprint); err != nil {
				return nil, err
			}
		}
		m["tls"] = tlsObj
	case sec == "" || sec == "none":
	default:
		return nil, fmt.Errorf("singbox http outbound does not support security %q", spec.Security)
	}

	return m, nil
}

func renderSingboxSnell(tag string, spec *OutboundSpec) (map[string]any, error) {
	if spec.Password == "" {
		return nil, fmt.Errorf("chain: snell requires psk")
	}

	switch spec.SnellVersion {
	case 4:
		m := map[string]any{
			"type":        "snell",
			"tag":         tag,
			"server":      spec.Host,
			"server_port": int(spec.Port),
			"psk":         spec.Password,
			"version":     4,
		}
		if spec.Obfs != "" {
			mode := strings.ToLower(strings.TrimSpace(spec.Obfs))
			switch mode {
			case "none", "http", "tls":
				m["obfs_mode"] = mode
			default:
				return nil, fmt.Errorf("singbox snell v4 does not support obfs_mode %q (supported: none, http, tls)", spec.Obfs)
			}
			if spec.ObfsHost != "" && mode != "none" {
				m["obfs_host"] = spec.ObfsHost
			}
		}
		return m, nil

	case 6:
		if (spec.Obfs != "" && !strings.EqualFold(strings.TrimSpace(spec.Obfs), "none")) || spec.ObfsHost != "" {
			return nil, fmt.Errorf("singbox snell v6 outbound does not support obfs options")
		}
		return map[string]any{
			"type":        "snell",
			"tag":         tag,
			"server":      spec.Host,
			"server_port": int(spec.Port),
			"psk":         spec.Password,
			"version":     6,
		}, nil

	case 0:
		return nil, fmt.Errorf("singbox snell outbound requires explicit version 4 or 6 (omitted version defaults to v5 which sing-box does not support; use mihomo container instead)")

	case 1, 2, 3, 5:
		return nil, fmt.Errorf("singbox does not support snell v%d outbound (only v4 and v6); use mihomo container instead", spec.SnellVersion)

	default:
		return nil, fmt.Errorf("singbox does not support snell version %d (supported: 4, 6)", spec.SnellVersion)
	}
}

func newSingboxBaseTLS(spec *OutboundSpec) map[string]any {
	tlsObj := map[string]any{
		"enabled": true,
	}
	if spec.SNI != "" {
		tlsObj["server_name"] = spec.SNI
	}
	if spec.SkipCertVerify {
		tlsObj["insecure"] = true
	}
	if len(spec.ALPN) > 0 {
		alpn := make([]string, 0, len(spec.ALPN))
		for _, a := range spec.ALPN {
			if trimmed := strings.TrimSpace(a); trimmed != "" {
				alpn = append(alpn, trimmed)
			}
		}
		if len(alpn) > 0 {
			tlsObj["alpn"] = alpn
		}
	}
	return tlsObj
}

func applySingboxUTLS(tlsObj map[string]any, rawFP string) error {
	fp := strings.ToLower(strings.TrimSpace(rawFP))
	if fp == "" {
		return nil
	}
	if _, ok := singboxUTLSFingerprints[fp]; !ok {
		return fmt.Errorf("singbox does not support uTLS fingerprint %q", rawFP)
	}
	tlsObj["utls"] = map[string]any{
		"enabled":     true,
		"fingerprint": fp,
	}
	return nil
}

func buildSingboxTLS(spec *OutboundSpec) (map[string]any, error) {
	sec := strings.ToLower(strings.TrimSpace(spec.Security))
	if sec == "none" {
		sec = ""
	}
	if spec.Protocol == contracts.ProtocolTrojan && sec == "" {
		sec = "tls"
	}
	if spec.TLS && sec == "" {
		sec = "tls"
	}

	switch sec {
	case "":
		return nil, nil
	case "tls":
		tlsObj := newSingboxBaseTLS(spec)
		if spec.Fingerprint != "" {
			if err := applySingboxUTLS(tlsObj, spec.Fingerprint); err != nil {
				return nil, err
			}
		}
		return tlsObj, nil
	case "reality":
		if spec.RealityPublicKey == "" {
			return nil, fmt.Errorf("chain: reality requires public key")
		}
		tlsObj := newSingboxBaseTLS(spec)
		fp := spec.Fingerprint
		if fp == "" {
			fp = "chrome"
		}
		if err := applySingboxUTLS(tlsObj, fp); err != nil {
			return nil, err
		}
		ro := map[string]any{
			"enabled":    true,
			"public_key": normalizeSingboxRealityPublicKey(spec.RealityPublicKey),
		}
		if spec.RealityShortID != "" {
			if len(spec.RealityShortID) > 16 || len(spec.RealityShortID)%2 != 0 || !isHexString(spec.RealityShortID) {
				return nil, fmt.Errorf("chain: invalid reality short_id (must be even-length hex up to 16 chars)")
			}
			ro["short_id"] = spec.RealityShortID
		}
		tlsObj["reality"] = ro
		return tlsObj, nil
	default:
		return nil, fmt.Errorf("singbox does not support security %q for %s", spec.Security, spec.Protocol)
	}
}

func normalizeSingboxRealityPublicKey(raw string) string {
	s := strings.TrimSpace(raw)
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.StdEncoding,
		base64.RawStdEncoding,
	} {
		if decoded, err := enc.DecodeString(s); err == nil && len(decoded) == 32 {
			return base64.RawURLEncoding.EncodeToString(decoded)
		}
	}
	return s
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func buildSingboxTransport(spec *OutboundSpec) (map[string]any, error) {
	t := strings.ToLower(strings.TrimSpace(spec.Transport))
	switch t {
	case "", "tcp":
		return nil, nil
	case "ws":
		tr := map[string]any{"type": "ws"}
		if spec.WSPath != "" {
			tr["path"] = spec.WSPath
		}
		if spec.WSHost != "" {
			tr["headers"] = map[string]any{"Host": spec.WSHost}
		}
		return tr, nil
	case "grpc":
		tr := map[string]any{"type": "grpc"}
		if spec.GRPCServiceName != "" {
			tr["service_name"] = spec.GRPCServiceName
		}
		return tr, nil
	case "h2", "http":
		tr := map[string]any{"type": "http"}
		if spec.H2Path != "" {
			tr["path"] = spec.H2Path
		}
		if spec.H2Host != "" {
			if hosts := splitCommaList(spec.H2Host); len(hosts) > 0 {
				tr["host"] = hosts
			}
		}
		return tr, nil
	case "httpupgrade":
		tr := map[string]any{"type": "httpupgrade"}
		if spec.HTTPUpgradePath != "" {
			tr["path"] = spec.HTTPUpgradePath
		}
		if spec.HTTPUpgradeHost != "" {
			tr["host"] = spec.HTTPUpgradeHost
		}
		return tr, nil
	case "xhttp", "splithttp":
		return nil, fmt.Errorf("singbox does not support %s transport for %s; use xray container instead", t, spec.Protocol)
	default:
		return nil, fmt.Errorf("singbox does not support %s transport for %s", t, spec.Protocol)
	}
}

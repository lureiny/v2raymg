package singbox

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
)

// GetUserSubscriptions returns one SubscriptionSpec per accessible singbox inbound
// for which the requested user currently has a forward port mapping.
func (c *SingboxContainer) GetUserSubscriptions(req contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	if req.User.Username == "" {
		return nil, fmt.Errorf("singbox: subscription request missing username")
	}
	if req.Host == "" {
		return nil, fmt.Errorf("singbox: subscription request missing host")
	}
	if c.userMgr == nil {
		return nil, nil
	}

	type inboundSubSnapshot struct {
		inb  *SingboxInbound
		meta contracts.InboundMeta
	}
	c.inboundsMu.Lock()
	snapshots := make([]inboundSubSnapshot, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		snapshots = append(snapshots, inboundSubSnapshot{
			inb:  inb,
			meta: c.enrichInboundMetaLocked(inb.Meta()),
		})
	}
	c.inboundsMu.Unlock()
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].inb.Tag() < snapshots[j].inb.Tag() })

	specs := make([]contracts.SubscriptionSpec, 0, len(snapshots))
	for _, snap := range snapshots {
		inb := snap.inb
		if !c.userMgr.CanUserAccessInboundByUsername(req.User.Username, snap.meta.Groups) {
			log.Debugf("singbox: subscription skip inbound %q for user %q (access denied)", inb.Tag(), req.User.Username)
			continue
		}
		port, ok := c.userMgr.GetUserPortByDst(req.User.Username, inb.Port())
		if !ok {
			log.Debugf("singbox: subscription skip inbound %q for user %q (no forward port mapping)", inb.Tag(), req.User.Username)
			continue
		}
		spec, err := buildSubscriptionSpecWithMeta(inb, snap.meta, req, port)
		if err != nil {
			if errors.Is(err, ErrProtocolNotSupported) {
				log.Warnf("singbox: skip inbound %q with unsupported protocol in subscription: %v", inb.Tag(), err)
				continue
			}
			return nil, fmt.Errorf("singbox: subscription for inbound %q: %w", inb.Tag(), err)
		}
		specs = append(specs, spec)
	}

	return specs, nil
}

func buildSubscriptionSpec(inb *SingboxInbound, req contracts.SubscriptionRequest, port uint32) (contracts.SubscriptionSpec, error) {
	return buildSubscriptionSpecWithMeta(inb, inb.Meta(), req, port)
}

func buildSubscriptionSpecWithMeta(inb *SingboxInbound, meta contracts.InboundMeta, req contracts.SubscriptionRequest, port uint32) (contracts.SubscriptionSpec, error) {
	nodeName := chain.ResolveSubscriptionNodeName(req.NodeName, inb.Tag(), meta)
	return buildSubscriptionSpecWithNodeName(inb, req.Host, port, req.User.Username, nodeName)
}

func buildSubscriptionSpecWithNodeName(inb *SingboxInbound, host string, port uint32, username, nodeName string) (contracts.SubscriptionSpec, error) {
	spec := contracts.SubscriptionSpec{
		Host:       host,
		Port:       port,
		NodeName:   nodeName,
		InboundTag: inb.Tag(),
		Username:   username,
		Extensions: map[string]any{},
	}

	switch inb.Protocol() {
	case contracts.ProtocolVLess:
		if err := fillVLESSSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolVMess:
		if err := fillVMessSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolTrojan:
		if err := fillTrojanSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolShadowsocks:
		if err := fillSSSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolHysteria2:
		if err := fillHysteria2SubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolTUIC:
		if err := fillTuicSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	case contracts.ProtocolAnyTLS:
		if err := fillAnyTLSSubscriptionSpec(&spec, inb); err != nil {
			return contracts.SubscriptionSpec{}, err
		}
	default:
		return contracts.SubscriptionSpec{}, fmt.Errorf("%w: %q", ErrProtocolNotSupported, inb.Protocol())
	}

	return spec, nil
}

func shouldSkipCertVerifyForClient(sec *protocolparams.SecuritySpec) bool {
	if sec == nil || sec.TLS == nil {
		return false
	}
	return sec.TLS.CertSource == "self_signed" || sec.TLS.SkipCertVerify
}

func applyStreamTransportToExt(spec *contracts.SubscriptionSpec, t *protocolparams.TransportSpec) {
	if t == nil {
		return
	}
	switch t.Kind {
	case contracts.TransportWS:
		spec.Extensions["transport"] = "ws"
		if t.WSPath != "" {
			spec.Extensions["ws_path"] = t.WSPath
		}
		if t.WSHost != "" {
			spec.Extensions["ws_host"] = t.WSHost
		}
	case contracts.TransportGRPC:
		spec.Extensions["transport"] = "grpc"
		if t.GRPCServiceName != "" {
			spec.Extensions["grpc_service_name"] = t.GRPCServiceName
		}
	case "h2", contracts.TransportHTTP:
		spec.Extensions["transport"] = "h2"
		if t.HTTPPath != "" {
			spec.Extensions["http_path"] = t.HTTPPath
		}
		if len(t.HTTPHost) > 0 {
			spec.Extensions["http_host"] = strings.Join(t.HTTPHost, ",")
		}
	case contracts.TransportHTTPUpgrade:
		spec.Extensions["transport"] = "httpupgrade"
		if t.HTTPUpgradePath != "" {
			spec.Extensions["httpupgrade_path"] = t.HTTPUpgradePath
		}
		if t.HTTPUpgradeHost != "" {
			spec.Extensions["httpupgrade_host"] = t.HTTPUpgradeHost
		}
	case contracts.TransportTCP, "":
	}
}

func fillVLESSSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.VLESS == nil {
		return fmt.Errorf("%w: vless inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	v := inb.ProtocolParams.VLESS
	if v.UUID == "" {
		return fmt.Errorf("%w: vless inbound %q has empty uuid", ErrMissingCredential, inb.Tag())
	}
	spec.Protocol = contracts.ProtocolVLess
	spec.Password = v.UUID

	node := &codec.VLessNode{
		NodeName: spec.NodeName,
		Host:     spec.Host,
		Port:     spec.Port,
		UUID:     v.UUID,
		Flow:     v.Flow,
	}
	if v.Flow != "" {
		spec.Extensions["flow"] = v.Flow
	}

	if sec := inb.ProtocolParams.Security; sec != nil {
		switch sec.Kind {
		case contracts.SecurityTLS:
			node.Security = "tls"
			spec.Extensions["security"] = "tls"
			if sec.TLS != nil {
				node.SNI = sec.TLS.SNI
				if sec.TLS.SNI != "" {
					spec.Extensions["server_name"] = sec.TLS.SNI
				}
				if shouldSkipCertVerifyForClient(sec) {
					node.SkipCertVerify = true
					spec.Extensions["skip_cert_verify"] = true
				}
				if sec.TLS.UTLSFingerprint != "" {
					node.Fingerprint = sec.TLS.UTLSFingerprint
					spec.Extensions["utls_fingerprint"] = sec.TLS.UTLSFingerprint
				}
			}
		case contracts.SecurityReality:
			node.Security = "reality"
			spec.Extensions["security"] = "reality"
			if rc := sec.Reality; rc != nil {
				if rc.PublicKey != "" {
					node.RealityPublicKey = rc.PublicKey
					spec.Extensions["reality_public_key"] = rc.PublicKey
				}
				if len(rc.ShortIDs) > 0 {
					node.RealityShortID = rc.ShortIDs[0]
					spec.Extensions["reality_short_ids"] = slices.Clone(rc.ShortIDs)
				}
				if len(rc.ServerNames) > 0 && node.SNI == "" {
					node.SNI = rc.ServerNames[0]
					spec.Extensions["server_name"] = rc.ServerNames[0]
				}
			}
		}
	}

	if t := inb.ProtocolParams.Transport; t != nil {
		applyStreamTransportToExt(spec, t)
		switch t.Kind {
		case contracts.TransportWS:
			node.Transport = "ws"
			node.WSPath = t.WSPath
			node.WSHost = t.WSHost
		case contracts.TransportGRPC:
			node.Transport = "grpc"
			node.GRPCServiceName = t.GRPCServiceName
		case "h2", contracts.TransportHTTP:
			node.Transport = "h2"
			node.H2Path = t.HTTPPath
			if len(t.HTTPHost) > 0 {
				node.H2Host = strings.Join(t.HTTPHost, ",")
			}
		case contracts.TransportHTTPUpgrade:
			node.Transport = "httpupgrade"
			node.HTTPUpgradePath = t.HTTPUpgradePath
			node.HTTPUpgradeHost = t.HTTPUpgradeHost
		case contracts.TransportTCP, "":
		}
	}

	spec.URI = node.Encode()
	return nil
}

func fillVMessSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.VMess == nil {
		return fmt.Errorf("%w: vmess inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	v := inb.ProtocolParams.VMess
	if v.UUID == "" {
		return fmt.Errorf("%w: vmess inbound %q has empty uuid", ErrMissingCredential, inb.Tag())
	}
	spec.Protocol = contracts.ProtocolVMess
	spec.Password = v.UUID

	node := &codec.VMessNode{
		NodeName: spec.NodeName,
		Host:     spec.Host,
		Port:     spec.Port,
		UUID:     v.UUID,
		AlterId:  v.AlterID,
		Cipher:   v.Cipher,
	}
	spec.Extensions["alter_id"] = v.AlterID

	if sec := inb.ProtocolParams.Security; sec != nil {
		switch sec.Kind {
		case contracts.SecurityTLS:
			node.Security = "tls"
			spec.Extensions["security"] = "tls"
			if sec.TLS != nil {
				node.SNI = sec.TLS.SNI
				if sec.TLS.SNI != "" {
					spec.Extensions["server_name"] = sec.TLS.SNI
				}
				if len(sec.TLS.ALPN) > 0 {
					node.ALPN = slices.Clone(sec.TLS.ALPN)
				}
				if shouldSkipCertVerifyForClient(sec) {
					node.SkipCertVerify = true
					spec.Extensions["skip_cert_verify"] = true
				}
				if sec.TLS.UTLSFingerprint != "" {
					node.Fingerprint = sec.TLS.UTLSFingerprint
					spec.Extensions["utls_fingerprint"] = sec.TLS.UTLSFingerprint
				}
			}
		case contracts.SecurityReality:
			spec.Extensions["security"] = "reality"
			if rc := sec.Reality; rc != nil {
				if rc.PublicKey != "" {
					spec.Extensions["reality_public_key"] = rc.PublicKey
				}
				if len(rc.ShortIDs) > 0 {
					spec.Extensions["reality_short_ids"] = slices.Clone(rc.ShortIDs)
				}
				if len(rc.ServerNames) > 0 && node.SNI == "" {
					node.SNI = rc.ServerNames[0]
					spec.Extensions["server_name"] = rc.ServerNames[0]
				}
			}
		}
	}

	if t := inb.ProtocolParams.Transport; t != nil {
		applyStreamTransportToExt(spec, t)
		switch t.Kind {
		case contracts.TransportWS:
			node.Transport = "ws"
			node.WSPath = t.WSPath
			node.WSHost = t.WSHost
		case contracts.TransportGRPC:
			node.Transport = "grpc"
			node.GRPCServiceName = t.GRPCServiceName
		case "h2", contracts.TransportHTTP:
			node.Transport = "h2"
			node.H2Path = t.HTTPPath
			if len(t.HTTPHost) > 0 {
				node.H2Host = strings.Join(t.HTTPHost, ",")
			}
		case contracts.TransportHTTPUpgrade:
			node.Transport = "httpupgrade"
			node.HTTPUpgradePath = t.HTTPUpgradePath
			node.HTTPUpgradeHost = t.HTTPUpgradeHost
		case contracts.TransportTCP, "":
		}
	}

	spec.URI = node.Encode()
	return nil
}

func fillTrojanSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.Trojan == nil {
		return fmt.Errorf("%w: trojan inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	tr := inb.ProtocolParams.Trojan
	if tr.Password == "" {
		return fmt.Errorf("%w: trojan inbound %q has empty password", ErrMissingCredential, inb.Tag())
	}
	spec.Protocol = contracts.ProtocolTrojan
	spec.Password = tr.Password

	node := &codec.TrojanNode{
		NodeName: spec.NodeName,
		Host:     spec.Host,
		Port:     spec.Port,
		Password: tr.Password,
	}

	if sec := inb.ProtocolParams.Security; sec != nil {
		switch sec.Kind {
		case contracts.SecurityTLS:
			spec.Extensions["security"] = "tls"
			if sec.TLS != nil {
				node.SNI = sec.TLS.SNI
				if sec.TLS.SNI != "" {
					spec.Extensions["server_name"] = sec.TLS.SNI
				}
				if shouldSkipCertVerifyForClient(sec) {
					node.SkipCertVerify = true
					spec.Extensions["skip_cert_verify"] = true
				}
				if sec.TLS.UTLSFingerprint != "" {
					node.Fingerprint = sec.TLS.UTLSFingerprint
					spec.Extensions["utls_fingerprint"] = sec.TLS.UTLSFingerprint
				}
			}
		case contracts.SecurityReality:
			node.Security = "reality"
			spec.Extensions["security"] = "reality"
			if rc := sec.Reality; rc != nil {
				if rc.PublicKey != "" {
					node.RealityPublicKey = rc.PublicKey
					spec.Extensions["reality_public_key"] = rc.PublicKey
				}
				if len(rc.ShortIDs) > 0 {
					node.RealityShortID = rc.ShortIDs[0]
					spec.Extensions["reality_short_ids"] = slices.Clone(rc.ShortIDs)
				}
				if len(rc.ServerNames) > 0 && node.SNI == "" {
					node.SNI = rc.ServerNames[0]
					spec.Extensions["server_name"] = rc.ServerNames[0]
				}
			}
		}
	}

	if t := inb.ProtocolParams.Transport; t != nil {
		applyStreamTransportToExt(spec, t)
		switch t.Kind {
		case contracts.TransportWS:
			node.Transport = "ws"
			node.WSPath = t.WSPath
			node.WSHost = t.WSHost
		case contracts.TransportGRPC:
			node.Transport = "grpc"
			node.GRPCServiceName = t.GRPCServiceName
		case "h2", contracts.TransportHTTP:
			node.Transport = "h2"
			node.H2Path = t.HTTPPath
			if len(t.HTTPHost) > 0 {
				node.H2Host = strings.Join(t.HTTPHost, ",")
			}
		case contracts.TransportHTTPUpgrade:
			node.Transport = "httpupgrade"
			node.HTTPUpgradePath = t.HTTPUpgradePath
			node.HTTPUpgradeHost = t.HTTPUpgradeHost
		case contracts.TransportTCP, "":
		}
	}

	spec.URI = node.Encode()
	return nil
}

func fillSSSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.SS == nil {
		return fmt.Errorf("%w: shadowsocks inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	ss := inb.ProtocolParams.SS
	if ss.Password == "" || ss.Cipher == "" {
		return fmt.Errorf("%w: shadowsocks inbound %q has empty cipher or password", ErrMissingCredential, inb.Tag())
	}

	nodeName := spec.NodeName
	if nodeName == "" {
		nodeName = inb.Tag()
	}

	node := &codec.ShadowsocksNode{
		NodeName: nodeName,
		Host:     spec.Host,
		Port:     spec.Port,
		Password: ss.Password,
		Method:   ss.Cipher,
	}
	if ss.Plugin != "" {
		node.Plugin = ss.Plugin
		opts := make(map[string]string, len(ss.PluginOpts)+1)
		for k, v := range ss.PluginOpts {
			opts[k] = v
		}
		if ss.Plugin == "shadow-tls" {
			if strings.TrimSpace(opts["version"]) == "" {
				opts["version"] = "3"
			}
			// Runtime shadow-tls dials fail on NXDOMAIN if plugin_host retains ":port".
			if host := strings.TrimSpace(opts["host"]); host != "" {
				opts["host"] = stripHostPort(host)
			}
		}
		if len(opts) > 0 {
			node.PluginOpts = opts
		}
	}

	spec.Protocol = contracts.ProtocolShadowsocks
	spec.Password = ss.Password
	spec.URI = node.Encode()

	spec.Extensions["method"] = ss.Cipher
	spec.Extensions["udp"] = ss.UDP
	if ss.Plugin != "" {
		spec.Extensions["plugin"] = ss.Plugin
		if v := node.PluginOpts["mode"]; v != "" {
			spec.Extensions["plugin_mode"] = v
		}
		if v := node.PluginOpts["host"]; v != "" {
			spec.Extensions["plugin_host"] = v
		}
		if v := node.PluginOpts["path"]; v != "" {
			spec.Extensions["plugin_path"] = v
		}
		if v := node.PluginOpts["tls"]; v == "true" {
			spec.Extensions["plugin_tls"] = true
		}
		if v := node.PluginOpts["password"]; v != "" {
			spec.Extensions["plugin_password"] = v
		}
		if v := node.PluginOpts["version"]; v != "" {
			spec.Extensions["plugin_version"] = v
		}
	}
	return nil
}

func fillHysteria2SubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.Hysteria2 == nil {
		return fmt.Errorf("%w: hysteria2 inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	hy2 := inb.ProtocolParams.Hysteria2
	if hy2.Password == "" {
		return fmt.Errorf("%w: hysteria2 inbound %q has empty password", ErrMissingCredential, inb.Tag())
	}

	spec.Protocol = contracts.ProtocolHysteria2
	spec.Password = hy2.Password

	node := &codec.Hysteria2Node{
		NodeName:     spec.NodeName,
		Host:         spec.Host,
		Port:         spec.Port,
		Password:     hy2.Password,
		Obfs:         hy2.Obfs,
		ObfsPassword: hy2.ObfsPassword,
		Up:           hy2.Up,
		Down:         hy2.Down,
		Masquerade:   hy2.Masquerade,
	}

	if sec := inb.ProtocolParams.Security; sec != nil && sec.Kind == contracts.SecurityTLS && sec.TLS != nil {
		node.SNI = sec.TLS.SNI
		if sec.TLS.SNI != "" {
			spec.Extensions["server_name"] = sec.TLS.SNI
		}
		if len(sec.TLS.ALPN) > 0 {
			node.ALPN = slices.Clone(sec.TLS.ALPN)
		}
		if shouldSkipCertVerifyForClient(sec) {
			node.SkipCertVerify = true
			spec.Extensions["skip_cert_verify"] = true
		}
	}

	if hy2.Obfs != "" {
		spec.Extensions["obfs"] = hy2.Obfs
		if hy2.ObfsPassword != "" {
			spec.Extensions["obfs_password"] = hy2.ObfsPassword
		}
	}
	if hy2.Up != "" {
		spec.Extensions["up"] = hy2.Up
	}
	if hy2.Down != "" {
		spec.Extensions["down"] = hy2.Down
	}
	if hy2.Masquerade != "" {
		spec.Extensions["masquerade"] = hy2.Masquerade
	}

	spec.URI = node.Encode()
	return nil
}

func fillTuicSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.TUIC == nil {
		return fmt.Errorf("%w: tuic inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	t := inb.ProtocolParams.TUIC
	if t.UUID == "" || t.Password == "" {
		return fmt.Errorf("%w: tuic inbound %q has empty uuid or password", ErrMissingCredential, inb.Tag())
	}

	spec.Protocol = contracts.ProtocolTUIC
	spec.Password = t.Password
	spec.Extensions["uuid"] = t.UUID

	node := &codec.TuicNode{
		NodeName:          spec.NodeName,
		Host:              spec.Host,
		Port:              spec.Port,
		UUID:              t.UUID,
		Password:          t.Password,
		CongestionControl: t.CongestionController,
		UDPRelayMode:      t.UDPRelayMode,
		ZeroRTTHandshake:  t.ZeroRTTHandshake,
		HeartbeatInterval: t.HeartbeatInterval,
	}

	if sec := inb.ProtocolParams.Security; sec != nil && sec.Kind == contracts.SecurityTLS && sec.TLS != nil {
		node.SNI = sec.TLS.SNI
		if sec.TLS.SNI != "" {
			spec.Extensions["server_name"] = sec.TLS.SNI
		}
		if len(sec.TLS.ALPN) > 0 {
			node.ALPN = slices.Clone(sec.TLS.ALPN)
		}
		if shouldSkipCertVerifyForClient(sec) {
			node.SkipCertVerify = true
			spec.Extensions["skip_cert_verify"] = true
		}
	}

	if t.CongestionController != "" {
		spec.Extensions["congestion_controller"] = t.CongestionController
	}
	if t.UDPRelayMode != "" {
		spec.Extensions["udp_relay_mode"] = t.UDPRelayMode
	}
	if t.ZeroRTTHandshake {
		spec.Extensions["zero_rtt_handshake"] = true
	}
	if t.HeartbeatInterval != "" {
		spec.Extensions["heartbeat_interval"] = t.HeartbeatInterval
	}
	if t.DisableSNI {
		spec.Extensions["disable_sni"] = true
		node.DisableSNI = true
	}

	spec.URI = node.Encode()
	return nil
}

func fillAnyTLSSubscriptionSpec(spec *contracts.SubscriptionSpec, inb *SingboxInbound) error {
	if inb.ProtocolParams == nil || inb.ProtocolParams.AnyTLS == nil {
		return fmt.Errorf("%w: anytls inbound %q has no ProtocolParams", ErrMissingCredential, inb.Tag())
	}
	a := inb.ProtocolParams.AnyTLS
	if a.Password == "" {
		return fmt.Errorf("%w: anytls inbound %q has empty password", ErrMissingCredential, inb.Tag())
	}

	spec.Protocol = contracts.ProtocolAnyTLS
	spec.Password = a.Password

	node := &codec.AnyTLSNode{
		NodeName:                 spec.NodeName,
		Host:                     spec.Host,
		Port:                     spec.Port,
		Password:                 a.Password,
		PaddingScheme:            a.PaddingScheme,
		IdleSessionCheckInterval: a.IdleSessionCheckInterval,
		IdleSessionTimeout:       a.IdleSessionTimeout,
		MinIdleSession:           a.MinIdleSession,
	}

	if sec := inb.ProtocolParams.Security; sec != nil && sec.Kind == contracts.SecurityTLS && sec.TLS != nil {
		node.SNI = sec.TLS.SNI
		if sec.TLS.SNI != "" {
			spec.Extensions["server_name"] = sec.TLS.SNI
		}
		if len(sec.TLS.ALPN) > 0 {
			node.ALPN = slices.Clone(sec.TLS.ALPN)
		}
		if shouldSkipCertVerifyForClient(sec) {
			node.SkipCertVerify = true
			spec.Extensions["skip_cert_verify"] = true
		}
		if sec.TLS.UTLSFingerprint != "" {
			spec.Extensions["utls_fingerprint"] = sec.TLS.UTLSFingerprint
		}
	}

	if a.IdleSessionCheckInterval > 0 {
		spec.Extensions["idle_session_check_interval_seconds"] = a.IdleSessionCheckInterval
	}
	if a.IdleSessionTimeout > 0 {
		spec.Extensions["idle_session_timeout_seconds"] = a.IdleSessionTimeout
	}
	if a.MinIdleSession > 0 {
		spec.Extensions["min_idle_session"] = a.MinIdleSession
	}

	spec.URI = node.Encode()
	return nil
}

// stripHostPort extracts a bare hostname or unbracketed IP address when s carries
// a host:port or [ipv6]:port value, leaving bare hostnames and bare IPv6 intact.
func stripHostPort(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		return strings.TrimSpace(host)
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	}
	return s
}

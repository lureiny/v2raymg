package singbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

// Errors surfaced by the singbox inbound and adapter layer.
var (
	ErrProtocolNotSupported = errors.New("singbox: protocol not supported (supported: vless/vmess/trojan/shadowsocks/hysteria2/tuic/anytls)")
	ErrMissingCredential    = errors.New("singbox: required credential missing")
)

var singboxSupportedSSCiphers = map[string]struct{}{
	"2022-blake3-aes-128-gcm":       {},
	"2022-blake3-aes-256-gcm":       {},
	"2022-blake3-chacha20-poly1305": {},
}

// SingboxInbound represents a single sing-box inbound managed by v2raymg.
// All users share a single listener credential; per-user isolation and traffic
// accounting happen in the forward layer.
type SingboxInbound struct {
	*inbound.DefaultInbound

	ProtocolParams *protocolparams.ProtocolParams `json:"protocol_params,omitempty"`

	userMgr *usermanager.UserManager

	userSyncMu   sync.Mutex
	addedUsersMu sync.Mutex
	addedUsers   map[string]struct{}

	metaMu           sync.RWMutex
	removed          atomic.Bool
	inboundType      contracts.InboundType
	groups           []string
	chainOutboundURI string
	outboundTag      string
	remark           string
	chainRef         *contracts.ChainRef
}

// NewSingboxInboundFromProtocolParams creates a SingboxInbound from structured ProtocolParams.
func NewSingboxInboundFromProtocolParams(pp *protocolparams.ProtocolParams) *SingboxInbound {
	if pp == nil {
		pp = &protocolparams.ProtocolParams{}
	}
	base := inbound.NewDefaultInbound(pp.Tag, pp.Protocol, pp.Port)
	listen := strings.TrimSpace(pp.ListenAddr)
	if listen == "" {
		listen = "127.0.0.1"
	}
	base.SetListenAddr(listen)
	return &SingboxInbound{
		DefaultInbound: base,
		ProtocolParams: pp,
		addedUsers:     make(map[string]struct{}),
		inboundType:    contracts.InboundTypeDirect,
	}
}

func shouldCleanupCertSource(src string) bool {
	return src == "pem" || src == "self_signed"
}

// cleanupCertFiles returns cert/key file paths owned by v2raymg ("pem" or "self_signed").
func (i *SingboxInbound) cleanupCertFiles() []string {
	if i == nil || i.ProtocolParams == nil || i.ProtocolParams.Security == nil {
		return nil
	}
	sec := i.ProtocolParams.Security
	if sec.Kind == contracts.SecurityTLS && sec.TLS != nil && shouldCleanupCertSource(sec.TLS.CertSource) {
		return []string{sec.TLS.CertFile, sec.TLS.KeyFile}
	}
	return nil
}

// GetInboundType returns the inbound's routing type, defaulting empty values to direct.
func (i *SingboxInbound) GetInboundType() contracts.InboundType {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	if i.inboundType == "" {
		return contracts.InboundTypeDirect
	}
	return i.inboundType
}

// Transport implements inbound.TransportSecurityProvider.
func (i *SingboxInbound) Transport() contracts.Transport {
	if i == nil {
		return contracts.TransportTCP
	}
	if i.ProtocolParams != nil {
		if i.ProtocolParams.Transport != nil && i.ProtocolParams.Transport.Kind != "" {
			return i.ProtocolParams.Transport.Kind
		}
		switch i.Protocol() {
		case contracts.ProtocolHysteria2, contracts.ProtocolTUIC:
			return contracts.TransportQUIC
		default:
			return contracts.TransportTCP
		}
	}
	return contracts.TransportTCP
}

// Security implements inbound.TransportSecurityProvider.
func (i *SingboxInbound) Security() contracts.Security {
	if i == nil {
		return contracts.SecurityNone
	}
	if i.ProtocolParams != nil && i.ProtocolParams.Security != nil && i.ProtocolParams.Security.Kind != "" {
		return i.ProtocolParams.Security.Kind
	}
	return contracts.SecurityNone
}

// Config returns a defensive copy of the inbound configuration with non-secret metadata only.
func (i *SingboxInbound) Config() *inbound.Config {
	if i == nil {
		return nil
	}
	return &inbound.Config{
		Tag:        i.Tag(),
		ListenAddr: i.ListenAddr(),
		Port:       i.Port(),
		Protocol:   i.Protocol(),
		Extensions: i.Extra(),
	}
}

// Extra returns a fresh defensive map of non-secret metadata only.
// Credentials, private keys, obfs/shadow-tls passwords, and chain_outbound_uri
// are never included.
func (i *SingboxInbound) Extra() map[string]any {
	if i == nil {
		return nil
	}
	extra := map[string]any{
		"transport":    string(i.Transport()),
		"security":     string(i.Security()),
		"inbound_type": string(i.GetInboundType()),
	}
	setNonEmptyString(extra, "outbound_tag", i.GetOutboundTag())
	if i.ProtocolParams == nil {
		return extra
	}
	populateTransportExtra(extra, i.ProtocolParams.Transport)
	populateSecurityExtra(extra, i.ProtocolParams.Security)
	populateProtocolExtra(extra, i.ProtocolParams)
	return extra
}

func setNonEmptyString(dst map[string]any, key, val string) {
	if val != "" {
		dst[key] = val
	}
}

func populateTransportExtra(dst map[string]any, t *protocolparams.TransportSpec) {
	if t == nil {
		return
	}
	setNonEmptyString(dst, "ws_path", t.WSPath)
	setNonEmptyString(dst, "ws_host", t.WSHost)
	setNonEmptyString(dst, "grpc_service_name", t.GRPCServiceName)
	setNonEmptyString(dst, "httpupgrade_path", t.HTTPUpgradePath)
	setNonEmptyString(dst, "httpupgrade_host", t.HTTPUpgradeHost)
	setNonEmptyString(dst, "http_path", t.HTTPPath)
	if len(t.HTTPHost) > 0 {
		dst["http_host"] = slices.Clone(t.HTTPHost)
	}
}

func populateSecurityExtra(dst map[string]any, s *protocolparams.SecuritySpec) {
	if s == nil {
		return
	}
	if s.TLS != nil {
		setNonEmptyString(dst, "sni", s.TLS.SNI)
		if len(s.TLS.ALPN) > 0 {
			dst["alpn"] = slices.Clone(s.TLS.ALPN)
		}
		setNonEmptyString(dst, "cert_source", s.TLS.CertSource)
		setNonEmptyString(dst, "min_version", s.TLS.MinVersion)
		setNonEmptyString(dst, "utls_fingerprint", s.TLS.UTLSFingerprint)
		if s.TLS.SkipCertVerify {
			dst["skip_cert_verify"] = true
		}
	}
	if s.Reality != nil {
		setNonEmptyString(dst, "reality_target", s.Reality.Target)
		if len(s.Reality.ServerNames) > 0 {
			dst["reality_server_names"] = slices.Clone(s.Reality.ServerNames)
		}
		if len(s.Reality.ShortIDs) > 0 {
			dst["reality_short_ids"] = slices.Clone(s.Reality.ShortIDs)
		}
		setNonEmptyString(dst, "reality_public_key", s.Reality.PublicKey)
		setNonEmptyString(dst, "reality_max_time_diff", s.Reality.MaxTimeDiff)
	}
}

func sanitizeNonSecretPluginOpts(opts map[string]string) map[string]string {
	if len(opts) == 0 {
		return nil
	}
	out := make(map[string]string, len(opts))
	for k, v := range opts {
		lower := strings.ToLower(strings.TrimSpace(k))
		if lower == "password" || lower == "passwd" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func populateProtocolExtra(dst map[string]any, pp *protocolparams.ProtocolParams) {
	if pp.VLESS != nil {
		setNonEmptyString(dst, "flow", pp.VLESS.Flow)
		setNonEmptyString(dst, "decryption", pp.VLESS.Decryption)
	}
	if pp.VMess != nil {
		if pp.VMess.AlterID != 0 {
			dst["alter_id"] = pp.VMess.AlterID
		}
		setNonEmptyString(dst, "cipher", pp.VMess.Cipher)
	}
	if pp.SS != nil {
		setNonEmptyString(dst, "cipher", pp.SS.Cipher)
		dst["udp"] = pp.SS.UDP
		setNonEmptyString(dst, "plugin", pp.SS.Plugin)
		if safeOpts := sanitizeNonSecretPluginOpts(pp.SS.PluginOpts); len(safeOpts) > 0 {
			dst["plugin_opts"] = safeOpts
		}
	}
	if pp.Hysteria2 != nil {
		setNonEmptyString(dst, "obfs", pp.Hysteria2.Obfs)
		setNonEmptyString(dst, "up", pp.Hysteria2.Up)
		setNonEmptyString(dst, "down", pp.Hysteria2.Down)
		setNonEmptyString(dst, "masquerade", pp.Hysteria2.Masquerade)
		if pp.Hysteria2.IgnoreClientBandwidth {
			dst["ignore_client_bandwidth"] = true
		}
	}
	if pp.TUIC != nil {
		setNonEmptyString(dst, "congestion_controller", pp.TUIC.CongestionController)
		setNonEmptyString(dst, "udp_relay_mode", pp.TUIC.UDPRelayMode)
		if pp.TUIC.ZeroRTTHandshake {
			dst["zero_rtt_handshake"] = true
		}
		setNonEmptyString(dst, "heartbeat_interval", pp.TUIC.HeartbeatInterval)
		if pp.TUIC.DisableSNI {
			dst["disable_sni"] = true
		}
	}
	if pp.AnyTLS != nil {
		setNonEmptyString(dst, "padding_scheme", pp.AnyTLS.PaddingScheme)
		if pp.AnyTLS.IdleSessionCheckInterval > 0 {
			dst["idle_session_check_interval_seconds"] = pp.AnyTLS.IdleSessionCheckInterval
		}
		if pp.AnyTLS.IdleSessionTimeout > 0 {
			dst["idle_session_timeout_seconds"] = pp.AnyTLS.IdleSessionTimeout
		}
		if pp.AnyTLS.MinIdleSession > 0 {
			dst["min_idle_session"] = pp.AnyTLS.MinIdleSession
		}
	}
}

// GetGroups returns a defensive copy of the inbound's access groups.
func (i *SingboxInbound) GetGroups() []string {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	return slices.Clone(i.groups)
}

// SetGroups atomically replaces the inbound's access groups.
func (i *SingboxInbound) SetGroups(groups []string) {
	i.metaMu.Lock()
	defer i.metaMu.Unlock()
	i.groups = slices.Clone(groups)
}

// GetChainOutboundURI returns the backend chain proxy URI (empty for direct inbounds).
func (i *SingboxInbound) GetChainOutboundURI() string {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	return i.chainOutboundURI
}

// GetOutboundTag returns the bound outbound tag for chain inbounds.
func (i *SingboxInbound) GetOutboundTag() string {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	return i.outboundTag
}

// GetRemark returns the optional inbound remark.
func (i *SingboxInbound) GetRemark() string {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	return i.remark
}

// GetChainRef returns a defensive copy of the inbound's cluster chain ref.
func (i *SingboxInbound) GetChainRef() *contracts.ChainRef {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	return i.chainRef.Clone()
}

// SetChainRef atomically replaces the inbound's cluster chain ref.
func (i *SingboxInbound) SetChainRef(ref *contracts.ChainRef) {
	i.metaMu.Lock()
	defer i.metaMu.Unlock()
	if i.inboundType == contracts.InboundTypeChain && ref != nil && !ref.IsEmpty() {
		i.chainRef = ref.Clone()
	} else {
		i.chainRef = nil
	}
}

// Meta returns a snapshot of the inbound's chain and visibility metadata.
func (i *SingboxInbound) Meta() contracts.InboundMeta {
	i.metaMu.RLock()
	defer i.metaMu.RUnlock()
	t := i.inboundType
	if t == "" {
		t = contracts.InboundTypeDirect
	}
	return contracts.InboundMeta{
		InboundType:      t,
		Groups:           slices.Clone(i.groups),
		ChainOutboundURI: i.chainOutboundURI,
		OutboundTag:      i.outboundTag,
		Remark:           i.remark,
		ChainRef:         i.chainRef.Clone(),
	}
}

// SetMeta atomically sets all chain and visibility metadata fields on the inbound.
func (i *SingboxInbound) SetMeta(meta contracts.InboundMeta) {
	i.metaMu.Lock()
	defer i.metaMu.Unlock()
	t := meta.InboundType
	if t == "" {
		t = contracts.InboundTypeDirect
	}
	i.inboundType = t
	i.groups = slices.Clone(meta.Groups)
	i.chainOutboundURI = meta.ChainOutboundURI
	i.remark = meta.Remark
	if t == contracts.InboundTypeChain {
		i.outboundTag = strings.TrimSpace(meta.OutboundTag)
	} else {
		i.outboundTag = ""
	}
	if t == contracts.InboundTypeChain && meta.ChainRef != nil && !meta.ChainRef.IsEmpty() {
		i.chainRef = meta.ChainRef.Clone()
	} else {
		i.chainRef = nil
	}
}

// Validate performs structural validation plus per-protocol sing-box v1.14.8 invariants.
func (i *SingboxInbound) Validate() error {
	if i == nil {
		return fmt.Errorf("%w: inbound is nil", ErrMissingCredential)
	}
	if err := i.DefaultInbound.Validate(); err != nil {
		return err
	}
	if i.ProtocolParams == nil {
		return fmt.Errorf("%w: singbox inbound missing ProtocolParams", ErrMissingCredential)
	}
	if i.ProtocolParams.Protocol != "" && i.ProtocolParams.Protocol != i.Protocol() {
		return fmt.Errorf("%w: protocol mismatch (%q vs %q)", ErrProtocolNotSupported, i.Protocol(), i.ProtocolParams.Protocol)
	}
	switch i.Protocol() {
	case contracts.ProtocolVLess:
		return i.validateVLESS()
	case contracts.ProtocolVMess:
		return i.validateVMess()
	case contracts.ProtocolTrojan:
		return i.validateTrojan()
	case contracts.ProtocolShadowsocks:
		return i.validateSS()
	case contracts.ProtocolHysteria2:
		return i.validateHysteria2()
	case contracts.ProtocolTUIC:
		return i.validateTuic()
	case contracts.ProtocolAnyTLS:
		return i.validateAnyTLS()
	default:
		return fmt.Errorf("%w: %q", ErrProtocolNotSupported, i.Protocol())
	}
}

func validateSingboxStreamTransport(proto contracts.Protocol, t *protocolparams.TransportSpec) error {
	if t == nil {
		return nil
	}
	switch t.Kind {
	case "", contracts.TransportTCP, contracts.TransportWS, contracts.TransportGRPC,
		contracts.TransportHTTPUpgrade, "h2", contracts.TransportHTTP:
		return nil
	case contracts.TransportXHTTP, contracts.TransportSplitHTTP:
		return fmt.Errorf("%w: sing-box %s inbound does not support %s transport", ErrProtocolNotSupported, proto, t.Kind)
	default:
		return fmt.Errorf("%w: sing-box %s inbound does not support %s transport", ErrProtocolNotSupported, proto, t.Kind)
	}
}

func validateSingboxTLSFields(proto contracts.Protocol, tls *protocolparams.TLSSpec) error {
	if tls == nil {
		return fmt.Errorf("%w: %s security=tls but TLS spec is nil", ErrMissingCredential, proto)
	}
	if tls.CertFile == "" || tls.KeyFile == "" {
		return fmt.Errorf("%w: %s tls requires cert_file and key_file", ErrMissingCredential, proto)
	}
	if tls.RejectUnknownSNI {
		return fmt.Errorf("%w: sing-box %s inbound does not support reject_unknown_sni", ErrProtocolNotSupported, proto)
	}
	if tls.MinVersion != "" {
		if _, err := normalizeSingboxTLSVersion(tls.MinVersion); err != nil {
			return fmt.Errorf("%w: %s %v", ErrProtocolNotSupported, proto, err)
		}
	}
	return nil
}

func validateSingboxRealityFields(proto contracts.Protocol, rc *protocolparams.RealitySpec) error {
	if rc == nil {
		return fmt.Errorf("%w: %s security=reality but Reality spec is nil", ErrMissingCredential, proto)
	}
	if rc.Target == "" {
		return fmt.Errorf("%w: %s reality target required", ErrMissingCredential, proto)
	}
	if _, _, err := parseHostPortTarget(rc.Target, 443); err != nil {
		return fmt.Errorf("%w: %s invalid reality_target %q: %v", ErrProtocolNotSupported, proto, rc.Target, err)
	}
	if len(rc.ServerNames) == 0 {
		return fmt.Errorf("%w: %s reality server_names required", ErrMissingCredential, proto)
	}
	if len(rc.ServerNames) > 1 {
		return fmt.Errorf("%w: sing-box %s reality inbound only supports a single reality_server_name (got %d)", ErrProtocolNotSupported, proto, len(rc.ServerNames))
	}
	if strings.TrimSpace(rc.MinClientVer) != "" {
		return fmt.Errorf("%w: sing-box %s inbound does not support reality_min_client_ver", ErrProtocolNotSupported, proto)
	}
	if rc.MaxTimeDiff != "" {
		if _, err := formatSingboxDurationSeconds(rc.MaxTimeDiff); err != nil {
			return fmt.Errorf("%w: %s invalid reality_max_time_diff %q: %v", ErrProtocolNotSupported, proto, rc.MaxTimeDiff, err)
		}
	}
	return nil
}

func validateSingboxOptionalSecurity(proto contracts.Protocol, sec *protocolparams.SecuritySpec) error {
	if sec == nil || sec.Kind == "" || sec.Kind == contracts.SecurityNone {
		return nil
	}
	switch sec.Kind {
	case contracts.SecurityTLS:
		return validateSingboxTLSFields(proto, sec.TLS)
	case contracts.SecurityReality:
		return validateSingboxRealityFields(proto, sec.Reality)
	default:
		return fmt.Errorf("%w: %s security %q not supported", ErrProtocolNotSupported, proto, sec.Kind)
	}
}

func (i *SingboxInbound) validateVLESS() error {
	v := i.ProtocolParams.VLESS
	if v == nil {
		return fmt.Errorf("%w: vless inbound missing ProtocolParams.VLESS", ErrMissingCredential)
	}
	if v.UUID == "" {
		return fmt.Errorf("%w: vless requires uuid", ErrMissingCredential)
	}
	if v.Decryption != "" && !strings.EqualFold(strings.TrimSpace(v.Decryption), "none") {
		return fmt.Errorf("%w: sing-box vless inbound does not support decryption %q (only \"none\" is supported)", ErrProtocolNotSupported, v.Decryption)
	}
	if err := validateSingboxStreamTransport(contracts.ProtocolVLess, i.ProtocolParams.Transport); err != nil {
		return err
	}
	if err := validateSingboxOptionalSecurity(contracts.ProtocolVLess, i.ProtocolParams.Security); err != nil {
		return err
	}
	if v.Flow != "" {
		if v.Flow != "xtls-rprx-vision" {
			return fmt.Errorf("%w: sing-box vless inbound does not support flow %q (only \"xtls-rprx-vision\" is supported)", ErrProtocolNotSupported, v.Flow)
		}
		t := i.ProtocolParams.Transport
		if t != nil && t.Kind != "" && t.Kind != contracts.TransportTCP {
			return fmt.Errorf("%w: vless flow %q is only supported over tcp transport", ErrProtocolNotSupported, v.Flow)
		}
		sec := i.ProtocolParams.Security
		if sec == nil || (sec.Kind != contracts.SecurityTLS && sec.Kind != contracts.SecurityReality) {
			return fmt.Errorf("%w: vless flow %q requires tls or reality security", ErrProtocolNotSupported, v.Flow)
		}
	}
	return nil
}

func (i *SingboxInbound) validateVMess() error {
	v := i.ProtocolParams.VMess
	if v == nil {
		return fmt.Errorf("%w: vmess inbound missing ProtocolParams.VMess", ErrMissingCredential)
	}
	if v.UUID == "" {
		return fmt.Errorf("%w: vmess requires uuid", ErrMissingCredential)
	}
	if v.AlterID < 0 {
		return fmt.Errorf("%w: vmess alter_id must be >= 0", ErrProtocolNotSupported)
	}
	if err := validateSingboxStreamTransport(contracts.ProtocolVMess, i.ProtocolParams.Transport); err != nil {
		return err
	}
	return validateSingboxOptionalSecurity(contracts.ProtocolVMess, i.ProtocolParams.Security)
}

func (i *SingboxInbound) validateTrojan() error {
	tr := i.ProtocolParams.Trojan
	if tr == nil {
		return fmt.Errorf("%w: trojan inbound missing ProtocolParams.Trojan", ErrMissingCredential)
	}
	if tr.Password == "" {
		return fmt.Errorf("%w: trojan requires password", ErrMissingCredential)
	}
	if err := validateSingboxStreamTransport(contracts.ProtocolTrojan, i.ProtocolParams.Transport); err != nil {
		return err
	}
	sec := i.ProtocolParams.Security
	if sec == nil {
		return fmt.Errorf("%w: trojan requires tls or reality security", ErrMissingCredential)
	}
	switch sec.Kind {
	case contracts.SecurityTLS:
		return validateSingboxTLSFields(contracts.ProtocolTrojan, sec.TLS)
	case contracts.SecurityReality:
		return validateSingboxRealityFields(contracts.ProtocolTrojan, sec.Reality)
	default:
		return fmt.Errorf("%w: trojan requires tls or reality security, got %q", ErrProtocolNotSupported, sec.Kind)
	}
}

func (i *SingboxInbound) validateSS() error {
	ss := i.ProtocolParams.SS
	if ss == nil {
		return fmt.Errorf("%w: shadowsocks inbound missing ProtocolParams.SS", ErrMissingCredential)
	}
	if ss.Password == "" {
		return fmt.Errorf("%w: shadowsocks requires password", ErrMissingCredential)
	}
	if ss.Cipher == "" {
		return fmt.Errorf("%w: shadowsocks requires cipher", ErrMissingCredential)
	}
	if _, ok := singboxSupportedSSCiphers[ss.Cipher]; !ok {
		return fmt.Errorf("%w: sing-box shadowsocks inbound is SS-2022-only (supported: 2022-blake3-aes-128-gcm, 2022-blake3-aes-256-gcm, 2022-blake3-chacha20-poly1305), got %q", ErrProtocolNotSupported, ss.Cipher)
	}
	if err := protocolparams.ValidateSS2022Cipher(ss.Cipher); err != nil {
		return fmt.Errorf("%w: %w", ErrProtocolNotSupported, err)
	}
	if err := protocolparams.ValidateSS2022Password(ss.Cipher, ss.Password); err != nil {
		return fmt.Errorf("singbox: %w", err)
	}
	if t := i.ProtocolParams.Transport; t != nil && t.Kind != "" && t.Kind != contracts.TransportTCP {
		return fmt.Errorf("%w: shadowsocks does not support transport %q", ErrProtocolNotSupported, t.Kind)
	}
	if sec := i.ProtocolParams.Security; sec != nil && sec.Kind != "" && sec.Kind != contracts.SecurityNone {
		return fmt.Errorf("%w: shadowsocks does not support security %q", ErrProtocolNotSupported, sec.Kind)
	}
	plugin := strings.TrimSpace(ss.Plugin)
	if plugin == "" {
		return nil
	}
	if plugin != "shadow-tls" {
		return fmt.Errorf("%w: sing-box shadowsocks inbound does not support SIP003 plugins (%q)", ErrProtocolNotSupported, ss.Plugin)
	}
	host := strings.TrimSpace(ss.PluginOpts["host"])
	if host == "" {
		return fmt.Errorf("%w: shadow-tls requires plugin_host", ErrMissingCredential)
	}
	if _, _, err := parseHostPortTarget(host, 443); err != nil {
		return fmt.Errorf("%w: invalid shadow-tls plugin_host %q: %v", ErrProtocolNotSupported, host, err)
	}
	ver := strings.TrimSpace(ss.PluginOpts["version"])
	switch ver {
	case "", "2", "3":
		pwd := strings.TrimSpace(ss.PluginOpts["password"])
		if pwd == "" {
			pwd = strings.TrimSpace(ss.PluginOpts["passwd"])
		}
		if pwd == "" {
			return fmt.Errorf("%w: shadow-tls v%s requires plugin_password", ErrMissingCredential, func() string {
				if ver == "" {
					return "3"
				}
				return ver
			}())
		}
	case "1":
		// v1 does not require a password.
	default:
		return fmt.Errorf("%w: shadow-tls plugin_version %q not supported (allowed: 1, 2, 3)", ErrProtocolNotSupported, ver)
	}
	return nil
}

func (i *SingboxInbound) validateHysteria2() error {
	hy2 := i.ProtocolParams.Hysteria2
	if hy2 == nil {
		return fmt.Errorf("%w: hysteria2 inbound missing ProtocolParams.Hysteria2", ErrMissingCredential)
	}
	if hy2.Password == "" {
		return fmt.Errorf("%w: hysteria2 requires password", ErrMissingCredential)
	}
	if t := i.ProtocolParams.Transport; t != nil && t.Kind != "" && t.Kind != contracts.TransportQUIC {
		return fmt.Errorf("%w: hysteria2 does not support transport %q", ErrProtocolNotSupported, t.Kind)
	}
	sec := i.ProtocolParams.Security
	if sec == nil {
		return fmt.Errorf("%w: hysteria2 requires tls security", ErrMissingCredential)
	}
	if sec.Kind != contracts.SecurityTLS {
		return fmt.Errorf("%w: hysteria2 security must be tls, got %q", ErrProtocolNotSupported, sec.Kind)
	}
	if err := validateSingboxTLSFields(contracts.ProtocolHysteria2, sec.TLS); err != nil {
		return err
	}
	switch hy2.Obfs {
	case "":
		if hy2.ObfsPassword != "" {
			return fmt.Errorf("%w: hysteria2 obfs_password set without obfs", ErrProtocolNotSupported)
		}
	case "salamander":
		if hy2.ObfsPassword == "" {
			return fmt.Errorf("%w: hysteria2 obfs=salamander requires obfs_password", ErrMissingCredential)
		}
	default:
		return fmt.Errorf("%w: hysteria2 obfs %q not recognised", ErrProtocolNotSupported, hy2.Obfs)
	}
	if hy2.Up != "" {
		if _, err := parseBandwidthMbps(hy2.Up); err != nil {
			return fmt.Errorf("%w: hysteria2 up %q: %v", ErrProtocolNotSupported, hy2.Up, err)
		}
	}
	if hy2.Down != "" {
		if _, err := parseBandwidthMbps(hy2.Down); err != nil {
			return fmt.Errorf("%w: hysteria2 down %q: %v", ErrProtocolNotSupported, hy2.Down, err)
		}
	}
	if hy2.Masquerade != "" {
		if _, err := parseHysteria2Masquerade(hy2.Masquerade); err != nil {
			return fmt.Errorf("%w: hysteria2 masquerade: %v", ErrProtocolNotSupported, err)
		}
	}
	return nil
}

func (i *SingboxInbound) validateTuic() error {
	t := i.ProtocolParams.TUIC
	if t == nil {
		return fmt.Errorf("%w: tuic inbound missing ProtocolParams.TUIC", ErrMissingCredential)
	}
	if t.UUID == "" {
		return fmt.Errorf("%w: tuic requires uuid", ErrMissingCredential)
	}
	if _, err := uuid.Parse(t.UUID); err != nil {
		return fmt.Errorf("%w: tuic invalid uuid %q", ErrMissingCredential, t.UUID)
	}
	if t.Password == "" {
		return fmt.Errorf("%w: tuic requires password", ErrMissingCredential)
	}
	if tr := i.ProtocolParams.Transport; tr != nil && tr.Kind != "" && tr.Kind != contracts.TransportQUIC {
		return fmt.Errorf("%w: tuic does not support transport %q", ErrProtocolNotSupported, tr.Kind)
	}
	sec := i.ProtocolParams.Security
	if sec == nil {
		return fmt.Errorf("%w: tuic requires tls security", ErrMissingCredential)
	}
	if sec.Kind != contracts.SecurityTLS {
		return fmt.Errorf("%w: tuic security must be tls, got %q", ErrProtocolNotSupported, sec.Kind)
	}
	if err := validateSingboxTLSFields(contracts.ProtocolTUIC, sec.TLS); err != nil {
		return err
	}
	switch t.CongestionController {
	case "", "bbr", "cubic", "new_reno":
	default:
		return fmt.Errorf("%w: tuic congestion_controller %q not recognised", ErrProtocolNotSupported, t.CongestionController)
	}
	switch t.UDPRelayMode {
	case "", "native", "quic":
	default:
		return fmt.Errorf("%w: tuic udp_relay_mode %q not recognised", ErrProtocolNotSupported, t.UDPRelayMode)
	}
	if t.HeartbeatInterval != "" {
		if _, err := formatTUICHeartbeat(t.HeartbeatInterval); err != nil {
			return fmt.Errorf("%w: tuic heartbeat_interval %q: %v", ErrProtocolNotSupported, t.HeartbeatInterval, err)
		}
	}
	return nil
}

func (i *SingboxInbound) validateAnyTLS() error {
	a := i.ProtocolParams.AnyTLS
	if a == nil {
		return fmt.Errorf("%w: anytls inbound missing ProtocolParams.AnyTLS", ErrMissingCredential)
	}
	if a.Password == "" {
		return fmt.Errorf("%w: anytls requires password", ErrMissingCredential)
	}
	if tr := i.ProtocolParams.Transport; tr != nil && tr.Kind != "" && tr.Kind != contracts.TransportTCP {
		return fmt.Errorf("%w: anytls does not support transport %q", ErrProtocolNotSupported, tr.Kind)
	}
	sec := i.ProtocolParams.Security
	if sec == nil {
		return fmt.Errorf("%w: anytls requires tls security", ErrMissingCredential)
	}
	if sec.Kind != contracts.SecurityTLS {
		return fmt.Errorf("%w: anytls security must be tls, got %q", ErrProtocolNotSupported, sec.Kind)
	}
	if err := validateSingboxTLSFields(contracts.ProtocolAnyTLS, sec.TLS); err != nil {
		return err
	}
	if a.IdleSessionCheckInterval < 0 {
		return fmt.Errorf("%w: anytls idle_session_check_interval_seconds must be >= 0", ErrProtocolNotSupported)
	}
	if a.IdleSessionTimeout < 0 {
		return fmt.Errorf("%w: anytls idle_session_timeout_seconds must be >= 0", ErrProtocolNotSupported)
	}
	if a.MinIdleSession < 0 {
		return fmt.Errorf("%w: anytls min_idle_session must be >= 0", ErrProtocolNotSupported)
	}
	return nil
}

func normalizeSingboxTLSVersion(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	upper := strings.ToUpper(s)
	upper = strings.TrimPrefix(upper, "TLS")
	upper = strings.TrimPrefix(upper, "V")
	upper = strings.TrimSpace(upper)
	switch upper {
	case "1.0", "1.1", "1.2", "1.3":
		return upper, nil
	default:
		return "", fmt.Errorf("unsupported tls min_version %q (allowed: 1.0, 1.1, 1.2, 1.3)", raw)
	}
}

func formatSingboxDurationSeconds(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		return strconv.Itoa(n) + "s", nil
	}
	if _, err := time.ParseDuration(s); err == nil {
		return s, nil
	}
	return "", fmt.Errorf("must be integer seconds or duration string")
}

func formatTUICHeartbeat(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return "", fmt.Errorf("must be > 0")
		}
		return strconv.Itoa(n) + "ms", nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return "", fmt.Errorf("must be positive duration or integer ms")
	}
	return s, nil
}

func parseHostPortTarget(raw string, defaultPort int) (string, int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, fmt.Errorf("target must not be empty")
	}
	if host, portStr, err := net.SplitHostPort(s); err == nil {
		if strings.TrimSpace(host) == "" {
			return "", 0, fmt.Errorf("empty host in %q", raw)
		}
		p, perr := strconv.Atoi(portStr)
		if perr != nil || p < 1 || p > 65535 {
			return "", 0, fmt.Errorf("port out of range [1, 65535] in %q", raw)
		}
		return host, p, nil
	}
	trimmed := strings.Trim(s, "[]")
	if ip := net.ParseIP(trimmed); ip != nil {
		return ip.String(), defaultPort, nil
	}
	if strings.Contains(s, ":") {
		return "", 0, fmt.Errorf("invalid host:port %q", raw)
	}
	return s, defaultPort, nil
}

func parseBandwidthMbps(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty bandwidth")
	}
	split := 0
	for split < len(s) {
		r := rune(s[split])
		if (r >= '0' && r <= '9') || r == '.' {
			split++
			continue
		}
		break
	}
	if split == 0 {
		return 0, fmt.Errorf("missing numeric value")
	}
	numStr := s[:split]
	unitStr := strings.ToLower(strings.TrimSpace(s[split:]))
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid numeric value")
	}

	var mult float64
	switch unitStr {
	case "", "m", "mb", "mbps", "mbit", "mbits":
		mult = 1
	case "g", "gb", "gbps", "gbit", "gbits":
		mult = 1000
	case "k", "kb", "kbps", "kbit", "kbits":
		mult = 0.001
	case "b", "bps", "bit", "bits":
		mult = 0.000001
	default:
		for _, r := range unitStr {
			if !unicode.IsLetter(r) {
				return 0, fmt.Errorf("invalid unit %q", unitStr)
			}
		}
		return 0, fmt.Errorf("unsupported unit %q", unitStr)
	}
	mbps := int(math.Round(val * mult))
	if mbps < 1 {
		return 0, fmt.Errorf("bandwidth must be >= 1 Mbps")
	}
	return mbps, nil
}

func parseHysteria2Masquerade(raw string) (any, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "file://"):
		dir := strings.TrimSpace(s[len("file://"):])
		if dir == "" {
			return nil, fmt.Errorf("file masquerade requires directory")
		}
		return map[string]any{
			"type":      "file",
			"directory": dir,
		}, nil
	case strings.HasPrefix(lower, "file:"):
		dir := strings.TrimSpace(s[len("file:"):])
		if dir == "" {
			return nil, fmt.Errorf("file masquerade requires directory")
		}
		return map[string]any{
			"type":      "file",
			"directory": dir,
		}, nil
	case strings.HasPrefix(lower, "proxy:"):
		target := strings.TrimSpace(s[len("proxy:"):])
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("proxy masquerade requires valid http/https URL")
		}
		return map[string]any{
			"type":         "proxy",
			"url":          target,
			"rewrite_host": true,
		}, nil
	case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid masquerade URL")
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unsupported masquerade format %q (expected http(s)://..., file:/path, or proxy:url)", raw)
	}
}

type singboxInboundJSON struct {
	Tag            string                         `json:"tag"`
	Protocol       string                         `json:"protocol"`
	Port           uint32                         `json:"port"`
	ListenAddr     string                         `json:"listen_addr"`
	ProtocolParams *protocolparams.ProtocolParams `json:"protocol_params,omitempty"`
}

// ToNative serialises the inbound for InboundStore.NativeJSON with top-level "port".
func (i *SingboxInbound) ToNative() ([]byte, error) {
	return json.Marshal(&singboxInboundJSON{
		Tag:            i.Tag(),
		Protocol:       string(i.Protocol()),
		Port:           i.Port(),
		ListenAddr:     i.ListenAddr(),
		ProtocolParams: i.ProtocolParams,
	})
}

// FromNative reconstructs and validates a SingboxInbound from NativeJSON.
func FromNative(data []byte) (*SingboxInbound, error) {
	var j singboxInboundJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("singbox: unmarshal inbound record: %w", err)
	}
	if j.ProtocolParams == nil {
		return nil, fmt.Errorf("%w: singbox inbound record missing protocol_params", ErrMissingCredential)
	}
	pp := j.ProtocolParams
	pp.Tag = j.Tag
	pp.Protocol = contracts.Protocol(j.Protocol)
	pp.Port = j.Port
	if j.ListenAddr != "" {
		pp.ListenAddr = j.ListenAddr
	} else if pp.ListenAddr == "" {
		pp.ListenAddr = "127.0.0.1"
	}
	inb := NewSingboxInboundFromProtocolParams(pp)
	if err := inb.Validate(); err != nil {
		return nil, err
	}
	return inb, nil
}

// SetUserManager wires UserManager into this inbound for forward port lifecycle.
func (i *SingboxInbound) SetUserManager(um *usermanager.UserManager) {
	i.userMgr = um
}

func forwardNetworkForProtocol(p contracts.Protocol) string {
	switch p {
	case contracts.ProtocolHysteria2, contracts.ProtocolTUIC:
		return "udp"
	default:
		return ""
	}
}

func (i *SingboxInbound) hasAddedUser(username string) bool {
	i.addedUsersMu.Lock()
	defer i.addedUsersMu.Unlock()
	_, ok := i.addedUsers[username]
	return ok
}

func (i *SingboxInbound) listAddedUsers() []string {
	i.addedUsersMu.Lock()
	defer i.addedUsersMu.Unlock()
	out := make([]string, 0, len(i.addedUsers))
	for u := range i.addedUsers {
		out = append(out, u)
	}
	return out
}

func (i *SingboxInbound) markAddedUser(username string) {
	i.addedUsersMu.Lock()
	defer i.addedUsersMu.Unlock()
	i.addedUsers[username] = struct{}{}
}

func (i *SingboxInbound) unmarkAddedUser(username string) {
	i.addedUsersMu.Lock()
	defer i.addedUsersMu.Unlock()
	delete(i.addedUsers, username)
}

// AddUser allocates a forward port mapping for username onto this inbound.
func (i *SingboxInbound) AddUser(username string, _ *contracts.User) (uint32, error) {
	if i.userMgr == nil {
		return 0, fmt.Errorf("singbox: inbound %q has no user manager", i.Tag())
	}
	if i.removed.Load() {
		return 0, nil
	}

	if i.hasAddedUser(username) {
		if port, ok := i.userMgr.GetUserPortByDst(username, i.Port()); ok {
			return port, nil
		}
		i.unmarkAddedUser(username)
	}

	bindPort, err := i.userMgr.GetBindPort(usermanager.GetBindPortRequest{
		Username:      username,
		TargetPort:    i.Port(),
		ContainerType: contracts.ContainerSingbox,
		InboundTag:    i.Tag(),
		Protocol:      i.Protocol(),
		Network:       forwardNetworkForProtocol(i.Protocol()),
	})
	if err != nil {
		return 0, fmt.Errorf("singbox: inbound %q: get bind port for %q: %w", i.Tag(), username, err)
	}
	if i.removed.Load() {
		_ = i.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
			Username: username,
			BindPort: bindPort,
		})
		return 0, nil
	}
	i.markAddedUser(username)
	return bindPort, nil
}

// RemoveUser tears down the forward rule for username on this inbound.
func (i *SingboxInbound) RemoveUser(username string) error {
	i.unmarkAddedUser(username)
	if i.userMgr == nil {
		return nil
	}
	port, ok := i.userMgr.GetUserPortByDstForCleanup(username, i.Port())
	if !ok {
		return nil
	}
	if err := i.userMgr.ReleaseBindPort(usermanager.ReleaseBindPortRequest{
		Username: username,
		BindPort: port,
	}); err != nil {
		return fmt.Errorf("singbox: inbound %q: release port for %q: %w", i.Tag(), username, err)
	}
	return nil
}

// ReleaseAllUserPorts releases all forward rules for this inbound and clears addedUsers.
func (i *SingboxInbound) ReleaseAllUserPorts() error {
	i.userSyncMu.Lock()
	defer i.userSyncMu.Unlock()
	if i.userMgr == nil {
		return nil
	}
	if err := i.userMgr.ReleaseInboundPorts(i.Tag(), i.Port()); err != nil {
		return err
	}
	i.addedUsersMu.Lock()
	clear(i.addedUsers)
	i.addedUsersMu.Unlock()
	return nil
}

var (
	_ inbound.Inbound                   = (*SingboxInbound)(nil)
	_ inbound.TransportSecurityProvider = (*SingboxInbound)(nil)
)

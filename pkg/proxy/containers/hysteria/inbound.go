package hysteria

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
)

const defaultHysteriaAuthType = "http"

// HysteriaInbound represents the single managed Hysteria2 inbound owned by a
// HysteriaContainer. The hysteria process always binds 127.0.0.1 behind the
// UDP forward layer while preserving the configured listen address for config
// continuity and inspection.
//
// SECURITY INVARIANT: traffic_stats_secret and traffic_stats_port are process
// control-plane credentials and MUST NEVER be stored in or emitted by
// HysteriaInbound (ToNative, Config, Extra, or Extensions).
type HysteriaInbound struct {
	*inbound.DefaultInbound

	mu               sync.RWMutex
	tag              string
	protocol         contracts.Protocol
	port             uint32
	domain           string
	host             string
	configuredListen string
	certFile         string
	keyFile          string
	authType         string
	authCallbackPort int
	version          string
	enabled          bool
	accessTags       []string
	remark           string
}

var (
	_ inbound.Inbound                   = (*HysteriaInbound)(nil)
	_ inbound.TransportSecurityProvider = (*HysteriaInbound)(nil)
)

// HysteriaInboundOption configures optional fields on a HysteriaInbound.
type HysteriaInboundOption func(*HysteriaInbound)

// WithInboundDomain sets the ACME/TLS domain for the HysteriaInbound.
func WithInboundDomain(domain string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.domain = domain
	}
}

// WithInboundHost sets the public host name configured on the container.
func WithInboundHost(host string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.host = host
	}
}

// WithInboundConfiguredListen sets the persisted configured listen hint.
func WithInboundConfiguredListen(listen string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.configuredListen = listen
	}
}

// WithInboundCertFiles sets the direct TLS certificate and key file paths.
func WithInboundCertFiles(certFile, keyFile string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.certFile = certFile
		i.keyFile = keyFile
	}
}

// WithInboundAuthType sets the authentication type (defaults to "http").
func WithInboundAuthType(authType string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		if authType != "" {
			i.authType = authType
		}
	}
}

// WithInboundAuthCallbackPort sets the v2raymg HTTP auth callback port.
func WithInboundAuthCallbackPort(port int) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.authCallbackPort = port
	}
}

// WithInboundVersion sets the hysteria binary version string.
func WithInboundVersion(version string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.version = version
	}
}

// WithInboundEnabled sets whether the inbound is enabled for forward rules.
func WithInboundEnabled(enabled bool) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.enabled = enabled
	}
}

// WithInboundAccessTags sets the Layer 2 access tags (defensively cloned).
func WithInboundAccessTags(tags []string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.accessTags = cloneStringSlice(tags)
	}
}

// WithInboundRemark sets the human-readable subscription remark.
func WithInboundRemark(remark string) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.remark = remark
	}
}

func withInboundProtocol(protocol contracts.Protocol) HysteriaInboundOption {
	return func(i *HysteriaInbound) {
		i.protocol = protocol
	}
}

// NewHysteriaInbound constructs a HysteriaInbound with loopback runtime
// binding ("127.0.0.1"), QUIC transport, TLS security, and HTTP auth mode.
func NewHysteriaInbound(tag string, port uint32, opts ...HysteriaInboundOption) *HysteriaInbound {
	base := inbound.NewDefaultInbound(tag, contracts.ProtocolHysteria2, port)
	// NewDefaultInbound substitutes "default-inbound" when tag is empty; keep the
	// exact caller-supplied tag so Validate() catches missing tags accurately.
	base.SetTag(tag)
	base.SetListenAddr("127.0.0.1")

	inb := &HysteriaInbound{
		DefaultInbound: base,
		tag:            tag,
		protocol:       contracts.ProtocolHysteria2,
		port:           port,
		authType:       defaultHysteriaAuthType,
		enabled:        true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(inb)
		}
	}
	if inb.authType == "" {
		inb.authType = defaultHysteriaAuthType
	}
	base.SetProtocol(inb.protocol)
	return inb
}

// NewHysteriaInboundFromConfig constructs a HysteriaInbound from HysteriaConfig
// and the v2raymg HTTP callback port without copying traffic_stats_secret or
// traffic_stats_port.
func NewHysteriaInboundFromConfig(cfg HysteriaConfig, authCallbackPort int, opts ...HysteriaInboundOption) *HysteriaInbound {
	allOpts := make([]HysteriaInboundOption, 0, 7+len(opts))
	allOpts = append(allOpts,
		WithInboundDomain(cfg.Domain),
		WithInboundHost(cfg.Host),
		WithInboundConfiguredListen(cfg.Listen),
		WithInboundCertFiles(cfg.CertFile, cfg.KeyFile),
		WithInboundAuthType(defaultHysteriaAuthType),
		WithInboundAuthCallbackPort(authCallbackPort),
		WithInboundVersion(cfg.Version),
	)
	allOpts = append(allOpts, opts...)
	var port uint32
	if cfg.Port > 0 {
		port = uint32(cfg.Port)
	}
	return NewHysteriaInbound(defaultInboundTag, port, allOpts...)
}

// Tag returns the inbound tag.
func (i *HysteriaInbound) Tag() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.tag
}

// Protocol returns the inbound protocol.
func (i *HysteriaInbound) Protocol() contracts.Protocol {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.protocol
}

// Port returns the loopback listen port.
func (i *HysteriaInbound) Port() uint32 {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.port
}

// ListenAddr always returns "127.0.0.1" because hysteria listens on loopback
// behind the UDP forward layer.
func (i *HysteriaInbound) ListenAddr() string {
	return "127.0.0.1"
}

// SetTag updates the inbound tag and keeps the embedded DefaultInbound synced.
func (i *HysteriaInbound) SetTag(tag string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.tag = tag
	if i.DefaultInbound != nil {
		i.DefaultInbound.SetTag(tag)
	}
}

// SetProtocol updates the inbound protocol and keeps the embedded DefaultInbound synced.
func (i *HysteriaInbound) SetProtocol(protocol contracts.Protocol) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.protocol = protocol
	if i.DefaultInbound != nil {
		i.DefaultInbound.SetProtocol(protocol)
	}
}

// SetPort updates the loopback listen port and keeps the embedded DefaultInbound synced.
func (i *HysteriaInbound) SetPort(port uint32) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.port = port
	if i.DefaultInbound != nil {
		i.DefaultInbound.SetPort(port)
	}
}

// SetListenAddr keeps runtime ListenAddr() locked to "127.0.0.1".
func (i *HysteriaInbound) SetListenAddr(_ string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.DefaultInbound != nil {
		i.DefaultInbound.SetListenAddr("127.0.0.1")
	}
}

// Transport implements inbound.TransportSecurityProvider.
func (i *HysteriaInbound) Transport() contracts.Transport {
	return contracts.TransportQUIC
}

// Security implements inbound.TransportSecurityProvider.
func (i *HysteriaInbound) Security() contracts.Security {
	return contracts.SecurityTLS
}

// Domain returns the configured TLS/ACME domain.
func (i *HysteriaInbound) Domain() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.domain
}

// Host returns the configured public host name.
func (i *HysteriaInbound) Host() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.host
}

// ConfiguredListen returns the original cfg.Listen value preserved separately
// from the runtime loopback ListenAddr().
func (i *HysteriaInbound) ConfiguredListen() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.configuredListen
}

// CertFile returns the configured direct TLS certificate path.
func (i *HysteriaInbound) CertFile() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.certFile
}

// KeyFile returns the configured direct TLS private key path.
func (i *HysteriaInbound) KeyFile() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.keyFile
}

// AuthType returns the authentication mode (defaults to "http").
func (i *HysteriaInbound) AuthType() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.authType == "" {
		return defaultHysteriaAuthType
	}
	return i.authType
}

// AuthCallbackPort returns the HTTP callback port used for hysteria auth.
func (i *HysteriaInbound) AuthCallbackPort() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.authCallbackPort
}

// Version returns the hysteria binary version string.
func (i *HysteriaInbound) Version() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.version
}

// Enabled reports whether the inbound is enabled.
func (i *HysteriaInbound) Enabled() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.enabled
}

// SetEnabled updates whether the inbound is enabled.
func (i *HysteriaInbound) SetEnabled(enabled bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.enabled = enabled
}

// AccessTags returns a defensive clone of the inbound's Layer 2 access tags.
func (i *HysteriaInbound) AccessTags() []string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return slices.Clone(i.accessTags)
}

// SetAccessTags replaces the inbound's Layer 2 access tags with a defensive clone.
func (i *HysteriaInbound) SetAccessTags(tags []string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.accessTags = cloneStringSlice(tags)
}

// Remark returns the inbound's remark.
func (i *HysteriaInbound) Remark() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.remark
}

// SetRemark updates the inbound's remark.
func (i *HysteriaInbound) SetRemark(remark string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.remark = remark
}

// SetVersion updates the hysteria version metadata on the inbound.
func (i *HysteriaInbound) SetVersion(version string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.version = version
}

// SetAuthCallbackPort updates the HTTP auth callback port metadata on the inbound.
func (i *HysteriaInbound) SetAuthCallbackPort(port int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.authCallbackPort = port
}

// Meta returns a defensive snapshot of the inbound's Layer 2 metadata.
func (i *HysteriaInbound) Meta() contracts.InboundMeta {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return contracts.InboundMeta{
		InboundType: contracts.InboundTypeDirect,
		AccessTags:  slices.Clone(i.accessTags),
		Remark:      i.remark,
	}
}

// SetMeta updates Layer 2 metadata on the inbound.
func (i *HysteriaInbound) SetMeta(meta contracts.InboundMeta) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.accessTags = cloneStringSlice(meta.AccessTags)
	i.remark = meta.Remark
}

func (i *HysteriaInbound) extraLocked() map[string]any {
	authType := i.authType
	if authType == "" {
		authType = defaultHysteriaAuthType
	}
	return map[string]any{
		"transport":          string(contracts.TransportQUIC),
		"security":           string(contracts.SecurityTLS),
		"domain":             i.domain,
		"host":               i.host,
		"configured_listen":  i.configuredListen,
		"auth_type":          authType,
		"auth_callback_port": i.authCallbackPort,
		"cert_file":          i.certFile,
		"key_file":           i.keyFile,
		"version":            i.version,
		"enabled":            i.enabled,
		"inbound_type":       string(contracts.InboundTypeDirect),
	}
}

// Extra returns a fresh defensively cloned metadata map for this inbound.
func (i *HysteriaInbound) Extra() map[string]any {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.extraLocked()
}

// Config returns a fresh defensively cloned generic inbound.Config snapshot.
func (i *HysteriaInbound) Config() *inbound.Config {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return &inbound.Config{
		Tag:        i.tag,
		ListenAddr: "127.0.0.1",
		Port:       i.port,
		Protocol:   i.protocol,
		Extensions: i.extraLocked(),
	}
}

type hysteriaInboundJSON struct {
	Tag              string `json:"tag"`
	Protocol         string `json:"protocol"`
	Port             uint32 `json:"port"`
	Listen           string `json:"listen"`
	ListenAddr       string `json:"listen_addr"`
	Domain           string `json:"domain"`
	Host             string `json:"host"`
	CertFile         string `json:"cert_file"`
	KeyFile          string `json:"key_file"`
	AuthType         string `json:"auth_type"`
	AuthCallbackPort int    `json:"auth_callback_port"`
	Version          string `json:"version"`
	Enabled          bool   `json:"enabled"`
}

// ToNative serializes HysteriaInbound to canonical JSON compatible with
// SQLite InboundStore, ParsePersistedPort, and isStoredInboundDisabled.
// It never includes traffic_stats_secret or traffic_stats_port.
func (i *HysteriaInbound) ToNative() ([]byte, error) {
	if i == nil {
		return nil, fmt.Errorf("%w: hysteria: inbound is nil", inbound.ErrInvalidConfig)
	}
	i.mu.RLock()
	authType := i.authType
	if authType == "" {
		authType = defaultHysteriaAuthType
	}
	protocol := i.protocol
	if protocol == "" {
		protocol = contracts.ProtocolHysteria2
	}
	payload := hysteriaInboundJSON{
		Tag:              i.tag,
		Protocol:         string(protocol),
		Port:             i.port,
		Listen:           i.configuredListen,
		ListenAddr:       "127.0.0.1",
		Domain:           i.domain,
		Host:             i.host,
		CertFile:         i.certFile,
		KeyFile:          i.keyFile,
		AuthType:         authType,
		AuthCallbackPort: i.authCallbackPort,
		Version:          i.version,
		Enabled:          i.enabled,
	}
	i.mu.RUnlock()
	return json.Marshal(&payload)
}

// FromNative reconstructs and validates a HysteriaInbound from serialized
// NativeJSON, supporting both legacy minimal records (tag/protocol/port/listen/
// domain/enabled) and full canonical records.
func FromNative(data []byte) (*HysteriaInbound, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("hysteria: empty native inbound JSON")
	}

	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawFields); err != nil {
		return nil, fmt.Errorf("hysteria: unmarshal inbound JSON: %w", err)
	}
	if rawFields == nil {
		return nil, fmt.Errorf("hysteria: native inbound JSON must be an object")
	}

	enabled := true
	if rawEnabled, exists := rawFields["enabled"]; exists {
		var parsedBool *bool
		if err := json.Unmarshal(rawEnabled, &parsedBool); err != nil || parsedBool == nil {
			return nil, fmt.Errorf("hysteria: corrupt enabled field in stored inbound config")
		}
		enabled = *parsedBool
	}

	var dec struct {
		Tag              string `json:"tag"`
		Protocol         string `json:"protocol"`
		Port             uint32 `json:"port"`
		Listen           string `json:"listen"`
		ConfiguredListen string `json:"configured_listen"`
		Domain           string `json:"domain"`
		Host             string `json:"host"`
		CertFile         string `json:"cert_file"`
		KeyFile          string `json:"key_file"`
		AuthType         string `json:"auth_type"`
		AuthCallbackPort int    `json:"auth_callback_port"`
		Version          string `json:"version"`
	}
	if err := json.Unmarshal(data, &dec); err != nil {
		return nil, fmt.Errorf("hysteria: decode inbound JSON: %w", err)
	}

	proto := contracts.Protocol(strings.TrimSpace(dec.Protocol))
	if proto == "" {
		proto = contracts.ProtocolHysteria2
	}
	listen := dec.Listen
	if listen == "" {
		listen = dec.ConfiguredListen
	}
	authType := dec.AuthType
	if authType == "" {
		authType = defaultHysteriaAuthType
	}

	inb := NewHysteriaInbound(
		dec.Tag,
		dec.Port,
		withInboundProtocol(proto),
		WithInboundConfiguredListen(listen),
		WithInboundDomain(dec.Domain),
		WithInboundHost(dec.Host),
		WithInboundCertFiles(dec.CertFile, dec.KeyFile),
		WithInboundAuthType(authType),
		WithInboundAuthCallbackPort(dec.AuthCallbackPort),
		WithInboundVersion(dec.Version),
		WithInboundEnabled(enabled),
	)
	if err := inb.Validate(); err != nil {
		return nil, err
	}
	return inb, nil
}

// Validate checks Tag, Protocol, Port in [100, 65535], cert/key pairing, and
// auth callback port bounds.
func (i *HysteriaInbound) Validate() error {
	if i == nil {
		return fmt.Errorf("%w: hysteria: inbound is nil", inbound.ErrInvalidConfig)
	}

	i.mu.RLock()
	tag := i.tag
	protocol := i.protocol
	port := i.port
	certFile := i.certFile
	keyFile := i.keyFile
	authCallbackPort := i.authCallbackPort
	i.mu.RUnlock()

	if tag == "" {
		return inbound.ErrInboundTagRequired
	}
	if err := contracts.ValidateInboundTag(tag); err != nil {
		return fmt.Errorf("%w: %w", inbound.ErrInvalidConfig, err)
	}
	if protocol != contracts.ProtocolHysteria2 {
		return fmt.Errorf("%w: hysteria: unsupported protocol %q", inbound.ErrInvalidConfig, protocol)
	}
	if port < 100 || port > 65535 {
		return inbound.ErrInboundPortOutOfRange
	}
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("%w: hysteria: cert_file and key_file must both be set or both be empty", inbound.ErrInvalidConfig)
	}
	if authCallbackPort < 0 || authCallbackPort > 65535 {
		return fmt.Errorf("%w: hysteria: auth_callback_port %d out of range [0, 65535]", inbound.ErrInvalidConfig, authCallbackPort)
	}
	return nil
}

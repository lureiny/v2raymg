package snell

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
)

const snellLoopbackListenAddr = "127.0.0.1"

// SnellInbound represents the single Mode A Snell inbound managed by SnellContainer.
// It embeds *inbound.DefaultInbound and implements both inbound.Inbound and
// inbound.TransportSecurityProvider. Runtime ListenAddr() is always loopback
// ("127.0.0.1") because external traffic enters through the forward layer.
type SnellInbound struct {
	*inbound.DefaultInbound

	mu               sync.RWMutex
	psk              string
	version          string
	obfs             string
	obfsHost         string
	ipv6             bool
	enabled          bool
	configuredListen string
	groups           []string
	remark           string
}

var (
	_ inbound.Inbound                   = (*SnellInbound)(nil)
	_ inbound.TransportSecurityProvider = (*SnellInbound)(nil)
)

// snellNativeJSON is the canonical persisted JSON representation stored in
// InboundRecord.NativeJSON and exposed in Detail.Native.
type snellNativeJSON struct {
	Tag              string `json:"tag"`
	Protocol         string `json:"protocol"`
	Port             uint32 `json:"port"`
	Listen           string `json:"listen"`
	PSK              string `json:"psk"`
	Version          string `json:"version"`
	Obfs             string `json:"obfs,omitempty"`
	ObfsHost         string `json:"obfs_host,omitempty"`
	IPv6             bool   `json:"ipv6"`
	Enabled          bool   `json:"enabled"`
	ConfiguredListen string `json:"configured_listen,omitempty"`
}

// NewSnellInbound creates a new SnellInbound with the given parameters.
// Runtime ListenAddr() is always "127.0.0.1"; configuredListen retains the
// configured listen address from SnellConfig (if any).
func NewSnellInbound(tag string, port uint32, psk, version, configuredListen string) *SnellInbound {
	base := inbound.NewDefaultInbound(tag, contracts.ProtocolSnell, port)
	// NewDefaultInbound substitutes "default-inbound" when tag == ""; preserve
	// the caller's exact tag so Validate() catches empty tags cleanly.
	base.SetTag(tag)
	base.SetListenAddr(snellLoopbackListenAddr)
	return &SnellInbound{
		DefaultInbound:   base,
		psk:              psk,
		version:          version,
		ipv6:             false,
		enabled:          true,
		configuredListen: configuredListen,
	}
}

// NewSnellInboundFromConfig constructs a SnellInbound from SnellConfig using
// the default Snell inbound tag ("snell-default").
func NewSnellInboundFromConfig(cfg SnellConfig) *SnellInbound {
	inb := NewSnellInbound(
		defaultInboundTag,
		uint32(cfg.Port),
		cfg.PSK,
		cfg.Version,
		cfg.Listen,
	)
	inb.SetObfs(cfg.Obfs)
	inb.SetObfsHost(cfg.ObfsHost)
	return inb
}

// Tag returns the inbound tag.
func (i *SnellInbound) Tag() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.DefaultInbound == nil {
		return ""
	}
	return i.DefaultInbound.Tag()
}

// Protocol returns the proxy protocol.
func (i *SnellInbound) Protocol() contracts.Protocol {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.DefaultInbound == nil {
		return ""
	}
	return i.DefaultInbound.Protocol()
}

// Port returns the internal listen port.
func (i *SnellInbound) Port() uint32 {
	if i == nil {
		return 0
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.DefaultInbound == nil {
		return 0
	}
	return i.DefaultInbound.Port()
}

// ListenAddr always returns "127.0.0.1" because Snell binds loopback only and
// the forward layer handles external ports.
func (i *SnellInbound) ListenAddr() string {
	return snellLoopbackListenAddr
}

// Transport implements inbound.TransportSecurityProvider.
func (i *SnellInbound) Transport() contracts.Transport {
	return contracts.TransportTCP
}

// Security implements inbound.TransportSecurityProvider.
func (i *SnellInbound) Security() contracts.Security {
	return contracts.SecurityNone
}

// PSK returns the configured pre-shared key.
func (i *SnellInbound) PSK() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.psk
}

// Version returns the configured snell-server version string.
func (i *SnellInbound) Version() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.version
}

// Obfs returns the configured obfuscation mode ("http", "tls", or "").
func (i *SnellInbound) Obfs() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.obfs
}

// ObfsHost returns the configured obfuscation host header override.
func (i *SnellInbound) ObfsHost() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.obfsHost
}

// IPv6 reports whether IPv6 is enabled for this inbound.
func (i *SnellInbound) IPv6() bool {
	if i == nil {
		return false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.ipv6
}

// Enabled reports whether this inbound is active.
func (i *SnellInbound) Enabled() bool {
	if i == nil {
		return false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.enabled
}

// ConfiguredListen returns the listen address originally configured on SnellConfig.
func (i *SnellInbound) ConfiguredListen() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.configuredListen
}

// Groups returns a defensive clone of the inbound's access groups.
func (i *SnellInbound) Groups() []string {
	if i == nil {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return slices.Clone(i.groups)
}

// Remark returns the optional subscription display remark.
func (i *SnellInbound) Remark() string {
	if i == nil {
		return ""
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.remark
}

// Meta returns a defensive snapshot of the inbound's routing and access metadata.
func (i *SnellInbound) Meta() contracts.InboundMeta {
	if i == nil {
		return contracts.InboundMeta{InboundType: contracts.InboundTypeDirect}
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return contracts.InboundMeta{
		InboundType: contracts.InboundTypeDirect,
		Groups:      slices.Clone(i.groups),
		Remark:      i.remark,
	}
}

func (i *SnellInbound) ensureBaseLocked() {
	if i.DefaultInbound == nil {
		i.DefaultInbound = inbound.NewDefaultInbound("", contracts.ProtocolSnell, 0)
		i.DefaultInbound.SetTag("")
		i.DefaultInbound.SetListenAddr(snellLoopbackListenAddr)
	}
}

// SetTag updates the inbound tag.
func (i *SnellInbound) SetTag(tag string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ensureBaseLocked()
	i.DefaultInbound.SetTag(tag)
}

// SetProtocol updates the inbound protocol.
func (i *SnellInbound) SetProtocol(protocol contracts.Protocol) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ensureBaseLocked()
	i.DefaultInbound.SetProtocol(protocol)
}

// SetPort updates the internal listen port.
func (i *SnellInbound) SetPort(port uint32) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ensureBaseLocked()
	i.DefaultInbound.SetPort(port)
}

// SetListenAddr keeps runtime ListenAddr() locked to "127.0.0.1".
func (i *SnellInbound) SetListenAddr(_ string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ensureBaseLocked()
	i.DefaultInbound.SetListenAddr(snellLoopbackListenAddr)
}

// SetPSK updates the pre-shared key.
func (i *SnellInbound) SetPSK(psk string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.psk = psk
}

// SetVersion updates the snell-server version string.
func (i *SnellInbound) SetVersion(version string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.version = version
}

// SetObfs updates the configured obfuscation mode.
func (i *SnellInbound) SetObfs(obfs string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.obfs = obfs
}

// SetObfsHost updates the configured obfuscation host override.
func (i *SnellInbound) SetObfsHost(obfsHost string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.obfsHost = obfsHost
}

// SetIPv6 updates the IPv6 flag.
func (i *SnellInbound) SetIPv6(ipv6 bool) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ipv6 = ipv6
}

// SetEnabled updates whether the inbound is active.
func (i *SnellInbound) SetEnabled(enabled bool) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.enabled = enabled
}

// SetConfiguredListen updates the configured listen address metadata.
func (i *SnellInbound) SetConfiguredListen(listen string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.configuredListen = listen
}

// SetGroups atomically replaces the inbound's access groups with a clone.
func (i *SnellInbound) SetGroups(groups []string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.groups = slices.Clone(groups)
}

// SetRemark updates the subscription remark.
func (i *SnellInbound) SetRemark(remark string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.remark = remark
}

// SetMeta atomically replaces groups and remark.
func (i *SnellInbound) SetMeta(groups []string, remark string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.groups = slices.Clone(groups)
	i.remark = remark
}

// Config returns a fresh defensively cloned generic inbound Config snapshot.
func (i *SnellInbound) Config() *inbound.Config {
	if i == nil {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()

	var tag string
	var protocol contracts.Protocol
	var port uint32
	if i.DefaultInbound != nil {
		tag = i.DefaultInbound.Tag()
		protocol = i.DefaultInbound.Protocol()
		port = i.DefaultInbound.Port()
	}
	return &inbound.Config{
		Tag:        tag,
		ListenAddr: snellLoopbackListenAddr,
		Port:       port,
		Protocol:   protocol,
		Extensions: i.extraLocked(),
	}
}

// Extra returns a fresh defensively cloned map of Snell-specific metadata.
func (i *SnellInbound) Extra() map[string]any {
	if i == nil {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.extraLocked()
}

func (i *SnellInbound) extraLocked() map[string]any {
	extra := map[string]any{
		"transport":         string(contracts.TransportTCP),
		"security":          string(contracts.SecurityNone),
		"version":           i.version,
		"ipv6":              i.ipv6,
		"enabled":           i.enabled,
		"configured_listen": i.configuredListen,
		"inbound_type":      string(contracts.InboundTypeDirect),
	}
	if i.obfs != "" {
		extra["obfs"] = i.obfs
	}
	if i.obfsHost != "" {
		extra["obfs_host"] = i.obfsHost
	}
	return extra
}

// ToNative serializes the SnellInbound to canonical JSON compatible with
// SQLite persistence, ParsePersistedPort, and isStoredInboundDisabled.
func (i *SnellInbound) ToNative() ([]byte, error) {
	if i == nil {
		return nil, fmt.Errorf("snell: nil inbound")
	}
	i.mu.RLock()
	var tag string
	var port uint32
	var protocol contracts.Protocol
	if i.DefaultInbound != nil {
		tag = i.DefaultInbound.Tag()
		port = i.DefaultInbound.Port()
		protocol = i.DefaultInbound.Protocol()
	}
	if protocol == "" {
		protocol = contracts.ProtocolSnell
	}
	payload := snellNativeJSON{
		Tag:              tag,
		Protocol:         string(protocol),
		Port:             port,
		Listen:           snellLoopbackListenAddr,
		PSK:              i.psk,
		Version:          i.version,
		Obfs:             i.obfs,
		ObfsHost:         i.obfsHost,
		IPv6:             i.ipv6,
		Enabled:          i.enabled,
		ConfiguredListen: i.configuredListen,
	}
	i.mu.RUnlock()
	return json.Marshal(payload)
}

// FromNative reconstructs a SnellInbound from either legacy minimal JSON
// (tag/protocol/port/listen/psk/enabled) or full canonical JSON, and validates
// the resulting inbound.
func FromNative(data []byte) (*SnellInbound, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("snell: empty inbound record")
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawFields); err != nil {
		return nil, fmt.Errorf("snell: unmarshal stored inbound config: %w", err)
	}
	if rawFields == nil {
		return nil, fmt.Errorf("snell: stored inbound config must be a JSON object")
	}

	enabled := true
	if rawEnabled, exists := rawFields["enabled"]; exists {
		var v any
		if err := json.Unmarshal(rawEnabled, &v); err != nil {
			return nil, fmt.Errorf("snell: unmarshal enabled field in stored inbound config: %w", err)
		}
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("snell: corrupt enabled field in stored inbound config (type %T)", v)
		}
		enabled = b
	}

	var j snellNativeJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("snell: unmarshal stored inbound config: %w", err)
	}

	protocol := contracts.Protocol(j.Protocol)
	if protocol == "" {
		protocol = contracts.ProtocolSnell
	}

	configuredListen := j.ConfiguredListen
	if configuredListen == "" && j.Listen != "" && j.Listen != snellLoopbackListenAddr {
		configuredListen = j.Listen
	}

	inb := NewSnellInbound(j.Tag, j.Port, j.PSK, j.Version, configuredListen)
	inb.SetProtocol(protocol)
	inb.SetObfs(j.Obfs)
	inb.SetObfsHost(j.ObfsHost)
	inb.SetIPv6(j.IPv6)
	inb.SetEnabled(enabled)

	if err := inb.Validate(); err != nil {
		return nil, err
	}
	return inb, nil
}

// Validate checks that the SnellInbound has a non-empty tag, port in [100, 65535],
// and snell protocol. Empty PSK and Version are tolerated so legacy and minimal
// test configurations remain valid.
func (i *SnellInbound) Validate() error {
	if i == nil {
		return inbound.ErrInvalidConfig
	}
	i.mu.RLock()
	defer i.mu.RUnlock()

	if i.DefaultInbound == nil {
		return inbound.ErrInboundTagRequired
	}
	if strings.TrimSpace(i.DefaultInbound.Tag()) == "" {
		return inbound.ErrInboundTagRequired
	}
	if err := i.DefaultInbound.Validate(); err != nil {
		return err
	}
	if p := i.DefaultInbound.Protocol(); p != contracts.ProtocolSnell {
		return inbound.ErrInvalidConfig.WithCause(fmt.Errorf("snell: unexpected protocol %q", p))
	}
	return nil
}

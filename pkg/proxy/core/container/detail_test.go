package container

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	proxyerrors "github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

type detailTestInbound struct {
	tag        string
	protocol   contracts.Protocol
	port       uint32
	listenAddr string
	transport  contracts.Transport
	security   contracts.Security
	hasTSP     bool
	cfg        *inbound.Config
	extra      map[string]any
	native     []byte
	nativeErr  error
}

func (i *detailTestInbound) Tag() string                  { return i.tag }
func (i *detailTestInbound) Protocol() contracts.Protocol { return i.protocol }
func (i *detailTestInbound) Port() uint32                 { return i.port }
func (i *detailTestInbound) ListenAddr() string           { return i.listenAddr }
func (i *detailTestInbound) Config() *inbound.Config      { return i.cfg }
func (i *detailTestInbound) Extra() map[string]any        { return i.extra }
func (i *detailTestInbound) ToNative() ([]byte, error)    { return i.native, i.nativeErr }
func (i *detailTestInbound) Validate() error              { return nil }

type detailTestTSPInbound struct {
	*detailTestInbound
}

func (i *detailTestTSPInbound) Transport() contracts.Transport { return i.transport }
func (i *detailTestTSPInbound) Security() contracts.Security   { return i.security }

func newDetailInbound(tag string, protocol contracts.Protocol, port uint32, tsp bool, transport contracts.Transport, security contracts.Security, native string) inbound.Inbound {
	base := &detailTestInbound{
		tag:        tag,
		protocol:   protocol,
		port:       port,
		listenAddr: "127.0.0.1",
		transport:  transport,
		security:   security,
		hasTSP:     tsp,
		native:     []byte(native),
	}
	if tsp {
		return &detailTestTSPInbound{detailTestInbound: base}
	}
	return base
}

type detailTestContainer struct {
	kind     contracts.ContainerType
	inbounds map[string]inbound.Inbound
	metas    map[string]contracts.InboundMeta
	queryLog *[]contracts.ContainerType
}

func (c *detailTestContainer) Init(any) error                              { return nil }
func (c *detailTestContainer) Start() error                                { return nil }
func (c *detailTestContainer) Stop() error                                 { return nil }
func (c *detailTestContainer) Restart() error                              { return nil }
func (c *detailTestContainer) Reload() error                               { return nil }
func (c *detailTestContainer) IsRunning() bool                             { return true }
func (c *detailTestContainer) Version() string                             { return "1.0.0" }
func (c *detailTestContainer) Type() contracts.ContainerType               { return c.kind }
func (c *detailTestContainer) ConfigFile() string                          { return "" }
func (c *detailTestContainer) GetRunFunc() (func() error, func() error)    { return nil, nil }
func (c *detailTestContainer) RemoveInboundConfig(string) error            { return nil }
func (c *detailTestContainer) FastAddInbound(string, map[string]any) error { return nil }
func (c *detailTestContainer) UserEventChannel() <-chan usermanager.UserEvent {
	return nil
}
func (c *detailTestContainer) Update(context.Context, UpdateRequest) (*UpdateResult, error) {
	return nil, ErrNotSupported
}
func (c *detailTestContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}

func (c *detailTestContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	if c.queryLog != nil {
		*c.queryLog = append(*c.queryLog, c.kind)
	}
	inb, ok := c.inbounds[tag]
	if !ok {
		return nil, ErrInboundNotFound
	}
	return inb, nil
}

func (c *detailTestContainer) ListInboundConfigs() []inbound.Inbound {
	out := make([]inbound.Inbound, 0, len(c.inbounds))
	for _, inb := range c.inbounds {
		out = append(out, inb)
	}
	return out
}

type detailTestMetaContainer struct {
	*detailTestContainer
}

func (c *detailTestMetaContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	meta, ok := c.metas[tag]
	return meta, ok
}

func TestNormalizeContainerType(t *testing.T) {
	cases := []struct {
		raw  string
		want contracts.ContainerType
	}{
		{"", ""},
		{"   \t\n ", ""},
		{"xray", contracts.ContainerXray},
		{"  XRAY ", contracts.ContainerXray},
		{"mihomo", contracts.ContainerMihomo},
		{"  Mihomo\t", contracts.ContainerMihomo},
		{"snell", contracts.ContainerSnell},
		{"hysteria", contracts.ContainerHysteria},
		{"hysteria2", contracts.ContainerHysteria},
		{"  HYSTERIA2 ", contracts.ContainerHysteria},
		{"singbox", contracts.ContainerSingbox},
		{"  SingBox ", contracts.ContainerSingbox},
		{"sing-box", contracts.ContainerSingbox},
		{"  SING-BOX ", contracts.ContainerSingbox},
		{"Custom-Core_V2", contracts.ContainerType("custom-core_v2")},
	}
	for _, tc := range cases {
		if got := contracts.NormalizeContainerType(tc.raw); got != tc.want {
			t.Errorf("NormalizeContainerType(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, valid := range []contracts.ContainerType{
		contracts.ContainerXray, contracts.ContainerV2ray, contracts.ContainerHysteria,
		contracts.ContainerSnell, contracts.ContainerMihomo, contracts.ContainerSingbox,
	} {
		if !valid.IsValid() {
			t.Errorf("ContainerType(%q).IsValid() = false, want true", valid)
		}
	}
	for _, invalid := range []contracts.ContainerType{"", "hysteria2", "sing-box", "unknown"} {
		if invalid.IsValid() {
			t.Errorf("ContainerType(%q).IsValid() = true, want false", invalid)
		}
	}
}

func TestContainerMgr_GetInboundDetail_ZeroTouchMock5thContainerAndFilter(t *testing.T) {
	const containerSingbox contracts.ContainerType = "singbox"

	var queryLog []contracts.ContainerType
	mgr := NewContainerMgr(nil, BuildOptions{})

	xray := &detailTestMetaContainer{
		detailTestContainer: &detailTestContainer{
			kind:     contracts.ContainerXray,
			queryLog: &queryLog,
			inbounds: map[string]inbound.Inbound{
				"x-vless": newDetailInbound("x-vless", contracts.ProtocolVLess, 10001, true, contracts.TransportTCP, contracts.SecurityReality, `{"tag":"x-vless","settings":{"clients":[{"id":"xray-secret-uuid"}]}}`),
			},
			metas: map[string]contracts.InboundMeta{
				"x-vless": {
					InboundType:      contracts.InboundTypeChain,
					Groups:           []string{"vip"},
					ChainOutboundURI: "socks5://u:secret-pass@198.51.100.2:1080#exit",
					Remark:           "US Exit",
				},
			},
		},
	}
	hysteria := &detailTestContainer{
		kind:     contracts.ContainerHysteria,
		queryLog: &queryLog,
		inbounds: map[string]inbound.Inbound{
			"hysteria-default": newDetailInbound("hysteria-default", contracts.ProtocolHysteria2, 9443, false, "", "", `{"tag":"hysteria-default","traffic_stats_secret":"hy-secret"}`),
		},
	}
	singbox := &detailTestMetaContainer{
		detailTestContainer: &detailTestContainer{
			kind:     containerSingbox,
			queryLog: &queryLog,
			inbounds: map[string]inbound.Inbound{
				"sb-tuic": &detailTestInbound{
					tag:        "sb-tuic",
					protocol:   contracts.ProtocolTUIC,
					port:       20443,
					listenAddr: "127.0.0.1",
					cfg: &inbound.Config{
						Extensions: map[string]any{
							"transport": "quic",
							"security":  "tls",
							"chain_uri": "trojan://leak@1.2.3.4:443",
						},
					},
					native: []byte(`{"type":"tuic","tag":"sb-tuic","users":[{"uuid":"sb-uuid","password":"sb-pw"}]}`),
				},
			},
			metas: map[string]contracts.InboundMeta{
				"sb-tuic": {
					InboundType:      contracts.InboundTypeChain,
					Groups:           []string{"sg"},
					ChainOutboundURI: "trojan://secret-pw@198.51.100.9:443",
					Remark:           "SingBox Chain",
				},
			},
		},
	}

	mgr.SetForTest(contracts.ContainerXray, xray)
	mgr.SetForTest(contracts.ContainerHysteria, hysteria)
	mgr.SetForTest(containerSingbox, singbox)

	summarizer := func(rawURI string) (string, string) {
		switch {
		case strings.HasPrefix(rawURI, "socks5://"):
			return "socks5", "198.51.100.2:1080"
		case strings.HasPrefix(rawURI, "trojan://"):
			return "trojan", "198.51.100.9:443"
		default:
			return "", ""
		}
	}

	t.Run("polymorphic lookup searches sorted types and finds mock 5th container", func(t *testing.T) {
		queryLog = nil
		d, err := mgr.GetInboundDetail("sb-tuic", "", summarizer)
		if err != nil {
			t.Fatalf("GetInboundDetail unexpected error: %v", err)
		}
		// Sorted order: hysteria, singbox (found -> stops before xray).
		wantOrder := []contracts.ContainerType{contracts.ContainerHysteria, containerSingbox}
		if !reflect.DeepEqual(queryLog, wantOrder) {
			t.Errorf("query order = %v, want %v", queryLog, wantOrder)
		}
		if d.Container != containerSingbox || d.Tag != "sb-tuic" {
			t.Errorf("got (%q, %q), want (singbox, sb-tuic)", d.Container, d.Tag)
		}
		if d.Transport != "quic" || d.Security != contracts.SecurityTLS {
			t.Errorf("transport/security = (%q, %q), want (quic, tls)", d.Transport, d.Security)
		}
		if d.ChainProtocol != "trojan" || d.ChainTarget != "198.51.100.9:443" {
			t.Errorf("chain summary = (%q, %q)", d.ChainProtocol, d.ChainTarget)
		}
		if _, leaked := d.Extensions["chain_uri"]; leaked {
			t.Error("chain_uri leaked into Detail.Extensions")
		}
	})

	t.Run("filter normalizes legacy hysteria2 alias and arbitrary future container", func(t *testing.T) {
		dHy, err := mgr.GetInboundDetail("hysteria-default", "  HYSTERIA2 ", summarizer)
		if err != nil {
			t.Fatalf("GetInboundDetail(HYSTERIA2) unexpected error: %v", err)
		}
		if dHy.Container != contracts.ContainerHysteria {
			t.Errorf("Container = %q, want %q", dHy.Container, contracts.ContainerHysteria)
		}

		dSB, err := mgr.GetInboundDetail("sb-tuic", " SingBox ", summarizer)
		if err != nil {
			t.Fatalf("GetInboundDetail(SingBox) unexpected error: %v", err)
		}
		if dSB.Container != containerSingbox {
			t.Errorf("Container = %q, want %q", dSB.Container, containerSingbox)
		}
	})

	t.Run("missing or unregistered container filter returns error while whitespace filter searches all", func(t *testing.T) {
		if _, err := mgr.GetInboundDetail("x-vless", contracts.ContainerMihomo, summarizer); err == nil {
			t.Fatal("expected error for unregistered container mihomo")
		}
		dWS, err := mgr.GetInboundDetail("x-vless", "   ", summarizer)
		if err != nil {
			t.Fatalf("expected whitespace-only container filter to act as unfiltered, got err: %v", err)
		}
		if dWS.Container != contracts.ContainerXray || dWS.Tag != "x-vless" {
			t.Fatalf("whitespace filter returned (%q, %q), want (xray, x-vless)", dWS.Container, dWS.Tag)
		}
		allWS, err := mgr.ListInboundDetails("  \t ", summarizer)
		if err != nil {
			t.Fatalf("ListInboundDetails whitespace filter err: %v", err)
		}
		if len(allWS) != 3 {
			t.Fatalf("ListInboundDetails whitespace filter returned %d details, want 3", len(allWS))
		}
	})

	t.Run("missing inbound tag returns ErrInboundNotFound and expected message", func(t *testing.T) {
		queryLog = nil
		_, err := mgr.GetInboundDetail("does-not-exist", "", summarizer)
		if err == nil {
			t.Fatal("expected error for missing tag")
		}
		if !strings.Contains(err.Error(), "inbound with tag(does-not-exist) is not exist") {
			t.Errorf("unexpected error message: %v", err)
		}
		if !errors.Is(err, ErrInboundNotFound) {
			t.Errorf("expected errors.Is(err, ErrInboundNotFound), got %v", err)
		}
		if !proxyerrors.HasCode(err, proxyerrors.ErrInboundNotFound) {
			t.Errorf("expected proxyerrors.ErrInboundNotFound code, got %v", err)
		}
		wantOrder := []contracts.ContainerType{contracts.ContainerHysteria, containerSingbox, contracts.ContainerXray}
		if !reflect.DeepEqual(queryLog, wantOrder) {
			t.Errorf("full search query order = %v, want %v", queryLog, wantOrder)
		}

		// Also with explicit containerFilter.
		_, errFiltered := mgr.GetInboundDetail("does-not-exist", contracts.ContainerXray, summarizer)
		if errFiltered == nil || !errors.Is(errFiltered, ErrInboundNotFound) {
			t.Errorf("filtered missing tag error = %v, want wrapping ErrInboundNotFound", errFiltered)
		}
	})
}

func TestContainerMgr_GetAndList_ErrorPropagationAndSorting(t *testing.T) {
	mgr := NewContainerMgr(nil, BuildOptions{})

	// Container with DefaultInbound (ToNative returns ErrInboundToNativeNotImplemented).
	defaultHy := &detailTestContainer{
		kind: contracts.ContainerHysteria,
		inbounds: map[string]inbound.Inbound{
			"hy-unimpl": inbound.NewDefaultInbound("hy-unimpl", contracts.ProtocolHysteria2, 9443),
		},
	}
	// Mock container returning (nil, nil) for GetInboundConfig (same as mockMgrContainer).
	nilMock := newMockMgrContainer("aaa-empty-mock")

	mgr.SetForTest("aaa-empty-mock", nilMock)
	mgr.SetForTest(contracts.ContainerHysteria, defaultHy)

	// Polymorphic GetInboundDetail skips nilMock (returns nil, nil), finds hy-unimpl in hysteria,
	// and MUST propagate ErrInboundToNativeNotImplemented instead of masking as not-found!
	_, err := mgr.GetInboundDetail("hy-unimpl", "", nil)
	if !errors.Is(err, inbound.ErrInboundToNativeNotImplemented) {
		t.Fatalf("expected ErrInboundToNativeNotImplemented propagation, got %v", err)
	}

	// Filtered GetInboundDetail also propagates ErrInboundToNativeNotImplemented.
	_, errFiltered := mgr.GetInboundDetail("hy-unimpl", "hysteria2", nil)
	if !errors.Is(errFiltered, inbound.ErrInboundToNativeNotImplemented) {
		t.Fatalf("expected filtered ErrInboundToNativeNotImplemented propagation, got %v", errFiltered)
	}

	// ListInboundDetails also propagates ToNative error.
	if _, errList := mgr.ListInboundDetails("", nil); !errors.Is(errList, inbound.ErrInboundToNativeNotImplemented) {
		t.Fatalf("expected ListInboundDetails error propagation, got %v", errList)
	}
}

func TestContainerMgr_ListInboundDetails_DeterministicSortAndMCPSanitize(t *testing.T) {
	mgr := NewContainerMgr(nil, BuildOptions{})
	mgr.SetForTest(contracts.ContainerXray, &detailTestMetaContainer{
		detailTestContainer: &detailTestContainer{
			kind: contracts.ContainerXray,
			inbounds: map[string]inbound.Inbound{
				"zeta":  newDetailInbound("zeta", contracts.ProtocolVLess, 10001, true, contracts.TransportTCP, contracts.SecurityReality, `{"tag":"zeta","settings":{"clients":[{"id":"xray-uuid-z"}]},"streamSettings":{"realitySettings":{"privateKey":"xray-priv-z"}}}`),
				"alpha": newDetailInbound("alpha", contracts.ProtocolVMess, 10002, true, contracts.TransportWS, contracts.SecurityTLS, `{"tag":"alpha","settings":{"clients":[{"id":"xray-uuid-a"}]}}`),
			},
			metas: map[string]contracts.InboundMeta{
				"zeta": {
					InboundType:      contracts.InboundTypeChain,
					Groups:           []string{"vip"},
					ChainOutboundURI: "socks5://user:super-secret@192.0.2.50:1080#exit",
					Remark:           "Zeta Chain",
				},
			},
		},
	})
	mgr.SetForTest("singbox", &detailTestContainer{
		kind: "singbox",
		inbounds: map[string]inbound.Inbound{
			"sb-2": newDetailInbound("sb-2", contracts.ProtocolAnyTLS, 10003, false, "", "", `{"tag":"sb-2","users":{"default":"sb-secret-pw"}}`),
			"sb-1": newDetailInbound("sb-1", contracts.ProtocolSnell, 10004, false, "", "", `{"tag":"sb-1","psk":"sb-secret-psk"}`),
		},
	})
	mgr.SetForTest(contracts.ContainerMihomo, &detailTestContainer{
		kind: contracts.ContainerMihomo,
		inbounds: map[string]inbound.Inbound{
			"mh-1": newDetailInbound("mh-1", contracts.ProtocolHysteria2, 10005, false, "", "", `{"tag":"mh-1","users":{"default":"mh-secret-pw"},"obfs-password":"mh-obfs-pw"}`),
		},
	})

	details, err := mgr.ListInboundDetails("", func(rawURI string) (string, string) {
		return "socks5", "192.0.2.50:1080"
	})
	if err != nil {
		t.Fatalf("ListInboundDetails unexpected error: %v", err)
	}

	gotOrder := make([]string, 0, len(details))
	for _, d := range details {
		gotOrder = append(gotOrder, string(d.Container)+":"+d.Tag)
	}
	wantOrder := []string{
		"mihomo:mh-1",
		"singbox:sb-1",
		"singbox:sb-2",
		"xray:alpha",
		"xray:zeta",
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("ListInboundDetails order = %v, want %v", gotOrder, wantOrder)
	}

	// Filtered list for singbox only.
	sbOnly, err := mgr.ListInboundDetails(" SINGBOX ", nil)
	if err != nil {
		t.Fatalf("ListInboundDetails(singbox) unexpected error: %v", err)
	}
	if len(sbOnly) != 2 || sbOnly[0].Tag != "sb-1" || sbOnly[1].Tag != "sb-2" {
		t.Fatalf("unexpected singbox filtered list: %+v", sbOnly)
	}

	// Filtered list for missing container fails.
	if _, err := mgr.ListInboundDetails("snell", nil); err == nil {
		t.Fatal("expected error for unregistered snell filter")
	}

	// End-to-end MCP sanitization on serialized []Detail.
	raw, err := json.Marshal(details)
	if err != nil {
		t.Fatalf("json.Marshal(details): %v", err)
	}
	sanitized := inbound.SanitizeDetailJSONForMCP(string(raw))
	for _, secret := range []string{
		"xray-uuid-z", "xray-priv-z", "xray-uuid-a", "super-secret",
		"sb-secret-pw", "sb-secret-psk", "mh-secret-pw", "mh-obfs-pw",
	} {
		if strings.Contains(sanitized, secret) {
			t.Errorf("secret %q leaked after SanitizeDetailJSONForMCP: %s", secret, sanitized)
		}
	}
	if !strings.Contains(sanitized, `"chain_target":"192.0.2.50:1080"`) {
		t.Errorf("expected chain_target preserved in sanitized output: %s", sanitized)
	}
}

func TestContainerMgr_NilReceiverAndEmptyList(t *testing.T) {
	var nilMgr *ContainerMgr
	if _, err := nilMgr.GetInboundDetail("tag", "", nil); err == nil {
		t.Fatal("expected error on nil ContainerMgr.GetInboundDetail")
	}
	if _, err := nilMgr.ListInboundDetails("", nil); err == nil {
		t.Fatal("expected error on nil ContainerMgr.ListInboundDetails")
	}

	emptyMgr := NewContainerMgr(nil, BuildOptions{})
	list, err := emptyMgr.ListInboundDetails("", nil)
	if err != nil {
		t.Fatalf("empty ListInboundDetails unexpected error: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", list)
	}
}

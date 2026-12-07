package inbound_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
)

type stubInbound struct {
	tag        string
	protocol   contracts.Protocol
	port       uint32
	listenAddr string
	cfg        *inbound.Config
	extra      map[string]any
	native     []byte
	nativeErr  error
}

func (s *stubInbound) Tag() string                  { return s.tag }
func (s *stubInbound) Protocol() contracts.Protocol { return s.protocol }
func (s *stubInbound) Port() uint32                 { return s.port }
func (s *stubInbound) ListenAddr() string           { return s.listenAddr }
func (s *stubInbound) Config() *inbound.Config      { return s.cfg }
func (s *stubInbound) Extra() map[string]any        { return s.extra }
func (s *stubInbound) ToNative() ([]byte, error)    { return s.native, s.nativeErr }
func (s *stubInbound) Validate() error              { return nil }

type stubTransportSecurityInbound struct {
	stubInbound
	transport contracts.Transport
	security  contracts.Security
}

func (s *stubTransportSecurityInbound) Transport() contracts.Transport { return s.transport }
func (s *stubTransportSecurityInbound) Security() contracts.Security   { return s.security }

func TestBuildDetail_NilInbound(t *testing.T) {
	if _, err := inbound.BuildDetail(contracts.ContainerXray, nil, nil, nil); err == nil {
		t.Fatal("expected error for nil inbound")
	}

	var typedNil *inbound.DefaultInbound
	if _, err := inbound.BuildDetail(contracts.ContainerHysteria, typedNil, nil, nil); err == nil {
		t.Fatal("expected error for typed nil inbound")
	}
}

func TestBuildDetail_ToNativeErrorsAndInvalidJSON(t *testing.T) {
	t.Run("ErrInboundToNativeNotImplemented propagated", func(t *testing.T) {
		def := inbound.NewDefaultInbound("hy2-default", contracts.ProtocolHysteria2, 9443)
		_, err := inbound.BuildDetail(contracts.ContainerHysteria, def, nil, nil)
		if !errors.Is(err, inbound.ErrInboundToNativeNotImplemented) {
			t.Fatalf("expected ErrInboundToNativeNotImplemented, got %v", err)
		}
	})

	t.Run("custom ToNative error propagated", func(t *testing.T) {
		boom := errors.New("encode exploded")
		inb := &stubInbound{tag: "bad", nativeErr: boom}
		_, err := inbound.BuildDetail("singbox", inb, nil, nil)
		if !errors.Is(err, boom) {
			t.Fatalf("expected wrapped boom error, got %v", err)
		}
	})

	t.Run("invalid or empty native JSON rejected", func(t *testing.T) {
		for _, raw := range [][]byte{nil, {}, []byte("   "), []byte("{broken")} {
			inb := &stubInbound{tag: "bad-json", native: raw}
			if _, err := inbound.BuildDetail("singbox", inb, nil, nil); err == nil {
				t.Errorf("expected invalid JSON error for %q, got nil", string(raw))
			}
		}
	})
}

func TestBuildDetail_TransportSecurityProviderVsExtensionFallback(t *testing.T) {
	t.Run("TransportSecurityProvider overrides extensions", func(t *testing.T) {
		inb := &stubTransportSecurityInbound{
			stubInbound: stubInbound{
				tag:        "vless-reality",
				protocol:   contracts.ProtocolVLess,
				port:       10001,
				listenAddr: "127.0.0.1",
				cfg: &inbound.Config{
					Extensions: map[string]any{
						"transport": "ws",
						"security":  "tls",
					},
				},
				extra: map[string]any{
					"transport": "httpupgrade",
					"security":  "none",
				},
				native: []byte(`{"tag":"vless-reality"}`),
			},
			transport: contracts.TransportGRPC,
			security:  contracts.SecurityReality,
		}

		d, err := inbound.BuildDetail(contracts.ContainerXray, inb, nil, nil)
		if err != nil {
			t.Fatalf("BuildDetail unexpected error: %v", err)
		}
		if d.Transport != contracts.TransportGRPC {
			t.Errorf("Transport = %q, want %q", d.Transport, contracts.TransportGRPC)
		}
		if d.Security != contracts.SecurityReality {
			t.Errorf("Security = %q, want %q", d.Security, contracts.SecurityReality)
		}
	})

	t.Run("partial TransportSecurityProvider falls back per empty field", func(t *testing.T) {
		inb := &stubTransportSecurityInbound{
			stubInbound: stubInbound{
				tag:        "partial",
				protocol:   contracts.ProtocolTrojan,
				port:       10002,
				listenAddr: "127.0.0.1",
				cfg: &inbound.Config{
					Extensions: map[string]any{
						"transport": contracts.TransportWS,
						"security":  contracts.SecurityTLS,
					},
				},
				extra:  map[string]any{"security": "reality"},
				native: []byte(`{"tag":"partial"}`),
			},
			transport: "",
			security:  contracts.SecurityTLS,
		}

		d, err := inbound.BuildDetail("singbox", inb, nil, nil)
		if err != nil {
			t.Fatalf("BuildDetail unexpected error: %v", err)
		}
		if d.Transport != contracts.TransportWS {
			t.Errorf("Transport = %q, want %q", d.Transport, contracts.TransportWS)
		}
		if d.Security != contracts.SecurityTLS {
			t.Errorf("Security = %q, want %q", d.Security, contracts.SecurityTLS)
		}
	})

	t.Run("extension fallback with Extra override and non-string safety", func(t *testing.T) {
		inb := &stubInbound{
			tag:        "vmess-ext",
			protocol:   contracts.ProtocolVMess,
			port:       10003,
			listenAddr: "127.0.0.1",
			cfg: &inbound.Config{
				Extensions: map[string]any{
					"transport": "ws",
					"security":  contracts.SecurityTLS,
				},
			},
			extra: map[string]any{
				"transport": "xhttp",
			},
			native: []byte(`{"tag":"vmess-ext"}`),
		}

		d, err := inbound.BuildDetail(contracts.ContainerMihomo, inb, nil, nil)
		if err != nil {
			t.Fatalf("BuildDetail unexpected error: %v", err)
		}
		if d.Transport != contracts.TransportXHTTP {
			t.Errorf("Transport = %q, want %q", d.Transport, contracts.TransportXHTTP)
		}
		if d.Security != contracts.SecurityTLS {
			t.Errorf("Security = %q, want %q", d.Security, contracts.SecurityTLS)
		}

		// Non-string transport/security objects must not panic or become garbage strings.
		inbNonStr := &stubInbound{
			tag:      "non-str",
			protocol: contracts.ProtocolVMess,
			port:     10004,
			cfg: &inbound.Config{
				Extensions: map[string]any{
					"transport": map[string]any{"kind": "ws"},
					"security":  42,
				},
			},
			native: []byte(`{"tag":"non-str"}`),
		}
		d2, err := inbound.BuildDetail("singbox", inbNonStr, nil, nil)
		if err != nil {
			t.Fatalf("BuildDetail unexpected error: %v", err)
		}
		if d2.Transport != "" || d2.Security != "" {
			t.Errorf("expected empty transport/security for non-string values, got (%q, %q)", d2.Transport, d2.Security)
		}
	})
}

func TestBuildDetail_ChainMetaAndNoRawURILeak(t *testing.T) {
	rawURI := "socks5://alice:super-secret-pass@203.0.113.10:1080#hk-exit"
	inb := &stubInbound{
		tag:        "chain-in",
		protocol:   contracts.ProtocolVLess,
		port:       10010,
		listenAddr: "127.0.0.1",
		cfg: &inbound.Config{
			Extensions: map[string]any{
				"chain_uri":          rawURI,
				"chain_outbound_uri": rawURI,
				"nested": map[string]any{
					"chain_uri": rawURI,
					"keep":      "yes",
				},
				"shared": "from-cfg",
			},
		},
		extra: map[string]any{
			"chain_outbound_uri": rawURI,
			"shared":             "from-extra",
		},
		native: []byte(`{"tag":"chain-in","listen":"127.0.0.1","port":10010}`),
	}
	meta := &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		AccessTags:       []string{"vip", "hk"},
		ChainOutboundURI: rawURI,
		Remark:           "HK Exit",
	}

	summarizer := func(uri string) (string, string) {
		if uri != rawURI {
			t.Errorf("summarizer received unexpected URI %q", uri)
		}
		return "socks5", "203.0.113.10:1080"
	}

	d, err := inbound.BuildDetail(contracts.ContainerXray, inb, meta, summarizer)
	if err != nil {
		t.Fatalf("BuildDetail unexpected error: %v", err)
	}

	if d.InboundType != contracts.InboundTypeChain {
		t.Errorf("InboundType = %q, want %q", d.InboundType, contracts.InboundTypeChain)
	}
	if d.ChainProtocol != "socks5" || d.ChainTarget != "203.0.113.10:1080" {
		t.Errorf("chain summary = (%q, %q), want (socks5, 203.0.113.10:1080)", d.ChainProtocol, d.ChainTarget)
	}
	if d.Remark != "HK Exit" {
		t.Errorf("Remark = %q, want HK Exit", d.Remark)
	}
	if !reflect.DeepEqual(d.AccessTags, []string{"vip", "hk"}) {
		t.Errorf("AccessTags = %v, want [vip hk]", d.AccessTags)
	}
	if d.Extensions["shared"] != "from-extra" {
		t.Errorf("Extensions[shared] = %v, want from-extra", d.Extensions["shared"])
	}
	if _, exists := d.Extensions["chain_uri"]; exists {
		t.Error("chain_uri should be stripped from Extensions")
	}
	if _, exists := d.Extensions["chain_outbound_uri"]; exists {
		t.Error("chain_outbound_uri should be stripped from Extensions")
	}
	nested := d.Extensions["nested"].(map[string]any)
	if _, exists := nested["chain_uri"]; exists {
		t.Error("nested chain_uri should be stripped from Extensions")
	}
	if nested["keep"] != "yes" {
		t.Errorf("nested[keep] = %v, want yes", nested["keep"])
	}

	rawJSON, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("json.Marshal(Detail): %v", err)
	}
	if strings.Contains(string(rawJSON), "super-secret-pass") || strings.Contains(string(rawJSON), rawURI) {
		t.Fatalf("Detail JSON leaked raw chain URI: %s", rawJSON)
	}

	// Direct inbound with nil meta defaults to InboundTypeDirect and does not invoke summarizer.
	called := false
	dDirect, err := inbound.BuildDetail("singbox", inb, &contracts.InboundMeta{
		InboundType:      "",
		ChainOutboundURI: rawURI,
	}, func(string) (string, string) {
		called = true
		return "bad", "bad"
	})
	if err != nil {
		t.Fatalf("BuildDetail direct unexpected error: %v", err)
	}
	if called {
		t.Error("summarizer must not be called for non-chain inbound")
	}
	if dDirect.InboundType != contracts.InboundTypeDirect {
		t.Errorf("InboundType = %q, want %q", dDirect.InboundType, contracts.InboundTypeDirect)
	}
	if dDirect.ChainProtocol != "" || dDirect.ChainTarget != "" {
		t.Errorf("expected empty chain summary on direct inbound, got (%q, %q)", dDirect.ChainProtocol, dDirect.ChainTarget)
	}

	// Extensions containing only chain_uri / chain_outbound_uri becomes nil after stripping.
	inbOnlyChainExt := &stubInbound{
		tag:    "only-chain-ext",
		extra:  map[string]any{"chain_uri": rawURI, "chain_outbound_uri": rawURI},
		native: []byte(`{"tag":"only-chain-ext"}`),
	}
	dOnly, err := inbound.BuildDetail("singbox", inbOnlyChainExt, nil, nil)
	if err != nil {
		t.Fatalf("BuildDetail unexpected error: %v", err)
	}
	if dOnly.Extensions != nil {
		t.Errorf("expected nil Extensions after stripping all keys, got %#v", dOnly.Extensions)
	}
}

func TestBuildDetail_DeepCloneMutationSafety(t *testing.T) {
	origNested := map[string]any{"k": "orig"}
	origSlice := []any{map[string]any{"inner": "v1"}, "s1"}
	origTypedMap := map[string]string{"a": "b"}
	origTypedSlice := []string{"x", "y"}
	origInts := []int{1, 2, 3}
	origNative := []byte(`{"tag":"clone-test","port":10020}`)
	origTags := []string{"vip", "us"}

	inb := &stubInbound{
		tag:        "clone-test",
		protocol:   contracts.ProtocolVLess,
		port:       10020,
		listenAddr: "127.0.0.1",
		cfg: &inbound.Config{
			Extensions: map[string]any{
				"nested":      origNested,
				"typed_slice": origTypedSlice,
			},
		},
		extra: map[string]any{
			"slice":     origSlice,
			"typed_map": origTypedMap,
			"ints":      origInts,
		},
		native: origNative,
	}
	meta := &contracts.InboundMeta{
		InboundType: contracts.InboundTypeDirect,
		AccessTags:  origTags,
	}

	d, err := inbound.BuildDetail("singbox", inb, meta, nil)
	if err != nil {
		t.Fatalf("BuildDetail unexpected error: %v", err)
	}

	// Mutate inputs after BuildDetail.
	origNested["k"] = "mutated-input"
	origSlice[0].(map[string]any)["inner"] = "mutated-input"
	origTypedMap["a"] = "mutated-input"
	origTypedSlice[0] = "mutated-input"
	origInts[0] = 999
	origNative[0] = 'X'
	origTags[0] = "mutated-input"

	if d.Extensions["nested"].(map[string]any)["k"] != "orig" {
		t.Errorf("Detail.Extensions[nested] mutated via input")
	}
	if d.Extensions["slice"].([]any)[0].(map[string]any)["inner"] != "v1" {
		t.Errorf("Detail.Extensions[slice] mutated via input")
	}
	if d.Extensions["typed_map"].(map[string]string)["a"] != "b" {
		t.Errorf("Detail.Extensions[typed_map] mutated via input")
	}
	if d.Extensions["typed_slice"].([]string)[0] != "x" {
		t.Errorf("Detail.Extensions[typed_slice] mutated via input")
	}
	if d.Extensions["ints"].([]int)[0] != 1 {
		t.Errorf("Detail.Extensions[ints] mutated via input")
	}
	if string(d.Native) != `{"tag":"clone-test","port":10020}` {
		t.Errorf("Detail.Native mutated via input: %s", string(d.Native))
	}
	if d.AccessTags[0] != "vip" {
		t.Errorf("Detail.AccessTags mutated via input: %v", d.AccessTags)
	}

	// Mutate returned Detail; verify source state is unaffected.
	d.Extensions["nested"].(map[string]any)["k"] = "mutated-detail"
	d.Extensions["typed_map"].(map[string]string)["a"] = "mutated-detail"
	d.AccessTags[1] = "mutated-detail"
	d.Native[1] = 'Z'

	if origNested["k"] != "mutated-input" {
		t.Errorf("input nested map mutated via Detail")
	}
	if origTypedMap["a"] != "mutated-input" {
		t.Errorf("input typed map mutated via Detail")
	}
	if origTags[1] != "us" {
		t.Errorf("input tags mutated via Detail")
	}
}

func TestBuildDetail_JSONTagsSchema(t *testing.T) {
	inb := &stubTransportSecurityInbound{
		stubInbound: stubInbound{
			tag:        "schema-in",
			protocol:   contracts.ProtocolVLess,
			port:       8443,
			listenAddr: "127.0.0.1",
			extra:      map[string]any{"custom": "val"},
			native:     []byte(`{"tag":"schema-in"}`),
		},
		transport: contracts.TransportWS,
		security:  contracts.SecurityTLS,
	}
	meta := &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		AccessTags:       []string{"vip"},
		ChainOutboundURI: "ss://aes-256-gcm:pw@1.2.3.4:8388",
		Remark:           "edge",
	}
	d, err := inbound.BuildDetail(contracts.ContainerXray, inb, meta, func(string) (string, string) {
		return "shadowsocks", "1.2.3.4:8388"
	})
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	wantKeys := []string{
		"container", "tag", "protocol", "port", "listen_addr",
		"transport", "security", "inbound_type", "access_tags",
		"remark", "chain_protocol", "chain_target", "extensions", "native",
	}
	for _, k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Errorf("JSON missing key %q in %s", k, string(raw))
		}
	}
}

func TestSanitizeDetailJSONForMCP(t *testing.T) {
	t.Run("empty and whitespace", func(t *testing.T) {
		for _, in := range []string{"", "   ", "\n\t"} {
			if got := inbound.SanitizeDetailJSONForMCP(in); got != "" {
				t.Errorf("SanitizeDetailJSONForMCP(%q) = %q, want empty", in, got)
			}
		}
	})

	t.Run("malformed and scalar JSON fail-safe without secret leak", func(t *testing.T) {
		badInputs := []string{
			`{"password":"secret-1",`,
			`not-json password=secret-2`,
			`{"tag":"ok"} {"password":"secret-3"}`,
			`"secret-scalar-password"`,
			`12345`,
		}
		for _, in := range badInputs {
			got := inbound.SanitizeDetailJSONForMCP(in)
			if got == "" {
				t.Errorf("expected non-empty fail-safe output for %q", in)
			}
			for _, secret := range []string{"secret-1", "secret-2", "secret-3", "secret-scalar-password"} {
				if strings.Contains(got, secret) {
					t.Errorf("malformed input leaked secret %q in output %q", secret, got)
				}
			}
		}
		if got := inbound.SanitizeDetailJSONForMCP("null"); got != "null" {
			t.Errorf("SanitizeDetailJSONForMCP(null) = %q, want null", got)
		}
	})

	t.Run("single Detail with all sensitive keys, clients, users, and empty preservation", func(t *testing.T) {
		input := `{
			"container": "xray",
			"tag": "vless-chain",
			"protocol": "vless",
			"port": 10443,
			"listen_addr": "127.0.0.1",
			"transport": "ws",
			"security": "reality",
			"inbound_type": "chain",
			"access_tags": ["vip"],
			"remark": "HK&SG",
			"chain_protocol": "socks5",
			"chain_target": "1.2.3.4:1080",
			"extensions": {
				"password": "ext-password",
				"empty_password": "",
				"psk": "ext-psk",
				"privateKey": "ext-priv-camel",
				"private_key": "ext-priv-snake",
				"obfs_password": "ext-obfs-snake",
				"obfs-password": "ext-obfs-kebab",
				"traffic_stats_secret": "ext-stats-secret",
				"auth_token": "ext-auth-token",
				"chain_uri": "socks5://u:p@1.2.3.4:1080",
				"chain_outbound_uri": "trojan://pw@1.2.3.4:443",
				"uuid": "ext-uuid",
				"publicKey": "keep-public-key",
				"id": "keep-unrelated-extension-id"
			},
			"native": {
				"tag": "vless-chain",
				"port": 10443,
				"psk": "snell-psk-secret",
				"traffic_stats_secret": "hy-stats-secret",
				"auth_token": "hy-auth-token",
				"settings": {
					"clients": [
						{"id": "client-uuid-1", "password": "client-pw-1", "email": "alice@example.com", "flow": "xtls-rprx-vision"},
						{"id": "", "email": "empty@example.com"}
					]
				},
				"streamSettings": {
					"realitySettings": {
						"privateKey": "xray-priv-key",
						"publicKey": "xray-pub-key",
						"shortIds": ["abcd"]
					}
				},
				"nested": {
					"password": "",
					"private_key": "nested-priv-snake",
					"obfs_password": "",
					"obfs-password": "nested-obfs-kebab",
					"uuid": "nested-uuid"
				}
			}
		}`

		got := inbound.SanitizeDetailJSONForMCP(input)
		if strings.Contains(got, `\u0026`) {
			t.Errorf("expected SetEscapeHTML(false) preserving '&', got %s", got)
		}
		for _, secret := range []string{
			"ext-password", "ext-psk", "ext-priv-camel", "ext-priv-snake",
			"ext-obfs-snake", "ext-obfs-kebab", "ext-stats-secret", "ext-auth-token",
			"socks5://u:p@1.2.3.4:1080", "trojan://pw@1.2.3.4:443", "ext-uuid",
			"snell-psk-secret", "hy-stats-secret", "hy-auth-token",
			"client-uuid-1", "client-pw-1", "xray-priv-key",
			"nested-priv-snake", "nested-obfs-kebab", "nested-uuid",
		} {
			if strings.Contains(got, secret) {
				t.Errorf("secret %q leaked in sanitized JSON: %s", secret, got)
			}
		}

		var parsed map[string]any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("sanitized output is not valid JSON: %v\n%s", err, got)
		}

		ext := parsed["extensions"].(map[string]any)
		for _, redactedKey := range []string{
			"password", "psk", "privateKey", "private_key",
			"obfs_password", "obfs-password", "traffic_stats_secret",
			"auth_token", "chain_uri", "chain_outbound_uri", "uuid",
		} {
			if ext[redactedKey] != "[REDACTED]" {
				t.Errorf("extensions[%q] = %#v, want [REDACTED]", redactedKey, ext[redactedKey])
			}
		}
		if ext["publicKey"] != "keep-public-key" {
			t.Errorf("publicKey should be preserved, got %v", ext["publicKey"])
		}
		if ext["id"] != "keep-unrelated-extension-id" {
			t.Errorf("unrelated id outside clients/users should be preserved, got %v", ext["id"])
		}

		native := parsed["native"].(map[string]any)
		clients := native["settings"].(map[string]any)["clients"].([]any)
		c0 := clients[0].(map[string]any)
		if c0["id"] != "[REDACTED]" || c0["password"] != "[REDACTED]" {
			t.Errorf("clients[0] credentials not redacted: %+v", c0)
		}
		if c0["email"] != "alice@example.com" || c0["flow"] != "xtls-rprx-vision" {
			t.Errorf("clients[0] non-secret fields altered: %+v", c0)
		}
		c1 := clients[1].(map[string]any)
		if c1["id"] != "" {
			t.Errorf("empty client id should stay empty, got %#v", c1["id"])
		}

		nested := native["nested"].(map[string]any)
		if nested["password"] != "" || nested["obfs_password"] != "" {
			t.Errorf("empty passwords should remain empty, got %+v", nested)
		}
		if parsed["remark"] != "HK&SG" || parsed["chain_protocol"] != "socks5" || parsed["chain_target"] != "1.2.3.4:1080" {
			t.Errorf("top-level metadata altered: %+v", parsed)
		}
	})

	t.Run("Detail array with mihomo map users, slice users, tuic, snell", func(t *testing.T) {
		input := `[
			{
				"container": "mihomo",
				"tag": "hy2-in",
				"protocol": "hysteria2",
				"port": 20001,
				"listen_addr": "127.0.0.1",
				"inbound_type": "direct",
				"native": {
					"name": "hy2-in",
					"type": "hysteria2",
					"users": {
						"default": "hy2-map-secret",
						"blank": "",
						"structured": {
							"password": "nested-user-pw",
							"uuid": "nested-user-uuid",
							"id": "nested-user-id",
							"role": "vip"
						}
					},
					"obfs": "salamander",
					"obfs-password": "salamander-secret"
				}
			},
			{
				"container": "mihomo",
				"tag": "vmess-in",
				"protocol": "vmess",
				"port": 20002,
				"listen_addr": "127.0.0.1",
				"inbound_type": "direct",
				"native": {
					"tag": "vmess-in",
					"shared_cred": {"uuid": "shared-vmess-uuid"},
					"users": [
						{"uuid": "slice-user-uuid", "password": "slice-user-pw", "id": "slice-user-id", "alterId": 0},
						{"uuid": "", "alterId": 0}
					]
				}
			}
		]`

		got := inbound.SanitizeDetailJSONForMCP(input)
		for _, secret := range []string{
			"hy2-map-secret", "nested-user-pw", "nested-user-uuid", "nested-user-id",
			"salamander-secret", "shared-vmess-uuid", "slice-user-uuid", "slice-user-pw", "slice-user-id",
		} {
			if strings.Contains(got, secret) {
				t.Errorf("secret %q leaked in array output: %s", secret, got)
			}
		}

		var arr []map[string]any
		if err := json.Unmarshal([]byte(got), &arr); err != nil {
			t.Fatalf("unmarshal array: %v", err)
		}
		if len(arr) != 2 {
			t.Fatalf("len = %d, want 2", len(arr))
		}

		hyNative := arr[0]["native"].(map[string]any)
		hyUsers := hyNative["users"].(map[string]any)
		if hyUsers["default"] != "[REDACTED]" || hyUsers["blank"] != "" {
			t.Errorf("unexpected mihomo map users: %+v", hyUsers)
		}
		structured := hyUsers["structured"].(map[string]any)
		if structured["password"] != "[REDACTED]" || structured["uuid"] != "[REDACTED]" || structured["id"] != "[REDACTED]" || structured["role"] != "vip" {
			t.Errorf("unexpected structured map user: %+v", structured)
		}
		if hyNative["obfs"] != "salamander" || hyNative["obfs-password"] != "[REDACTED]" {
			t.Errorf("unexpected obfs fields: %+v", hyNative)
		}

		vmNative := arr[1]["native"].(map[string]any)
		if vmNative["shared_cred"].(map[string]any)["uuid"] != "[REDACTED]" {
			t.Errorf("shared_cred.uuid not redacted")
		}
		vmUsers := vmNative["users"].([]any)
		u0 := vmUsers[0].(map[string]any)
		if u0["uuid"] != "[REDACTED]" || u0["password"] != "[REDACTED]" || u0["id"] != "[REDACTED]" {
			t.Errorf("slice user entry not redacted: %+v", u0)
		}
		if u0["alterId"] != float64(0) {
			t.Errorf("alterId altered: %v", u0["alterId"])
		}
		if vmUsers[1].(map[string]any)["uuid"] != "" {
			t.Errorf("empty slice user uuid should stay empty")
		}
	})

	t.Run("legacy arbitrary JSON object without Detail envelope", func(t *testing.T) {
		legacy := `{
			"tag": "legacy-xray",
			"listen": "0.0.0.0",
			"port": 443,
			"protocol": "vless",
			"psk": "legacy-psk",
			"traffic_stats_secret": "legacy-stats",
			"auth_token": "legacy-token",
			"settings": {
				"clients": [{"id": "legacy-client-id", "email": "u@x.com"}]
			},
			"streamSettings": {
				"realitySettings": {"privateKey": "legacy-priv-key", "publicKey": "legacy-pub-key"}
			}
		}`
		got := inbound.SanitizeDetailJSONForMCP(legacy)
		for _, secret := range []string{"legacy-psk", "legacy-stats", "legacy-token", "legacy-client-id", "legacy-priv-key"} {
			if strings.Contains(got, secret) {
				t.Errorf("legacy secret %q leaked: %s", secret, got)
			}
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(got), &m); err != nil {
			t.Fatalf("unmarshal legacy sanitized JSON: %v", err)
		}
		if m["tag"] != "legacy-xray" || m["psk"] != "[REDACTED]" {
			t.Errorf("unexpected legacy top-level fields: %+v", m)
		}
		pub := m["streamSettings"].(map[string]any)["realitySettings"].(map[string]any)["publicKey"]
		if pub != "legacy-pub-key" {
			t.Errorf("legacy publicKey altered: %v", pub)
		}
	})
}

func TestSanitizeDetailJSONForMCP_ExhaustiveBypassRegression(t *testing.T) {
	cases := []struct {
		name           string
		input          string
		secrets        []string
		assertNonEmpty func(t *testing.T, parsed map[string]any)
	}{
		{
			name: "tls certificates string key and certificateFile key",
			input: `{
				"container":"xray","tag":"tls-str","protocol":"vless","port":443,"listen_addr":"0.0.0.0","inbound_type":"direct",
				"native":{
					"tag":"tls-str","port":443,"protocol":"vless",
					"streamSettings":{
						"tlsSettings":{
							"certificates":[
								{"certificate":"-----BEGIN CERTIFICATE-----\nCERT-KEEP\n-----END CERTIFICATE-----","key":"-----BEGIN PRIVATE KEY-----\nSECRET-PEM-STR\n-----END PRIVATE KEY-----"}
							]
						}
					}
				}
			}`,
			secrets: []string{"SECRET-PEM-STR"},
			assertNonEmpty: func(t *testing.T, parsed map[string]any) {
				certs := parsed["native"].(map[string]any)["streamSettings"].(map[string]any)["tlsSettings"].(map[string]any)["certificates"].([]any)
				c0 := certs[0].(map[string]any)
				if c0["key"] != "[REDACTED]" {
					t.Errorf("certificates[0].key = %#v, want [REDACTED]", c0["key"])
				}
				if !strings.Contains(c0["certificate"].(string), "CERT-KEEP") {
					t.Errorf("certificate altered: %#v", c0["certificate"])
				}
			},
		},
		{
			name: "tls certificates slice string key and standalone certificateFile map",
			input: `{
				"container":"xray","tag":"tls-slice","protocol":"vless","port":443,"listen_addr":"0.0.0.0","inbound_type":"direct",
				"native":{
					"tag":"tls-slice","port":443,"protocol":"vless",
					"standaloneCert":{"certificateFile":"/etc/ssl/site.crt","key":["SECRET-PEM-LINE1","SECRET-PEM-LINE2"]},
					"streamSettings":{
						"tlsSettings":{
							"certificates":[
								{"certificate":["CERT-LINE-KEEP"],"key":["SECRET-ARR-1","SECRET-ARR-2"]},
								{"certificate":["CERT-EMPTY-KEY"],"key":[]}
							]
						}
					}
				}
			}`,
			secrets: []string{"SECRET-PEM-LINE1", "SECRET-PEM-LINE2", "SECRET-ARR-1", "SECRET-ARR-2"},
			assertNonEmpty: func(t *testing.T, parsed map[string]any) {
				native := parsed["native"].(map[string]any)
				standalone := native["standaloneCert"].(map[string]any)
				if standalone["key"] != "[REDACTED]" || standalone["certificateFile"] != "/etc/ssl/site.crt" {
					t.Errorf("standaloneCert mismatch: %+v", standalone)
				}
				certs := native["streamSettings"].(map[string]any)["tlsSettings"].(map[string]any)["certificates"].([]any)
				c0 := certs[0].(map[string]any)
				if c0["key"] != "[REDACTED]" {
					t.Errorf("certificates[0].key = %#v, want [REDACTED]", c0["key"])
				}
				if len(c0["certificate"].([]any)) != 1 || c0["certificate"].([]any)[0] != "CERT-LINE-KEEP" {
					t.Errorf("certificates[0].certificate altered: %#v", c0["certificate"])
				}
				c1 := certs[1].(map[string]any)
				if keyArr, ok := c1["key"].([]any); !ok || len(keyArr) != 0 {
					t.Errorf("empty certificates[1].key slice should stay empty, got %#v", c1["key"])
				}
			},
		},
		{
			name: "reality mldsa65Seed, private-key, extensions secrets, and non-secrets preserved",
			input: `{
				"container":"xray","tag":"vless-pq","protocol":"vless","port":8443,"listen_addr":"127.0.0.1","inbound_type":"direct",
				"extensions":{
					"reality_private_key":"EXT-REALITY-PRIV",
					"reality_mldsa65_seed":"EXT-MLDSA-SEED",
					"reality_public_key":"EXT-REALITY-PUB-KEEP",
					"private_key":"EXT-PRIV-KEY",
					"psk":"EXT-PSK",
					"password":"EXT-PASSWORD",
					"seed":"EXT-SEED"
				},
				"native":{
					"tag":"vless-pq","port":8443,"protocol":"vless",
					"streamSettings":{
						"realitySettings":{
							"private-key":"NATIVE-KEBAB-PRIV",
							"mldsa65Seed":"NATIVE-MLDSA-SEED",
							"publicKey":"NATIVE-PUB-KEEP",
							"serverNames":["example.com"],
							"shortIds":["abcd1234"]
						}
					}
				}
			}`,
			secrets: []string{
				"EXT-REALITY-PRIV", "EXT-MLDSA-SEED", "EXT-PRIV-KEY", "EXT-PSK", "EXT-PASSWORD", "EXT-SEED",
				"NATIVE-KEBAB-PRIV", "NATIVE-MLDSA-SEED",
			},
			assertNonEmpty: func(t *testing.T, parsed map[string]any) {
				ext := parsed["extensions"].(map[string]any)
				for _, k := range []string{"reality_private_key", "reality_mldsa65_seed", "private_key", "psk", "password", "seed"} {
					if ext[k] != "[REDACTED]" {
						t.Errorf("extensions[%q] = %#v, want [REDACTED]", k, ext[k])
					}
				}
				if ext["reality_public_key"] != "EXT-REALITY-PUB-KEEP" {
					t.Errorf("reality_public_key altered: %#v", ext["reality_public_key"])
				}
				rs := parsed["native"].(map[string]any)["streamSettings"].(map[string]any)["realitySettings"].(map[string]any)
				if rs["private-key"] != "[REDACTED]" || rs["mldsa65Seed"] != "[REDACTED]" {
					t.Errorf("realitySettings secrets not redacted: %+v", rs)
				}
				if rs["publicKey"] != "NATIVE-PUB-KEEP" {
					t.Errorf("publicKey altered: %#v", rs["publicKey"])
				}
				if sNames := rs["serverNames"].([]any); len(sNames) != 1 || sNames[0] != "example.com" {
					t.Errorf("serverNames altered: %#v", rs["serverNames"])
				}
				if sIDs := rs["shortIds"].([]any); len(sIDs) != 1 || sIDs[0] != "abcd1234" {
					t.Errorf("shortIds altered: %#v", rs["shortIds"])
				}
			},
		},
		{
			name: "settings.accounts[].pass and user+pass map, quicSettings.key, kcpSettings.seed, wireguard secretKey, echServerKeys",
			input: `{
				"container":"xray","tag":"multi-bypass","protocol":"socks","port":1080,"listen_addr":"127.0.0.1","inbound_type":"direct",
				"native":{
					"tag":"multi-bypass","port":1080,"protocol":"socks",
					"meta":{"key":"keep-non-secret-key","seed":"keep-non-secret-seed","pass":"keep-non-secret-pass"},
					"settings":{
						"secretKey":"WG-SECRET-KEY",
						"accounts":[
							{"user":"socks-user-keep","pass":"SOCKS-PASS-SECRET"},
							{"pass":"PASS-ONLY-IN-ACCOUNTS"}
						]
					},
					"accountPair":{"user":"pair-user-keep","pass":"PAIR-PASS-SECRET"},
					"streamSettings":{
						"quicSettings":{"security":"aes-128-gcm","key":"QUIC-KEY-SECRET","header":{"type":"srtp"}},
						"kcpSettings":{"seed":"KCP-SEED-SECRET","header":{"type":"utp"}},
						"tlsSettings":{"echServerKeys":["ECH-SERVER-KEY-1","ECH-SERVER-KEY-2"]}
					}
				}
			}`,
			secrets: []string{
				"WG-SECRET-KEY", "SOCKS-PASS-SECRET", "PASS-ONLY-IN-ACCOUNTS",
				"PAIR-PASS-SECRET", "QUIC-KEY-SECRET", "KCP-SEED-SECRET",
				"ECH-SERVER-KEY-1", "ECH-SERVER-KEY-2",
			},
			assertNonEmpty: func(t *testing.T, parsed map[string]any) {
				if parsed["tag"] != "multi-bypass" || parsed["protocol"] != "socks" || parsed["port"] != float64(1080) {
					t.Errorf("top-level metadata altered: %+v", parsed)
				}
				native := parsed["native"].(map[string]any)
				meta := native["meta"].(map[string]any)
				if meta["key"] != "keep-non-secret-key" || meta["seed"] != "keep-non-secret-seed" || meta["pass"] != "keep-non-secret-pass" {
					t.Errorf("non-contextual metadata key/seed/pass should be preserved: %+v", meta)
				}
				settings := native["settings"].(map[string]any)
				if settings["secretKey"] != "[REDACTED]" {
					t.Errorf("settings.secretKey = %#v, want [REDACTED]", settings["secretKey"])
				}
				accounts := settings["accounts"].([]any)
				a0 := accounts[0].(map[string]any)
				a1 := accounts[1].(map[string]any)
				if a0["user"] != "socks-user-keep" || a0["pass"] != "[REDACTED]" || a1["pass"] != "[REDACTED]" {
					t.Errorf("accounts redaction mismatch: %+v", accounts)
				}
				pair := native["accountPair"].(map[string]any)
				if pair["user"] != "pair-user-keep" || pair["pass"] != "[REDACTED]" {
					t.Errorf("accountPair redaction mismatch: %+v", pair)
				}
				ss := native["streamSettings"].(map[string]any)
				qs := ss["quicSettings"].(map[string]any)
				if qs["key"] != "[REDACTED]" || qs["security"] != "aes-128-gcm" || qs["header"].(map[string]any)["type"] != "srtp" {
					t.Errorf("quicSettings mismatch: %+v", qs)
				}
				ks := ss["kcpSettings"].(map[string]any)
				if ks["seed"] != "[REDACTED]" || ks["header"].(map[string]any)["type"] != "utp" {
					t.Errorf("kcpSettings mismatch: %+v", ks)
				}
				ts := ss["tlsSettings"].(map[string]any)
				if ts["echServerKeys"] != "[REDACTED]" {
					t.Errorf("tlsSettings.echServerKeys = %#v, want [REDACTED]", ts["echServerKeys"])
				}
			},
		},
		{
			name: "case and separator insensitive variants (secret_key, secret-key, ech_server_keys, mldsa65_seed)",
			input: `{
				"secret_key":"SEC-SNAKE","secret-key":"SEC-KEBAB",
				"ech_server_keys":"ECH-SNAKE","mldsa65_seed":"MLDSA-SNAKE",
				"REALITY_MLDSA65_SEED":"REALITY-MLDSA-UPPER",
				"REALITY-PRIVATE-KEY":"REALITY-PRIV-KEBAB"
			}`,
			secrets: []string{
				"SEC-SNAKE", "SEC-KEBAB", "ECH-SNAKE",
				"MLDSA-SNAKE", "REALITY-MLDSA-UPPER", "REALITY-PRIV-KEBAB",
			},
			assertNonEmpty: func(t *testing.T, parsed map[string]any) {
				for k, v := range parsed {
					if v != "[REDACTED]" {
						t.Errorf("key %q = %#v, want [REDACTED]", k, v)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := inbound.SanitizeDetailJSONForMCP(tc.input)
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("secret %q leaked in sanitized JSON:\n%s", secret, got)
				}
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("sanitized output invalid JSON: %v\n%s", err, got)
			}
			tc.assertNonEmpty(t, parsed)
		})
	}

	t.Run("BuildDetail preserves adapter-free extensions then SanitizeDetailJSONForMCP redacts them", func(t *testing.T) {
		inb := &stubInbound{
			tag:        "vless-adapter-raw",
			protocol:   contracts.ProtocolVLess,
			port:       10444,
			listenAddr: "127.0.0.1",
			cfg: &inbound.Config{
				Extensions: map[string]any{
					"reality_private_key":  "BUILD-EXT-PRIV",
					"reality_mldsa65_seed": "BUILD-EXT-SEED",
					"reality_public_key":   "BUILD-EXT-PUB-KEEP",
					"psk":                  "BUILD-EXT-PSK",
					"password":             "BUILD-EXT-PW",
					"seed":                 "BUILD-EXT-RAW-SEED",
				},
			},
			native: []byte(`{"tag":"vless-adapter-raw","streamSettings":{"realitySettings":{"privateKey":"NATIVE-PRIV","mldsa65Seed":"NATIVE-SEED","publicKey":"NATIVE-PUB-KEEP"}}}`),
		}
		detail, err := inbound.BuildDetail(contracts.ContainerXray, inb, nil, nil)
		if err != nil {
			t.Fatalf("BuildDetail: %v", err)
		}
		raw, err := json.Marshal(detail)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		got := inbound.SanitizeDetailJSONForMCP(string(raw))
		for _, secret := range []string{
			"BUILD-EXT-PRIV", "BUILD-EXT-SEED", "BUILD-EXT-PSK",
			"BUILD-EXT-PW", "BUILD-EXT-RAW-SEED", "NATIVE-PRIV", "NATIVE-SEED",
		} {
			if strings.Contains(got, secret) {
				t.Fatalf("secret %q leaked after BuildDetail -> SanitizeDetailJSONForMCP: %s", secret, got)
			}
		}
		if !strings.Contains(got, "BUILD-EXT-PUB-KEEP") || !strings.Contains(got, "NATIVE-PUB-KEEP") {
			t.Fatalf("public keys should remain intact: %s", got)
		}
	})
}

func TestBuildDetail_And_SanitizeDetailJSONForMCP_ChainRef(t *testing.T) {
	ref := &contracts.ChainRef{
		ExitNodeID:     "exit-node-uuid-1",
		ExitNodeName:   "hk-exit-01",
		ExitContainer:  "hysteria",
		ExitInboundTag: "hysteria-default",
		RelayID:        "relay-uuid-99",
	}
	inb := &stubInbound{
		tag:        "chain-with-ref",
		protocol:   contracts.ProtocolVLess,
		port:       10445,
		listenAddr: "127.0.0.1",
		native:     []byte(`{"tag":"chain-with-ref","port":10445,"settings":{"clients":[{"id":"client-secret-uuid","email":"a@b.c"}]}}`),
	}
	meta := &contracts.InboundMeta{
		InboundType:      contracts.InboundTypeChain,
		ChainOutboundURI: "hy2://__relay_relay-uuid-99:super-secret-token@203.0.113.20:30001?sni=hk.example.com#HK",
		Remark:           "HK Relay",
		ChainRef:         ref,
	}

	d, err := inbound.BuildDetail(contracts.ContainerMihomo, inb, meta, func(string) (string, string) {
		return "hysteria2", "203.0.113.20:30001"
	})
	if err != nil {
		t.Fatalf("BuildDetail: %v", err)
	}
	if d.ChainRef == nil {
		t.Fatal("expected Detail.ChainRef to be populated")
	}
	if !reflect.DeepEqual(d.ChainRef, ref) {
		t.Fatalf("Detail.ChainRef = %+v, want %+v", d.ChainRef, ref)
	}

	// Mutating input ChainRef after BuildDetail must not affect Detail.ChainRef.
	ref.RelayID = "mutated-after-build"
	if d.ChainRef.RelayID != "relay-uuid-99" {
		t.Errorf("Detail.ChainRef mutated through input: %+v", d.ChainRef)
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("json.Marshal(Detail): %v", err)
	}
	sanitized := inbound.SanitizeDetailJSONForMCP(string(raw))
	if strings.Contains(sanitized, "client-secret-uuid") {
		t.Fatalf("client secret leaked in sanitized JSON: %s", sanitized)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(sanitized), &parsed); err != nil {
		t.Fatalf("json.Unmarshal(sanitized): %v", err)
	}
	gotRef, ok := parsed["chain_ref"].(map[string]any)
	if !ok {
		t.Fatalf("chain_ref missing or wrong type after MCP sanitize: %v", parsed["chain_ref"])
	}
	wantRef := map[string]string{
		"exit_node_id":     "exit-node-uuid-1",
		"exit_node_name":   "hk-exit-01",
		"exit_container":   "hysteria",
		"exit_inbound_tag": "hysteria-default",
		"relay_id":         "relay-uuid-99",
	}
	for k, wantVal := range wantRef {
		if gotRef[k] != wantVal {
			t.Errorf("chain_ref[%q] = %#v, want %q", k, gotRef[k], wantVal)
		}
	}

	// Empty ChainRef or non-chain inbound must omit Detail.ChainRef.
	dEmptyRef, err := inbound.BuildDetail(contracts.ContainerMihomo, inb, &contracts.InboundMeta{
		InboundType: contracts.InboundTypeChain,
		ChainRef:    &contracts.ChainRef{},
	}, nil)
	if err != nil {
		t.Fatalf("BuildDetail empty ref: %v", err)
	}
	if dEmptyRef.ChainRef != nil {
		t.Errorf("expected nil ChainRef when meta.ChainRef is empty, got %+v", dEmptyRef.ChainRef)
	}

	dDirect, err := inbound.BuildDetail(contracts.ContainerXray, inb, &contracts.InboundMeta{
		InboundType: contracts.InboundTypeDirect,
		ChainRef:    &contracts.ChainRef{ExitNodeID: "ignored", RelayID: "ignored"},
	}, nil)
	if err != nil {
		t.Fatalf("BuildDetail direct: %v", err)
	}
	if dDirect.ChainRef != nil {
		t.Errorf("expected nil ChainRef on direct inbound, got %+v", dDirect.ChainRef)
	}
}

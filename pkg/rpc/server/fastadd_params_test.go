package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureContainer records the params passed to FastAddInbound.
// kind is optional — when empty, Type() returns ContainerXray for backward
// compat with existing tests. Set kind to test other container types.
type captureContainer struct {
	lastTag    string
	lastParams map[string]any
	kind       contracts.ContainerType
	inbounds   []inbound.Inbound
}

func (c *captureContainer) Init(any) error  { return nil }
func (c *captureContainer) Start() error    { return nil }
func (c *captureContainer) Stop() error     { return nil }
func (c *captureContainer) Restart() error  { return nil }
func (c *captureContainer) Reload() error   { return nil }
func (c *captureContainer) IsRunning() bool { return true }
func (c *captureContainer) Version() string { return "test" }
func (c *captureContainer) Type() container.ContainerType {
	if c.kind == "" {
		return contracts.ContainerXray
	}
	return c.kind
}
func (c *captureContainer) ConfigFile() string { return "" }
func (c *captureContainer) Update(context.Context, container.UpdateRequest) (*container.UpdateResult, error) {
	return nil, nil
}
func (c *captureContainer) GetRunFunc() (func() error, func() error) { return nil, nil }
func (c *captureContainer) RemoveInboundConfig(string) error         { return nil }
func (c *captureContainer) GetInboundConfig(tag string) (inbound.Inbound, error) {
	for _, inb := range c.inbounds {
		if inb != nil && inb.Tag() == tag {
			return inb, nil
		}
	}
	return nil, fmt.Errorf("inbound %q not found", tag)
}
func (c *captureContainer) ListInboundConfigs() []inbound.Inbound          { return c.inbounds }
func (c *captureContainer) UserEventChannel() <-chan usermanager.UserEvent { return nil }
func (c *captureContainer) GetUserSubscriptions(contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return nil, nil
}
func (c *captureContainer) FastAddInbound(tag string, params map[string]any) error {
	c.lastTag = tag
	c.lastParams = params
	return nil
}

// noopCertMgr satisfies the CertManager interface for testing.
type noopCertMgr struct{}

func (n *noopCertMgr) ObtainNewCert(string) error                   { return nil }
func (n *noopCertMgr) AddCertificates(string, []byte, []byte) error { return nil }
func (n *noopCertMgr) GetCertInfo(string) interface{}               { return nil }
func (n *noopCertMgr) DeleteCert(string) error                      { return nil }
func (n *noopCertMgr) GetAllCert() []*proto.Cert                    { return nil }

func newFastAddTestServer(cc *captureContainer) *EndNodeServer {
	mgr := container.NewContainerMgr(nil, container.BuildOptions{})
	// Inject captureContainer into the manager's internal map (same package access)
	mgr.SetForTest(contracts.ContainerXray, cc)
	return &EndNodeServer{
		containerMgr: mgr,
		certManager:  &noopCertMgr{},
	}
}

// TestFastAddInbound_AllCombinations verifies all 14 protocol combinations
// correctly pass parameters from proto through RPC server to the Executor.
func TestFastAddInbound_AllCombinations(t *testing.T) {
	cases := []struct {
		name     string
		req      *proto.FastAddInboundReq
		wantKeys map[string]any
	}{
		{
			name: "vless-tcp-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-tcp", Port: 10001, Security: "tls", Transport: "tcp",
				ExtraParams: map[string]string{"self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "tcp", "security": "tls", "self_signed": true},
		},
		{
			name: "vless-tcp-reality",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-reality", Port: 10002, Security: "reality", Transport: "tcp",
				Domain: "www.microsoft.com", RealityTarget: "www.microsoft.com:443",
				RealityServerNames: []string{"www.microsoft.com"}, RealityShortIds: []string{"0123456789abcdef"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "tcp", "security": "reality", "reality_target": "www.microsoft.com:443"},
		},
		{
			name: "vless-ws-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-ws", Port: 10003, Security: "tls", Transport: "ws",
				ExtraParams: map[string]string{"ws_path": "/wstest", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "ws", "ws_path": "/wstest"},
		},
		{
			name: "vless-grpc-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-grpc", Port: 10004, Security: "tls", Transport: "grpc",
				ExtraParams: map[string]string{"grpc_service_name": "mygrpc", "alpn": "h2", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "grpc", "grpc_service_name": "mygrpc", "alpn": []string{"h2"}},
		},
		{
			name: "vless-grpc-reality",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-grpc-r", Port: 10005, Security: "reality", Transport: "grpc",
				Domain: "www.microsoft.com", RealityTarget: "www.microsoft.com:443",
				RealityServerNames: []string{"www.microsoft.com"},
				ExtraParams:        map[string]string{"grpc_service_name": "mygrpc"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "grpc", "grpc_service_name": "mygrpc", "security": "reality"},
		},
		{
			name: "vless-httpupgrade-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-hu", Port: 10006, Security: "tls", Transport: "httpupgrade",
				ExtraParams: map[string]string{"httpupgrade_path": "/upgrade", "alpn": "http/1.1", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "httpupgrade", "httpupgrade_path": "/upgrade", "alpn": []string{"http/1.1"}},
		},
		{
			name: "vless-xhttp-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-xhttp", Port: 10007, Security: "tls", Transport: "xhttp",
				ExtraParams: map[string]string{"xhttp_path": "/xhttp", "xhttp_mode": "auto", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "xhttp", "xhttp_path": "/xhttp", "xhttp_mode": "auto"},
		},
		{
			name: "vless-xhttp-reality",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-xhttp-r", Port: 10008, Security: "reality", Transport: "xhttp",
				Domain: "www.microsoft.com", RealityTarget: "www.microsoft.com:443",
				RealityServerNames: []string{"www.microsoft.com"},
				ExtraParams:        map[string]string{"xhttp_path": "/xhttp"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "xhttp", "security": "reality", "xhttp_path": "/xhttp"},
		},
		{
			name: "vless-splithttp-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-split", Port: 10009, Security: "tls", Transport: "splithttp",
				ExtraParams: map[string]string{"xhttp_path": "/split", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "splithttp", "xhttp_path": "/split"},
		},
		{
			name: "vless-splithttp-reality",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "vless-split-r", Port: 10010, Security: "reality", Transport: "splithttp",
				Domain: "www.microsoft.com", RealityTarget: "www.microsoft.com:443",
				RealityServerNames: []string{"www.microsoft.com"},
				ExtraParams:        map[string]string{"xhttp_path": "/split"},
			},
			wantKeys: map[string]any{"protocol": "vless", "transport": "splithttp", "security": "reality"},
		},
		{
			name: "vmess-tcp-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
				Tag:                "vmess-tcp", Port: 10011, Security: "tls", Transport: "tcp",
				ExtraParams: map[string]string{"self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vmess", "transport": "tcp", "security": "tls"},
		},
		{
			name: "vmess-ws-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VMESSSettingBuilderType,
				Tag:                "vmess-ws", Port: 10012, Security: "tls", Transport: "ws",
				ExtraParams: map[string]string{"ws_path": "/vmessws", "self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "vmess", "transport": "ws", "ws_path": "/vmessws"},
		},
		{
			name: "trojan-tcp-tls",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_TrojanSettingBuilderType,
				Tag:                "trojan-tcp", Port: 10013, Security: "tls", Transport: "tcp",
				ExtraParams: map[string]string{"self_signed": "true"},
			},
			wantKeys: map[string]any{"protocol": "trojan", "transport": "tcp", "security": "tls"},
		},
		{
			name: "ss-tcp-none",
			req: &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_SSSettingBuilderType,
				Tag:                "ss-tcp", Port: 10014, Security: "none", Transport: "tcp",
				ExtraParams: map[string]string{"method": "2022-blake3-aes-256-gcm"},
			},
			wantKeys: map[string]any{"protocol": "shadowsocks", "transport": "tcp", "method": "2022-blake3-aes-256-gcm"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc := &captureContainer{}
			srv := newFastAddTestServer(cc)

			rsp, err := srv.FastAddInbound(context.Background(), tc.req)
			require.NoError(t, err)
			require.Equal(t, int32(0), rsp.Code, "RPC error: %s", rsp.Msg)
			require.NotNil(t, cc.lastParams, "FastAddInbound was not called on container")

			for k, want := range tc.wantKeys {
				got, exists := cc.lastParams[k]
				assert.True(t, exists, "param %q missing from params", k)
				assert.Equal(t, want, got, "param %q value mismatch", k)
			}
		})
	}
}

// TestFastAddInbound_EmptyDomainNotBlocked verifies that empty domain
// doesn't trigger cert acquisition error.
func TestFastAddInbound_EmptyDomainNotBlocked(t *testing.T) {
	cc := &captureContainer{}
	srv := newFastAddTestServer(cc)

	rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		Tag:                "test-no-domain", Port: 9999, Security: "tls", Transport: "tcp",
		ExtraParams: map[string]string{"self_signed": "true"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp.Code, "empty domain should not fail: %s", rsp.Msg)
	assert.NotNil(t, cc.lastParams)
	assert.Equal(t, true, cc.lastParams["self_signed"])
}

// TestFastAddInbound_LegacyStreamFallback verifies legacy StreamBuilderType
// still works when Transport field is empty.
func TestFastAddInbound_LegacyStreamFallback(t *testing.T) {
	cc := &captureContainer{}
	srv := newFastAddTestServer(cc)

	rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		StreamBuilderType:  proto.BuilderType_WSBuilderType, // legacy enum
		// Transport NOT set — should fallback to "ws"
		Tag: "test-legacy", Port: 9998, Security: "tls",
		ExtraParams: map[string]string{"self_signed": "true"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp.Code, "error: %s", rsp.Msg)
	assert.Equal(t, "ws", cc.lastParams["transport"])
}

// TestFastAddInbound_XHTTPHostPassedAsSlice verifies xhttp_host arrives as []string
// (not string), matching what profilegen/adapter expect.
func TestFastAddInbound_XHTTPHostPassedAsSlice(t *testing.T) {
	cc := &captureContainer{}
	srv := newFastAddTestServer(cc)

	rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		Tag:                "test-xhttp-host", Port: 9997, Security: "tls", Transport: "xhttp",
		ExtraParams: map[string]string{
			"xhttp_host":  "cdn.example.com",
			"self_signed": "true",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), rsp.Code, "error: %s", rsp.Msg)

	// Must arrive as []string, not string
	got, ok := cc.lastParams["xhttp_host"]
	require.True(t, ok, "xhttp_host missing")
	gotSlice, ok := got.([]string)
	require.True(t, ok, "xhttp_host should be []string, got %T", got)
	assert.Equal(t, []string{"cdn.example.com"}, gotSlice)
}

// TestFastAddInbound_RealityWithDomainNoCertTrigger verifies that security=reality
// with a non-empty domain does NOT trigger cert acquisition.
func TestFastAddInbound_RealityWithDomainNoCertTrigger(t *testing.T) {
	// Use a cert manager that fails on any ObtainNewCert call
	failCertMgr := &failingCertMgr{}
	cc := &captureContainer{}
	mgr := container.NewContainerMgr(nil, container.BuildOptions{})
	mgr.SetForTest(contracts.ContainerXray, cc)
	srv := &EndNodeServer{
		containerMgr: mgr,
		certManager:  failCertMgr,
	}

	rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
		InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
		Tag:                "test-reality-domain", Port: 9996, Security: "reality", Transport: "tcp",
		Domain:             "www.microsoft.com",
		RealityTarget:      "www.microsoft.com:443",
		RealityServerNames: []string{"www.microsoft.com"},
	})
	require.NoError(t, err)
	// Should succeed — cert manager should NOT be called for reality
	assert.Equal(t, int32(0), rsp.Code, "reality+domain should not trigger cert: %s", rsp.Msg)
	assert.NotNil(t, cc.lastParams)
}

// failingCertMgr fails on any ObtainNewCert call to detect unwanted cert triggers.
type failingCertMgr struct{ noopCertMgr }

func (f *failingCertMgr) ObtainNewCert(domain string) error {
	return fmt.Errorf("UNEXPECTED cert acquisition for domain %q", domain)
}

// TestFastAddInbound_DefaultSecurityByProtocol verifies that omitted Security
// defaults to "none" (without injecting self_signed) for non-TLS protocols
// such as shadowsocks/socks5/http/snell, while preserving explicit Security="tls"
// for shadowsocks and defaulting TLS-capable protocols to "tls".
func TestFastAddInbound_DefaultSecurityByProtocol(t *testing.T) {
	t.Run("resolveFastAddSecurity matrix", func(t *testing.T) {
		cases := []struct {
			name     string
			protocol string
			explicit string
			isXtls   bool
			want     string
		}{
			{name: "shadowsocks omitted", protocol: "shadowsocks", want: "none"},
			{name: "ss alias omitted", protocol: "ss", want: "none"},
			{name: "socks5 omitted", protocol: "socks5", want: "none"},
			{name: "http omitted", protocol: "http", want: "none"},
			{name: "snell omitted", protocol: "snell", want: "none"},
			{name: "shadowsocks explicit tls", protocol: "shadowsocks", explicit: "tls", want: "tls"},
			{name: "socks5 explicit tls", protocol: "socks5", explicit: "tls", want: "tls"},
			{name: "http explicit tls", protocol: "http", explicit: "tls", want: "tls"},
			{name: "vless omitted", protocol: "vless", want: "tls"},
			{name: "vless xtls", protocol: "vless", isXtls: true, want: "xtls"},
			{name: "vmess omitted", protocol: "vmess", want: "tls"},
			{name: "trojan omitted", protocol: "trojan", want: "tls"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := resolveFastAddSecurity(tc.protocol, tc.explicit, tc.isXtls)
				assert.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("FastAddInbound shadowsocks omitted security defaults to none without self_signed", func(t *testing.T) {
		cc := &captureContainer{}
		srv := newFastAddTestServer(cc)
		srv.certManager = &failingCertMgr{}

		rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
			InboundBuilderType: proto.BuilderType_SSSettingBuilderType,
			Tag:                "ss-omitted-sec",
			Port:               10020,
			Domain:             "ss.example.com",
			ExtraParams:        map[string]string{"method": "2022-blake3-aes-256-gcm"},
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), rsp.Code, "RPC error: %s", rsp.Msg)
		require.NotNil(t, cc.lastParams)
		assert.Equal(t, "none", cc.lastParams["security"])
		_, hasSelfSigned := cc.lastParams["self_signed"]
		assert.False(t, hasSelfSigned, "omitted-security shadowsocks must not set self_signed")
	})

	t.Run("FastAddInbound shadowsocks explicit tls preserved", func(t *testing.T) {
		cc := &captureContainer{}
		srv := newFastAddTestServer(cc)

		rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
			InboundBuilderType: proto.BuilderType_SSSettingBuilderType,
			Tag:                "ss-explicit-tls",
			Port:               10021,
			Security:           "tls",
			ExtraParams:        map[string]string{"method": "2022-blake3-aes-256-gcm"},
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), rsp.Code, "RPC error: %s", rsp.Msg)
		require.NotNil(t, cc.lastParams)
		assert.Equal(t, "tls", cc.lastParams["security"])
		assert.Equal(t, true, cc.lastParams["self_signed"])
	})
}

type fastAddACMESpyCertMgr struct {
	obtainCalls  []string
	getInfoCalls []string
	certInfo     interface{}
	certFiles    map[string][2]string
	obtainErr    error
}

func (m *fastAddACMESpyCertMgr) ObtainNewCert(domain string) error {
	m.obtainCalls = append(m.obtainCalls, domain)
	return m.obtainErr
}

func (m *fastAddACMESpyCertMgr) AddCertificates(string, []byte, []byte) error { return nil }

func (m *fastAddACMESpyCertMgr) GetCertInfo(domain string) interface{} {
	m.getInfoCalls = append(m.getInfoCalls, domain)
	return m.certInfo
}

func (m *fastAddACMESpyCertMgr) DeleteCert(string) error   { return nil }
func (m *fastAddACMESpyCertMgr) GetAllCert() []*proto.Cert { return nil }

func (m *fastAddACMESpyCertMgr) GetCertFiles(domain string) (string, string, bool) {
	if pair, ok := m.certFiles[domain]; ok {
		return pair[0], pair[1], true
	}
	return "", "", false
}

// TestFastAddInbound_ACMESkipGuard verifies D6-10:
// ACME ObtainNewCert is skipped when extra_params provides self_signed (truthy),
// explicit cert+key file paths (with aliases), or PEM material / cert_source=pem,
// while still being called for bare domain + tls/xtls.
func TestFastAddInbound_ACMESkipGuard(t *testing.T) {
	const testPEMCert = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	const testPEMKey = "-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----\n"

	skipCases := []struct {
		name           string
		security       string
		extraParams    map[string]string
		wantCertSource string
		wantSelfSigned any
	}{
		{
			name:           "self_signed lowercase true with tls",
			security:       "tls",
			extraParams:    map[string]string{"self_signed": "true"},
			wantCertSource: "self_signed",
			wantSelfSigned: true,
		},
		{
			name:           "self_signed uppercase TRUE with tls",
			security:       "tls",
			extraParams:    map[string]string{"self_signed": "TRUE"},
			wantCertSource: "self_signed",
			wantSelfSigned: true,
		},
		{
			name:           "self_signed numeric 1 with xtls",
			security:       "xtls",
			extraParams:    map[string]string{"self_signed": "1"},
			wantCertSource: "self_signed",
			wantSelfSigned: true,
		},
		{
			name:           "explicit cert_file and key_file",
			security:       "tls",
			extraParams:    map[string]string{"cert_file": "/etc/ssl/site.crt", "key_file": "/etc/ssl/site.key"},
			wantCertSource: "file",
		},
		{
			name:           "explicit certificateFile and keyFile aliases",
			security:       "tls",
			extraParams:    map[string]string{"certificateFile": "/etc/ssl/alias.crt", "keyFile": "/etc/ssl/alias.key"},
			wantCertSource: "file",
		},
		{
			name:        "explicit certificateFile and keyFile aliases with xtls",
			security:    "xtls",
			extraParams: map[string]string{"certificateFile": "/etc/ssl/alias-xtls.crt", "keyFile": "/etc/ssl/alias-xtls.key"},
		},
		{
			name:           "mixed cert_file and keyFile aliases",
			security:       "tls",
			extraParams:    map[string]string{"cert_file": "/etc/ssl/mix.crt", "keyFile": "/etc/ssl/mix.key"},
			wantCertSource: "file",
		},
		{
			name:           "PEM certificate and key material",
			security:       "tls",
			extraParams:    map[string]string{"certificate": testPEMCert, "key": testPEMKey},
			wantCertSource: "pem",
		},
		{
			name:           "PEM certificate and key with cert_source=PEM",
			security:       "tls",
			extraParams:    map[string]string{"cert_source": "PEM", "certificate": testPEMCert, "key": testPEMKey},
			wantCertSource: "pem",
		},
	}

	for _, tc := range skipCases {
		t.Run(tc.name, func(t *testing.T) {
			cc := &captureContainer{}
			mgr := container.NewContainerMgr(nil, container.BuildOptions{})
			mgr.SetForTest(contracts.ContainerXray, cc)
			spy := &fastAddACMESpyCertMgr{}
			srv := &EndNodeServer{
				containerMgr: mgr,
				certManager:  spy,
			}

			rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "skip-acme-in",
				Port:               10443,
				Domain:             "skip.example.com",
				Security:           tc.security,
				ExtraParams:        tc.extraParams,
			})
			require.NoError(t, err)
			require.Equal(t, int32(0), rsp.Code, "unexpected RPC failure: %s", rsp.Msg)
			assert.Empty(t, spy.obtainCalls, "ObtainNewCert must be skipped")
			assert.Empty(t, spy.getInfoCalls, "GetCertInfo must be skipped")
			require.NotNil(t, cc.lastParams)
			if tc.wantCertSource != "" {
				assert.Equal(t, tc.wantCertSource, cc.lastParams["cert_source"])
			}
			assert.NotEmpty(t, cc.lastParams["cert_file"])
			assert.NotEmpty(t, cc.lastParams["key_file"])
			assert.Equal(t, "skip.example.com", cc.lastParams["domain"])
			if tc.wantSelfSigned != nil {
				assert.Equal(t, tc.wantSelfSigned, cc.lastParams["self_signed"])
				assert.Equal(t, "skip.example.com", cc.lastParams["server_name"])
			}
		})
	}

	t.Run("cert_source=pem without cert files still skips ACME ObtainNewCert", func(t *testing.T) {
		cc := &captureContainer{}
		mgr := container.NewContainerMgr(nil, container.BuildOptions{})
		mgr.SetForTest(contracts.ContainerXray, cc)
		spy := &fastAddACMESpyCertMgr{}
		srv := &EndNodeServer{
			containerMgr: mgr,
			certManager:  spy,
		}

		rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
			InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
			Tag:                "pem-src-only",
			Port:               10444,
			Domain:             "pem-only.example.com",
			Security:           "tls",
			ExtraParams:        map[string]string{"cert_source": "pem"},
		})
		require.NoError(t, err)
		assert.Empty(t, spy.obtainCalls, "ObtainNewCert must be skipped when cert_source=pem")
		assert.Equal(t, int32(1020), rsp.Code)
	})

	callCases := []struct {
		name        string
		security    string
		extraParams map[string]string
	}{
		{
			name:     "bare domain with tls calls ACME",
			security: "tls",
		},
		{
			name:     "bare domain with xtls calls ACME",
			security: "xtls",
		},
		{
			name:        "domain with self_signed=false calls ACME",
			security:    "tls",
			extraParams: map[string]string{"self_signed": "false"},
		},
		{
			name:        "domain with incomplete cert_file only calls ACME",
			security:    "tls",
			extraParams: map[string]string{"cert_file": "/only/cert.pem"},
		},
	}

	for _, tc := range callCases {
		t.Run(tc.name, func(t *testing.T) {
			cc := &captureContainer{}
			mgr := container.NewContainerMgr(nil, container.BuildOptions{})
			mgr.SetForTest(contracts.ContainerXray, cc)
			spy := &fastAddACMESpyCertMgr{
				certFiles: map[string][2]string{
					"acme.example.com": {"/certs/acme.crt", "/certs/acme.key"},
				},
			}
			srv := &EndNodeServer{
				containerMgr: mgr,
				certManager:  spy,
			}

			rsp, err := srv.FastAddInbound(context.Background(), &proto.FastAddInboundReq{
				InboundBuilderType: proto.BuilderType_VLESSSettingBuilderType,
				Tag:                "acme-in",
				Port:               10445,
				Domain:             "acme.example.com",
				Security:           tc.security,
				ExtraParams:        tc.extraParams,
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"acme.example.com"}, spy.getInfoCalls)
			assert.Equal(t, []string{"acme.example.com"}, spy.obtainCalls)
			if tc.extraParams["cert_file"] == "" {
				assert.Equal(t, int32(0), rsp.Code, "unexpected error: %s", rsp.Msg)
			}
		})
	}
}

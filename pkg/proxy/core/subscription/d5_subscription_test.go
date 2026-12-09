package subscription

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/codec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateFakeSSSub_FragmentOutsideBase64(t *testing.T) {
	outer := GenerateFakeSSSub()
	rawURIBytes, err := base64.RawURLEncoding.DecodeString(outer)
	require.NoError(t, err)
	uri := string(rawURIBytes)
	require.True(t, strings.HasPrefix(uri, "ss://"))
	require.True(t, strings.HasSuffix(uri, "#fake"))

	encoded := strings.TrimSuffix(strings.TrimPrefix(uri, "ss://"), "#fake")
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	assert.NotContains(t, string(decoded), "#fake")

	node, err := codec.DecodeShadowsocks(uri)
	require.NoError(t, err)
	assert.Equal(t, "fake", node.NodeName)
	assert.Equal(t, "aes-256-cfb", node.Method)
	assert.GreaterOrEqual(t, node.Port, uint32(1024))
	assert.Less(t, node.Port, uint32(65535))
	assert.NotEmpty(t, node.Host)
	assert.NotEmpty(t, node.Password)
}

func TestSSRF_BlocksZeroNetwork(t *testing.T) {
	for _, addr := range []string{"0.0.0.1:443", "0.0.0.0:80", "0.255.255.254:8080"} {
		if err := classifyBlockedAddr(addr); err == nil {
			t.Errorf("classifyBlockedAddr(%q) = nil, want blocked", addr)
		}
	}
	if err := classifyBlockedAddr("8.8.8.8:443"); err != nil {
		t.Errorf("classifyBlockedAddr(8.8.8.8:443) = %v, want allowed", err)
	}
}

func TestFetchWithContext_CancelsImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := FetchExternalSubWithContext(ctx, srv.URL)
	assert.ErrorIs(t, err, context.Canceled)

	_, err = FetchProxyGroupsFromURLWithContext(ctx, srv.URL)
	assert.ErrorIs(t, err, context.Canceled)

	_, err = FetchRuleProvidersFromURLWithContext(ctx, srv.URL)
	assert.ErrorIs(t, err, context.Canceled)

	_, err = FetchRulesFromURLWithContext(ctx, srv.URL)
	assert.ErrorIs(t, err, context.Canceled)

	_, err = NewRemoteFetcher([]string{srv.URL}).FetchWithContext(ctx)
	assert.Error(t, err)
}

func TestSSNodeToSpec_PluginTLSFlagAndFalseValues(t *testing.T) {
	cases := []struct {
		name    string
		plugin  string
		wantSet bool
		wantVal bool
	}{
		{
			name:    "bare tls flag",
			plugin:  "v2ray-plugin;mode=websocket;tls;host=ws.example.com",
			wantSet: true,
			wantVal: true,
		},
		{
			name:    "tls=1",
			plugin:  "v2ray-plugin;mode=websocket;tls=1",
			wantSet: true,
			wantVal: true,
		},
		{
			name:    "tls=true",
			plugin:  "v2ray-plugin;mode=websocket;tls=true",
			wantSet: true,
			wantVal: true,
		},
		{
			name:    "tls=false stays false",
			plugin:  "v2ray-plugin;mode=websocket;tls=false",
			wantSet: false,
		},
		{
			name:    "tls=0 stays false",
			plugin:  "v2ray-plugin;mode=websocket;tls=0",
			wantSet: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := "ss://" + base64.URLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + "@example.com:8388?plugin=" + strings.ReplaceAll(tc.plugin, ";", "%3B") + "#ss"
			node, err := codec.DecodeShadowsocks(u)
			require.NoError(t, err)
			spec := ssNodeToSpec(node, u)
			v, exists := spec.Extensions["plugin_tls"]
			assert.Equal(t, tc.wantSet, exists)
			if tc.wantSet {
				assert.Equal(t, tc.wantVal, v)
			}
		})
	}
}

func TestHysteria2NodeToSpec_CopiesMportAndPinSHA256(t *testing.T) {
	uri := "hy2://pass@hy.example.com:443?sni=hy.example.com&mport=40000-50000&pinSHA256=sha256:abcdef&alpn=h3#hy"
	specs := URIsToSpecs([]string{uri})
	require.Len(t, specs, 1)
	assert.Equal(t, "40000-50000", specs[0].Extensions["mport"])
	assert.Equal(t, "sha256:abcdef", specs[0].Extensions["pinSHA256"])
	assert.Equal(t, []string{"h3"}, specs[0].Extensions["alpn"])
}

func TestParseRuleParam_TwoThreeFourParts(t *testing.T) {
	r2, err := ParseRuleParam("MATCH,DIRECT")
	require.NoError(t, err)
	assert.Equal(t, RuleConfig{Type: "MATCH", Value: "", Policy: "DIRECT"}, *r2)
	assert.Equal(t, "MATCH,DIRECT", r2.String())

	rEmptyVal, err := ParseRuleParam("MATCH,,Proxy")
	require.NoError(t, err)
	assert.Equal(t, "MATCH,Proxy", rEmptyVal.String())

	r4, err := ParseRuleParam("IP-CIDR,10.0.0.0/8,DIRECT,no-resolve")
	require.NoError(t, err)
	assert.Equal(t, "no-resolve", r4.Option)
	assert.Equal(t, "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve", r4.String())

	for _, bad := range []string{"only,Two", ",DIRECT", "MATCH,", "A,B,C,D,E"} {
		_, err := ParseRuleParam(bad)
		assert.Error(t, err, "input %q should fail", bad)
	}
}

type failingWarnContainer struct {
	container.Container
	kind  contracts.ContainerType
	specs []contracts.SubscriptionSpec
	err   error
}

func (f *failingWarnContainer) Type() contracts.ContainerType { return f.kind }
func (f *failingWarnContainer) GetUserSubscriptions(_ contracts.SubscriptionRequest) ([]contracts.SubscriptionSpec, error) {
	return f.specs, f.err
}

type stubWarnSource struct {
	types []contracts.ContainerType
	items map[contracts.ContainerType]container.Container
}

func (s *stubWarnSource) Types() []contracts.ContainerType { return s.types }
func (s *stubWarnSource) Get(kind contracts.ContainerType) (container.Container, bool) {
	c, ok := s.items[kind]
	return c, ok
}

type stubUserLookup struct{ user *contracts.User }

func (u *stubUserLookup) GetUser(_ string) (*contracts.User, error) { return u.user, nil }

func TestManager_LogsWarnOnFailingContainer(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := log.Default()
	log.SetDefault(log.New(log.WithOutput(&logBuf), log.WithLevel(log.LevelWarn)))
	t.Cleanup(func() { log.SetDefault(prevLogger) })

	src := &stubWarnSource{
		types: []contracts.ContainerType{contracts.ContainerXray, contracts.ContainerHysteria},
		items: map[contracts.ContainerType]container.Container{
			contracts.ContainerXray: &failingWarnContainer{
				kind: contracts.ContainerXray,
				err:  errors.New("xray read broken"),
			},
			contracts.ContainerHysteria: &failingWarnContainer{
				kind: contracts.ContainerHysteria,
				specs: []contracts.SubscriptionSpec{
					{Protocol: contracts.ProtocolHysteria2, Host: "1.2.3.4", Port: 443, Password: "pw"},
				},
			},
		},
	}
	mgr := &Manager{
		containers: src,
		users:      &stubUserLookup{user: &contracts.User{Username: "alice"}},
	}

	specs, err := mgr.GetSubscription(contracts.SubscriptionRequest{
		User: contracts.User{Username: "alice"},
	})
	require.NoError(t, err)
	require.Len(t, specs, 1)

	assert.Contains(t, logBuf.String(), "container failed to get user subscriptions")
}

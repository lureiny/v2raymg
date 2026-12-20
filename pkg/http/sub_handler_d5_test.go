package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/cluster"
	commonrpc "github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/http/auth"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v3"
)

type subTestRPCServer struct {
	proto.UnimplementedEndNodeAccessServer
	rsp *proto.GetSubRsp
}

func (s *subTestRPCServer) GetSub(_ context.Context, _ *proto.GetSubReq) (*proto.GetSubRsp, error) {
	return s.rsp, nil
}

type subTestUserLister struct {
	users map[string]*contracts.User
}

func (l *subTestUserLister) ListUsersWithPasswd() map[string]string {
	out := make(map[string]string, len(l.users))
	for name, u := range l.users {
		out[name] = u.LoginPassword
	}
	return out
}

func (l *subTestUserLister) GetUser(name string) (*contracts.User, error) {
	u, ok := l.users[name]
	if !ok {
		return nil, errors.New("user not found")
	}
	return u, nil
}

func startSubTestNode(t *testing.T, name, nodeID, token string, rpcSrv proto.EndNodeAccessServer) *cluster.Node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer(grpc.ForceServerCodec(commonrpc.NewEncryptMessageCodec(token)))
	proto.RegisterEndNodeAccessServer(gs, rpcSrv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	addr := lis.Addr().(*net.TCPAddr)
	now := time.Now().Unix()
	n := &cluster.Node{
		Node: &proto.Node{
			Name:   name,
			Host:   "127.0.0.1",
			Port:   int32(addr.Port),
			NodeId: nodeID,
		},
		CreateTime: now,
	}
	n.SetOutToken("peer-token")
	n.SetReportHeartBeatTime(now)
	t.Cleanup(n.CloseConn)
	return n
}

func setupSubTestHTTPServer(t *testing.T, clusterToken string, userLister UserLister, cfgOverrides ...func(*HttpServerConfig)) (*HttpServer, *httptest.Server, *cluster.Node, *subTestRPCServer) {
	t.Helper()
	rpcSrv := &subTestRPCServer{}
	node := startSubTestNode(t, "node-a", "id-a", clusterToken, rpcSrv)
	cfg := HttpServerConfig{
		Token:                   "admin-secret",
		Name:                    "node-a",
		JWTSecret:               "sub-handler-jwt-secret-32-chars!!",
		JWTExpireHours:          1,
		EnableSubUserInfoHeader: true,
	}
	for _, fn := range cfgOverrides {
		fn(&cfg)
	}
	s := NewHttpServer()
	s.Init(
		cfg,
		&cluster.LocalNode{Node: proto.Node{Name: "node-a", NodeId: "id-a", Host: "127.0.0.1", Port: 19002}},
		&testClusterNodesList{nodes: []*cluster.Node{node}, token: clusterToken},
		nil,
		userLister,
		false,
	)
	ts := httptest.NewServer(s.RestfulServer)
	t.Cleanup(ts.Close)
	return s, ts, node, rpcSrv
}

func TestFormatSubUserInfo_D5_10_ClashPreservesZeroAndNever(t *testing.T) {
	vars := buildSubUserInfoVarMap(subUserInfoVars{
		Upload:   512,
		Download: 1024,
		Total:    0,
	})
	rendered := renderSubUserInfoFormat("upload=${upload}; download=${download}; total=${total_gb} GB; expire=${expire_string}", vars)
	assert.Equal(t, "upload=512; download=1024; total=0 GB; expire=never", rendered)

	// In Clash mode, genuine 0 GB / never values must NOT be stripped even when dropTotal/dropExpire are true;
	// only sentinel -1 fields drop.
	clashKept := stripClashEmptyFields(rendered, true, true)
	assert.Equal(t, "upload=512; download=1024; total=0 GB; expire=never", clashKept)

	// Sentinel -1 still gets stripped when default Clash numeric keys are used.
	clashDefault := renderSubUserInfoFormat(DefaultSubUserInfoFormat, buildSubUserInfoVarMap(subUserInfoVars{
		Upload:   10,
		Download: 20,
		Total:    0,
	}))
	stripped := stripClashEmptyFields(clashDefault, true, true)
	assert.Equal(t, "upload=10; download=20", stripped)
}

func TestSubHandler_D5_1_LosslessSpecsJsonFallbackAndUseSNI(t *testing.T) {
	// Ensure no external clash template calls hit the internet during test.
	converter.SetClashTemplateURLs(nil)

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {
				Username:      "alice",
				LoginPassword: hashed,
				TrafficLimit:  0,
			},
		},
	}

	_, ts, _, rpcSrv := setupSubTestHTTPServer(t, "sub-d5-cluster-tok", ul)

	hySpec := contracts.SubscriptionSpec{
		URI:        "hy2://hy-pw@hy.example.com:443?sni=tls.example.com#hy-rich",
		Protocol:   contracts.ProtocolHysteria2,
		Host:       "hy.example.com",
		Port:       443,
		Password:   "hy-pw",
		NodeName:   "hy-rich",
		InboundTag: "hy-in",
		Extensions: map[string]any{
			"server_name": "tls.example.com",
			"mport":       "40000-50000",
			"pinSHA256":   "sha256:DEADBEEF",
			"alpn":        []string{"h3"},
			"up":          "50 Mbps",
		},
	}
	vmRealitySpec := contracts.SubscriptionSpec{
		URI:        "vless://uuid-1@real.example.com:443?security=reality&sni=reality-sni.example.com&pbk=pub1#vl-real",
		Protocol:   contracts.ProtocolVLess,
		Host:       "real.example.com",
		Port:       443,
		Password:   "uuid-1",
		NodeName:   "vl-real",
		InboundTag: "vl-in",
		Extensions: map[string]any{
			"security":           "reality",
			"server_name":        "reality-sni.example.com",
			"reality_public_key": "pub1",
			"utls_fingerprint":   "chrome",
		},
	}
	anyTLSSpec := contracts.SubscriptionSpec{
		URI:        "anytls://any-pw@any.example.com:443?sni=any.example.com#any-rich",
		Protocol:   contracts.ProtocolAnyTLS,
		Host:       "any.example.com",
		Port:       443,
		Password:   "any-pw",
		NodeName:   "any-rich",
		InboundTag: "any-in",
		Extensions: map[string]any{
			"server_name":                  "any.example.com",
			"utls_fingerprint":             "firefox",
			"idle_session_timeout_seconds": 60,
		},
	}
	b0, _ := json.Marshal(hySpec)
	b1, _ := json.Marshal(vmRealitySpec)
	b2, _ := json.Marshal(anyTLSSpec)

	rpcSrv.rsp = &proto.GetSubRsp{
		Code:      0,
		Uris:      []string{hySpec.URI, vmRealitySpec.URI, anyTLSSpec.URI},
		SpecsJson: [][]byte{b0, b1, b2},
	}

	// 1. Default Clash response uses lossless SpecsJson (retains SNI + non-URI extensions)
	// and custom sub_userinfo_format preserves 0 GB / never under Clash User-Agent.
	customFmt := "upload=${upload}; download=${download}; total=${total_gb} GB; expire=${expire_string}"
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/sub?target=all&client=clash&user=alice&pwd=secret&sub_userinfo_format="+
		url.QueryEscape(customFmt), nil)
	req.Header.Set("User-Agent", "Clash/1.0")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	body := string(bodyBytes)

	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, body, "ports: 40000-50000")
	assert.Contains(t, body, "fingerprint: DEADBEEF")
	assert.Contains(t, body, "idle-session-timeout: 60")
	assert.Contains(t, body, "client-fingerprint: firefox")
	assert.Contains(t, body, "sni: tls.example.com")
	assert.Equal(t, "upload=0; download=0; total=0 GB; expire=never", resp.Header.Get("Subscription-Userinfo"))

	// 2. ?use_sni=false strips non-Reality SNI while preserving Reality server_name!
	respNoSNI, err := http.Get(ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret&use_sni=false")
	require.NoError(t, err)
	noSNIBytes, err := io.ReadAll(respNoSNI.Body)
	respNoSNI.Body.Close()
	require.NoError(t, err)
	textNoSNI := string(noSNIBytes)
	require.Equal(t, http.StatusOK, respNoSNI.StatusCode)
	assert.NotContains(t, textNoSNI, "sni: tls.example.com")
	assert.NotContains(t, textNoSNI, "sni: any.example.com")
	assert.Contains(t, textNoSNI, "servername: reality-sni.example.com")

	// 3. Legacy GetSubRsp with only Uris (empty SpecsJson) still falls back cleanly.
	rpcSrv.rsp = &proto.GetSubRsp{
		Code: 0,
		Uris: []string{hySpec.URI},
	}
	respFallback, err := http.Get(ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret")
	require.NoError(t, err)
	fbBytes, err := io.ReadAll(respFallback.Body)
	respFallback.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, respFallback.StatusCode)
	assert.Contains(t, string(fbBytes), "hy.example.com")
}

func TestSubHandler_D5_13_CanceledContextPropagatedToExtFetch(t *testing.T) {
	converter.SetClashTemplateURLs(nil)
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	defer restoreSSRF()

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {Username: "alice", LoginPassword: hashed},
		},
	}

	s, _, _, rpcSrv := setupSubTestHTTPServer(t, "sub-cancel-tok", ul)
	rpcSrv.rsp = &proto.GetSubRsp{Code: 0, Uris: []string{"hy2://pw@example.com:443#hy"}}

	extCalled := make(chan struct{}, 1)
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case extCalled <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer extSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sub?target=all&client=clash&user=alice&pwd=secret&ext_sub="+extSrv.URL, nil).WithContext(ctx)
	s.RestfulServer.ServeHTTP(w, req)

	// Handler still succeeds (ext_sub failure falls back to local specs) without hanging on extSrv,
	// proving c.Request.Context() was threaded through to FetchAndMergeExtSubsWithContext.
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, extCalled, "pre-canceled request context should abort before reaching server")
	assert.True(t, strings.Contains(w.Body.String(), "proxies:"))
}

func TestSubHandler_DirectTemplateURL_SuccessAndFailFast(t *testing.T) {
	converter.SetClashTemplateURLs(nil)
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	defer restoreSSRF()

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {Username: "alice", LoginPassword: hashed},
		},
	}

	_, ts, _, rpcSrv := setupSubTestHTTPServer(t, "sub-tmpl-url-tok", ul)
	rpcSrv.rsp = &proto.GetSubRsp{
		Code: 0,
		Uris: []string{
			"trojan://pw@hk.example.com:443#HK-01",
			"trojan://pw@us.example.com:443#US-01",
		},
	}

	tmplYAML := `dns:
  enable: true
proxy-providers:
  remote:
    type: http
proxy-groups:
  - name: Proxy
    type: select
    proxies: [Streaming, Auto, DIRECT]
  - name: Streaming
    type: select
    proxies: [DIRECT]
  - name: Auto
    type: url-test
    include-all: true
    filter: HK|US
    exclude-filter: EXP
    tolerance: 50
  - name: Unrelated
    type: select
    proxies: [DIRECT]
rules:
  - MATCH,Proxy
`
	var tmplStatus = http.StatusOK
	var tmplBody = tmplYAML
	tmplSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(tmplStatus)
		_, _ = w.Write([]byte(tmplBody))
	}))
	defer tmplSrv.Close()

	// 1. Success: direct template_url with custom proxy_group overriding Streaming without inject_into.
	reqURL := ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret" +
		"&template_url=" + url.QueryEscape(tmplSrv.URL+"/my.yaml") +
		"&proxy_group=" + url.QueryEscape("Streaming:select:HK|SG")
	resp, err := http.Get(reqURL)
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bodyBytes))

	var parsed map[string]interface{}
	require.NoError(t, yaml.Unmarshal(bodyBytes, &parsed))
	_, hasDNS := parsed["dns"]
	_, hasProviders := parsed["proxy-providers"]
	assert.False(t, hasDNS, "dns must be stripped")
	assert.False(t, hasProviders, "proxy-providers must be stripped")

	rawProxies, _ := parsed["proxies"].([]interface{})
	require.Len(t, rawProxies, 2)

	byName := make(map[string]map[string]interface{})
	for _, item := range parsed["proxy-groups"].([]interface{}) {
		m := item.(map[string]interface{})
		byName[m["name"].(string)] = m
	}

	// Overriding Streaming without inject_into keeps Proxy refs untouched and does not touch Unrelated.
	assert.Equal(t, []interface{}{"Streaming", "Auto", "DIRECT", "Manual"}, byName["Proxy"]["proxies"])
	assert.Equal(t, []interface{}{"DIRECT", "Manual"}, byName["Unrelated"]["proxies"])

	// Dynamic Auto group is untouched (no Manual appended, mihomo fields preserved).
	_, autoHasProxies := byName["Auto"]["proxies"]
	assert.False(t, autoHasProxies)
	assert.Equal(t, true, byName["Auto"]["include-all"])
	assert.Equal(t, "HK|US", byName["Auto"]["filter"])
	assert.Equal(t, "EXP", byName["Auto"]["exclude-filter"])
	assert.Equal(t, 50, byName["Auto"]["tolerance"])

	// Overridden Streaming emits mihomo native include-all + filter and omits empty url/interval.
	assert.Equal(t, true, byName["Streaming"]["include-all"])
	assert.Equal(t, "HK|SG", byName["Streaming"]["filter"])
	_, hasURL := byName["Streaming"]["url"]
	_, hasInterval := byName["Streaming"]["interval"]
	assert.False(t, hasURL)
	assert.False(t, hasInterval)

	// 2. Fail-fast: HTTP 500 from template_url returns 500 instead of falling back to built-in template.
	tmplStatus = http.StatusInternalServerError
	tmplBody = "boom"
	respFail, err := http.Get(ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret&template_url=" + url.QueryEscape(tmplSrv.URL+"/fail.yaml"))
	require.NoError(t, err)
	failBytes, err := io.ReadAll(respFail.Body)
	respFail.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, respFail.StatusCode)
	assert.Contains(t, string(failBytes), "fetch clash template_url failed")

	// 3. Fail-fast: non-Clash YAML from template_url returns 500.
	tmplStatus = http.StatusOK
	tmplBody = "foo: bar\n"
	respBadYAML, err := http.Get(ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret&template_url=" + url.QueryEscape(tmplSrv.URL+"/notclash.yaml"))
	require.NoError(t, err)
	badBytes, err := io.ReadAll(respBadYAML.Body)
	respBadYAML.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, respBadYAML.StatusCode)
	assert.Contains(t, string(badBytes), "fetch clash template_url failed")
}

func TestSubHandler_TemplateURLCombinedWithRemoteGroupsAndRules(t *testing.T) {
	converter.SetClashTemplateURLs(nil)
	restoreSSRF := subscription.SetSSRFGuardEnabledForTest(false)
	defer restoreSSRF()

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {Username: "alice", LoginPassword: hashed, TrafficLimit: 0},
		},
	}

	_, ts, _, rpcSrv := setupSubTestHTTPServer(t, "sub-tmpl-combo-tok", ul)
	rpcSrv.rsp = &proto.GetSubRsp{
		Code: 0,
		Uris: []string{
			"trojan://pw@hk.example.com:443#HK-01",
			"trojan://pw@us.example.com:443#US-01",
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/template.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`proxy-groups:
  - name: Proxy
    type: select
    proxies: [Streaming, DIRECT]
  - name: Streaming
    type: select
    proxies: [DIRECT]
  - name: Unrelated
    type: select
    proxies: [DIRECT]
rules:
  - MATCH,Proxy
`))
	})
	mux.HandleFunc("/groups.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# comment header\n\nStreaming:select:HK|TW\n\n# trailing comment\n"))
	})
	mux.HandleFunc("/rules.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("DOMAIN-SUFFIX,stream.example,Streaming\nDOMAIN-SUFFIX,direct.example,DIRECT\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reqURL := ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret" +
		"&template_url=" + url.QueryEscape(srv.URL+"/template.yaml") +
		"&proxy_groups_url=" + url.QueryEscape(srv.URL+"/groups.txt") +
		"&rules_url=" + url.QueryEscape(srv.URL+"/rules.txt")
	resp, err := http.Get(reqURL)
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bodyBytes))
	assert.NotEmpty(t, resp.Header.Get("Subscription-Userinfo"), "Subscription-Userinfo header should be emitted")

	var parsed map[string]interface{}
	require.NoError(t, yaml.Unmarshal(bodyBytes, &parsed))

	byName := make(map[string]map[string]interface{})
	for _, item := range parsed["proxy-groups"].([]interface{}) {
		m := item.(map[string]interface{})
		byName[m["name"].(string)] = m
	}

	assert.Equal(t, []interface{}{"Streaming", "DIRECT", "Manual"}, byName["Proxy"]["proxies"])
	assert.Equal(t, []interface{}{"DIRECT", "Manual"}, byName["Unrelated"]["proxies"])
	assert.Equal(t, true, byName["Streaming"]["include-all"])
	assert.Equal(t, "HK|TW", byName["Streaming"]["filter"])

	rules := parsed["rules"].([]interface{})
	require.Equal(t, []interface{}{
		"DOMAIN-SUFFIX,stream.example,Streaming",
		"DOMAIN-SUFFIX,direct.example,DIRECT",
		"MATCH,Proxy",
	}, rules)
}

func TestSubHandler_TemplateURL_SSRFGuardEnabledBlocksLoopback(t *testing.T) {
	converter.SetClashTemplateURLs(nil)

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {Username: "alice", LoginPassword: hashed},
		},
	}

	_, ts, _, rpcSrv := setupSubTestHTTPServer(t, "sub-tmpl-ssrf-tok", ul)
	rpcSrv.rsp = &proto.GetSubRsp{
		Code: 0,
		Uris: []string{"trojan://pw@hk.example.com:443#HK-01"},
	}

	hit := false
	tmplSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_, _ = w.Write([]byte("proxies: []\nrules:\n  - MATCH,DIRECT\n"))
	}))
	defer tmplSrv.Close()

	resp, err := http.Get(ts.URL + "/sub?target=all&client=clash&user=alice&pwd=secret&template_url=" + url.QueryEscape(tmplSrv.URL+"/t.yaml"))
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(bodyBytes), "fetch clash template_url failed")
	assert.Contains(t, string(bodyBytes), "ssrf guard")
	assert.False(t, hit, "SSRF guard must block loopback template fetch before dialing")
}

func TestSubHandler_TemplateURL_IgnoredForNonClashClients(t *testing.T) {
	converter.SetClashTemplateURLs(nil)

	hashed, err := auth.HashLoginPassword("secret")
	require.NoError(t, err)
	ul := &subTestUserLister{
		users: map[string]*contracts.User{
			"alice": {Username: "alice", LoginPassword: hashed},
		},
	}

	_, ts, _, rpcSrv := setupSubTestHTTPServer(t, "sub-tmpl-nonclash-tok", ul)
	rpcSrv.rsp = &proto.GetSubRsp{
		Code: 0,
		Uris: []string{"trojan://pw@hk.example.com:443#HK-01"},
	}

	badTemplate := url.QueryEscape("http://127.0.0.1:1/bad.yaml")

	for _, tc := range []struct {
		name  string
		query string
	}{
		{name: "surge client", query: "&client=surge"},
		{name: "default base64 without clash ua", query: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/sub?target=all&user=alice&pwd=secret"+tc.query+"&template_url="+badTemplate, nil)
			req.Header.Set("User-Agent", "Mozilla/5.0")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			bodyBytes, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode, string(bodyBytes))
			assert.NotEmpty(t, strings.TrimSpace(string(bodyBytes)))
		})
	}
}

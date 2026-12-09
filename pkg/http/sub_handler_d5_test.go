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

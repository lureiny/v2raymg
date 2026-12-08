package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/usermanager"
)

type authHysteriaOtherStubContainer struct {
	container.Container
}

func (c *authHysteriaOtherStubContainer) Type() container.ContainerType {
	return contracts.ContainerSnell
}

type authHysteriaNoMetaStubContainer struct {
	container.Container
}

func (c *authHysteriaNoMetaStubContainer) Type() container.ContainerType {
	return contracts.ContainerHysteria
}

type authHysteriaActiveStubContainer struct {
	container.Container
	hasMeta bool
	meta    contracts.InboundMeta
	inbs    []inbound.Inbound
}

func (c *authHysteriaActiveStubContainer) Type() container.ContainerType {
	return contracts.ContainerHysteria
}

func (c *authHysteriaActiveStubContainer) ListInboundConfigs() []inbound.Inbound {
	return c.inbs
}

func (c *authHysteriaActiveStubContainer) GetInboundMeta(tag string) (contracts.InboundMeta, bool) {
	if !c.hasMeta || tag != "hysteria-default" {
		return contracts.InboundMeta{}, false
	}
	return c.meta, true
}

func postAuthHysteria2(s *HttpServer, auth string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	body, _ := json.Marshal(AuthHysteria2Data{
		Addr: "1.2.3.4:4321",
		Auth: auth,
		TX:   0,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/authHysteria2", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	s.RestfulServer.ServeHTTP(w, req)
	return w
}

func TestAuthHysteria2_FailClosedWhenContainerDisabledOrUnloaded(t *testing.T) {
	ul := newMockUserLister(&contracts.User{
		Username:  "alice",
		AuthToken: "alice-secret-token",
	})

	t.Run("fail-closed when ContainerMgr is non-nil and hysteria is not loaded", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerSnell, &authHysteriaOtherStubContainer{})

		s := newTestHttpServer(ul)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria container unloaded, got %d (%s)", resp.Code, resp.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if okVal, _ := out["ok"].(bool); okVal {
			t.Fatalf("expected ok=false, got %v", out)
		}
	})

	t.Run("fail-closed when ContainerMgr has nil hysteria container", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerHysteria, nil)

		s := newTestHttpServer(ul)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria container is nil, got %d (%s)", resp.Code, resp.Body.String())
		}
	})

	t.Run("fail-closed when hysteria container does not implement InboundMetaProvider", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerHysteria, &authHysteriaNoMetaStubContainer{})

		s := newTestHttpServer(ul)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria container lacks InboundMetaProvider, got %d (%s)", resp.Code, resp.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if okVal, _ := out["ok"].(bool); okVal {
			t.Fatalf("expected ok=false, got %v", out)
		}
	})

	t.Run("fail-closed when hysteria-default inbound is disabled", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerHysteria, &authHysteriaActiveStubContainer{
			hasMeta: false,
		})

		s := newTestHttpServer(ul)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria-default is disabled, got %d (%s)", resp.Code, resp.Body.String())
		}
	})

	t.Run("allows valid user when hysteria container and inbound are enabled", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerHysteria, &authHysteriaActiveStubContainer{
			hasMeta: true,
			meta: contracts.InboundMeta{
				InboundType: contracts.InboundTypeDirect,
			},
		})

		s := newTestHttpServer(ul)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		// Plain auth token
		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for enabled hysteria + valid user, got %d (%s)", resp.Code, resp.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if okVal, _ := out["ok"].(bool); !okVal || out["id"] != "alice" {
			t.Fatalf("unexpected response body: %v", out)
		}

		// Base64-encoded auth token
		b64 := base64.RawStdEncoding.EncodeToString([]byte("alice-secret-token"))
		respB64 := postAuthHysteria2(s, b64)
		if respB64.Code != http.StatusOK {
			t.Fatalf("expected 200 for base64 auth token, got %d (%s)", respB64.Code, respB64.Body.String())
		}

		// Wrong token still rejected
		respWrong := postAuthHysteria2(s, "wrong-token")
		if respWrong.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for wrong token, got %d", respWrong.Code)
		}
	})

	t.Run("legacy fallback when ContainerMgr is nil", func(t *testing.T) {
		s := newTestHttpServer(ul)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "alice-secret-token")
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 in legacy nil ContainerMgr fallback, got %d (%s)", resp.Code, resp.Body.String())
		}
	})

	t.Run("chain relay auth token validation and fail-closed gating", func(t *testing.T) {
		relayChecker := &stubChainRelayAuthChecker{
			validTokens: map[string]string{
				"relay-secret-uuid": "relay-id-42",
			},
		}

		// Active & enabled hysteria container accepts relay token with __relay:<id>
		cmEnabled := container.NewContainerMgr(nil, container.BuildOptions{})
		cmEnabled.SetForTest(contracts.ContainerHysteria, &authHysteriaActiveStubContainer{
			hasMeta: true,
			meta: contracts.InboundMeta{
				InboundType: contracts.InboundTypeDirect,
				Groups:      []string{"vip"}, // relays bypass human group isolation
			},
		})
		s := newTestHttpServer(ul)
		s.SetContainerMgr(cmEnabled)
		s.SetChainRelayAuth(relayChecker)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		resp := postAuthHysteria2(s, "relay-secret-uuid")
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for valid relay token, got %d (%s)", resp.Code, resp.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if okVal, _ := out["ok"].(bool); !okVal || out["id"] != "__relay:relay-id-42" {
			t.Fatalf("unexpected relay auth response: %v", out)
		}

		// Wrong token still rejected (403)
		respWrong := postAuthHysteria2(s, "wrong-relay-token")
		if respWrong.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for wrong relay token, got %d", respWrong.Code)
		}

		// Fail-closed (403) when hysteria container is unloaded even for valid relay token
		cmUnloaded := container.NewContainerMgr(nil, container.BuildOptions{})
		s.SetContainerMgr(cmUnloaded)
		respUnloaded := postAuthHysteria2(s, "relay-secret-uuid")
		if respUnloaded.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria container unloaded, got %d", respUnloaded.Code)
		}

		// Fail-closed (403) when hysteria-default inbound is disabled even for valid relay token
		cmDisabledInb := container.NewContainerMgr(nil, container.BuildOptions{})
		cmDisabledInb.SetForTest(contracts.ContainerHysteria, &authHysteriaActiveStubContainer{hasMeta: false})
		s.SetContainerMgr(cmDisabledInb)
		respDisabled := postAuthHysteria2(s, "relay-secret-uuid")
		if respDisabled.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when hysteria-default disabled, got %d", respDisabled.Code)
		}
	})
}

type stubChainRelayAuthChecker struct {
	validTokens map[string]string
}

func (c *stubChainRelayAuthChecker) ValidateAuthToken(ct contracts.ContainerType, inboundTag, token string) (string, bool) {
	if ct != contracts.ContainerHysteria || inboundTag != "hysteria-default" {
		return "", false
	}
	id, ok := c.validTokens[token]
	return id, ok
}

func TestAuthHysteria2_InboundGroupsOverrideAndNilContainerMgrNodeGroups(t *testing.T) {
	um := usermanager.NewUserManager(nil, "node-a")
	ngs := &memNodeGroupsStub{groups: []string{"default"}}
	um.EnableClusterSync("default", ngs)

	if err := um.AddUser(usermanager.AddUserRequest{Username: "special", Password: "pw1", Group: "hy-special"}); err != nil {
		t.Fatalf("add special: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "defuser", Password: "pw2", Group: "default"}); err != nil {
		t.Fatalf("add defuser: %v", err)
	}
	if err := um.AddUser(usermanager.AddUserRequest{Username: "outsider", Password: "pw3", Group: "other"}); err != nil {
		t.Fatalf("add outsider: %v", err)
	}
	uSpecial, _ := um.GetUser("special")
	uDef, _ := um.GetUser("defuser")
	uOutsider, _ := um.GetUser("outsider")

	t.Run("hysteria-default groups overrides node.groups", func(t *testing.T) {
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		cm.SetForTest(contracts.ContainerHysteria, &authHysteriaActiveStubContainer{
			hasMeta: true,
			meta: contracts.InboundMeta{
				InboundType: contracts.InboundTypeDirect,
				Groups:      []string{"hy-special"},
			},
		})
		s := newTestHttpServer(um)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		// User matched by hysteria-default groups override is allowed even though NOT in node.groups.
		if resp := postAuthHysteria2(s, uSpecial.AuthToken); resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for special user matching override groups, got %d (%s)", resp.Code, resp.Body.String())
		}
		b64 := base64.RawStdEncoding.EncodeToString([]byte(uSpecial.AuthToken))
		if resp := postAuthHysteria2(s, b64); resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for base64 special token, got %d (%s)", resp.Code, resp.Body.String())
		}

		// User in node.groups only (not in hysteria-default groups) is blocked.
		if resp := postAuthHysteria2(s, uDef.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for defuser excluded by inbound groups override, got %d", resp.Code)
		}

		// User in neither node.groups nor hysteria-default groups is blocked.
		if resp := postAuthHysteria2(s, uOutsider.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for outsider, got %d", resp.Code)
		}
	})

	t.Run("cm == nil enforces node.groups via InboundAccessChecker", func(t *testing.T) {
		s := newTestHttpServer(um)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		// defuser is in node.groups=["default"] -> allowed.
		if resp := postAuthHysteria2(s, uDef.AuthToken); resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for defuser in node.groups when cm==nil, got %d (%s)", resp.Code, resp.Body.String())
		}
		// special and outsider are NOT in node.groups -> blocked.
		if resp := postAuthHysteria2(s, uSpecial.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for special not in node.groups when cm==nil, got %d", resp.Code)
		}
		if resp := postAuthHysteria2(s, uOutsider.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for outsider when cm==nil, got %d", resp.Code)
		}

		// Empty node.groups fails closed when cm==nil.
		if err := um.SetNodeGroups(nil); err != nil {
			t.Fatalf("SetNodeGroups(nil): %v", err)
		}
		if resp := postAuthHysteria2(s, uDef.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for defuser when node.groups is empty and cm==nil, got %d", resp.Code)
		}
	})

	t.Run("strict empty node.groups with cm != nil", func(t *testing.T) {
		if err := um.SetNodeGroups(nil); err != nil {
			t.Fatalf("SetNodeGroups(nil): %v", err)
		}
		cm := container.NewContainerMgr(nil, container.BuildOptions{})
		hyStub := &authHysteriaActiveStubContainer{
			hasMeta: true,
			meta: contracts.InboundMeta{
				InboundType: contracts.InboundTypeDirect,
				Groups:      nil,
			},
		}
		cm.SetForTest(contracts.ContainerHysteria, hyStub)

		s := newTestHttpServer(um)
		s.SetContainerMgr(cm)
		s.RegisterHandler(&AuthHysteria2{}, http.MethodPost)

		// groups=[] inherits empty node.groups -> fails closed.
		if resp := postAuthHysteria2(s, uDef.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for groups=[] when node.groups is empty, got %d", resp.Code)
		}
		// Explicit groups=["hy-special"] still overrides empty node.groups.
		hyStub.meta.Groups = []string{"hy-special"}
		if resp := postAuthHysteria2(s, uSpecial.AuthToken); resp.Code != http.StatusOK {
			t.Fatalf("expected 200 for groups override when node.groups is empty, got %d", resp.Code)
		}
		if resp := postAuthHysteria2(s, uDef.AuthToken); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for defuser not matching groups override, got %d", resp.Code)
		}
	})
}

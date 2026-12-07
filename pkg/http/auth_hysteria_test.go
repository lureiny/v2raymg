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

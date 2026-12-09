package certmgmtlego

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/certmgmt/domain"
)

func TestRenewBeforeDuration(t *testing.T) {
	cases := []struct {
		name string
		req  domain.IssueRequest
		want time.Duration
	}{
		{"RenewBefore wins over days", domain.IssueRequest{RenewBefore: 48 * time.Hour, RenewBeforeDays: 30}, 48 * time.Hour},
		{"days fallback when RenewBefore zero", domain.IssueRequest{RenewBeforeDays: 10}, 10 * 24 * time.Hour},
		{"default 30d when neither set", domain.IssueRequest{}, 30 * 24 * time.Hour},
		// Regression: a window larger than the legacy 30-day default must be honored,
		// not silently capped — this is exactly the gate the hours plumbing fixes.
		{"window larger than 30 days honored", domain.IssueRequest{RenewBefore: 60 * 24 * time.Hour}, 60 * 24 * time.Hour},
	}
	for _, tc := range cases {
		if got := renewBeforeDuration(tc.req); got != tc.want {
			t.Errorf("%s: renewBeforeDuration=%s want %s", tc.name, got, tc.want)
		}
	}
}

func TestLegoIssuer_RenewMissingAccountReturnsErrACMEAccountNotRegistered(t *testing.T) {
	basePath := t.TempDir()
	const dom = "missing-acct.example.com"
	rec := &domain.CertificateRecord{
		Domain:     dom,
		NotAfter:   time.Now().Add(24 * time.Hour),
		ObtainedBy: "http01",
	}
	res := &domain.LegoResource{
		Domain:         dom,
		CertificatePEM: []byte("cert"),
		PrivateKeyPEM:  []byte("key"),
	}
	if err := SaveCert(basePath, rec, res); err != nil {
		t.Fatalf("SaveCert: %v", err)
	}

	issuer := NewLegoIssuer(basePath)
	_, err := issuer.Renew(t.Context(), rec, domain.IssueRequest{
		Domains:         []string{dom},
		Email:           "noreg@example.com",
		RenewBeforeDays: 30,
		Challenge:       domain.ChallengeConfig{Type: domain.ChallengeHTTP01},
	})
	if !errors.Is(err, domain.ErrACMEAccountNotRegistered) {
		t.Fatalf("expected ErrACMEAccountNotRegistered, got: %v", err)
	}
}

func newStubACMEServer(t *testing.T, onNewAccount func(baseURL string)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "test-nonce-123")
		switch r.URL.Path {
		case "/dir":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newNonce":   srv.URL + "/nonce",
				"newAccount": srv.URL + "/acct",
				"newOrder":   srv.URL + "/order",
				"revokeCert": srv.URL + "/revoke",
				"keyChange":  srv.URL + "/key-change",
			})
		case "/nonce":
			w.WriteHeader(http.StatusOK)
		case "/acct":
			if onNewAccount != nil {
				onNewAccount(srv.URL)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", srv.URL+"/acct/1")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "valid",
				"contact": []string{"mailto:test@example.com"},
			})
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":   "urn:ietf:params:acme:error:malformed",
				"detail": "stub stop after registration",
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLegoIssuer_IssueRegistersFreshAccountAndPropagatesSaveAccountError(t *testing.T) {
	t.Run("fresh account registers and persists registration", func(t *testing.T) {
		basePath := t.TempDir()
		srv := newStubACMEServer(t, nil)
		caURL := srv.URL + "/dir"
		const email = "fresh@example.com"

		issuer := NewLegoIssuer(basePath)
		_, err := issuer.Issue(context.Background(), domain.IssueRequest{
			Domains:   []string{"fresh.example.com"},
			Email:     email,
			CAURL:     caURL,
			Challenge: domain.ChallengeConfig{Type: domain.ChallengeHTTP01, HTTP: &domain.HTTPChallengeConfig{Mode: "server", ListenAddr: "127.0.0.1:0"}},
		})
		if err == nil {
			t.Fatal("expected error at stub order stage, got nil")
		}
		if errors.Is(err, domain.ErrACMEAccountNotRegistered) {
			t.Fatalf("Issue must register when no account exists yet, got: %v", err)
		}
		acct, loadErr := LoadAccount(basePath, caURL, email)
		if loadErr != nil {
			t.Fatalf("LoadAccount: %v", loadErr)
		}
		if acct == nil || acct.Registration == nil {
			t.Fatalf("expected Issue to register and save ACME account, got %+v", acct)
		}
	})

	t.Run("SaveAccount failure is propagated by Issue", func(t *testing.T) {
		basePath := t.TempDir()
		const email = "fail@example.com"
		srv := newStubACMEServer(t, func(baseURL string) {
			u, _ := url.Parse(baseURL)
			acctDir := filepath.Join(basePath, "accounts", strings.ReplaceAll(u.Host, ":", "_"), email)
			// Block writing account.json by placing a directory at its exact path.
			_ = os.MkdirAll(filepath.Join(acctDir, "account.json"), 0o700)
		})
		caURL := srv.URL + "/dir"

		issuer := NewLegoIssuer(basePath)
		_, err := issuer.Issue(context.Background(), domain.IssueRequest{
			Domains:   []string{"fail.example.com"},
			Email:     email,
			CAURL:     caURL,
			Challenge: domain.ChallengeConfig{Type: domain.ChallengeHTTP01, HTTP: &domain.HTTPChallengeConfig{Mode: "server", ListenAddr: "127.0.0.1:0"}},
		})
		if !errors.Is(err, domain.ErrStorageIO) {
			t.Fatalf("expected ErrStorageIO from SaveAccount failure, got: %v", err)
		}
		if !strings.Contains(err.Error(), "save ACME account") {
			t.Fatalf("expected 'save ACME account' error context, got: %v", err)
		}
	})
}

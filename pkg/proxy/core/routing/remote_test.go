package routing

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
)

func TestRemoteRuleFetcher_SSRFBlocked(t *testing.T) {
	// Ensure SSRF guard is enabled.
	restore := subscription.SetSSRFGuardEnabledForTest(true)
	defer restore()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, "DOMAIN-SUFFIX,example.com")
	}))
	defer srv.Close()

	fetcher := NewRemoteRuleFetcher(t.TempDir())
	if _, err := fetcher.FetchAndCache(context.Background(), "file:///etc/passwd"); err == nil {
		t.Error("expected file:// scheme to be rejected")
	}
	if _, err := fetcher.FetchAndCache(context.Background(), srv.URL); err == nil {
		t.Error("expected loopback HTTP fetch to be rejected by SSRF guard")
	}
}

func TestRemoteRuleFetcher_FetchCacheFallbackAndLimits(t *testing.T) {
	restore := subscription.SetSSRFGuardEnabledForTest(false)
	defer restore()

	var status atomic.Int32
	var body atomic.Value
	status.Store(http.StatusOK)
	body.Store("payload:\n  - DOMAIN-SUFFIX,example.com\n  - IP-CIDR,1.1.1.1/32,no-resolve\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	fetcher := NewRemoteRuleFetcher(cacheDir)

	// 1. Fresh fetch writes cache with 0600 perms.
	set, fromCache, warnErr, err := fetcher.LoadOrFetch(context.Background(), srv.URL)
	if err != nil || fromCache || warnErr != nil {
		t.Fatalf("LoadOrFetch fresh = (fromCache=%v warn=%v err=%v)", fromCache, warnErr, err)
	}
	if set.EntryCount != 2 {
		t.Fatalf("EntryCount = %d, want 2", set.EntryCount)
	}
	cacheFile := fetcher.cachePath(srv.URL)
	info, err := os.Stat(cacheFile)
	if err != nil {
		t.Fatalf("cache file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("cache file perm = %o, want 0600", perm)
	}

	// 2. Non-200 failure falls back to cache and never leaks response body.
	status.Store(http.StatusInternalServerError)
	body.Store("TOP-SECRET-INTERNAL-STACKTRACE")
	if _, err := fetcher.FetchAndCache(context.Background(), srv.URL); err == nil {
		t.Fatal("expected HTTP 500 error")
	} else if strings.Contains(err.Error(), "TOP-SECRET-INTERNAL-STACKTRACE") {
		t.Fatalf("error leaked response body: %v", err)
	}

	cachedSet, fromCache, warnErr, err := fetcher.LoadOrFetch(context.Background(), srv.URL)
	if err != nil || !fromCache || warnErr == nil {
		t.Fatalf("LoadOrFetch fallback = (fromCache=%v warn=%v err=%v)", fromCache, warnErr, err)
	}
	if cachedSet.ContentHash != set.ContentHash {
		t.Errorf("cached hash mismatch: %s vs %s", cachedSet.ContentHash, set.ContentHash)
	}

	// 3. Parse failure never leaks body and no cache yields combined error.
	body.Store("NOT-VALID-HTML-<secret-token-body>")
	status.Store(http.StatusOK)
	noCacheURL := srv.URL + "/uncached"
	_, fromCache, warnErr, err = fetcher.LoadOrFetch(context.Background(), noCacheURL)
	if err == nil || fromCache || warnErr == nil {
		t.Fatalf("expected uncached failure, got fromCache=%v warn=%v err=%v", fromCache, warnErr, err)
	}
	if strings.Contains(err.Error(), "secret-token-body") {
		t.Fatalf("error leaked raw response body: %v", err)
	}

	// 4. Oversized body rejected.
	body.Store(strings.Repeat("a", MaxRemoteRuleBytes+1))
	if _, err := fetcher.FetchAndCache(context.Background(), srv.URL+"/huge"); err == nil {
		t.Fatal("expected oversized response to be rejected")
	}

	// 5. Redirect limit and scheme validation enforced.
	var hops atomic.Int32
	var redirSrv *httptest.Server
	redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			hops.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/badscheme":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		default:
			_, _ = w.Write([]byte("example.com"))
		}
	}))
	defer redirSrv.Close()

	if _, err := fetcher.FetchAndCache(context.Background(), redirSrv.URL+"/loop"); err == nil {
		t.Fatal("expected redirect loop to fail")
	}
	if _, err := fetcher.FetchAndCache(context.Background(), redirSrv.URL+"/badscheme"); err == nil {
		t.Fatal("expected redirect to file:// to fail")
	}

	// 6. Corrupt cache file rejected.
	corruptDir := t.TempDir()
	corruptFetcher := NewRemoteRuleFetcher(corruptDir)
	_ = os.WriteFile(corruptFetcher.cachePath(srv.URL), []byte("{invalid"), 0600)
	if _, err := corruptFetcher.LoadCache(srv.URL); err == nil {
		t.Fatal("expected corrupt cache to fail")
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "unused"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

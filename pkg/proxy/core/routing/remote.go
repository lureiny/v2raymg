package routing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription"
)

const (
	// DefaultRemoteFetchTimeout is the default HTTP timeout for FetchAndCache.
	DefaultRemoteFetchTimeout = 15 * time.Second
	// DefaultLoadOrFetchTimeout bounds the fetch attempt in LoadOrFetch before falling back to cache.
	DefaultLoadOrFetchTimeout = 10 * time.Second
	// MaxRemoteRedirects caps the number of HTTP redirects followed when fetching a remote rule list.
	MaxRemoteRedirects = 5
)

// RemoteRuleFetcher fetches, SSRF-guards, parses, and atomically caches remote rule lists.
type RemoteRuleFetcher struct {
	cacheDir string
	timeout  time.Duration
}

// NewRemoteRuleFetcher constructs a RemoteRuleFetcher writing cache files under cacheDir.
func NewRemoteRuleFetcher(cacheDir string) *RemoteRuleFetcher {
	return &RemoteRuleFetcher{
		cacheDir: strings.TrimSpace(cacheDir),
		timeout:  DefaultRemoteFetchTimeout,
	}
}

func (f *RemoteRuleFetcher) newHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultRemoteFetchTimeout
	}
	client := subscription.SafeHTTPClient(timeout)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= MaxRemoteRedirects {
			return fmt.Errorf("too many redirects (max %d)", MaxRemoteRedirects)
		}
		if err := subscription.ValidateOutboundURL(req.URL.String()); err != nil {
			return fmt.Errorf("redirect URL rejected: %w", err)
		}
		return nil
	}
	return client
}

func (f *RemoteRuleFetcher) cachePath(rawURL string) string {
	if f == nil || f.cacheDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(rawURL))
	return filepath.Join(f.cacheDir, hex.EncodeToString(sum[:])+".json")
}

// FetchAndCache strictly validates rawURL against SSRF, fetches HTTP 200 content
// capped at MaxRemoteRuleBytes, parses it, and atomically writes the local cache.
// Never includes raw remote response bodies in errors.
func (f *RemoteRuleFetcher) FetchAndCache(ctx context.Context, rawURL string) (*ParsedRuleSet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(rawURL)
	if err := subscription.ValidateOutboundURL(trimmed); err != nil {
		return nil, fmt.Errorf("invalid remote rule URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, fmt.Errorf("build remote rule request: %w", err)
	}

	timeout := DefaultRemoteFetchTimeout
	if f != nil && f.timeout > 0 {
		timeout = f.timeout
	}
	resp, err := f.newHTTPClient(timeout).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch remote rule list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("remote rule list returned unexpected HTTP status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxRemoteRuleBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read remote rule list body: %w", err)
	}
	if len(body) > MaxRemoteRuleBytes {
		return nil, fmt.Errorf("remote rule list exceeds maximum size of %d bytes", MaxRemoteRuleBytes)
	}

	parsed, err := ParseRuleList(body)
	if err != nil {
		return nil, fmt.Errorf("parse remote rule list: %w", err)
	}

	if path := f.cachePath(trimmed); path != "" {
		if err := writeCacheAtomic(path, parsed); err != nil {
			return nil, fmt.Errorf("cache remote rule list: %w", err)
		}
	}
	return parsed, nil
}

// LoadOrFetch attempts FetchAndCache with a 10s child timeout and falls back
// to LoadCache on failure.
func (f *RemoteRuleFetcher) LoadOrFetch(ctx context.Context, rawURL string) (set *ParsedRuleSet, fromCache bool, warnErr error, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, DefaultLoadOrFetchTimeout)
	defer cancel()

	set, fetchErr := f.FetchAndCache(fetchCtx, rawURL)
	if fetchErr == nil {
		return set, false, nil, nil
	}

	cached, cacheErr := f.LoadCache(rawURL)
	if cacheErr == nil {
		return cached, true, fetchErr, nil
	}

	return nil, false, fetchErr, fmt.Errorf("remote rule unavailable: fetch failed (%w) and no usable local cache (%v)", fetchErr, cacheErr)
}

// LoadCache loads a previously cached ParsedRuleSet for rawURL.
func (f *RemoteRuleFetcher) LoadCache(rawURL string) (*ParsedRuleSet, error) {
	trimmed := strings.TrimSpace(rawURL)
	path := f.cachePath(trimmed)
	if path == "" {
		return nil, fmt.Errorf("remote rule cache directory is not configured")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read remote rule cache: %w", err)
	}

	var parsed ParsedRuleSet
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode remote rule cache: %w", err)
	}

	count := len(parsed.Domain) + len(parsed.DomainSuffix) + len(parsed.DomainKeyword) + len(parsed.IPCIDR)
	if count == 0 {
		return nil, fmt.Errorf("remote rule cache is empty")
	}
	if count > MaxRemoteRuleEntries {
		return nil, fmt.Errorf("remote rule cache exceeds maximum entry count of %d", MaxRemoteRuleEntries)
	}
	parsed.EntryCount = count
	if parsed.ContentHash == "" {
		parsed.ContentHash = computeRuleSetHash(&parsed)
	}
	return &parsed, nil
}

func writeCacheAtomic(dstPath string, parsed *ParsedRuleSet) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(parsed)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".rule-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

package forward

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// TokenBucketLimiter implements rate limiting using a token bucket algorithm.
// It implements the Limiter interface.
//
// Tokens represent bytes. The bucket refills at `rate` bytes per second
// with a maximum burst capacity of `burst` bytes.
// A zero or negative rate means unlimited (passthrough).
type TokenBucketLimiter struct {
	unlimited atomic.Bool // fast lock-free check for passthrough

	rate     float64 // tokens (bytes) per second
	burst    float64 // max bucket size
	maxChunk float64 // max bytes per single waitForTokens call (for smoothing)

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// NewTokenBucketLimiter creates a limiter with the given rate (bytes/sec) and burst size.
// If rate <= 0, the limiter is a passthrough (unlimited).
// Burst is calculated as max(rate/4, 64*1024) for tighter limiting.
// maxChunk is calculated as max(rate/10, 16*1024) to smooth throughput.
func NewTokenBucketLimiter(bytesPerSec int64, burst int64) *TokenBucketLimiter {
	r := float64(bytesPerSec)

	// Tighter burst: max(rate/4, 64KB)
	b := r / 4
	if b < 64*1024 {
		b = 64 * 1024
	}

	// maxChunk for smoothing: max(rate/10, 16KB)
	mc := r / 10
	if mc < 16*1024 {
		mc = 16 * 1024
	}

	l := &TokenBucketLimiter{
		rate:     r,
		burst:    b,
		maxChunk: mc,
		tokens:   b, // start full but limited burst
		last:     time.Now(),
	}
	l.unlimited.Store(bytesPerSec <= 0)
	return l
}

// IsUnlimited returns true if the limiter is a passthrough.
// Uses atomic load for lock-free concurrent access.
func (l *TokenBucketLimiter) IsUnlimited() bool {
	return l.unlimited.Load()
}

// SetRate atomically updates the rate (bytes/sec) of this limiter.
// If rate <= 0, the limiter becomes unlimited.
// Burst is recalculated as max(rate/4, 64KB).
// maxChunk is recalculated as max(rate/10, 16KB).
// When switching from unlimited to limited, tokens are limited to avoid burst rush.
func (l *TokenBucketLimiter) SetRate(rate int64) {
	if rate <= 0 {
		l.unlimited.Store(true) // set unlimited BEFORE zeroing rate to avoid divide-by-zero window
		l.mu.Lock()
		l.rate = 0
		l.burst = 0
		l.maxChunk = 0
		l.tokens = 0
		l.mu.Unlock()
		return
	}

	r := float64(rate)

	l.mu.Lock()
	now := time.Now()
	wasUnlimited := l.rate <= 0
	if !wasUnlimited && l.rate > 0 {
		elapsed := now.Sub(l.last).Seconds()
		l.tokens += elapsed * l.rate
	}
	l.last = now
	l.rate = r

	// Tighter burst: max(rate/4, 64KB)
	l.burst = r / 4
	if l.burst < 64*1024 {
		l.burst = 64 * 1024
	}

	// maxChunk for smoothing: max(rate/10, 16KB)
	l.maxChunk = r / 10
	if l.maxChunk < 16*1024 {
		l.maxChunk = 16 * 1024
	}

	// When switching from unlimited to limited, limit tokens to avoid burst rush
	// Tokens are clamped to [0, burst/2] instead of full burst.
	if wasUnlimited {
		if l.tokens < 0 {
			l.tokens = 0
		}
		if l.tokens > l.burst/2 {
			l.tokens = l.burst / 2
		}
	} else {
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		if l.tokens < -l.burst {
			l.tokens = -l.burst
		}
	}
	l.mu.Unlock()
	l.unlimited.Store(false) // set limited AFTER rate is ready to avoid stale-false with rate=0
}

// GetRate returns the current rate setting (bytes/sec).
// Returns 0 if unlimited.
func (l *TokenBucketLimiter) GetRate() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rate <= 0 {
		return 0
	}
	return int64(l.rate)
}

// LimitReader returns a rate-limited reader. It ALWAYS wraps, even when the
// limiter is currently unlimited: this is a stable-reference bucket whose rate
// can flip unlimited→limited later via in-place SetRate, and the wrapper
// re-checks IsUnlimited() on every Read (inside waitForTokens, before any lock),
// so a connection established while unlimited starts honoring a rate set
// afterwards. The unlimited-path cost is a single atomic.Bool load per Read.
func (l *TokenBucketLimiter) LimitReader(r io.Reader) io.Reader {
	return &limitedReader{r: r, limiter: l}
}

// LimitWriter returns a rate-limited writer. Always wraps, for the same reason
// as LimitReader.
func (l *TokenBucketLimiter) LimitWriter(w io.Writer) io.Writer {
	return &limitedWriter{w: w, limiter: l}
}

// refundTokens returns tokens that were deducted by waitForTokens but not
// actually consumed by a short read/write. No-op when unlimited. Capped at burst
// so a refund never inflates the bucket beyond capacity.
func (l *TokenBucketLimiter) refundTokens(k int) {
	if k <= 0 || l.IsUnlimited() {
		return
	}
	l.mu.Lock()
	if l.rate > 0 {
		l.tokens += float64(k)
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
	}
	l.mu.Unlock()
}

// waitForTokens blocks until tokens are available, consuming them using
// reservation/debt accounting (FIFO queueing without 1-byte micro-fragments).
// May return fewer tokens than n when limited by available tokens/maxChunk,
// while keeping grants >= minGrant (at least 256 B for rates >= 2 KiB/s, up to
// n/burst/maxChunk) so framed protocols such as SS2022 are not split mid-header.
func (l *TokenBucketLimiter) waitForTokens(n int) int {
	if n <= 0 {
		return 0
	}
	if l.IsUnlimited() {
		return n
	}

	l.mu.Lock()

	// Re-check under lock: rate may have been set to 0 between the atomic
	// check above and acquiring the mutex (stale-false window).
	if l.rate <= 0 {
		l.mu.Unlock()
		return n
	}

	// Refill tokens based on elapsed time
	now := time.Now()
	elapsed := now.Sub(l.last).Seconds()
	l.last = now
	l.tokens += elapsed * l.rate
	if l.tokens > l.burst {
		l.tokens = l.burst
	}

	// Minimum pacing quantum (~20ms) so concurrent flows sharing a saturated
	// bucket never degrade into tiny 1-64 B fragments that break AEAD headers
	// (e.g. Xray SS2022 rejects handshakes split below ~128 B).
	minGrant := int(l.rate / 50)
	if l.rate >= 2048 {
		if minGrant < 256 {
			minGrant = 256
		}
		if minGrant > 4096 {
			minGrant = 4096
		}
	} else {
		if minGrant < 1 {
			minGrant = 1
		}
		if minGrant > 256 {
			minGrant = 256
		}
	}
	if l.maxChunk > 0 && minGrant > int(l.maxChunk) {
		minGrant = int(l.maxChunk)
	}
	if l.burst >= 1 && minGrant > int(l.burst) {
		minGrant = int(l.burst)
	}
	if minGrant > n {
		minGrant = n
	}
	if minGrant < 1 {
		minGrant = 1
	}

	if int(l.tokens) >= minGrant {
		allowed := int(l.tokens)
		if l.maxChunk > 0 && allowed > int(l.maxChunk) {
			allowed = int(l.maxChunk)
		}
		if allowed > n {
			allowed = n
		}
		l.tokens -= float64(allowed)
		l.mu.Unlock()
		return allowed
	}

	// Reserve minGrant in advance (allowing tokens to go negative as debt) so
	// concurrent callers queue in FIFO order and sleep once for their quantum.
	deficit := float64(minGrant) - l.tokens
	wait := time.Duration(deficit / l.rate * float64(time.Second))
	l.tokens -= float64(minGrant)
	l.mu.Unlock()

	if wait > 0 {
		time.Sleep(wait)
	}
	return minGrant
}

// limitedReader wraps an io.Reader with rate limiting.
type limitedReader struct {
	r       io.Reader
	limiter *TokenBucketLimiter
}

func (lr *limitedReader) Read(p []byte) (int, error) {
	// Limit the read size to what the token bucket allows
	allowed := lr.limiter.waitForTokens(len(p))
	n, err := lr.r.Read(p[:allowed])
	if n < allowed {
		// Short read: refund the tokens we deducted but did not spend, so small
		// packets don't burn budget at buffer granularity on a shared bucket.
		lr.limiter.refundTokens(allowed - n)
	}
	return n, err
}

// limitedWriter wraps an io.Writer with rate limiting.
type limitedWriter struct {
	w       io.Writer
	limiter *TokenBucketLimiter
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	totalWritten := 0
	for totalWritten < len(p) {
		remaining := p[totalWritten:]
		allowed := lw.limiter.waitForTokens(len(remaining))
		n, err := lw.w.Write(remaining[:allowed])
		if n < allowed {
			lw.limiter.refundTokens(allowed - n)
		}
		totalWritten += n
		if err != nil {
			return totalWritten, err
		}
	}
	return totalWritten, nil
}

// WaitN blocks until n tokens are available, consuming them from the same
// underlying bucket used by LimitReader/LimitWriter.
// Returns nil immediately when unlimited. Returns ctx.Err() if ctx fires.
// Unlike waitForTokens, this method always acquires the full n tokens
// (blocking as long as needed), so callers MUST pass a bounded context
// when they cannot afford to wait (e.g. UDP packet pacing uses ~10ms).
func (l *TokenBucketLimiter) WaitN(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	if l.IsUnlimited() {
		return nil
	}
	remaining := n
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			l.refundTokens(n - remaining)
			return err
		}
		got, wait := l.reserveTokens(remaining)
		if got > 0 {
			remaining -= got
			if remaining == 0 {
				return nil
			}
		}
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			l.refundTokens(n - remaining)
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// reserveTokens atomically refills based on elapsed time, takes up to n tokens
// (up to maxChunk), and returns (consumed, waitHint). When consumed == 0, the
// caller should wait for waitHint before retrying.
func (l *TokenBucketLimiter) reserveTokens(n int) (int, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.rate <= 0 {
		// Became unlimited between outer check and lock acquisition.
		return n, 0
	}

	now := time.Now()
	elapsed := now.Sub(l.last).Seconds()
	l.last = now
	l.tokens += elapsed * l.rate
	if l.tokens > l.burst {
		l.tokens = l.burst
	}

	allowed := int(l.tokens)
	if allowed <= 0 {
		deficit := 1.0 - l.tokens
		wait := time.Duration(deficit / l.rate * float64(time.Second))
		if wait <= 0 {
			wait = time.Millisecond
		}
		return 0, wait
	}

	if l.maxChunk > 0 && allowed > int(l.maxChunk) {
		allowed = int(l.maxChunk)
	}
	if allowed > n {
		allowed = n
	}
	l.tokens -= float64(allowed)
	return allowed, 0
}

// NoopLimiter is a limiter that does nothing (passthrough).
// It is used as a sentinel value to indicate no rate limiting.
type NoopLimiter struct{}

func (NoopLimiter) LimitReader(r io.Reader) io.Reader    { return r }
func (NoopLimiter) LimitWriter(w io.Writer) io.Writer    { return w }
func (NoopLimiter) WaitN(_ context.Context, _ int) error { return nil }

// CompositeLimiter enforces multiple TokenBucketLimiters together (e.g.
// [user, inbound, node], ordered narrowest to widest) while avoiding phantom
// quota drain on wider buckets when a narrower bucket clamps, a read/write is
// short, or a UDP WaitN fails/times out.
type CompositeLimiter struct {
	limiters []*TokenBucketLimiter
}

// NewCompositeLimiter creates a CompositeLimiter from the given limiters,
// filtering out nil entries. Callers should order limiters narrowest to widest
// (e.g. user, inbound, node) so tighter scopes fail fast without touching wider
// buckets.
func NewCompositeLimiter(limiters ...*TokenBucketLimiter) *CompositeLimiter {
	filtered := make([]*TokenBucketLimiter, 0, len(limiters))
	for _, l := range limiters {
		if l != nil {
			filtered = append(filtered, l)
		}
	}
	return &CompositeLimiter{limiters: filtered}
}

// allUnlimited returns true when every member limiter is currently unlimited.
// Uses atomic bool loads only, bypassing all mutexes on the fast path.
func (c *CompositeLimiter) allUnlimited() bool {
	if c == nil {
		return true
	}
	for _, lim := range c.limiters {
		if !lim.IsUnlimited() {
			return false
		}
	}
	return true
}

// acquire requests up to n tokens across all limiters (narrowest to widest).
// Whenever a later limiter grants fewer tokens than earlier ones, the surplus
// is immediately refunded to all earlier limiters so every bucket is charged
// the same final allowed count.
func (c *CompositeLimiter) acquire(n int) int {
	allowed := n
	for i, lim := range c.limiters {
		got := lim.waitForTokens(allowed)
		if got < allowed {
			diff := allowed - got
			for j := 0; j < i; j++ {
				c.limiters[j].refundTokens(diff)
			}
			allowed = got
		}
	}
	return allowed
}

// refundAll returns k unused tokens to every limiter in the composite.
func (c *CompositeLimiter) refundAll(k int) {
	if k <= 0 {
		return
	}
	for _, lim := range c.limiters {
		lim.refundTokens(k)
	}
}

// LimitReader returns a reader limited by all member limiters.
// Always wraps so subsequent in-place SetRate updates apply immediately to
// already-open streams.
func (c *CompositeLimiter) LimitReader(r io.Reader) io.Reader {
	return &compositeLimitedReader{r: r, limiter: c}
}

// LimitWriter returns a writer limited by all member limiters.
// Always wraps for the same reason as LimitReader.
func (c *CompositeLimiter) LimitWriter(w io.Writer) io.Writer {
	return &compositeLimitedWriter{w: w, limiter: c}
}

type compositeLimitedReader struct {
	r       io.Reader
	limiter *CompositeLimiter
}

func (lr *compositeLimitedReader) Read(p []byte) (int, error) {
	if len(p) == 0 || lr.limiter.allUnlimited() {
		return lr.r.Read(p)
	}
	allowed := lr.limiter.acquire(len(p))
	n, err := lr.r.Read(p[:allowed])
	if n < allowed {
		lr.limiter.refundAll(allowed - n)
	}
	return n, err
}

type compositeLimitedWriter struct {
	w       io.Writer
	limiter *CompositeLimiter
}

func (lw *compositeLimitedWriter) Write(p []byte) (int, error) {
	if len(p) == 0 || lw.limiter.allUnlimited() {
		return lw.w.Write(p)
	}
	totalWritten := 0
	for totalWritten < len(p) {
		remaining := p[totalWritten:]
		allowed := lw.limiter.acquire(len(remaining))
		n, err := lw.w.Write(remaining[:allowed])
		if n < allowed {
			lw.limiter.refundAll(allowed - n)
		}
		totalWritten += n
		if err != nil {
			return totalWritten, err
		}
	}
	return totalWritten, nil
}

// WaitN acquires n tokens from all member limiters (narrowest to widest).
// If any limiter fails or times out, all previously acquired tokens from
// earlier limiters are refunded so dropped UDP packets never drain wider
// buckets.
func (c *CompositeLimiter) WaitN(ctx context.Context, n int) error {
	if n <= 0 || c.allUnlimited() {
		return nil
	}
	for i, lim := range c.limiters {
		if err := lim.WaitN(ctx, n); err != nil {
			for j := 0; j < i; j++ {
				c.limiters[j].refundTokens(n)
			}
			return err
		}
	}
	return nil
}

// Verify interface compliance at compile time.
var _ Limiter = (*TokenBucketLimiter)(nil)
var _ Limiter = (*CompositeLimiter)(nil)
var _ Limiter = NoopLimiter{}

// --- User-level bandwidth limiting ---

// userBandwidthLimiter manages per-user token buckets for upload and download.
// All rules belonging to the same user share these buckets, achieving
// aggregate bandwidth limits across all user's inbounds.
// IMPORTANT: Limiter references are always stable - we never return nil or create
// new limiter objects. This ensures relays created before bandwidth is set
// will still see the updated rates.
type userBandwidthLimiter struct {
	uploadLimiter   *TokenBucketLimiter // always non-nil for stable reference
	downloadLimiter *TokenBucketLimiter // always non-nil for stable reference
	uploadRate      atomic.Int64        // bytes/sec, 0 = unlimited
	downloadRate    atomic.Int64        // bytes/sec, 0 = unlimited
	uploadSet       atomic.Bool         // true if upload limit was explicitly set
	downloadSet     atomic.Bool         // true if download limit was explicitly set
}

// newUserBandwidthLimiter creates a new user bandwidth limiter.
// Values <= 0 mean unlimited. setXxx flags indicate if the limit was explicitly set.
// Always creates TokenBucketLimiter objects (even for rate=0) to ensure stable references.
func newUserBandwidthLimiter(uploadBPS, downloadBPS int64, uploadSet, downloadSet bool) *userBandwidthLimiter {
	l := &userBandwidthLimiter{}
	l.uploadRate.Store(uploadBPS)
	l.downloadRate.Store(downloadBPS)
	l.uploadSet.Store(uploadSet)
	l.downloadSet.Store(downloadSet)
	l.initLimiters()
	return l
}

// initLimiters creates token bucket limiters based on current rate settings.
// Always creates non-nil TokenBucketLimiter objects to ensure stable references.
// When rate=0, the limiter is unlimited (passthrough).
func (l *userBandwidthLimiter) initLimiters() {
	uploadRate := l.uploadRate.Load()
	downloadRate := l.downloadRate.Load()

	// Always create TokenBucketLimiter, even for rate=0 (unlimited)
	// This ensures stable references for relays
	l.uploadLimiter = NewTokenBucketLimiter(uploadRate, uploadRate)
	l.downloadLimiter = NewTokenBucketLimiter(downloadRate, downloadRate)
}

// UploadLimiter returns the upload limiter.
// Always returns a stable TokenBucketLimiter reference (never nil).
func (l *userBandwidthLimiter) UploadLimiter() Limiter {
	return l.uploadLimiter
}

// DownloadLimiter returns the download limiter.
// Always returns a stable TokenBucketLimiter reference (never nil).
func (l *userBandwidthLimiter) DownloadLimiter() Limiter {
	return l.downloadLimiter
}

// UpdateRates atomically updates the bandwidth rates and set flags.
// Values <= 0 mean unlimited. setXxx indicates if the limit was explicitly set.
// This method updates existing limiter objects in-place to ensure relays
// holding references to these limiters see the updated rates immediately.
// IMPORTANT: Never creates new limiter objects - always updates in-place.
func (l *userBandwidthLimiter) UpdateRates(uploadBPS, downloadBPS int64, uploadSet, downloadSet bool) {
	l.uploadRate.Store(uploadBPS)
	l.downloadRate.Store(downloadBPS)
	l.uploadSet.Store(uploadSet)
	l.downloadSet.Store(downloadSet)

	// Update limiter in-place (never replace reference)
	// TokenBucketLimiter.SetRate(0) makes it unlimited
	l.uploadLimiter.SetRate(uploadBPS)
	l.downloadLimiter.SetRate(downloadBPS)
}

// UploadRate returns the current upload rate setting.
func (l *userBandwidthLimiter) UploadRate() int64 {
	return l.uploadRate.Load()
}

// DownloadRate returns the current download rate setting.
func (l *userBandwidthLimiter) DownloadRate() int64 {
	return l.downloadRate.Load()
}

// IsUploadSet returns true if upload limit was explicitly set.
func (l *userBandwidthLimiter) IsUploadSet() bool {
	return l.uploadSet.Load()
}

// IsDownloadSet returns true if download limit was explicitly set.
func (l *userBandwidthLimiter) IsDownloadSet() bool {
	return l.downloadSet.Load()
}

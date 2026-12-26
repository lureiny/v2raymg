package forward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
)

const (
	defaultDialTimeout = 5 * time.Second
	defaultBufferSize  = 32 * 1024 // 32 KB copy buffer

	// DefaultTCPHalfCloseTimeout is the per-connection idle grace period after
	// one direction finishes cleanly (EOF). It applies independently of
	// max_clients and independent of other connections sharing the same IP.
	DefaultTCPHalfCloseTimeout = 30 * time.Second
	// DefaultTCPWriteTimeout bounds how long a single Write call may stay
	// stalled without making forward progress (e.g. peer stopped reading/ACKing).
	DefaultTCPWriteTimeout = 30 * time.Second
	// DefaultTCPUserTimeout sets Linux TCP_USER_TIMEOUT so sockets with
	// unacknowledged data or zero-window stalls fail promptly instead of
	// hanging for ~15 minutes (tcp_retries2=15).
	DefaultTCPUserTimeout = 30 * time.Second
)

// keepAliveConfigForUserTimeout derives TCP keepalive parameters coordinated
// with TCP_USER_TIMEOUT so Linux tcp_keepalive_timer does not tear down healthy
// idle connections after a single lost keepalive probe.
//
// For userTimeout >= 6s, Idle + Interval*Count == userTimeout (rounded down to
// whole seconds, Count=3), e.g. 30s -> Idle=15s, Interval=5s, Count=3.
func keepAliveConfigForUserTimeout(userTimeout time.Duration) net.KeepAliveConfig {
	if userTimeout <= 0 {
		userTimeout = DefaultTCPUserTimeout
	}
	if userTimeout < 6*time.Second {
		return net.KeepAliveConfig{
			Enable:   true,
			Idle:     time.Second,
			Interval: time.Second,
			Count:    2,
		}
	}
	totalSec := userTimeout.Truncate(time.Second)
	const count = 3
	interval := ((totalSec - totalSec/2) / time.Duration(count)).Truncate(time.Second)
	if interval < time.Second {
		interval = time.Second
	}
	idle := totalSec - interval*time.Duration(count)
	if idle < time.Second {
		idle = time.Second
	}
	return net.KeepAliveConfig{
		Enable:   true,
		Idle:     idle,
		Interval: interval,
		Count:    count,
	}
}

func configureTCPConn(conn net.Conn, userTimeout time.Duration) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	if userTimeout <= 0 {
		userTimeout = DefaultTCPUserTimeout
	}
	if err := tc.SetKeepAliveConfig(keepAliveConfigForUserTimeout(userTimeout)); err != nil {
		log.Debug("[TCPRelay] failed to configure TCP keepalive", "err", err)
	}
	if err := setTCPUserTimeout(tc, userTimeout); err != nil {
		log.Debug("[TCPRelay] failed to configure TCP_USER_TIMEOUT", "err", err)
	}
}

func abortTCPConn(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}

func isTimeoutOrStallErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

type copyResult struct {
	err error
}

// TCPRelay listens on a local TCP port and forwards connections to a target address.
// It supports traffic counting, rate limiting, connection limits, and
// per-connection half-close / stalled-write reclamation.
//
// Data path:
// - client -> relay(upload) -> target
// - target -> relay(download) -> client
//
// Shutdown model:
//   - Stop() cancels context, closes listener, and waits for all active connection goroutines.
//   - Each connection half-close signals the peer direction to drain with an independent
//     per-connection progress timer, regardless of max_clients.
//   - Timed-out or stalled connections are aborted with SO_LINGER(0) so queued
//     kernel buffers are released immediately instead of lingering as orphans.
type TCPRelay struct {
	listenAddr string
	targetAddr string
	family     string // address-family network suffix: "" | "4" | "6"

	counter     *TrafficCounter
	limiterUp   Limiter // upload (client → target), nil = unlimited
	limiterDown Limiter // download (target → client), nil = unlimited

	maxConns    int   // 0 = unlimited
	activeConns int64 // atomic

	clientLimiter ClientLimiter // remote IP based client limiter

	halfCloseTimeout time.Duration
	writeTimeout     time.Duration
	tcpUserTimeout   time.Duration

	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup // tracks active connections
}

// TCPRelayConfig configures a TCPRelay.
type TCPRelayConfig struct {
	ListenAddr       string
	Family           string // address-family network suffix: "" (tcp) | "4" (tcp4) | "6" (tcp6)
	TargetAddr       string
	Counter          *TrafficCounter
	LimiterUp        Limiter       // nil = no limit
	LimiterDown      Limiter       // nil = no limit
	MaxConns         int           // 0 = unlimited
	ClientLimiter    ClientLimiter // nil = no client-level limit
	HalfCloseTimeout time.Duration // <= 0 uses DefaultTCPHalfCloseTimeout
	WriteTimeout     time.Duration // <= 0 uses DefaultTCPWriteTimeout
	TCPUserTimeout   time.Duration // <= 0 uses DefaultTCPUserTimeout
}

// NewTCPRelay creates a new TCPRelay but does not start listening.
func NewTCPRelay(cfg TCPRelayConfig) *TCPRelay {
	halfCloseTimeout := cfg.HalfCloseTimeout
	if halfCloseTimeout <= 0 {
		halfCloseTimeout = DefaultTCPHalfCloseTimeout
	}
	writeTimeout := cfg.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = DefaultTCPWriteTimeout
	}
	tcpUserTimeout := cfg.TCPUserTimeout
	if tcpUserTimeout <= 0 {
		tcpUserTimeout = DefaultTCPUserTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &TCPRelay{
		listenAddr:       cfg.ListenAddr,
		family:           cfg.Family,
		targetAddr:       cfg.TargetAddr,
		counter:          cfg.Counter,
		limiterUp:        cfg.LimiterUp,
		limiterDown:      cfg.LimiterDown,
		maxConns:         cfg.MaxConns,
		clientLimiter:    cfg.ClientLimiter,
		halfCloseTimeout: halfCloseTimeout,
		writeTimeout:     writeTimeout,
		tcpUserTimeout:   tcpUserTimeout,
		ctx:              ctx,
		cancel:           cancel,
	}
}

func (r *TCPRelay) effectiveHalfCloseTimeout() time.Duration {
	timeout := r.halfCloseTimeout
	if timeout <= 0 {
		timeout = DefaultTCPHalfCloseTimeout
	}
	if r.clientLimitEnabled() {
		if p, ok := r.clientLimiter.(interface{ DrainTimeout() time.Duration }); ok {
			if d := p.DrainTimeout(); d > 0 && d < timeout {
				timeout = d
			}
		}
	}
	return timeout
}

// isTemporaryAcceptErr reports whether an Accept error is transient and should
// be retried after a backoff (fd exhaustion, aborted connections) rather than
// treated as fatal.
func isTemporaryAcceptErr(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Temporary() { //nolint:staticcheck // Temporary() still flags EMFILE/ECONNABORTED
		return true
	}
	return errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ECONNABORTED)
}

// listenDualStack listens best-effort on both address families. For a wildcard
// host (":port") Go creates a single IPV6_V6ONLY=0 socket that accepts both v4
// and v6. If that bind fails (e.g. IPv6 disabled), it falls back to the IPv4
// wildcard so the relay still starts — the best-effort dual-stack semantics
// PROJECT_GUIDE requires. A non-wildcard host is bound as-is.
func listenDualStack(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	if host, port, e := net.SplitHostPort(addr); e == nil && (host == "" || host == "::") {
		if ln2, e2 := net.Listen("tcp", net.JoinHostPort("0.0.0.0", port)); e2 == nil {
			log.Warnf("[TCPRelay] dual-stack bind %q failed (%v); fell back to IPv4-only", addr, err)
			return ln2, nil
		}
	}
	return nil, err // both families failed → real error
}

// Start begins listening and accepting connections.
func (r *TCPRelay) Start() error {
	ln, err := listenTCP(r.listenAddr, r.family)
	if err != nil {
		return fmt.Errorf("relay listen %s: %w", r.listenAddr, err)
	}
	r.listener = ln

	r.wg.Add(1)
	go r.acceptLoop()

	return nil
}

// Stop stops accepting new connections and waits for existing ones to drain.
func (r *TCPRelay) Stop() {
	r.cancel()
	if r.listener != nil {
		r.listener.Close()
	}
	r.wg.Wait()
}

// ListenAddr returns the actual listen address (useful when port is 0).
func (r *TCPRelay) ListenAddr() string {
	if r.listener != nil {
		return r.listener.Addr().String()
	}
	return r.listenAddr
}

// ActiveConnections returns the current number of active connections.
func (r *TCPRelay) ActiveConnections() int64 {
	return atomic.LoadInt64(&r.activeConns)
}

func (r *TCPRelay) acceptLoop() {
	defer r.wg.Done()

	var tempDelay time.Duration
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			select {
			case <-r.ctx.Done():
				return
			default:
			}
			// Transient (EMFILE/ENFILE/ECONNABORTED): exponential backoff 5ms→1s
			// so fd exhaustion can't spin the loop at 100% CPU with no log.
			if isTemporaryAcceptErr(err) {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay *= 2
				}
				if tempDelay > time.Second {
					tempDelay = time.Second
				}
				log.Warnf("[TCPRelay] transient accept error on %s, backing off %v: %v", r.listenAddr, tempDelay, err)
				select {
				case <-time.After(tempDelay):
				case <-r.ctx.Done():
					return
				}
				continue
			}
			// Permanent: the listener is unusable; stop the accept loop.
			log.Errorf("[TCPRelay] accept failed on %s, stopping relay: %v", r.listenAddr, err)
			return
		}
		tempDelay = 0 // reset backoff after a successful accept

		// Get remote IP for client limiter
		remoteIP := ""
		if remoteAddr := conn.RemoteAddr(); remoteAddr != nil {
			if ip, ok := remoteAddr.(*net.TCPAddr); ok {
				remoteIP = ip.IP.String()
			} else {
				remoteIP = remoteAddr.String()
			}
		}

		// Client limiter check (acquire before connection is counted)
		if r.clientLimiter != nil && remoteIP != "" {
			if !r.clientLimiter.Acquire(remoteIP) {
				conn.Close()
				continue
			}
		}

		// Connection limit check
		if r.maxConns > 0 && atomic.LoadInt64(&r.activeConns) >= int64(r.maxConns) {
			if r.clientLimiter != nil && remoteIP != "" {
				r.clientLimiter.CancelAcquire(remoteIP)
			}
			conn.Close()
			continue
		}

		r.wg.Add(1)
		go r.handleConn(conn, remoteIP)
	}
}

func (r *TCPRelay) handleConn(clientConn net.Conn, remoteIP string) {
	defer r.wg.Done()
	defer clientConn.Close()

	// Dial target FIRST - before incrementing any counters
	// This ensures +1 only happens after connection is fully established
	dialer := net.Dialer{
		Timeout:         defaultDialTimeout,
		KeepAliveConfig: keepAliveConfigForUserTimeout(r.tcpUserTimeout),
	}
	targetConn, err := dialer.DialContext(r.ctx, "tcp", r.targetAddr)
	if err != nil {
		// Dial failed - cancel the pending acquire to clean up the slot
		if r.clientLimiter != nil && remoteIP != "" {
			r.clientLimiter.CancelAcquire(remoteIP)
		}
		clientConn.Close()
		return
	}
	defer targetConn.Close()

	configureTCPConn(clientConn, r.tcpUserTimeout)
	configureTCPConn(targetConn, r.tcpUserTimeout)

	// Connection established - now increment counters
	atomic.AddInt64(&r.activeConns, 1)
	if r.counter != nil {
		r.counter.IncrConns()
	}

	// Confirm acquire in client limiter (this is the actual +1 for slot counting)
	if r.clientLimiter != nil && remoteIP != "" {
		r.clientLimiter.ConfirmAcquire(remoteIP)
	}

	// Cleanup function - using sync.Once to ensure exactly-once execution
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			atomic.AddInt64(&r.activeConns, -1)
			if r.counter != nil {
				r.counter.DecrConns()
			}
			// Release client limiter (only after successful acquire)
			if r.clientLimiter != nil && remoteIP != "" {
				r.clientLimiter.Release(remoteIP)
			}
		})
	}

	// Track per-connection forward write progress (independent of max_clients
	// and independent of other connections sharing the same remote IP).
	var lastProgressNano atomic.Int64
	lastProgressNano.Store(time.Now().UnixNano())
	recordProgress := func() {
		lastProgressNano.Store(time.Now().UnixNano())
	}

	var copyWg sync.WaitGroup
	copyWg.Add(2)

	uploadDone := make(chan copyResult, 1)
	downloadDone := make(chan copyResult, 1)

	// Client → Target (upload)
	go func() {
		defer copyWg.Done()
		err := r.copyWithCount(targetConn, clientConn, true, recordProgress)
		if err == nil {
			if tc, ok := targetConn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
		}
		uploadDone <- copyResult{err: err}
	}()

	// Target → Client (download)
	go func() {
		defer copyWg.Done()
		err := r.copyWithCount(clientConn, targetConn, false, recordProgress)
		if err == nil {
			if tc, ok := clientConn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
		}
		downloadDone <- copyResult{err: err}
	}()

	var (
		drainTimer *time.Timer
		drainCh    <-chan time.Time
	)
	stopDrainTimer := func() {
		if drainTimer != nil {
			if !drainTimer.Stop() {
				select {
				case <-drainTimer.C:
				default:
				}
			}
			drainTimer = nil
			drainCh = nil
		}
	}
	defer stopDrainTimer()

	armDrainTimer := func(d time.Duration) {
		if d <= 0 {
			d = DefaultTCPHalfCloseTimeout
		}
		stopDrainTimer()
		drainTimer = time.NewTimer(d)
		drainCh = drainTimer.C
	}

	closeGraceful := func() {
		_ = clientConn.Close()
		_ = targetConn.Close()
	}

	abortConns := func(reset bool) {
		if reset {
			abortTCPConn(clientConn)
			abortTCPConn(targetConn)
			return
		}
		closeGraceful()
	}

	onDirectionDone := func(res copyResult, otherDone bool) bool {
		if res.err != nil {
			abortConns(isTimeoutOrStallErr(res.err))
			copyWg.Wait()
			cleanup()
			return true
		}
		if otherDone {
			closeGraceful()
			copyWg.Wait()
			cleanup()
			return true
		}
		// First direction closed cleanly: grant the reverse direction a fresh
		// per-connection drain window renewed only by real Write progress.
		lastProgressNano.Store(time.Now().UnixNano())
		armDrainTimer(r.effectiveHalfCloseTimeout())
		return false
	}

	uploadComplete := false
	downloadComplete := false

	for {
		select {
		case res := <-uploadDone:
			uploadComplete = true
			if onDirectionDone(res, downloadComplete) {
				return
			}
		case res := <-downloadDone:
			downloadComplete = true
			if onDirectionDone(res, uploadComplete) {
				return
			}
		case <-drainCh:
			timeout := r.effectiveHalfCloseTimeout()
			elapsed := time.Since(time.Unix(0, lastProgressNano.Load()))
			if elapsed >= timeout {
				abortConns(true)
				copyWg.Wait()
				cleanup()
				return
			}
			armDrainTimer(timeout - elapsed)
		case <-r.ctx.Done():
			closeGraceful()
			copyWg.Wait()
			cleanup()
			return
		}
	}
}

func (r *TCPRelay) clientLimitEnabled() bool {
	if r.clientLimiter == nil {
		return false
	}
	if checker, ok := r.clientLimiter.(interface{ IsEnabled() bool }); ok {
		return checker.IsEnabled()
	}
	return true
}

// copyWithCount copies from src to dst, counting bytes, rate-limiting, applying
// a rolling write deadline, and reporting real write progress (n > 0).
// isUpload: true = client→target (upload), false = target→client (download).
func (r *TCPRelay) copyWithCount(dst io.Writer, src io.Reader, isUpload bool, onProgress func()) error {
	reader := src

	if isUpload && r.limiterUp != nil {
		reader = r.limiterUp.LimitReader(reader)
	}
	if !isUpload && r.limiterDown != nil {
		reader = r.limiterDown.LimitReader(reader)
	}

	deadlineConn, _ := dst.(interface{ SetWriteDeadline(time.Time) error })
	if deadlineConn != nil && r.writeTimeout > 0 {
		defer func() {
			_ = deadlineConn.SetWriteDeadline(time.Time{})
		}()
	}

	refreshInterval := r.writeTimeout / 5
	if refreshInterval <= 0 {
		refreshInterval = r.writeTimeout
	}

	pw := &progressWriter{
		w:               dst,
		counter:         r.counter,
		isUpload:        isUpload,
		onProgress:      onProgress,
		deadlineConn:    deadlineConn,
		writeTimeout:    r.writeTimeout,
		refreshInterval: refreshInterval,
	}

	buf := make([]byte, defaultBufferSize)
	_, err := io.CopyBuffer(pw, reader, buf)
	return err
}

// progressWriter wraps a Writer to apply a throttled rolling write deadline,
// record TrafficCounter bytes, and notify onProgress only when bytes are written.
type progressWriter struct {
	w               io.Writer
	counter         *TrafficCounter
	isUpload        bool
	onProgress      func()
	deadlineConn    interface{ SetWriteDeadline(time.Time) error }
	writeTimeout    time.Duration
	refreshInterval time.Duration
	lastDeadlineSet time.Time
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	if pw.deadlineConn != nil && pw.writeTimeout > 0 {
		now := time.Now()
		if pw.lastDeadlineSet.IsZero() || now.Sub(pw.lastDeadlineSet) >= pw.refreshInterval {
			_ = pw.deadlineConn.SetWriteDeadline(now.Add(pw.writeTimeout))
			pw.lastDeadlineSet = now
		}
	}
	n, err := pw.w.Write(p)
	if n > 0 {
		if pw.counter != nil {
			if pw.isUpload {
				pw.counter.AddUpload(int64(n))
			} else {
				pw.counter.AddDownload(int64(n))
			}
		}
		if pw.onProgress != nil {
			pw.onProgress()
		}
	}
	return n, err
}

// Compile-time interface conformance check.
var _ Relay = (*TCPRelay)(nil)

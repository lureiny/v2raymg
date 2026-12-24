package forward

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// --- Unit accounting tests ---

func TestCompositeLimiter_AllUnlimitedFastPath(t *testing.T) {
	// Nil entries are filtered out; empty composite is always unlimited.
	empty := NewCompositeLimiter(nil, nil)
	if !empty.allUnlimited() {
		t.Fatal("empty composite should report allUnlimited")
	}

	u := NewTokenBucketLimiter(0, 0)
	inb := NewTokenBucketLimiter(0, 0)
	node := NewTokenBucketLimiter(0, 0)
	c := NewCompositeLimiter(u, nil, inb, node)

	if !c.allUnlimited() {
		t.Fatal("composite of zero-rate limiters should report allUnlimited")
	}

	// Read / Write / WaitN bypass locking when allUnlimited.
	payload := bytes.Repeat([]byte("a"), 128*1024)
	r := c.LimitReader(bytes.NewReader(payload))
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("LimitReader unlimited read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("LimitReader mismatch: got %d bytes, want %d", len(got), len(payload))
	}

	// Zero-length Read and Write should pass through immediately (fresh reader before EOF).
	if n, err := c.LimitReader(bytes.NewReader(payload)).Read(nil); n != 0 || err != nil {
		t.Fatalf("zero-length read: n=%d err=%v", n, err)
	}

	var buf bytes.Buffer
	w := c.LimitWriter(&buf)
	if n, err := w.Write(nil); n != 0 || err != nil {
		t.Fatalf("zero-length write: n=%d err=%v", n, err)
	}
	if n, err := w.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("LimitWriter unlimited write: n=%d err=%v", n, err)
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("LimitWriter mismatch: got %d bytes, want %d", buf.Len(), len(payload))
	}

	if err := c.WaitN(context.Background(), 1<<20); err != nil {
		t.Fatalf("WaitN unlimited: %v", err)
	}
	if err := c.WaitN(context.Background(), 0); err != nil {
		t.Fatalf("WaitN zero: %v", err)
	}

	// Flipping any member limited disables fast path; flipping back restores it.
	inb.SetRate(100 * 1024)
	if c.allUnlimited() {
		t.Fatal("expected allUnlimited=false after setting inbound rate")
	}
	inb.SetRate(0)
	if !c.allUnlimited() {
		t.Fatal("expected allUnlimited=true after clearing inbound rate")
	}
}

// setLimiterTokens deterministically pins tokens and resets last=now for exact
// accounting assertions (with a huge rate only where needed to prevent refill
// drift, we freeze refill by giving a tiny rate + exact tokens).
func newTestBucket(rate, burst, maxChunk, tokens float64) *TokenBucketLimiter {
	l := &TokenBucketLimiter{
		rate:     rate,
		burst:    burst,
		maxChunk: maxChunk,
		tokens:   tokens,
		last:     time.Now(),
	}
	l.unlimited.Store(false)
	return l
}

func bucketTokens(l *TokenBucketLimiter) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tokens
}

func assertTokensApprox(t *testing.T, name string, l *TokenBucketLimiter, want float64) {
	t.Helper()
	got := bucketTokens(l)
	// Allow tiny refill epsilon (rate=1 token/s => <0.05 token drift during test).
	if math.Abs(got-want) > 2.0 {
		t.Errorf("%s tokens = %.2f, want %.2f (diff=%.2f)", name, got, want, got-want)
	}
}

type compositeShortReader struct {
	data []byte
	max  int
}

func (s *compositeShortReader) Read(p []byte) (int, error) {
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > s.max {
		n = s.max
	}
	if n > len(s.data) {
		n = len(s.data)
	}
	copy(p, s.data[:n])
	s.data = s.data[n:]
	return n, nil
}

func TestCompositeLimiter_LimitReaderClampAndRefund(t *testing.T) {
	// Rate=1 B/s effectively freezes refill during the microsecond test.
	t.Run("middle_clamp_refunds_narrow", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 1200)
		node := newTestBucket(1, 10000, 10000, 8000)
		c := NewCompositeLimiter(user, inb, node)

		src := bytes.NewReader(bytes.Repeat([]byte("z"), 4000))
		p := make([]byte, 4000)
		n, err := c.LimitReader(src).Read(p)
		if err != nil || n != 1200 {
			t.Fatalf("Read n=%d err=%v, want n=1200 nil", n, err)
		}
		assertTokensApprox(t, "user", user, 5000-1200)
		assertTokensApprox(t, "inb", inb, 0)
		assertTokensApprox(t, "node", node, 8000-1200)
	})

	t.Run("widest_clamp_refunds_narrow_and_middle", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 4000)
		node := newTestBucket(1, 10000, 10000, 900)
		c := NewCompositeLimiter(user, inb, node)

		p := make([]byte, 3000)
		n, err := c.LimitReader(bytes.NewReader(bytes.Repeat([]byte("w"), 3000))).Read(p)
		if err != nil || n != 900 {
			t.Fatalf("Read n=%d err=%v, want n=900 nil", n, err)
		}
		assertTokensApprox(t, "user", user, 5000-900)
		assertTokensApprox(t, "inb", inb, 4000-900)
		assertTokensApprox(t, "node", node, 0)
	})

	t.Run("short_read_refunds_all_buckets", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 3000)
		node := newTestBucket(1, 10000, 10000, 2000)
		c := NewCompositeLimiter(user, inb, node)

		sr := &compositeShortReader{data: bytes.Repeat([]byte("s"), 4000), max: 450}
		p := make([]byte, 4000)
		n, err := c.LimitReader(sr).Read(p)
		if err != nil || n != 450 {
			t.Fatalf("Read n=%d err=%v, want n=450 nil", n, err)
		}
		assertTokensApprox(t, "user", user, 5000-450)
		assertTokensApprox(t, "inb", inb, 3000-450)
		assertTokensApprox(t, "node", node, 2000-450)
	})
}

type shortErrWriter struct {
	limit int
	err   error
	buf   bytes.Buffer
}

func (s *shortErrWriter) Write(p []byte) (int, error) {
	if len(p) > s.limit {
		s.buf.Write(p[:s.limit])
		return s.limit, s.err
	}
	return s.buf.Write(p)
}

func TestCompositeLimiter_LimitWriterClampAndRefund(t *testing.T) {
	t.Run("multi_chunk_clamp_exact_accounting", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 6000)
		inb := newTestBucket(1, 10000, 1000, 5000) // maxChunk=1000 forces loop
		node := newTestBucket(1, 10000, 10000, 7000)
		c := NewCompositeLimiter(user, inb, node)

		var dst bytes.Buffer
		data := bytes.Repeat([]byte("m"), 2500)
		n, err := c.LimitWriter(&dst).Write(data)
		if err != nil || n != 2500 {
			t.Fatalf("Write n=%d err=%v, want 2500 nil", n, err)
		}
		if !bytes.Equal(dst.Bytes(), data) {
			t.Fatal("written payload mismatch")
		}
		assertTokensApprox(t, "user", user, 6000-2500)
		assertTokensApprox(t, "inb", inb, 5000-2500)
		assertTokensApprox(t, "node", node, 7000-2500)
	})

	t.Run("short_write_with_error_refunds_all_buckets", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 4000)
		node := newTestBucket(1, 10000, 10000, 2000)
		c := NewCompositeLimiter(user, inb, node)

		sentinel := errors.New("broken pipe")
		sw := &shortErrWriter{limit: 300, err: sentinel}
		n, err := c.LimitWriter(sw).Write(bytes.Repeat([]byte("e"), 3000))
		if !errors.Is(err, sentinel) || n != 300 {
			t.Fatalf("Write n=%d err=%v, want 300 %v", n, err, sentinel)
		}
		assertTokensApprox(t, "user", user, 5000-300)
		assertTokensApprox(t, "inb", inb, 4000-300)
		assertTokensApprox(t, "node", node, 2000-300)
	})
}

func TestCompositeLimiter_WaitNPartialFailureRefund(t *testing.T) {
	t.Run("narrow_failure_leaves_wider_untouched", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 100) // cannot satisfy 1000
		inb := newTestBucket(1, 10000, 10000, 5000)
		node := newTestBucket(1, 10000, 10000, 5000)
		c := NewCompositeLimiter(user, inb, node)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		if err := c.WaitN(ctx, 1000); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitN err=%v, want DeadlineExceeded", err)
		}
		assertTokensApprox(t, "user", user, 100)
		assertTokensApprox(t, "inb", inb, 5000)
		assertTokensApprox(t, "node", node, 5000)
	})

	t.Run("middle_failure_refunds_narrow_leaves_widest_untouched", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 200) // cannot satisfy 1000
		node := newTestBucket(1, 10000, 10000, 5000)
		c := NewCompositeLimiter(user, inb, node)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		if err := c.WaitN(ctx, 1000); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitN err=%v, want DeadlineExceeded", err)
		}
		assertTokensApprox(t, "user", user, 5000)
		assertTokensApprox(t, "inb", inb, 200)
		assertTokensApprox(t, "node", node, 5000)
	})

	t.Run("widest_failure_refunds_narrow_and_middle", func(t *testing.T) {
		user := newTestBucket(1, 10000, 10000, 5000)
		inb := newTestBucket(1, 10000, 10000, 4000)
		node := newTestBucket(1, 10000, 10000, 300) // cannot satisfy 1000
		c := NewCompositeLimiter(user, inb, node)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		if err := c.WaitN(ctx, 1000); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitN err=%v, want DeadlineExceeded", err)
		}
		assertTokensApprox(t, "user", user, 5000)
		assertTokensApprox(t, "inb", inb, 4000)
		assertTokensApprox(t, "node", node, 300)
	})

	t.Run("throttled_userA_does_not_drain_node_for_userB", func(t *testing.T) {
		userA := newTestBucket(1, 10000, 10000, 0)
		inb1 := newTestBucket(1, 10000, 10000, 10000)
		userB := newTestBucket(1, 10000, 10000, 10000)
		inb2 := newTestBucket(1, 10000, 10000, 10000)
		node := newTestBucket(1, 10000, 10000, 3000)

		compA := NewCompositeLimiter(userA, inb1, node)
		compB := NewCompositeLimiter(userB, inb2, node)

		// User A attempts 5 dropped packets; none should touch node.
		for i := 0; i < 5; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			err := compA.WaitN(ctx, 1000)
			cancel()
			if err == nil {
				t.Fatalf("attempt %d: expected userA WaitN to fail", i)
			}
		}
		assertTokensApprox(t, "node_after_userA_drops", node, 3000)
		assertTokensApprox(t, "inb1_after_userA_drops", inb1, 10000)

		// User B must still be able to consume all 3000 tokens from node.
		for i := 0; i < 3; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
			err := compB.WaitN(ctx, 1000)
			cancel()
			if err != nil {
				t.Fatalf("userB consume %d failed: %v", i, err)
			}
		}
		assertTokensApprox(t, "node_after_userB", node, 0)
	})
}

// --- ScopeBandwidthController & InboundBandwidthKey tests ---

func TestInboundBandwidthKey_Normalization(t *testing.T) {
	cases := []struct {
		ct   contracts.ContainerType
		tag  string
		want string
	}{
		{"sing-box", "inb-1", "singbox:inb-1"},
		{" Sing-Box ", " inb-1 ", "singbox:inb-1"},
		{"hysteria2", "hy-tag", "hysteria:hy-tag"},
		{"HYSTERIA2", " hy-tag ", "hysteria:hy-tag"},
		{"xray", "vless-in", "xray:vless-in"},
		{"", "vless-in", ""},
		{"   ", "vless-in", ""},
		{"xray", "", ""},
		{"xray", "   ", ""},
	}
	for _, tc := range cases {
		if got := InboundBandwidthKey(tc.ct, tc.tag); got != tc.want {
			t.Errorf("InboundBandwidthKey(%q, %q) = %q, want %q", tc.ct, tc.tag, got, tc.want)
		}
	}
}

func TestScopeBandwidthController_ValidationAndLifecycle(t *testing.T) {
	constructors := []struct {
		name string
		make func(t *testing.T) *DefaultForwardManager
	}{
		{
			name: "NewForwardManager",
			make: func(t *testing.T) *DefaultForwardManager {
				m, err := NewForwardManager(WithPortRange(20000, 30000))
				if err != nil {
					t.Fatalf("NewForwardManager: %v", err)
				}
				return m
			},
		},
		{
			name: "NewDefaultForwardManager",
			make: func(t *testing.T) *DefaultForwardManager {
				return newTestManager(t)
			},
		},
	}

	for _, ctor := range constructors {
		t.Run(ctor.name, func(t *testing.T) {
			m := ctor.make(t)
			defer m.Close()

			var ctrl ScopeBandwidthController = m

			if m.nodeBandwidth == nil || m.inboundBandwidth == nil {
				t.Fatal("constructors must initialize nodeBandwidth and inboundBandwidth")
			}

			// Validation errors
			if err := ctrl.SetNodeBandwidthLimit("bogus", 1024); err == nil {
				t.Error("expected error for invalid node kind")
			}
			if err := ctrl.SetNodeBandwidthLimit(BandwidthUpload, -1); err == nil {
				t.Error("expected error for negative node rate")
			}
			if _, ok := ctrl.GetNodeBandwidthLimit("bogus"); ok {
				t.Error("expected ok=false for invalid node kind")
			}
			if err := ctrl.SetInboundBandwidthLimit("", "tag1", BandwidthUpload, 1024); err == nil {
				t.Error("expected error for empty container type")
			}
			if err := ctrl.SetInboundBandwidthLimit("xray", "   ", BandwidthUpload, 1024); err == nil {
				t.Error("expected error for empty inbound tag")
			}
			if err := ctrl.SetInboundBandwidthLimit("xray", "tag1", "bogus", 1024); err == nil {
				t.Error("expected error for invalid inbound kind")
			}
			if err := ctrl.SetInboundBandwidthLimit("xray", "tag1", BandwidthDownload, -10); err == nil {
				t.Error("expected error for negative inbound rate")
			}
			if _, ok := ctrl.GetInboundBandwidthLimit("", "tag1", BandwidthUpload); ok {
				t.Error("expected ok=false for empty container type")
			}
			if _, ok := ctrl.GetInboundBandwidthLimit("xray", "tag1", "bogus"); ok {
				t.Error("expected ok=false for invalid inbound kind")
			}
			if ctrl.DropInboundBandwidth("", "tag1") {
				t.Error("expected false dropping empty container type")
			}
			if ctrl.DropInboundBandwidth("xray", "") {
				t.Error("expected false dropping empty inbound tag")
			}

			// Initially unset
			if _, ok := ctrl.GetNodeBandwidthLimit(BandwidthUpload); ok {
				t.Error("node upload should start unset")
			}
			if _, ok := ctrl.GetInboundBandwidthLimit("singbox", "sb-1", BandwidthUpload); ok {
				t.Error("inbound upload should start unset")
			}

			// Clearing unknown inbound is a no-op and must not allocate an entry.
			if err := ctrl.SetInboundBandwidthLimit("xray", "missing", BandwidthUpload, 0); err != nil {
				t.Fatalf("clear missing inbound: %v", err)
			}
			if ctrl.DropInboundBandwidth("xray", "missing") {
				t.Error("clearing missing inbound should not allocate entry")
			}

			// Node Set / Get / Clear preserves stable pointer.
			nodePtr := m.nodeBandwidth
			if err := ctrl.SetNodeBandwidthLimit(BandwidthUpload, 4096); err != nil {
				t.Fatalf("SetNodeBandwidthLimit up: %v", err)
			}
			if err := ctrl.SetNodeBandwidthLimit(BandwidthDownload, 8192); err != nil {
				t.Fatalf("SetNodeBandwidthLimit down: %v", err)
			}
			if r, ok := ctrl.GetNodeBandwidthLimit(BandwidthUpload); !ok || r != 4096 {
				t.Fatalf("GetNode upload = (%d, %v), want (4096, true)", r, ok)
			}
			if r, ok := ctrl.GetNodeBandwidthLimit(BandwidthDownload); !ok || r != 8192 {
				t.Fatalf("GetNode download = (%d, %v), want (8192, true)", r, ok)
			}
			if err := ctrl.SetNodeBandwidthLimit(BandwidthUpload, 0); err != nil {
				t.Fatalf("clear node upload: %v", err)
			}
			if r, ok := ctrl.GetNodeBandwidthLimit(BandwidthUpload); ok || r != 0 {
				t.Fatalf("GetNode cleared upload = (%d, %v), want (0, false)", r, ok)
			}
			if r, ok := ctrl.GetNodeBandwidthLimit(BandwidthDownload); !ok || r != 8192 {
				t.Fatalf("GetNode download should stay intact = (%d, %v)", r, ok)
			}
			if m.nodeBandwidth != nodePtr {
				t.Fatal("nodeBandwidth pointer must remain stable after clear")
			}

			// Alias normalization: sing-box <-> singbox, hysteria2 <-> hysteria.
			if err := ctrl.SetInboundBandwidthLimit("sing-box", "sb-1", BandwidthUpload, 10000); err != nil {
				t.Fatalf("SetInbound sing-box: %v", err)
			}
			sbPtr := m.inboundBandwidth["singbox:sb-1"]
			if sbPtr == nil {
				t.Fatal("expected canonical key singbox:sb-1")
			}
			if r, ok := ctrl.GetInboundBandwidthLimit("singbox", "sb-1", BandwidthUpload); !ok || r != 10000 {
				t.Fatalf("GetInbound singbox = (%d, %v), want (10000, true)", r, ok)
			}
			if err := ctrl.SetInboundBandwidthLimit("singbox", "sb-1", BandwidthUpload, 0); err != nil {
				t.Fatalf("clear inbound singbox: %v", err)
			}
			if r, ok := ctrl.GetInboundBandwidthLimit("sing-box", "sb-1", BandwidthUpload); ok || r != 0 {
				t.Fatalf("GetInbound cleared = (%d, %v), want (0, false)", r, ok)
			}
			if m.inboundBandwidth["singbox:sb-1"] != sbPtr {
				t.Fatal("inboundBandwidth pointer must remain stable after clear")
			}

			if err := ctrl.SetInboundBandwidthLimit("hysteria2", "hy-1", BandwidthDownload, 20000); err != nil {
				t.Fatalf("SetInbound hysteria2: %v", err)
			}
			if r, ok := ctrl.GetInboundBandwidthLimit("hysteria", "hy-1", BandwidthDownload); !ok || r != 20000 {
				t.Fatalf("GetInbound hysteria = (%d, %v), want (20000, true)", r, ok)
			}

			// Existing user bandwidth API remains completely independent.
			if err := m.SetUserBandwidthLimit("alice", BandwidthUpload, 5000); err != nil {
				t.Fatalf("SetUserBandwidthLimit: %v", err)
			}
			if r, ok := m.GetUserBandwidthLimit("alice", BandwidthUpload); !ok || r != 5000 {
				t.Fatalf("GetUserBandwidthLimit = (%d, %v), want (5000, true)", r, ok)
			}

			// DropInboundBandwidth removes entry and reports whether it existed.
			if !ctrl.DropInboundBandwidth("hysteria", "hy-1") {
				t.Error("expected true dropping hysteria:hy-1")
			}
			if ctrl.DropInboundBandwidth("hysteria2", "hy-1") {
				t.Error("expected false dropping already-dropped hysteria2:hy-1")
			}
			if _, ok := ctrl.GetInboundBandwidthLimit("hysteria", "hy-1", BandwidthDownload); ok {
				t.Error("expected ok=false after DropInboundBandwidth")
			}
			if r, ok := m.GetUserBandwidthLimit("alice", BandwidthUpload); !ok || r != 5000 {
				t.Fatalf("user bandwidth must be unaffected by DropInboundBandwidth: (%d, %v)", r, ok)
			}
		})
	}
}

func TestScopeBandwidthController_ZeroValueFields(t *testing.T) {
	// Zero-value struct guards: nil nodeBandwidth / inboundBandwidth don't panic.
	m := &DefaultForwardManager{}
	if _, ok := m.GetNodeBandwidthLimit(BandwidthUpload); ok {
		t.Error("expected ok=false on zero-value nodeBandwidth")
	}
	if err := m.SetNodeBandwidthLimit(BandwidthUpload, 0); err != nil {
		t.Fatalf("clear zero-value nodeBandwidth: %v", err)
	}
	if err := m.SetNodeBandwidthLimit(BandwidthUpload, 1024); err != nil {
		t.Fatalf("set zero-value nodeBandwidth: %v", err)
	}
	if r, ok := m.GetNodeBandwidthLimit(BandwidthUpload); !ok || r != 1024 {
		t.Fatalf("get nodeBandwidth = (%d, %v), want (1024, true)", r, ok)
	}

	if err := m.SetInboundBandwidthLimit("xray", "inb", BandwidthUpload, 0); err != nil {
		t.Fatalf("clear zero-value inboundBandwidth: %v", err)
	}
	if err := m.SetInboundBandwidthLimit("xray", "inb", BandwidthUpload, 2048); err != nil {
		t.Fatalf("set zero-value inboundBandwidth: %v", err)
	}
	if r, ok := m.GetInboundBandwidthLimit("xray", "inb", BandwidthUpload); !ok || r != 2048 {
		t.Fatalf("get inboundBandwidth = (%d, %v), want (2048, true)", r, ok)
	}
}

// --- Real TCP relay helpers ---

type tcpSink struct {
	ln    net.Listener
	bytes atomic.Int64
	wg    sync.WaitGroup
}

func startTCPSink(t *testing.T) *tcpSink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen sink: %v", err)
	}
	s := &tcpSink{ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer c.Close()
				buf := make([]byte, 32*1024)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						s.bytes.Add(int64(n))
					}
					if err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *tcpSink) Addr() string { return s.ln.Addr().String() }

// startTCPSource writes continuously to every accepted connection until closed.
func startTCPSource(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen source: %v", err)
	}
	payload := bytes.Repeat([]byte("D"), 32*1024)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				for {
					if _, err := c.Write(payload); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

type tcpUploadStream struct {
	conn net.Conn
	stop chan struct{}
	done chan struct{}
}

func dialTCPUploadStream(t *testing.T, addr string) *tcpUploadStream {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	s := &tcpUploadStream{
		conn: conn,
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	payload := bytes.Repeat([]byte("U"), 16*1024)
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			if _, err := conn.Write(payload); err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
		}
	}()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *tcpUploadStream) Close() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	_ = s.conn.Close()
	<-s.done
}

type tcpDownloadStream struct {
	conn  net.Conn
	bytes atomic.Int64
	stop  chan struct{}
	done  chan struct{}
}

func dialTCPDownloadStream(t *testing.T, addr string) *tcpDownloadStream {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	s := &tcpDownloadStream{
		conn: conn,
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go func() {
		defer close(s.done)
		buf := make([]byte, 32*1024)
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, err := conn.Read(buf)
			if n > 0 {
				s.bytes.Add(int64(n))
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
		}
	}()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *tcpDownloadStream) Close() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	_ = s.conn.Close()
	<-s.done
}

func measureBPS(warmup, window time.Duration, counter func() int64) float64 {
	if warmup > 0 {
		time.Sleep(warmup)
	}
	startBytes := counter()
	t0 := time.Now()
	time.Sleep(window)
	endBytes := counter()
	elapsed := time.Since(t0).Seconds()
	return float64(endBytes-startBytes) / elapsed
}

func assertRateRange(t *testing.T, label string, gotBPS, wantBPS, minFactor, maxFactor float64) {
	t.Helper()
	lo := wantBPS * minFactor
	hi := wantBPS * maxFactor
	t.Logf("%s: measured=%.0f B/s (target=%.0f B/s, ratio=%.2fx, allowed=[%.2fx, %.2fx])",
		label, gotBPS, wantBPS, gotBPS/wantBPS, minFactor, maxFactor)
	if gotBPS < lo || gotBPS > hi {
		t.Errorf("%s: throughput %.0f B/s outside [%.0f, %.0f] B/s (target %.0f B/s)",
			label, gotBPS, lo, hi, wantBPS)
	}
}

func addTCPRule(t *testing.T, m *DefaultForwardManager, user string, ct contracts.ContainerType, inbound, target string) string {
	t.Helper()
	rule, err := m.AddRule(ForwardRule{
		Username:      user,
		ContainerType: ct,
		InboundTag:    inbound,
		ListenAddr:    "127.0.0.1",
		TargetAddr:    target,
		Network:       string(NetworkTCP),
	})
	if err != nil {
		t.Fatalf("AddRule(%s/%s/%s): %v", ct, inbound, user, err)
	}
	return "127.0.0.1:" + itoaPort(rule.ListenPort)
}

func addUDPRule(t *testing.T, m *DefaultForwardManager, user string, ct contracts.ContainerType, inbound, target string) string {
	t.Helper()
	rule, err := m.AddRule(ForwardRule{
		Username:      user,
		ContainerType: ct,
		InboundTag:    inbound,
		ListenAddr:    "127.0.0.1",
		TargetAddr:    target,
		Network:       string(NetworkUDP),
	})
	if err != nil {
		t.Fatalf("AddRule UDP(%s/%s/%s): %v", ct, inbound, user, err)
	}
	return "127.0.0.1:" + itoaPort(rule.ListenPort)
}

func itoaPort(p uint32) string {
	if p == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for p > 0 {
		i--
		buf[i] = byte('0' + p%10)
		p /= 10
	}
	return string(buf[i:])
}

// --- Real TCP relay scenarios S1–S9 ---

func TestCompositeTCP_S1_NodeOnlyAcrossUsersAndInbounds(t *testing.T) {
	const nodeCap = 300 * 1024
	m := newTestManager(t)
	defer m.Close()

	if err := m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap); err != nil {
		t.Fatalf("SetNodeBandwidthLimit: %v", err)
	}
	sink := startTCPSink(t)
	addrs := []string{
		addTCPRule(t, m, "u1", "xray", "inb1", sink.Addr()),
		addTCPRule(t, m, "u2", "xray", "inb1", sink.Addr()),
		addTCPRule(t, m, "u1", "singbox", "inb2", sink.Addr()),
		addTCPRule(t, m, "u3", "sing-box", "inb2", sink.Addr()),
	}
	for _, addr := range addrs {
		dialTCPUploadStream(t, addr)
	}
	bps := measureBPS(500*time.Millisecond, 1200*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S1 node aggregate", bps, nodeCap, 0.65, 1.30)
}

func TestCompositeTCP_S2_InboundOnlyAndIsolation(t *testing.T) {
	const inb1Cap = 250 * 1024
	m := newTestManager(t)
	defer m.Close()

	if err := m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inb1Cap); err != nil {
		t.Fatalf("SetInboundBandwidthLimit: %v", err)
	}
	sink1 := startTCPSink(t)
	sink2 := startTCPSink(t)

	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "xray", "inb1", sink1.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u2", "xray", "inb1", sink1.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u3", "xray", "inb2", sink2.Addr()))

	time.Sleep(500 * time.Millisecond)
	s1Start, s2Start := sink1.bytes.Load(), sink2.bytes.Load()
	t0 := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()

	bps1 := float64(sink1.bytes.Load()-s1Start) / elapsed
	bps2 := float64(sink2.bytes.Load()-s2Start) / elapsed
	assertRateRange(t, "S2 inb1 capped", bps1, inb1Cap, 0.65, 1.30)
	t.Logf("S2 inb2 uncapped: measured=%.0f B/s", bps2)
	if bps2 < 4*inb1Cap {
		t.Errorf("S2 inb2 uncapped should be much faster than inb1 cap: got %.0f B/s (want >= %.0f B/s)", bps2, float64(4*inb1Cap))
	}
}

func TestCompositeTCP_S3_UserTightest(t *testing.T) {
	const (
		userCap = 200 * 1024
		inbCap  = 600 * 1024
		nodeCap = 1500 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, userCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inbCap)
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)

	sink := startTCPSink(t)
	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "xray", "inb1", sink.Addr()))
	bps := measureBPS(600*time.Millisecond, 1200*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S3 user tightest", bps, userCap, 0.65, 1.30)
}

func TestCompositeTCP_S4_InboundTightest(t *testing.T) {
	const (
		userCap = 600 * 1024
		inbCap  = 250 * 1024
		nodeCap = 1500 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, userCap)
	_ = m.SetUserBandwidthLimit("u2", BandwidthUpload, userCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inbCap)
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)

	sink := startTCPSink(t)
	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "xray", "inb1", sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u2", "xray", "inb1", sink.Addr()))
	bps := measureBPS(500*time.Millisecond, 1200*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S4 inbound tightest", bps, inbCap, 0.65, 1.30)
}

func TestCompositeTCP_S5_NodeTightest(t *testing.T) {
	const (
		userCap = 1500 * 1024
		inbCap  = 800 * 1024
		nodeCap = 300 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, userCap)
	_ = m.SetUserBandwidthLimit("u2", BandwidthUpload, userCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inbCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb2", BandwidthUpload, inbCap)
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)

	sink := startTCPSink(t)
	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "xray", "inb1", sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u2", "xray", "inb2", sink.Addr()))
	bps := measureBPS(500*time.Millisecond, 1200*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S5 node tightest", bps, nodeCap, 0.65, 1.30)
}

func TestCompositeTCP_S6_AsymmetricMultiInboundMultiUser(t *testing.T) {
	const (
		u1Cap   = 180 * 1024
		inb1Cap = 360 * 1024
		inb2Cap = 1500 * 1024
		nodeCap = 700 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, u1Cap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inb1Cap)
	_ = m.SetInboundBandwidthLimit("singbox", "inb2", BandwidthUpload, inb2Cap)
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)

	u1Inb1Sink := startTCPSink(t)
	u1Inb2Sink := startTCPSink(t)
	u2Inb1Sink := startTCPSink(t)
	u3Inb2Sink := startTCPSink(t)

	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "xray", "inb1", u1Inb1Sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u1", "sing-box", "inb2", u1Inb2Sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u2", "xray", "inb1", u2Inb1Sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "u3", "singbox", "inb2", u3Inb2Sink.Addr()))

	time.Sleep(600 * time.Millisecond)
	s0 := [4]int64{u1Inb1Sink.bytes.Load(), u1Inb2Sink.bytes.Load(), u2Inb1Sink.bytes.Load(), u3Inb2Sink.bytes.Load()}
	t0 := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()
	d := [4]int64{
		u1Inb1Sink.bytes.Load() - s0[0],
		u1Inb2Sink.bytes.Load() - s0[1],
		u2Inb1Sink.bytes.Load() - s0[2],
		u3Inb2Sink.bytes.Load() - s0[3],
	}

	u1BPS := float64(d[0]+d[1]) / elapsed
	inb1BPS := float64(d[0]+d[2]) / elapsed
	nodeBPS := float64(d[0]+d[1]+d[2]+d[3]) / elapsed

	t.Logf("S6: u1=%.0f (cap %d), inb1=%.0f (cap %d), node=%.0f (cap %d)",
		u1BPS, u1Cap, inb1BPS, inb1Cap, nodeBPS, nodeCap)
	if u1BPS > u1Cap*1.30 {
		t.Errorf("S6 u1 exceeded cap: %.0f > %.0f", u1BPS, float64(u1Cap)*1.30)
	}
	if inb1BPS > inb1Cap*1.30 {
		t.Errorf("S6 inb1 exceeded cap: %.0f > %.0f", inb1BPS, float64(inb1Cap)*1.30)
	}
	assertRateRange(t, "S6 node aggregate", nodeBPS, nodeCap, 0.65, 1.30)
}

func TestCompositeTCP_S7_UploadDownloadIndependence(t *testing.T) {
	const (
		upCap   = 200 * 1024
		downCap = 800 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	// Upload limited by User tier; Download limited by Inbound tier.
	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, upCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthDownload, downCap)

	upSink := startTCPSink(t)
	downSource := startTCPSource(t)

	upAddr := addTCPRule(t, m, "u1", "xray", "inb1", upSink.Addr())
	downAddr := addTCPRule(t, m, "u1", "xray", "inb2", downSource)
	_ = m.SetInboundBandwidthLimit("xray", "inb2", BandwidthDownload, downCap)

	dialTCPUploadStream(t, upAddr)
	ds := dialTCPDownloadStream(t, downAddr)

	time.Sleep(600 * time.Millisecond)
	u0, d0 := upSink.bytes.Load(), ds.bytes.Load()
	t0 := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()

	upBPS := float64(upSink.bytes.Load()-u0) / elapsed
	downBPS := float64(ds.bytes.Load()-d0) / elapsed
	assertRateRange(t, "S7 upload", upBPS, upCap, 0.65, 1.30)
	assertRateRange(t, "S7 download", downBPS, downCap, 0.65, 1.30)
}

func TestCompositeTCP_S8_DynamicHotUpdateAllTiers(t *testing.T) {
	const (
		nodeCap = 800 * 1024
		inbCap  = 400 * 1024
		userCap = 200 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	sink := startTCPSink(t)
	addr := addTCPRule(t, m, "u1", "xray", "inb1", sink.Addr())
	// Single persistent TCP connection across all tighten & release phases.
	dialTCPUploadStream(t, addr)

	base := measureBPS(100*time.Millisecond, 300*time.Millisecond, sink.bytes.Load)
	t.Logf("S8 unlimited baseline: %.0f B/s", base)
	if base < 2*nodeCap {
		t.Errorf("S8 baseline unexpectedly low: %.0f B/s", base)
	}

	// Tighten Node -> Inbound -> User
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)
	bps := measureBPS(450*time.Millisecond, 900*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S8 node tighten", bps, nodeCap, 0.60, 1.35)

	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inbCap)
	bps = measureBPS(450*time.Millisecond, 900*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S8 inbound tighten", bps, inbCap, 0.60, 1.35)

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, userCap)
	bps = measureBPS(550*time.Millisecond, 900*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S8 user tighten", bps, userCap, 0.60, 1.35)

	// Release User -> Inbound -> Node (same connection!)
	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, 0)
	bps = measureBPS(350*time.Millisecond, 900*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S8 user release -> inbound", bps, inbCap, 0.60, 1.35)

	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, 0)
	bps = measureBPS(350*time.Millisecond, 900*time.Millisecond, sink.bytes.Load)
	assertRateRange(t, "S8 inbound release -> node", bps, nodeCap, 0.60, 1.35)

	_ = m.SetNodeBandwidthLimit(BandwidthUpload, 0)
	released := measureBPS(200*time.Millisecond, 400*time.Millisecond, sink.bytes.Load)
	t.Logf("S8 all released: %.0f B/s", released)
	if released < 2*nodeCap {
		t.Errorf("S8 released throughput unexpectedly low: %.0f B/s (want >= %.0f B/s)", released, float64(2*nodeCap))
	}
}

func TestCompositeTCP_S9_ChainRelayRule(t *testing.T) {
	const (
		aliceCap = 200 * 1024
		inb1Cap  = 450 * 1024
		nodeCap  = 300 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("alice", BandwidthUpload, aliceCap)

	aliceSink := startTCPSink(t)
	relay1Sink := startTCPSink(t)
	relay2Sink := startTCPSink(t)

	dialTCPUploadStream(t, addTCPRule(t, m, "alice", "xray", "inb1", aliceSink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "__relay:test-1", "xray", "inb1", relay1Sink.Addr()))
	dialTCPUploadStream(t, addTCPRule(t, m, "__relay:test-2", "xray", "inb2", relay2Sink.Addr()))

	// Phase 1: only human user limit set -> __relay:test-1 must be unthrottled.
	time.Sleep(550 * time.Millisecond)
	a0, r10 := aliceSink.bytes.Load(), relay1Sink.bytes.Load()
	t0 := time.Now()
	time.Sleep(900 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()
	aliceBPS := float64(aliceSink.bytes.Load()-a0) / elapsed
	relay1BPS := float64(relay1Sink.bytes.Load()-r10) / elapsed
	assertRateRange(t, "S9p1 alice capped", aliceBPS, aliceCap, 0.60, 1.35)
	t.Logf("S9p1 __relay:test-1 uncapped: %.0f B/s", relay1BPS)
	if relay1BPS < 4*aliceCap {
		t.Errorf("S9p1 __relay:test-1 should be unaffected by alice cap: %.0f B/s", relay1BPS)
	}

	// Phase 2: Inbound 1 cap governs alice + __relay:test-1 combined.
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inb1Cap)
	time.Sleep(450 * time.Millisecond)
	a0, r10 = aliceSink.bytes.Load(), relay1Sink.bytes.Load()
	t0 = time.Now()
	time.Sleep(900 * time.Millisecond)
	elapsed = time.Since(t0).Seconds()
	inb1BPS := float64((aliceSink.bytes.Load()-a0)+(relay1Sink.bytes.Load()-r10)) / elapsed
	assertRateRange(t, "S9p2 inb1 (alice+relay1)", inb1BPS, inb1Cap, 0.60, 1.35)

	// Phase 3: Node cap governs alice + __relay:test-1 + __relay:test-2 combined.
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)
	time.Sleep(450 * time.Millisecond)
	a0, r10 = aliceSink.bytes.Load(), relay1Sink.bytes.Load()
	r20 := relay2Sink.bytes.Load()
	t0 = time.Now()
	time.Sleep(900 * time.Millisecond)
	elapsed = time.Since(t0).Seconds()
	totalBPS := float64((aliceSink.bytes.Load()-a0)+(relay1Sink.bytes.Load()-r10)+(relay2Sink.bytes.Load()-r20)) / elapsed
	assertRateRange(t, "S9p3 node (alice+relay1+relay2)", totalBPS, nodeCap, 0.60, 1.35)
}

// --- Real UDP relay helpers ---

type udpSink struct {
	pc    *net.UDPConn
	bytes atomic.Int64
	stop  chan struct{}
	done  chan struct{}
}

func startUDPSink(t *testing.T) *udpSink {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen udp sink: %v", err)
	}
	s := &udpSink{pc: pc, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		buf := make([]byte, 64*1024)
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			_ = pc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, _, err := pc.ReadFromUDP(buf)
			if n > 0 {
				s.bytes.Add(int64(n))
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(s.stop)
		_ = pc.Close()
		<-s.done
	})
	return s
}

func (s *udpSink) Addr() string { return s.pc.LocalAddr().String() }

type udpSender struct {
	conn *net.UDPConn
	stop chan struct{}
	done chan struct{}
}

func startUDPSender(t *testing.T, addr string, pktSize int, interval time.Duration) *udpSender {
	t.Helper()
	raddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatalf("resolve udp %s: %v", addr, err)
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatalf("dial udp %s: %v", addr, err)
	}
	s := &udpSender{conn: conn, stop: make(chan struct{}), done: make(chan struct{})}
	payload := bytes.Repeat([]byte("P"), pktSize)
	go func() {
		defer close(s.done)
		if interval <= 0 {
			for {
				select {
				case <-s.stop:
					return
				default:
				}
				_, _ = conn.Write(payload)
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				_, _ = conn.Write(payload)
			}
		}
	}()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *udpSender) Close() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	_ = s.conn.Close()
	<-s.done
}

// --- Real UDP relay scenarios U1–U3 ---

func TestCompositeUDP_U1_SharedInboundCapAndIsolation(t *testing.T) {
	const inb1Cap = 200 * 1024
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetInboundBandwidthLimit("xray", "udp-inb1", BandwidthUpload, inb1Cap)

	sink1 := startUDPSink(t)
	sink2 := startUDPSink(t)

	// 512B packets take ~2.5ms to refill at 200 KB/s (well below udpLimiterWait=10ms).
	// Offer ~500 KB/s per sender on inb1 (512B every 1ms) and ~1 MB/s on inb2.
	startUDPSender(t, addUDPRule(t, m, "u1", "xray", "udp-inb1", sink1.Addr()), 512, 1*time.Millisecond)
	startUDPSender(t, addUDPRule(t, m, "u2", "xray", "udp-inb1", sink1.Addr()), 512, 1*time.Millisecond)
	startUDPSender(t, addUDPRule(t, m, "u3", "xray", "udp-inb2", sink2.Addr()), 512, 500*time.Microsecond)

	time.Sleep(600 * time.Millisecond)
	s10, s20 := sink1.bytes.Load(), sink2.bytes.Load()
	t0 := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()

	bps1 := float64(sink1.bytes.Load()-s10) / elapsed
	bps2 := float64(sink2.bytes.Load()-s20) / elapsed
	assertRateRange(t, "U1 udp-inb1 capped", bps1, inb1Cap, 0.50, 1.35)
	t.Logf("U1 udp-inb2 uncapped: %.0f B/s", bps2)
	if bps2 < 2.5*inb1Cap {
		t.Errorf("U1 udp-inb2 should remain isolated and faster than inb1 cap: %.0f B/s", bps2)
	}
}

func TestCompositeUDP_U2_ThreeTierAndDropRefundUnderFlood(t *testing.T) {
	const (
		userACap = 30 * 1024  // 1024B packet takes ~33ms > 10ms udpLimiterWait -> drops heavily
		inbCap   = 500 * 1024 // wider than node
		nodeCap  = 300 * 1024 // 512B packet takes ~1.7ms < 10ms udpLimiterWait
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("userA", BandwidthUpload, userACap)
	_ = m.SetInboundBandwidthLimit("xray", "inb1", BandwidthUpload, inbCap)
	_ = m.SetInboundBandwidthLimit("xray", "inb2", BandwidthUpload, inbCap)
	_ = m.SetNodeBandwidthLimit(BandwidthUpload, nodeCap)

	sinkA := startUDPSink(t)
	sinkB := startUDPSink(t)

	addrA := addUDPRule(t, m, "userA", "xray", "inb1", sinkA.Addr())
	addrB := addUDPRule(t, m, "userB", "xray", "inb2", sinkB.Addr())

	// User A floods 1024B packets continuously (drains burst, then almost every packet
	// times out at index 0 in userA bucket and MUST NOT touch Node quota).
	startUDPSender(t, addrA, 1024, 250*time.Microsecond)
	// User B sends 512B packets (~500 KB/s offered) sharing the 300 KB/s Node bucket.
	startUDPSender(t, addrB, 512, 1*time.Millisecond)

	// Drain initial 64KB bursts across userA and node.
	time.Sleep(1200 * time.Millisecond)
	a0, b0 := sinkA.bytes.Load(), sinkB.bytes.Load()
	t0 := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()

	bpsA := float64(sinkA.bytes.Load()-a0) / elapsed
	bpsB := float64(sinkB.bytes.Load()-b0) / elapsed
	totalBPS := bpsA + bpsB

	t.Logf("U2: userA=%.0f B/s (cap %d), userB=%.0f B/s, total=%.0f B/s (nodeCap %d)",
		bpsA, userACap, bpsB, totalBPS, nodeCap)
	if bpsA > userACap*1.40 {
		t.Errorf("U2 userA exceeded cap: %.0f > %.0f", bpsA, float64(userACap)*1.40)
	}
	if bpsB < 0.55*nodeCap {
		t.Errorf("U2 userB appears starved by userA flood: %.0f < %.0f", bpsB, 0.55*float64(nodeCap))
	}
	if totalBPS > 1.35*nodeCap {
		t.Errorf("U2 total exceeded node cap: %.0f > %.0f", totalBPS, 1.35*float64(nodeCap))
	}
}

func TestCompositeUDP_U3_HotUpdateAndDirectionalSeparation(t *testing.T) {
	const (
		upCap      = 200 * 1024
		downInbCap = 600 * 1024
		downNode   = 250 * 1024
	)
	m := newTestManager(t)
	defer m.Close()

	_ = m.SetUserBandwidthLimit("u1", BandwidthUpload, upCap)
	_ = m.SetInboundBandwidthLimit("xray", "udp-bi", BandwidthDownload, downInbCap)

	// Target counts uploaded bytes and blasts 512B downstream packets back to the
	// relay's upstream socket once discovered, decoupling upload and download.
	targetPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen target udp: %v", err)
	}
	var upBytes atomic.Int64
	var peerAddr atomic.Pointer[net.UDPAddr]
	stopTarget := make(chan struct{})
	var targetWG sync.WaitGroup
	targetWG.Add(2)
	go func() {
		defer targetWG.Done()
		buf := make([]byte, 64*1024)
		for {
			select {
			case <-stopTarget:
				return
			default:
			}
			_ = targetPC.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, addr, err := targetPC.ReadFromUDP(buf)
			if n > 0 {
				upBytes.Add(int64(n))
				if peerAddr.Load() == nil && addr != nil {
					cp := *addr
					peerAddr.Store(&cp)
				}
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
		}
	}()
	go func() {
		defer targetWG.Done()
		payload := bytes.Repeat([]byte("R"), 1024)
		ticker := time.NewTicker(350 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopTarget:
				return
			case <-ticker.C:
				if addr := peerAddr.Load(); addr != nil {
					_, _ = targetPC.WriteToUDP(payload, addr)
				}
			}
		}
	}()
	t.Cleanup(func() {
		close(stopTarget)
		_ = targetPC.Close()
		targetWG.Wait()
	})

	relayAddr := addUDPRule(t, m, "u1", "xray", "udp-bi", targetPC.LocalAddr().String())
	raddr, err := net.ResolveUDPAddr("udp", relayAddr)
	if err != nil {
		t.Fatalf("resolve relay udp: %v", err)
	}
	clientConn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatalf("dial relay udp: %v", err)
	}
	var downBytes atomic.Int64
	stopClient := make(chan struct{})
	var clientWG sync.WaitGroup
	clientWG.Add(2)
	go func() {
		defer clientWG.Done()
		payload := bytes.Repeat([]byte("S"), 512)
		ticker := time.NewTicker(1 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopClient:
				return
			case <-ticker.C:
				_, _ = clientConn.Write(payload)
			}
		}
	}()
	go func() {
		defer clientWG.Done()
		buf := make([]byte, 64*1024)
		for {
			select {
			case <-stopClient:
				return
			default:
			}
			_ = clientConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, err := clientConn.Read(buf)
			if n > 0 {
				downBytes.Add(int64(n))
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stopClient)
		_ = clientConn.Close()
		clientWG.Wait()
	})

	// Phase 1: Upload capped by User (200 KB/s), Download capped by Inbound (600 KB/s).
	time.Sleep(600 * time.Millisecond)
	u0, d0 := upBytes.Load(), downBytes.Load()
	t0 := time.Now()
	time.Sleep(1000 * time.Millisecond)
	elapsed := time.Since(t0).Seconds()
	assertRateRange(t, "U3p1 upload (user cap)", float64(upBytes.Load()-u0)/elapsed, upCap, 0.50, 1.35)
	assertRateRange(t, "U3p1 download (inbound cap)", float64(downBytes.Load()-d0)/elapsed, downInbCap, 0.50, 1.35)

	// Phase 2: Hot-tighten Node download to 250 KB/s on the same UDP session.
	_ = m.SetNodeBandwidthLimit(BandwidthDownload, downNode)
	time.Sleep(450 * time.Millisecond)
	u0, d0 = upBytes.Load(), downBytes.Load()
	t0 = time.Now()
	time.Sleep(1000 * time.Millisecond)
	elapsed = time.Since(t0).Seconds()
	assertRateRange(t, "U3p2 upload unchanged", float64(upBytes.Load()-u0)/elapsed, upCap, 0.50, 1.35)
	assertRateRange(t, "U3p2 download (node cap)", float64(downBytes.Load()-d0)/elapsed, downNode, 0.50, 1.35)

	// Phase 3: Release Node & Inbound download caps; upload stays capped.
	_ = m.SetNodeBandwidthLimit(BandwidthDownload, 0)
	_ = m.SetInboundBandwidthLimit("xray", "udp-bi", BandwidthDownload, 0)
	time.Sleep(300 * time.Millisecond)
	u0, d0 = upBytes.Load(), downBytes.Load()
	t0 = time.Now()
	time.Sleep(900 * time.Millisecond)
	elapsed = time.Since(t0).Seconds()
	downReleased := float64(downBytes.Load()-d0) / elapsed
	assertRateRange(t, "U3p3 upload still capped", float64(upBytes.Load()-u0)/elapsed, upCap, 0.50, 1.35)
	t.Logf("U3p3 download released: %.0f B/s", downReleased)
	if downReleased < 3*downNode {
		t.Errorf("U3p3 released download unexpectedly low: %.0f B/s (want >= %.0f B/s)", downReleased, float64(3*downNode))
	}
}

type minGrantCheckReader struct {
	minSeen atomic.Int64
	reads   atomic.Int64
	bytes   atomic.Int64
	stop    <-chan struct{}
}

func (r *minGrantCheckReader) Read(p []byte) (int, error) {
	select {
	case <-r.stop:
		return 0, io.EOF
	default:
	}
	sz := int64(len(p))
	r.reads.Add(1)
	r.bytes.Add(sz)
	for {
		cur := r.minSeen.Load()
		if sz >= cur {
			break
		}
		if r.minSeen.CompareAndSwap(cur, sz) {
			break
		}
	}
	return len(p), nil
}

func TestTokenBucketLimiter_SaturatedMinGrant(t *testing.T) {
	const rate = 256 * 1024 // 256 KiB/s

	t.Run("direct_and_composite_never_fragment_below_256B", func(t *testing.T) {
		for _, useComposite := range []bool{false, true} {
			name := "direct"
			if useComposite {
				name = "composite"
			}
			t.Run(name, func(t *testing.T) {
				shared := NewTokenBucketLimiter(rate, rate)
				var lim Limiter = shared
				if useComposite {
					user := NewTokenBucketLimiter(1024*1024, 1024*1024)
					node := NewTokenBucketLimiter(2048*1024, 2048*1024)
					lim = NewCompositeLimiter(user, shared, node)
				}

				stop := make(chan struct{})
				satReader := &minGrantCheckReader{stop: stop}
				satReader.minSeen.Store(math.MaxInt64)
				probeReader := &minGrantCheckReader{stop: stop}
				probeReader.minSeen.Store(math.MaxInt64)

				var wg sync.WaitGroup
				runReader := func(src io.Reader) {
					defer wg.Done()
					buf := make([]byte, 32*1024)
					lr := lim.LimitReader(src)
					for {
						if _, err := lr.Read(buf); err != nil {
							return
						}
					}
				}

				// Goroutine A saturates the 256 KiB/s bucket first.
				wg.Add(1)
				go runReader(satReader)
				time.Sleep(450 * time.Millisecond) // drain initial 64 KiB burst

				// Goroutine B joins while the bucket is fully saturated.
				wg.Add(1)
				go runReader(probeReader)

				totalBytes := func() int64 {
					return satReader.bytes.Load() + probeReader.bytes.Load()
				}
				bps := measureBPS(150*time.Millisecond, 1000*time.Millisecond, totalBytes)
				close(stop)
				wg.Wait()

				if probeReader.reads.Load() == 0 {
					t.Fatal("probe reader performed zero reads")
				}
				if got := satReader.minSeen.Load(); got < 256 {
					t.Errorf("saturating reader saw micro-fragment %d B (want >= 256 B)", got)
				}
				if got := probeReader.minSeen.Load(); got < 256 {
					t.Errorf("probe reader saw micro-fragment %d B (want >= 256 B)", got)
				}
				t.Logf("%s: satMin=%d B (%d reads), probeMin=%d B (%d reads)",
					name, satReader.minSeen.Load(), satReader.reads.Load(),
					probeReader.minSeen.Load(), probeReader.reads.Load())
				assertRateRange(t, name+" saturated throughput", bps, rate, 0.70, 1.30)
			})
		}
	})

	t.Run("setrate_debt_and_reserve_tokens_backoff", func(t *testing.T) {
		l := NewTokenBucketLimiter(rate, rate)
		// Force negative debt and verify reserveTokens waits for full deficit.
		l.mu.Lock()
		l.tokens = -4096
		l.last = time.Now()
		l.mu.Unlock()

		got, wait := l.reserveTokens(512)
		if got != 0 {
			t.Fatalf("reserveTokens with debt returned got=%d, want 0", got)
		}
		if wait < 10*time.Millisecond {
			t.Fatalf("reserveTokens wait=%v, want >= 10ms to include reservation debt", wait)
		}

		// Lowering rate clamps debt to [-newBurst, newBurst].
		l.mu.Lock()
		l.tokens = -200 * 1024
		l.last = time.Now()
		l.mu.Unlock()
		l.SetRate(64 * 1024) // new burst = 64 KiB
		if tok := bucketTokens(l); tok < -64*1024-1 {
			t.Fatalf("SetRate failed to clamp negative debt: tokens=%.2f", tok)
		}

		// Clearing rate resets debt to 0 and WaitN returns nil immediately.
		l.SetRate(0)
		if tok := bucketTokens(l); tok != 0 {
			t.Fatalf("SetRate(0) failed to clear tokens: tokens=%.2f", tok)
		}
		if err := l.WaitN(context.Background(), 4096); err != nil {
			t.Fatalf("WaitN after SetRate(0): %v", err)
		}

		// Zero-length waitForTokens returns 0 without sleeping or altering tokens.
		if got := l.waitForTokens(0); got != 0 {
			t.Fatalf("waitForTokens(0) = %d, want 0", got)
		}
		l.SetRate(rate)
		if got := l.waitForTokens(0); got != 0 {
			t.Fatalf("waitForTokens(0) while limited = %d, want 0", got)
		}
	})
}

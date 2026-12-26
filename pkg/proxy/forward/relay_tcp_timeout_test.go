package forward

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"
)

func waitForActiveConns(t *testing.T, relay *TCPRelay, want int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if relay.ActiveConnections() == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("ActiveConnections() = %d, want %d within %v", relay.ActiveConnections(), want, timeout)
}

func isCloseOrResetErr(err error) bool {
	return err == nil || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func TestTCPRelay_HalfCloseReclaimedWhenMaxClientsDisabled(t *testing.T) {
	cases := []struct {
		name    string
		limiter func() ClientLimiter
	}{
		{
			name: "max_clients_zero_limiter",
			limiter: func() ClientLimiter {
				return newRemoteIPClientLimiter(ClientLimitConfig{
					MaxClients:              0,
					RecycleDelaySec:         0,
					SingleDirectionDrainSec: 0,
				})
			},
		},
		{
			name: "nil_client_limiter",
			limiter: func() ClientLimiter {
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()

			targetClosed := make(chan struct{}, 1)
			clientDone := make(chan struct{})
			stopTarget := make(chan struct{})
			defer close(stopTarget)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				// Read client upload until EOF, then hold reverse half open indefinitely.
				_, _ = io.Copy(io.Discard, conn)
				select {
				case <-clientDone:
				case <-stopTarget:
					return
				}
				// Verify the relay tore down the target socket (RST/close).
				_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if _, err := conn.Write([]byte("probe")); err != nil {
					select {
					case targetClosed <- struct{}{}:
					default:
					}
				}
			}()

			relay := NewTCPRelay(TCPRelayConfig{
				ListenAddr:       "127.0.0.1:0",
				TargetAddr:       ln.Addr().String(),
				ClientLimiter:    tc.limiter(),
				HalfCloseTimeout: 150 * time.Millisecond,
				WriteTimeout:     time.Second,
				TCPUserTimeout:   2 * time.Second,
			})
			if err := relay.Start(); err != nil {
				t.Fatalf("relay start: %v", err)
			}
			defer relay.Stop()

			c, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer c.Close()

			if _, err := c.Write([]byte("hi")); err != nil {
				t.Fatalf("write: %v", err)
			}
			halfCloseAt := time.Now()
			if err := c.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatalf("CloseWrite: %v", err)
			}

			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = io.ReadAll(c)
			elapsed := time.Since(halfCloseAt)
			close(clientDone)
			if !isCloseOrResetErr(err) {
				t.Fatalf("expected half-closed conn to be reclaimed with EOF/RST, got: %v", err)
			}
			if elapsed < 100*time.Millisecond {
				t.Fatalf("half-closed conn closed too early (%v), expected ~150ms HalfCloseTimeout", elapsed)
			}

			waitForActiveConns(t, relay, 0, 2*time.Second)

			select {
			case <-targetClosed:
			case <-time.After(2 * time.Second):
				t.Fatal("target did not observe connection close/reset")
			}
		})
	}
}

func TestTCPRelay_HalfCloseAllowsActiveReverseDrainWhenMaxClientsDisabled(t *testing.T) {
	// Download streams for ~1s (10 * 100ms), exceeding HalfCloseTimeout (200ms).
	targetAddr, total, stopTarget := startDribbleServer(t, 10, 100*time.Millisecond)
	defer stopTarget()

	limiter := newRemoteIPClientLimiter(ClientLimitConfig{
		MaxClients:              0,
		RecycleDelaySec:         0,
		SingleDirectionDrainSec: 0,
	})
	relay := NewTCPRelay(TCPRelayConfig{
		ListenAddr:       "127.0.0.1:0",
		TargetAddr:       targetAddr,
		ClientLimiter:    limiter,
		HalfCloseTimeout: 200 * time.Millisecond,
		WriteTimeout:     2 * time.Second,
		TCPUserTimeout:   3 * time.Second,
	})
	if err := relay.Start(); err != nil {
		t.Fatalf("relay start: %v", err)
	}
	defer relay.Stop()

	c, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	if _, err := c.Write([]byte("hi")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("expected clean reverse drain with err=nil, got err=%v len=%d", err, len(got))
	}
	if len(got) != total {
		t.Fatalf("reverse drain truncated: got %d bytes, want %d", len(got), total)
	}
}

func TestTCPRelay_SameIPOtherConnActivityDoesNotKeepStalledConnAlive(t *testing.T) {
	for _, maxClients := range []int{0, 1} {
		name := "max_clients_0"
		if maxClients > 0 {
			name = "max_clients_1"
		}
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()

			stopStalled := make(chan struct{})
			defer close(stopStalled)
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						buf := make([]byte, 16)
						_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
						n, err := c.Read(buf)
						if err != nil {
							return
						}
						cmd := string(buf[:n])
						if cmd == "stall" {
							_, _ = io.Copy(io.Discard, c)
							// Hold the reverse half open until the test ends (EOF on
							// upload would make c.Read return immediately).
							select {
							case <-stopStalled:
							case <-time.After(5 * time.Second):
							}
							return
						}
						_ = c.SetReadDeadline(time.Time{})
						_, _ = c.Write(buf[:n])
						_, _ = io.Copy(c, c)
					}(conn)
				}
			}()

			limiter := newRemoteIPClientLimiter(ClientLimitConfig{
				MaxClients:              maxClients,
				RecycleDelaySec:         60,
				SingleDirectionDrainSec: 2,
			})
			relay := NewTCPRelay(TCPRelayConfig{
				ListenAddr:       "127.0.0.1:0",
				TargetAddr:       ln.Addr().String(),
				ClientLimiter:    limiter,
				HalfCloseTimeout: 150 * time.Millisecond,
				WriteTimeout:     2 * time.Second,
				TCPUserTimeout:   3 * time.Second,
			})
			if err := relay.Start(); err != nil {
				t.Fatalf("relay start: %v", err)
			}
			defer relay.Stop()

			// Conn B: active healthy echo connection from the same IP (127.0.0.1).
			connB, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial connB: %v", err)
			}
			defer connB.Close()

			stopPing := make(chan struct{})
			pingErr := make(chan error, 1)
			go func() {
				buf := make([]byte, 4)
				for {
					select {
					case <-stopPing:
						return
					default:
					}
					_ = connB.SetDeadline(time.Now().Add(1 * time.Second))
					if _, err := connB.Write([]byte("ping")); err != nil {
						pingErr <- err
						return
					}
					if _, err := io.ReadFull(connB, buf); err != nil {
						pingErr <- err
						return
					}
					if !bytes.Equal(buf, []byte("ping")) {
						pingErr <- errors.New("unexpected echo payload")
						return
					}
					time.Sleep(30 * time.Millisecond)
				}
			}()

			// Wait until connB is actively registered.
			waitForActiveConns(t, relay, 1, 2*time.Second)

			// Conn A: half-closes and stalls with no further reverse traffic.
			connA, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
			if err != nil {
				close(stopPing)
				t.Fatalf("dial connA: %v", err)
			}
			defer connA.Close()

			if _, err := connA.Write([]byte("stall")); err != nil {
				close(stopPing)
				t.Fatalf("connA write: %v", err)
			}
			if err := connA.(*net.TCPConn).CloseWrite(); err != nil {
				close(stopPing)
				t.Fatalf("connA CloseWrite: %v", err)
			}

			waitForActiveConns(t, relay, 2, 2*time.Second)

			// Conn A must be reclaimed independently even though Conn B keeps pinging.
			_ = connA.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = io.ReadAll(connA)
			if !isCloseOrResetErr(err) {
				close(stopPing)
				t.Fatalf("stalled connA not reclaimed while connB active: %v", err)
			}

			waitForActiveConns(t, relay, 1, 2*time.Second)

			// Ensure Conn B is still healthy after Conn A was reclaimed.
			time.Sleep(100 * time.Millisecond)
			close(stopPing)
			select {
			case err := <-pingErr:
				t.Fatalf("healthy connB failed: %v", err)
			default:
			}
		})
	}
}

func TestTCPRelay_StalledWriteReclaimed(t *testing.T) {
	t.Run("CLOSE-WAIT_full_SendQ", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		writerErr := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetWriteBuffer(16 * 1024)
			}
			buf := make([]byte, 16)
			if _, err := io.ReadFull(conn, buf[:2]); err != nil {
				writerErr <- err
				return
			}
			chunk := bytes.Repeat([]byte("A"), 64*1024)
			for {
				_ = conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
				if _, err := conn.Write(chunk); err != nil {
					writerErr <- err
					return
				}
			}
		}()

		relay := NewTCPRelay(TCPRelayConfig{
			ListenAddr:       "127.0.0.1:0",
			TargetAddr:       ln.Addr().String(),
			HalfCloseTimeout: 200 * time.Millisecond,
			WriteTimeout:     200 * time.Millisecond,
			TCPUserTimeout:   2 * time.Second,
		})
		if err := relay.Start(); err != nil {
			t.Fatalf("relay start: %v", err)
		}
		defer relay.Stop()

		c, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()

		tc := c.(*net.TCPConn)
		_ = tc.SetReadBuffer(4096)
		if _, err := tc.Write([]byte("go")); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := tc.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}

		select {
		case err := <-writerErr:
			if err == nil {
				t.Fatal("expected target writer error after stalled relay abort")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("target writer remained blocked; stalled CLOSE-WAIT write was not reclaimed")
		}
		waitForActiveConns(t, relay, 0, 2*time.Second)
	})

	t.Run("ESTABLISHED_full_SendQ", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		writerErr := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetWriteBuffer(16 * 1024)
			}
			buf := make([]byte, 16)
			if _, err := io.ReadFull(conn, buf[:2]); err != nil {
				writerErr <- err
				return
			}
			chunk := bytes.Repeat([]byte("B"), 64*1024)
			for {
				_ = conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
				if _, err := conn.Write(chunk); err != nil {
					writerErr <- err
					return
				}
			}
		}()

		// HalfCloseTimeout is intentionally much longer than WriteTimeout so this
		// test proves stalled-write reclamation works even without FIN.
		relay := NewTCPRelay(TCPRelayConfig{
			ListenAddr:       "127.0.0.1:0",
			TargetAddr:       ln.Addr().String(),
			HalfCloseTimeout: 10 * time.Second,
			WriteTimeout:     200 * time.Millisecond,
			TCPUserTimeout:   2 * time.Second,
		})
		if err := relay.Start(); err != nil {
			t.Fatalf("relay start: %v", err)
		}
		defer relay.Stop()

		c, err := net.DialTimeout("tcp", relay.ListenAddr(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()

		tc := c.(*net.TCPConn)
		_ = tc.SetReadBuffer(4096)
		if _, err := tc.Write([]byte("go")); err != nil {
			t.Fatalf("write: %v", err)
		}

		select {
		case err := <-writerErr:
			if err == nil {
				t.Fatal("expected target writer error after stalled relay abort")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("target writer remained blocked; stalled ESTABLISHED write was not reclaimed")
		}
		waitForActiveConns(t, relay, 0, 2*time.Second)
	})

	t.Run("TwoHopChain_ManyStalledPlusHealthySameIP", func(t *testing.T) {
		const stalledCount = 10

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		var writerWg sync.WaitGroup
		writerDone := make(chan struct{}, stalledCount)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					if tc, ok := c.(*net.TCPConn); ok {
						_ = tc.SetWriteBuffer(16 * 1024)
					}
					hdr := make([]byte, 5)
					if _, err := io.ReadFull(c, hdr); err != nil {
						return
					}
					if string(hdr) == "stall" {
						defer func() {
							writerDone <- struct{}{}
							writerWg.Done()
						}()
						chunk := bytes.Repeat([]byte("C"), 64*1024)
						for {
							_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
							if _, err := c.Write(chunk); err != nil {
								return
							}
						}
					}
					// Healthy echo mode ("echo!")
					_, _ = io.Copy(c, c)
				}(conn)
			}
		}()

		limiterB := newRemoteIPClientLimiter(ClientLimitConfig{MaxClients: 0})
		relayB := NewTCPRelay(TCPRelayConfig{
			ListenAddr:       "127.0.0.1:0",
			TargetAddr:       ln.Addr().String(),
			ClientLimiter:    limiterB,
			HalfCloseTimeout: 200 * time.Millisecond,
			WriteTimeout:     200 * time.Millisecond,
			TCPUserTimeout:   2 * time.Second,
		})
		if err := relayB.Start(); err != nil {
			t.Fatalf("relayB start: %v", err)
		}
		defer relayB.Stop()

		limiterA := newRemoteIPClientLimiter(ClientLimitConfig{MaxClients: 0})
		relayA := NewTCPRelay(TCPRelayConfig{
			ListenAddr:       "127.0.0.1:0",
			TargetAddr:       relayB.ListenAddr(),
			ClientLimiter:    limiterA,
			HalfCloseTimeout: 200 * time.Millisecond,
			WriteTimeout:     200 * time.Millisecond,
			TCPUserTimeout:   2 * time.Second,
		})
		if err := relayA.Start(); err != nil {
			t.Fatalf("relayA start: %v", err)
		}
		defer relayA.Stop()

		// Healthy connection through both hops.
		healthy, err := net.DialTimeout("tcp", relayA.ListenAddr(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial healthy: %v", err)
		}
		defer healthy.Close()
		if _, err := healthy.Write([]byte("echo!")); err != nil {
			t.Fatalf("healthy header write: %v", err)
		}

		stopHealthy := make(chan struct{})
		healthyErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 2)
			for {
				select {
				case <-stopHealthy:
					return
				default:
				}
				_ = healthy.SetDeadline(time.Now().Add(1 * time.Second))
				if _, err := healthy.Write([]byte("ok")); err != nil {
					healthyErr <- err
					return
				}
				if _, err := io.ReadFull(healthy, buf); err != nil {
					healthyErr <- err
					return
				}
				if string(buf) != "ok" {
					healthyErr <- errors.New("unexpected healthy echo")
					return
				}
				time.Sleep(30 * time.Millisecond)
			}
		}()

		// 10 stalled half-closed connections all from 127.0.0.1.
		stalledConns := make([]net.Conn, 0, stalledCount)
		writerWg.Add(stalledCount)
		for i := 0; i < stalledCount; i++ {
			c, err := net.DialTimeout("tcp", relayA.ListenAddr(), 2*time.Second)
			if err != nil {
				close(stopHealthy)
				t.Fatalf("dial stalled[%d]: %v", i, err)
			}
			stalledConns = append(stalledConns, c)
			tc := c.(*net.TCPConn)
			_ = tc.SetReadBuffer(4096)
			if _, err := tc.Write([]byte("stall")); err != nil {
				close(stopHealthy)
				t.Fatalf("stalled[%d] write: %v", i, err)
			}
			if err := tc.CloseWrite(); err != nil {
				close(stopHealthy)
				t.Fatalf("stalled[%d] CloseWrite: %v", i, err)
			}
		}
		defer func() {
			for _, c := range stalledConns {
				_ = c.Close()
			}
		}()

		// Wait for all 10 target writers to unblock and exit.
		doneCount := 0
		deadline := time.After(4 * time.Second)
		for doneCount < stalledCount {
			select {
			case <-writerDone:
				doneCount++
			case <-deadline:
				close(stopHealthy)
				t.Fatalf("only %d/%d stalled target writers exited before timeout", doneCount, stalledCount)
			}
		}

		waitForActiveConns(t, relayA, 1, 2*time.Second)
		waitForActiveConns(t, relayB, 1, 2*time.Second)

		// Verify healthy connection still echoes cleanly after all stalled connections closed.
		time.Sleep(100 * time.Millisecond)
		close(stopHealthy)
		select {
		case err := <-healthyErr:
			t.Fatalf("healthy connection failed: %v", err)
		default:
		}
	})
}

func TestForwardManager_TCPTimeoutsFromConfig(t *testing.T) {
	echoAddr, stopEcho := startEchoServer(t)
	defer stopEcho()

	t.Run("explicit_values_propagate", func(t *testing.T) {
		m, err := NewDefaultForwardManager(PortAllocatorConfig{
			MinPort:                10000,
			MaxPort:                10010,
			TCPHalfCloseTimeoutSec: 12,
			TCPWriteTimeoutSec:     34,
			TCPUserTimeoutSec:      56,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		defer m.Close()

		rule, err := m.AddRule(ForwardRule{
			Username:      "u1",
			ContainerType: "mihomo",
			InboundTag:    "in1",
			ListenAddr:    "127.0.0.1",
			TargetAddr:    echoAddr,
		})
		if err != nil {
			t.Fatalf("AddRule: %v", err)
		}

		m.mu.RLock()
		mr := m.rules[rule.RuleKey()]
		m.mu.RUnlock()
		tcpRelay, ok := mr.relay.(*TCPRelay)
		if !ok {
			t.Fatalf("expected *TCPRelay, got %T", mr.relay)
		}
		if tcpRelay.halfCloseTimeout != 12*time.Second {
			t.Errorf("halfCloseTimeout = %v, want 12s", tcpRelay.halfCloseTimeout)
		}
		if tcpRelay.writeTimeout != 34*time.Second {
			t.Errorf("writeTimeout = %v, want 34s", tcpRelay.writeTimeout)
		}
		if tcpRelay.tcpUserTimeout != 56*time.Second {
			t.Errorf("tcpUserTimeout = %v, want 56s", tcpRelay.tcpUserTimeout)
		}
	})

	t.Run("zero_values_use_defaults", func(t *testing.T) {
		m, err := NewDefaultForwardManager(PortAllocatorConfig{
			MinPort: 10020,
			MaxPort: 10030,
		})
		if err != nil {
			t.Fatalf("NewDefaultForwardManager: %v", err)
		}
		defer m.Close()

		rule, err := m.AddRule(ForwardRule{
			Username:      "u2",
			ContainerType: "mihomo",
			InboundTag:    "in2",
			ListenAddr:    "127.0.0.1",
			TargetAddr:    echoAddr,
		})
		if err != nil {
			t.Fatalf("AddRule: %v", err)
		}

		m.mu.RLock()
		mr := m.rules[rule.RuleKey()]
		m.mu.RUnlock()
		tcpRelay, ok := mr.relay.(*TCPRelay)
		if !ok {
			t.Fatalf("expected *TCPRelay, got %T", mr.relay)
		}
		if tcpRelay.halfCloseTimeout != DefaultTCPHalfCloseTimeout {
			t.Errorf("halfCloseTimeout = %v, want %v", tcpRelay.halfCloseTimeout, DefaultTCPHalfCloseTimeout)
		}
		if tcpRelay.writeTimeout != DefaultTCPWriteTimeout {
			t.Errorf("writeTimeout = %v, want %v", tcpRelay.writeTimeout, DefaultTCPWriteTimeout)
		}
		if tcpRelay.tcpUserTimeout != DefaultTCPUserTimeout {
			t.Errorf("tcpUserTimeout = %v, want %v", tcpRelay.tcpUserTimeout, DefaultTCPUserTimeout)
		}
	})
}

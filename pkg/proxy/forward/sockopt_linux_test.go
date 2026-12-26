//go:build linux

package forward

import (
	"net"
	"syscall"
	"testing"
	"time"
)

func TestKeepAliveConfigForUserTimeout(t *testing.T) {
	cases := []struct {
		name        string
		userTimeout time.Duration
		wantIdle    time.Duration
		wantIntvl   time.Duration
		wantCount   int
		wantSumEq   bool
	}{
		{name: "30s", userTimeout: 30 * time.Second, wantIdle: 15 * time.Second, wantIntvl: 5 * time.Second, wantCount: 3, wantSumEq: true},
		{name: "60s", userTimeout: 60 * time.Second, wantIdle: 30 * time.Second, wantIntvl: 10 * time.Second, wantCount: 3, wantSumEq: true},
		{name: "15s", userTimeout: 15 * time.Second, wantIdle: 9 * time.Second, wantIntvl: 2 * time.Second, wantCount: 3, wantSumEq: true},
		{name: "10s", userTimeout: 10 * time.Second, wantIdle: 7 * time.Second, wantIntvl: 1 * time.Second, wantCount: 3, wantSumEq: true},
		{name: "6s", userTimeout: 6 * time.Second, wantIdle: 3 * time.Second, wantIntvl: 1 * time.Second, wantCount: 3, wantSumEq: true},
		{name: "2s", userTimeout: 2 * time.Second, wantIdle: 1 * time.Second, wantIntvl: 1 * time.Second, wantCount: 2, wantSumEq: false},
		{name: "0_default_30s", userTimeout: 0, wantIdle: 15 * time.Second, wantIntvl: 5 * time.Second, wantCount: 3, wantSumEq: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := keepAliveConfigForUserTimeout(tc.userTimeout)
			if !cfg.Enable {
				t.Fatal("expected Enable=true")
			}
			if cfg.Idle != tc.wantIdle || cfg.Interval != tc.wantIntvl || cfg.Count != tc.wantCount {
				t.Fatalf("got %+v, want Idle=%v Interval=%v Count=%d", cfg, tc.wantIdle, tc.wantIntvl, tc.wantCount)
			}
			if tc.wantSumEq {
				wantTotal := tc.userTimeout
				if wantTotal <= 0 {
					wantTotal = DefaultTCPUserTimeout
				}
				if got := cfg.Idle + cfg.Interval*time.Duration(cfg.Count); got != wantTotal {
					t.Fatalf("Idle + Interval*Count = %v, want %v", got, wantTotal)
				}
			}
		})
	}
}

func TestConfigureTCPConn_SetsLinuxTCPUserTimeoutAndKeepAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	client, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	server := <-accepted
	defer server.Close()

	configureTCPConn(client, 30*time.Second)

	tc := client.(*net.TCPConn)
	rawConn, err := tc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	var (
		userTimeout int
		keepAlive   int
		keepIdle    int
		keepIntvl   int
		keepCnt     int
		sockErr     error
	)
	if err := rawConn.Control(func(fd uintptr) {
		userTimeout, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, linuxTCPUserTimeout)
		if sockErr != nil {
			return
		}
		keepAlive, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE)
		if sockErr != nil {
			return
		}
		keepIdle, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE)
		if sockErr != nil {
			return
		}
		keepIntvl, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPINTVL)
		if sockErr != nil {
			return
		}
		keepCnt, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPCNT)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if sockErr != nil {
		t.Fatalf("getsockopt: %v", sockErr)
	}

	if userTimeout != 30000 {
		t.Errorf("TCP_USER_TIMEOUT = %d ms, want 30000", userTimeout)
	}
	if keepAlive != 1 {
		t.Errorf("SO_KEEPALIVE = %d, want 1", keepAlive)
	}
	if keepIdle != 15 {
		t.Errorf("TCP_KEEPIDLE = %d s, want 15", keepIdle)
	}
	if keepIntvl != 5 {
		t.Errorf("TCP_KEEPINTVL = %d s, want 5", keepIntvl)
	}
	if keepCnt != 3 {
		t.Errorf("TCP_KEEPCNT = %d, want 3", keepCnt)
	}
}

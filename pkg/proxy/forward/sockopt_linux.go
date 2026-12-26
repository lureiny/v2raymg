//go:build linux

package forward

import (
	"net"
	"syscall"
	"time"
)

// linuxTCPUserTimeout is Linux's TCP_USER_TIMEOUT socket option (RFC 5482).
// Defined locally to avoid pulling golang.org/x/sys/unix in as a direct dependency.
const linuxTCPUserTimeout = 18

func setTCPUserTimeout(tc *net.TCPConn, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	ms := int(d / time.Millisecond)
	if ms < 1 {
		ms = 1
	}
	rawConn, err := tc.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, linuxTCPUserTimeout, ms)
	}); err != nil {
		return err
	}
	return sockErr
}

//go:build !linux

package forward

import (
	"net"
	"time"
)

func setTCPUserTimeout(*net.TCPConn, time.Duration) error {
	return nil
}

package http

import (
	"net"
	"strings"
	"testing"
)

// TestHttpServer_Listen_PortInUse: an unbindable HTTP address surfaces an error
// for fail-fast handling instead of being swallowed in a goroutine (finding #2).
func TestHttpServer_Listen_PortInUse(t *testing.T) {
	occ, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()
	port := occ.Addr().(*net.TCPAddr).Port
	s := &HttpServer{Host: "127.0.0.1", Port: port}
	if _, err := s.Listen(); err == nil {
		t.Fatal("expected a bind error for an occupied HTTP port")
	}
}

func TestHttpServer_Listen_IPv6(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	probe.Close()

	s := &HttpServer{Host: "::1", Port: 0}
	lis, err := s.Listen()
	if err != nil {
		t.Fatalf("expected IPv6 Listen to succeed, got: %v", err)
	}
	defer lis.Close()
	if !strings.Contains(lis.Addr().String(), "[::1]:") {
		t.Fatalf("expected [::1] listener addr, got %s", lis.Addr().String())
	}

	// Occupied IPv6 port must also format [::1]:port without "too many colons in address"
	port := lis.Addr().(*net.TCPAddr).Port
	sBusy := &HttpServer{Host: "::1", Port: port}
	_, errBusy := sBusy.Listen()
	if errBusy == nil {
		t.Fatal("expected bind error for occupied IPv6 port")
	}
	if strings.Contains(errBusy.Error(), "too many colons") {
		t.Fatalf("unexpected address formatting failure: %v", errBusy)
	}
}

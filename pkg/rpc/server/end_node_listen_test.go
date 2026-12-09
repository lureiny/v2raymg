package server

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// TestEndNodeServer_Listen_UnconfiguredDisabled: an unconfigured RPC address is
// a legitimate disabled-RPC (HTTP-only) node, so Listen returns (nil, nil) —
// not an error that would fail-fast the whole node.
func TestEndNodeServer_Listen_UnconfiguredDisabled(t *testing.T) {
	s := &EndNodeServer{} // Host="", Port=0
	lis, err := s.Listen()
	if err != nil {
		t.Fatalf("unconfigured RPC must not error, got: %v", err)
	}
	if lis != nil {
		lis.Close()
		t.Fatal("unconfigured RPC must return a nil listener (disabled)")
	}
}

// TestEndNodeServer_Listen_PortInUse: a configured-but-unbindable RPC address
// surfaces an error for fail-fast handling (finding #2).
func TestEndNodeServer_Listen_PortInUse(t *testing.T) {
	occ, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()
	port := occ.Addr().(*net.TCPAddr).Port
	s := &EndNodeServer{Host: "127.0.0.1", Port: port}
	if _, err := s.Listen(); err == nil {
		t.Fatal("expected a bind error for an occupied RPC port")
	}
}

func TestEndNodeServer_Listen_IPv6(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	s := &EndNodeServer{Host: "::1", Port: port}
	lis, err := s.Listen()
	if err != nil {
		t.Fatalf("expected IPv6 RPC Listen to succeed, got: %v", err)
	}
	defer lis.Close()
	if !strings.Contains(lis.Addr().String(), "[::1]:") {
		t.Fatalf("expected [::1] listener addr, got %s", lis.Addr().String())
	}

	// Occupied IPv6 port surfaces bind error without "too many colons in address"
	sBusy := &EndNodeServer{Host: "::1", Port: port}
	_, errBusy := sBusy.Listen()
	if errBusy == nil {
		t.Fatal("expected bind error for occupied IPv6 RPC port")
	}
	if strings.Contains(errBusy.Error(), "too many colons") {
		t.Fatalf("unexpected address formatting failure: %v", errBusy)
	}
}

func TestEndNodeServer_ShutdownStopsLoopsAndGRPC(t *testing.T) {
	s := newNodesSyncServer(t, "shutdown-node")
	s.Host = "127.0.0.1"
	s.cfg.Cluster.Token = "cluster-token-abcdef01"

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Port = probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	lis, err := s.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		s.Serve(lis)
		close(serveDone)
	}()

	// Verify listener is reachable before shutdown.
	conn, err := net.DialTimeout("tcp", lis.Addr().String(), time.Second)
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		t.Fatalf("dial serving RPC listener: %v", err)
	}
	_ = conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}

	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}

	// Idempotent second Shutdown must be safe.
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown returned error: %v", err)
	}
}

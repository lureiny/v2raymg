package http

import (
	"context"
	"net"
	stdhttp "net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestHttpServer_ServeAndShutdown(t *testing.T) {
	s := NewHttpServer()
	s.Host = "127.0.0.1"
	s.RestfulServer.GET("/ping", func(c *gin.Context) {
		c.String(stdhttp.StatusOK, "pong")
	})

	lis, err := s.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		s.Serve(lis)
		close(serveDone)
	}()

	resp, err := stdhttp.Get("http://" + lis.Addr().String() + "/ping")
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		t.Fatalf("GET /ping before shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /ping status = %d, want 200", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}

	// Idempotent repeat Shutdown must be safe.
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

func TestHttpServer_ShutdownBeforeServe(t *testing.T) {
	s := NewHttpServer()
	s.Host = "127.0.0.1"

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown before Serve: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		s.Serve(lis)
		close(serveDone)
	}()

	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve blocked even though Shutdown was already called")
	}
}

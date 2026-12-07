package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestNewDownloader_SetsFiniteHTTPTimeout(t *testing.T) {
	d := NewDownloader()
	if d == nil || d.HTTPClient == nil {
		t.Fatal("expected non-nil Downloader and HTTPClient")
	}
	if d.HTTPClient.Timeout <= 0 {
		t.Fatalf("expected positive HTTPClient.Timeout, got %v", d.HTTPClient.Timeout)
	}
	if d.HTTPClient.Timeout != 5*time.Minute {
		t.Fatalf("expected HTTPClient.Timeout == 5m, got %v", d.HTTPClient.Timeout)
	}
}

func TestDownloadToFile_RespectsContextCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	dst := filepath.Join(t.TempDir(), "bin")
	go func() {
		errCh <- NewDownloader().DownloadToFile(ctx, srv.URL, dst)
	}()

	<-started
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error on canceled context")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DownloadToFile did not return promptly after context cancel")
	}
}

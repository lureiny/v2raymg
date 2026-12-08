package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitHubReleaseClient_New(t *testing.T) {
	client := NewGitHubReleaseClient()
	if client == nil {
		t.Fatal("expected non-nil client")
	}
	if client.BaseURL == "" {
		t.Error("expected non-empty BaseURL")
	}
}

func TestGitHubReleaseClient_FetchRelease_DecodesDigest(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tag_name": "v1.14.8",
			"assets": [
				{
					"name": "sing-box-1.14.8-linux-amd64.tar.gz",
					"browser_download_url": "https://example.com/sing-box-1.14.8-linux-amd64.tar.gz",
					"digest": "sha256:6e8f1df4be5a483351e55a2e6ab24e21b7a2c804d2d787a7899c7a969ee9f9b7"
				},
				{
					"name": "sing-box-1.14.8-linux-amd64.tar.gz.sha256sum",
					"browser_download_url": "https://example.com/sing-box.sha256sum",
					"digest": null
				},
				{
					"name": "legacy-asset.zip",
					"browser_download_url": "https://example.com/legacy-asset.zip"
				}
			]
		}`))
	}))
	defer srv.Close()

	client := NewGitHubReleaseClient()
	client.BaseURL = srv.URL

	rel, err := client.FetchRelease(context.Background(), "SagerNet", "sing-box", "v1.14.8")
	if err != nil {
		t.Fatalf("FetchRelease(tagged) error: %v", err)
	}
	if gotPath != "/repos/SagerNet/sing-box/releases/tags/v1.14.8" {
		t.Errorf("request path = %q, want /repos/SagerNet/sing-box/releases/tags/v1.14.8", gotPath)
	}
	if rel.TagName != "v1.14.8" {
		t.Errorf("TagName = %q, want v1.14.8", rel.TagName)
	}
	if len(rel.Assets) != 3 {
		t.Fatalf("len(Assets) = %d, want 3", len(rel.Assets))
	}
	if rel.Assets[0].Name != "sing-box-1.14.8-linux-amd64.tar.gz" ||
		rel.Assets[0].URL != "https://example.com/sing-box-1.14.8-linux-amd64.tar.gz" ||
		rel.Assets[0].Digest != "sha256:6e8f1df4be5a483351e55a2e6ab24e21b7a2c804d2d787a7899c7a969ee9f9b7" {
		t.Errorf("Assets[0] = %+v", rel.Assets[0])
	}
	if rel.Assets[1].Digest != "" {
		t.Errorf("Assets[1].Digest = %q, want empty for null digest", rel.Assets[1].Digest)
	}
	if rel.Assets[2].Digest != "" {
		t.Errorf("Assets[2].Digest = %q, want empty for omitted digest", rel.Assets[2].Digest)
	}

	if _, err := client.FetchRelease(context.Background(), "SagerNet", "sing-box", "latest"); err != nil {
		t.Fatalf("FetchRelease(latest) error: %v", err)
	}
	if gotPath != "/repos/SagerNet/sing-box/releases/latest" {
		t.Errorf("latest request path = %q, want /repos/SagerNet/sing-box/releases/latest", gotPath)
	}
}

func TestNormalizeTag(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"", "latest"},
		{"v1.8.4", "1.8.4"},
		{"1.8.4", "1.8.4"},
		{"  latest  ", "latest"},
		{"v2.0.0", "2.0.0"},
	}

	for _, tt := range tests {
		result := NormalizeTag(tt.input)
		if result != tt.expected {
			t.Errorf("NormalizeTag(%q) = %q, want %q", tt.input, result, tt.expected)
		}
	}
}

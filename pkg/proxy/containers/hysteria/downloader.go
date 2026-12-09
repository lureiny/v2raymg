package hysteria

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/lureiny/v2raymg/pkg/proxy/tools"
)

func hysteriaAssetNameForArch(arch string) (string, error) {
	switch arch {
	case "amd64":
		return "hysteria-linux-amd64", nil
	case "arm64":
		return "hysteria-linux-arm64", nil
	default:
		return "", fmt.Errorf("hysteria: unsupported architecture %q", arch)
	}
}

// downloadHysteria downloads the hysteria binary for the current linux architecture.
// version must be the full GitHub release tag, e.g. "app/v2.7.1".
// ctx cancellation aborts the download: callers on the container lifecycle
// path pass the session context so a stop cannot hang behind a stalled
// download (the default HTTP client has no timeout of its own).
func downloadHysteria(ctx context.Context, version, destPath string) error {
	asset, err := hysteriaAssetNameForArch(runtime.GOARCH)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://github.com/apernet/hysteria/releases/download/%s/%s", version, asset)

	tmpPath := destPath + ".tmp"
	defer os.Remove(tmpPath)

	if err := tools.NewDownloader().DownloadToFile(ctx, url, tmpPath); err != nil {
		return fmt.Errorf("hysteria: download %s: %w", url, err)
	}

	if err := os.Chmod(tmpPath, 0755); err != nil {
		return fmt.Errorf("hysteria: chmod binary: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return fmt.Errorf("hysteria: create directory: %w", err)
	}

	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("hysteria: move binary: %w", err)
	}

	return nil
}

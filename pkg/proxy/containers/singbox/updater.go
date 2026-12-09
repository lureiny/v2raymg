package singbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/tools"
)

const maxExtractedBinarySize = 256 * 1024 * 1024 // 256 MiB

// ErrUpdateFailed is the singbox updater's stage-tagged error.
type ErrUpdateFailed struct {
	Stage   string
	Cause   error
	Wrapped error
}

func (e *ErrUpdateFailed) Error() string {
	return fmt.Sprintf("singbox update %s failed: %v", e.Stage, e.Cause)
}

func (e *ErrUpdateFailed) Unwrap() []error {
	errs := make([]error, 0, 2)
	if e.Cause != nil {
		errs = append(errs, e.Cause)
	}
	if e.Wrapped != nil {
		errs = append(errs, e.Wrapped)
	}
	return errs
}

// ErrRestartFailed is wrapped by restart-stage ErrUpdateFailed errors.
var ErrRestartFailed = errors.New("singbox updater: restart failed")

// ReleaseClient fetches GitHub release metadata.
type ReleaseClient interface {
	FetchRelease(ctx context.Context, owner, repo, tag string) (*tools.GitHubRelease, error)
}

// AssetDownloader downloads release assets to local files.
type AssetDownloader interface {
	DownloadToFile(ctx context.Context, url, output string) error
}

// BinarySwapper performs atomic binary replacement and rollback.
type BinarySwapper interface {
	SwapAtomic(binaryPath, newBinaryPath string) (backupPath string, err error)
	Rollback(binaryPath, backupPath string) error
}

// ProcessController controls process restarts and readiness checks during updates.
type ProcessController interface {
	Start() error
	Stop() error
	IsRunning() bool
	WaitReady(ctx context.Context) error
}

// UpdaterConfig holds configuration for the sing-box updater.
type UpdaterConfig struct {
	BinaryPath       string
	Owner            string
	Repo             string
	DownloadDir      string
	ReadinessTimeout time.Duration
}

// Updater owns the fetch -> verify -> extract -> swap -> restart flow for sing-box.
type Updater struct {
	cfg           UpdaterConfig
	releaseClient ReleaseClient
	downloader    AssetDownloader
	swapper       BinarySwapper
	processCtrl   ProcessController
	mu            sync.Mutex   // serializes Update() calls (including stop/start restart)
	downloadMu    sync.Mutex   // serializes remote fetch/download/verify/extract
	swapMu        sync.RWMutex // innermost leaf lock protecting BinaryPath across SwapAtomic/Rollback vs exec
}

func (u *Updater) withBinaryRLock(fn func()) {
	if u == nil {
		fn()
		return
	}
	u.swapMu.RLock()
	defer u.swapMu.RUnlock()
	fn()
}

// NewUpdater creates a sing-box Updater with default production dependencies.
func NewUpdater(cfg UpdaterConfig) (*Updater, error) {
	if cfg.BinaryPath == "" {
		return nil, errors.New("singbox updater: BinaryPath required")
	}
	if cfg.Owner == "" {
		cfg.Owner = "SagerNet"
	}
	if cfg.Repo == "" {
		cfg.Repo = "sing-box"
	}
	if cfg.DownloadDir == "" {
		cfg.DownloadDir = "/tmp"
	}
	if cfg.ReadinessTimeout == 0 {
		cfg.ReadinessTimeout = 10 * time.Second
	}
	if err := os.MkdirAll(cfg.DownloadDir, 0755); err != nil {
		return nil, fmt.Errorf("singbox updater: ensure download dir: %w", err)
	}
	return &Updater{
		cfg:           cfg,
		releaseClient: tools.NewGitHubReleaseClient(),
		downloader:    tools.NewDownloader(),
		swapper:       tools.NewBinarySwapper(),
	}, nil
}

// SetProcessController wires the process controller used for post-swap restarts.
func (u *Updater) SetProcessController(pc ProcessController) { u.processCtrl = pc }

var (
	updaterRuntimeGOOS   = runtime.GOOS
	updaterRuntimeGOARCH = runtime.GOARCH
)

// EnsureInstalled guarantees a binary exists at u.cfg.BinaryPath without acquiring
// u.mu or touching u.processCtrl, so Start() can auto-download safely without creating
// an AB-BA lock cycle with Update() (BaseContainer.opMu <-> Updater.mu).
func (u *Updater) EnsureInstalled(ctx context.Context, targetTag string) error {
	u.downloadMu.Lock()
	defer u.downloadMu.Unlock()

	if _, err := os.Stat(u.cfg.BinaryPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return &ErrUpdateFailed{Stage: "fetch", Cause: fmt.Errorf("stat binary %s: %w", u.cfg.BinaryPath, err)}
	}

	tag := strings.TrimSpace(targetTag)
	if tag == "" {
		tag = "latest"
	}
	_, _, err := u.installReleaseLocked(ctx, tag)
	return err
}

// Update runs the download -> verify -> extract -> swap -> restart flow for linux/amd64 and linux/arm64.
func (u *Updater) Update(ctx context.Context, req container.UpdateRequest) (*container.UpdateResult, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if updaterRuntimeGOOS != "linux" || (updaterRuntimeGOARCH != "amd64" && updaterRuntimeGOARCH != "arm64") {
		return nil, &ErrUpdateFailed{
			Stage: "fetch",
			Cause: fmt.Errorf("only linux/amd64 and linux/arm64 are supported (current runtime is %s/%s)", updaterRuntimeGOOS, updaterRuntimeGOARCH),
		}
	}

	tag := strings.TrimSpace(req.TargetTag)
	if tag == "" {
		tag = "latest"
	}
	if req.RestartPolicy == "" {
		req.RestartPolicy = container.RestartPolicyAlways
	}

	result := &container.UpdateResult{
		Tag:       tag,
		ToVersion: tag,
	}
	if req.DryRun {
		return result, nil
	}

	u.downloadMu.Lock()
	installRes, backupPath, err := u.installReleaseLocked(ctx, tag)
	u.downloadMu.Unlock()
	if installRes != nil {
		result.Tag = installRes.Tag
		result.ToVersion = installRes.ToVersion
		result.ChecksumVerified = installRes.ChecksumVerified
	}
	if err != nil {
		return result, err
	}

	if req.RestartPolicy != container.RestartPolicyNever && u.processCtrl != nil {
		wasRunning := u.processCtrl.IsRunning()
		if wasRunning {
			if err := u.processCtrl.Stop(); err != nil {
				return result, u.restartFailure(ctx, err, backupPath, wasRunning)
			}
		}
		if err := u.processCtrl.Start(); err != nil {
			return result, u.restartFailure(ctx, err, backupPath, wasRunning)
		}
		readinessTimeout := u.effectiveReadinessTimeout()
		readyCtx, cancel := context.WithTimeout(ctx, readinessTimeout)
		readyErr := u.processCtrl.WaitReady(readyCtx)
		cancel()
		if readyErr != nil {
			if stopErr := u.processCtrl.Stop(); stopErr != nil {
				readyErr = errors.Join(readyErr, fmt.Errorf("stop after readiness failure: %w", stopErr))
			}
			return result, u.restartFailure(ctx, readyErr, backupPath, wasRunning)
		}
		result.Restarted = true
	}

	return result, nil
}

// installReleaseLocked performs fetch -> download -> verify -> extract -> atomic swap.
// Caller MUST hold u.downloadMu (and must NOT hold processCtrl locks inside it).
func (u *Updater) installReleaseLocked(ctx context.Context, tag string) (*container.UpdateResult, string, error) {
	if updaterRuntimeGOOS != "linux" || (updaterRuntimeGOARCH != "amd64" && updaterRuntimeGOARCH != "arm64") {
		return nil, "", &ErrUpdateFailed{
			Stage: "fetch",
			Cause: fmt.Errorf("only linux/amd64 and linux/arm64 are supported (current runtime is %s/%s)", updaterRuntimeGOOS, updaterRuntimeGOARCH),
		}
	}

	result := &container.UpdateResult{
		Tag:       tag,
		ToVersion: tag,
	}

	log.Info("[Singbox Updater] fetching release", "owner", u.cfg.Owner, "repo", u.cfg.Repo, "tag", tag)
	release, err := u.releaseClient.FetchRelease(ctx, u.cfg.Owner, u.cfg.Repo, tag)
	if err != nil {
		return result, "", &ErrUpdateFailed{Stage: "fetch", Cause: err}
	}
	result.Tag = release.TagName
	result.ToVersion = release.TagName

	asset, err := pickSingboxArchiveAsset(release, updaterRuntimeGOARCH)
	if err != nil {
		return result, "", &ErrUpdateFailed{Stage: "fetch", Cause: err}
	}
	log.Info("[Singbox Updater] selected asset", "name", asset.Name)

	tmpArchive, err := os.CreateTemp(u.cfg.DownloadDir, "sing-box-archive-*.tar.gz")
	if err != nil {
		return result, "", &ErrUpdateFailed{Stage: "download", Cause: fmt.Errorf("create temp archive: %w", err)}
	}
	archivePath := tmpArchive.Name()
	_ = tmpArchive.Close()
	defer os.Remove(archivePath)

	if err := u.downloader.DownloadToFile(ctx, asset.URL, archivePath); err != nil {
		return result, "", &ErrUpdateFailed{Stage: "download", Cause: err}
	}

	if strings.TrimSpace(asset.Digest) != "" {
		expectedHex, err := parseSHA256Digest(asset.Digest)
		if err != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: err}
		}
		if err := tools.VerifyChecksum(archivePath, expectedHex); err != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: err}
		}
		result.ChecksumVerified = true
	} else if shaURL := findAssetURL(release, asset.Name+".sha256sum"); shaURL != "" {
		tmpSum, sumErr := os.CreateTemp(u.cfg.DownloadDir, "sing-box-sha256-*.txt")
		if sumErr != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: fmt.Errorf("create temp checksum file: %w", sumErr)}
		}
		sumPath := tmpSum.Name()
		_ = tmpSum.Close()
		defer os.Remove(sumPath)

		if err := u.downloader.DownloadToFile(ctx, shaURL, sumPath); err != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: fmt.Errorf("download checksum file: %w", err)}
		}
		expectedHex, err := extractChecksumFor(sumPath, asset.Name)
		if err != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: err}
		}
		if err := tools.VerifyChecksum(archivePath, expectedHex); err != nil {
			return result, "", &ErrUpdateFailed{Stage: "verify", Cause: err}
		}
		result.ChecksumVerified = true
	} else {
		log.Debugf("[Singbox Updater] no asset digest or .sha256sum for %s; skipping SHA256 verification", asset.Name)
	}

	extractedPath, err := extractSingboxTarGz(archivePath, u.cfg.DownloadDir)
	if err != nil {
		return result, "", &ErrUpdateFailed{Stage: "extract", Cause: err}
	}
	defer os.Remove(extractedPath)

	if err := os.MkdirAll(filepath.Dir(u.cfg.BinaryPath), 0755); err != nil {
		return result, "", &ErrUpdateFailed{Stage: "swap", Cause: fmt.Errorf("ensure binary dir: %w", err)}
	}
	u.swapMu.Lock()
	backupPath, err := u.swapper.SwapAtomic(u.cfg.BinaryPath, extractedPath)
	u.swapMu.Unlock()
	if err != nil {
		return result, "", &ErrUpdateFailed{Stage: "swap", Cause: err}
	}
	log.Info("[Singbox Updater] binary swapped", "backup", backupPath)
	return result, backupPath, nil
}

func (u *Updater) effectiveReadinessTimeout() time.Duration {
	if u.cfg.ReadinessTimeout > 0 {
		return u.cfg.ReadinessTimeout
	}
	return 10 * time.Second
}

func (u *Updater) restartFailure(ctx context.Context, restartErr error, backupPath string, wasRunning bool) error {
	u.swapMu.Lock()
	rbErr := u.swapper.Rollback(u.cfg.BinaryPath, backupPath)
	u.swapMu.Unlock()
	if rbErr != nil {
		log.Errorf("[Singbox Updater] rollback after restart failure also failed: restart=%v rollback=%v; check %s.bak",
			restartErr, rbErr, u.cfg.BinaryPath)
		return &ErrUpdateFailed{
			Stage:   "restart",
			Cause:   errors.Join(restartErr, fmt.Errorf("rollback failed: %w", rbErr)),
			Wrapped: ErrRestartFailed,
		}
	}

	if wasRunning && u.processCtrl != nil && !u.processCtrl.IsRunning() {
		if rbStartErr := u.processCtrl.Start(); rbStartErr != nil {
			restartErr = errors.Join(restartErr, fmt.Errorf("restart previous binary after rollback: %w", rbStartErr))
		} else {
			rbBaseCtx := ctx
			if rbBaseCtx == nil || rbBaseCtx.Err() != nil {
				rbBaseCtx = context.Background()
			}
			rbCtx, cancel := context.WithTimeout(rbBaseCtx, u.effectiveReadinessTimeout())
			rbReadyErr := u.processCtrl.WaitReady(rbCtx)
			cancel()
			if rbReadyErr != nil {
				if stopErr := u.processCtrl.Stop(); stopErr != nil {
					rbReadyErr = errors.Join(rbReadyErr, fmt.Errorf("stop rolled-back binary after readiness failure: %w", stopErr))
				}
				restartErr = errors.Join(restartErr, fmt.Errorf("wait ready on previous binary after rollback: %w", rbReadyErr))
			} else {
				log.Info("[Singbox Updater] restarted previous binary after rollback")
			}
		}
	}

	return &ErrUpdateFailed{Stage: "restart", Cause: restartErr, Wrapped: ErrRestartFailed}
}

func pickSingboxArchiveAsset(release *tools.GitHubRelease, arch string) (tools.GitHubAsset, error) {
	if release == nil {
		return tools.GitHubAsset{}, fmt.Errorf("nil release")
	}
	ver := strings.TrimPrefix(strings.TrimSpace(release.TagName), "v")
	if ver == "" {
		return tools.GitHubAsset{}, fmt.Errorf("release tag_name is empty")
	}
	expected := fmt.Sprintf("sing-box-%s-linux-%s.tar.gz", ver, arch)
	for _, a := range release.Assets {
		if a.Name == expected {
			if strings.TrimSpace(a.URL) == "" {
				return tools.GitHubAsset{}, fmt.Errorf("asset %q has empty download URL", expected)
			}
			return a, nil
		}
	}
	return tools.GitHubAsset{}, fmt.Errorf("no asset %q in release %s", expected, release.TagName)
}

func findAssetURL(release *tools.GitHubRelease, name string) string {
	for _, a := range release.Assets {
		if a.Name == name {
			return a.URL
		}
	}
	return ""
}

func parseSHA256Digest(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty sha256 digest")
	}
	if strings.Contains(s, ":") {
		prefix, rest, ok := strings.Cut(s, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(prefix), "sha256") {
			return "", fmt.Errorf("unsupported digest algorithm in %q (expected sha256:...)", raw)
		}
		s = strings.TrimSpace(rest)
	}
	decoded, err := hex.DecodeString(s)
	if err != nil || len(decoded) != 32 {
		return "", fmt.Errorf("invalid sha256 digest %q", raw)
	}
	return strings.ToLower(s), nil
}

func extractChecksumFor(path, assetName string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read checksums file: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "./")
		if name == assetName {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("checksums file has no entry for %q", assetName)
}

func validateTarEntryName(name string) error {
	if name == "" {
		return fmt.Errorf("empty tar entry name")
	}
	if strings.Contains(name, "\\") {
		return fmt.Errorf("invalid tar entry path %q", name)
	}
	if path.IsAbs(name) {
		return fmt.Errorf("absolute tar entry path %q not allowed", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return fmt.Errorf("path traversal in tar entry %q", name)
		}
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("path traversal in tar entry %q", name)
	}
	return nil
}

func extractSingboxTarGz(archivePath, downloadDir string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read tar entry: %w", err)
		}

		if err := validateTarEntryName(hdr.Name); err != nil {
			return "", err
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return "", fmt.Errorf("symlinks/hardlinks not permitted in archive (%q)", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		clean := path.Clean(hdr.Name)
		if path.Base(clean) != "sing-box" {
			continue
		}

		if hdr.Size < 0 || hdr.Size > maxExtractedBinarySize {
			return "", fmt.Errorf("sing-box binary size %d exceeds max %d bytes", hdr.Size, maxExtractedBinarySize)
		}

		tmp, err := os.CreateTemp(downloadDir, "sing-box-extracted-*")
		if err != nil {
			return "", fmt.Errorf("create temp extracted binary: %w", err)
		}
		tmpPath := tmp.Name()

		written, copyErr := io.Copy(tmp, io.LimitReader(tr, maxExtractedBinarySize+1))
		closeErr := tmp.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extract sing-box binary: %w", copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("close extracted binary: %w", closeErr)
		}
		if written == 0 {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extracted sing-box binary is empty")
		}
		if written > maxExtractedBinarySize {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extracted sing-box binary exceeds max %d bytes", maxExtractedBinarySize)
		}
		if err := os.Chmod(tmpPath, 0755); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("chmod extracted binary: %w", err)
		}
		return tmpPath, nil
	}

	return "", fmt.Errorf("sing-box binary not found in archive")
}

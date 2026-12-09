package singbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/tools"
)

type fakeReleaseClient struct {
	release *tools.GitHubRelease
	err     error
}

func (f *fakeReleaseClient) FetchRelease(_ context.Context, _, _, _ string) (*tools.GitHubRelease, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.release, nil
}

type fakeAssetDownloader struct {
	files map[string][]byte
	err   error
	mu    sync.Mutex
	calls []string
}

func (d *fakeAssetDownloader) DownloadToFile(_ context.Context, url, output string) error {
	d.mu.Lock()
	d.calls = append(d.calls, url)
	d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	data, ok := d.files[url]
	if !ok {
		return fmt.Errorf("unexpected download url %q", url)
	}
	return os.WriteFile(output, data, 0600)
}

type fakeProcessCtrl struct {
	running   atomic.Bool
	stopErr   error
	startErr  error
	readyErr  error
	stopCount atomic.Int32
	starts    atomic.Int32
}

func (p *fakeProcessCtrl) Start() error {
	p.starts.Add(1)
	if p.startErr != nil {
		return p.startErr
	}
	p.running.Store(true)
	return nil
}

func (p *fakeProcessCtrl) Stop() error {
	p.stopCount.Add(1)
	if p.stopErr != nil {
		return p.stopErr
	}
	p.running.Store(false)
	return nil
}

func (p *fakeProcessCtrl) IsRunning() bool { return p.running.Load() }

func (p *fakeProcessCtrl) WaitReady(_ context.Context) error { return p.readyErr }

type failingRollbackSwapper struct {
	inner       BinarySwapper
	rollbackErr error
}

func (s *failingRollbackSwapper) SwapAtomic(binaryPath, newBinaryPath string) (string, error) {
	return s.inner.SwapAtomic(binaryPath, newBinaryPath)
}

func (s *failingRollbackSwapper) Rollback(_, _ string) error { return s.rollbackErr }

type tarEntrySpec struct {
	name     string
	content  []byte
	typeflag byte
	linkname string
	size     int64
}

func buildTestTarGz(t *testing.T, entries ...tarEntrySpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		sz := int64(len(e.content))
		if e.size > 0 {
			sz = e.size
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0755,
			Size:     sz,
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeSymlink || tf == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%q): %v", e.name, err)
		}
		if tf == tar.TypeReg || tf == tar.TypeRegA {
			if _, err := tw.Write(e.content); err != nil {
				t.Fatalf("Write(%q): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzw.Close: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func withUpdaterRuntime(t *testing.T, goos, goarch string) {
	t.Helper()
	origOS, origArch := updaterRuntimeGOOS, updaterRuntimeGOARCH
	updaterRuntimeGOOS = goos
	updaterRuntimeGOARCH = goarch
	t.Cleanup(func() {
		updaterRuntimeGOOS = origOS
		updaterRuntimeGOARCH = origArch
	})
}

func TestNewUpdaterValidationAndDefaults(t *testing.T) {
	if _, err := NewUpdater(UpdaterConfig{}); err == nil {
		t.Fatal("expected error for empty BinaryPath")
	}
	u, err := NewUpdater(UpdaterConfig{
		BinaryPath:  filepath.Join(t.TempDir(), "sing-box"),
		DownloadDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	if u.cfg.Owner != "SagerNet" || u.cfg.Repo != "sing-box" {
		t.Fatalf("unexpected owner/repo defaults: %s/%s", u.cfg.Owner, u.cfg.Repo)
	}
}

func TestUpdaterRuntimeAndDryRunChecks(t *testing.T) {
	u, err := NewUpdater(UpdaterConfig{
		BinaryPath:  filepath.Join(t.TempDir(), "sing-box"),
		DownloadDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}

	withUpdaterRuntime(t, "linux", "amd64")
	res, err := u.Update(context.Background(), container.UpdateRequest{TargetTag: "v1.14.8", DryRun: true})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if res.Tag != "v1.14.8" || res.Restarted {
		t.Fatalf("unexpected DryRun result: %+v", res)
	}

	withUpdaterRuntime(t, "darwin", "arm64")
	if _, err := u.Update(context.Background(), container.UpdateRequest{}); err == nil {
		t.Fatal("expected error on non-linux runtime")
	}

	withUpdaterRuntime(t, "linux", "386")
	if _, err := u.Update(context.Background(), container.UpdateRequest{}); err == nil {
		t.Fatal("expected error on unsupported linux/386 runtime")
	}
}

func TestUpdaterDigestAndSha256SumAndArchSelection(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run("digest_"+arch, func(t *testing.T) {
			withUpdaterRuntime(t, "linux", arch)
			dir := t.TempDir()
			binPath := filepath.Join(dir, "sing-box")
			if err := os.WriteFile(binPath, []byte("old-binary"), 0755); err != nil {
				t.Fatalf("write old binary: %v", err)
			}

			newBin := []byte("#!/bin/sh\necho new-sing-box\n")
			archiveName := fmt.Sprintf("sing-box-1.14.8-linux-%s.tar.gz", arch)
			archiveData := buildTestTarGz(t,
				tarEntrySpec{name: "sing-box-1.14.8-linux-" + arch + "/LICENSE", content: []byte("MIT")},
				tarEntrySpec{name: "sing-box-1.14.8-linux-" + arch + "/sing-box", content: newBin},
			)
			archiveURL := "https://example.com/" + archiveName

			u, err := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
			if err != nil {
				t.Fatalf("NewUpdater: %v", err)
			}
			u.releaseClient = &fakeReleaseClient{
				release: &tools.GitHubRelease{
					TagName: "v1.14.8",
					Assets: []tools.GitHubAsset{
						{Name: archiveName, URL: archiveURL, Digest: "sha256:" + sha256Hex(archiveData)},
					},
				},
			}
			u.downloader = &fakeAssetDownloader{files: map[string][]byte{archiveURL: archiveData}}
			pc := &fakeProcessCtrl{}
			pc.running.Store(true)
			u.SetProcessController(pc)

			res, err := u.Update(context.Background(), container.UpdateRequest{TargetTag: "latest"})
			if err != nil {
				t.Fatalf("Update failed: %v", err)
			}
			if !res.ChecksumVerified || !res.Restarted || res.Tag != "v1.14.8" {
				t.Fatalf("unexpected UpdateResult: %+v", res)
			}
			got, err := os.ReadFile(binPath)
			if err != nil {
				t.Fatalf("read updated binary: %v", err)
			}
			if !bytes.Equal(got, newBin) {
				t.Fatalf("binary contents mismatch: got %q", string(got))
			}
		})
	}

	t.Run("sha256sum_fallback", func(t *testing.T) {
		withUpdaterRuntime(t, "linux", "amd64")
		dir := t.TempDir()
		binPath := filepath.Join(dir, "sing-box")
		newBin := []byte("binary-via-sha256sum")
		archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
		archiveData := buildTestTarGz(t, tarEntrySpec{name: "sing-box", content: newBin})
		sumData := []byte(fmt.Sprintf("%s  ./%s\n", sha256Hex(archiveData), archiveName))

		u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
		u.releaseClient = &fakeReleaseClient{
			release: &tools.GitHubRelease{
				TagName: "v1.14.8",
				Assets: []tools.GitHubAsset{
					{Name: archiveName, URL: "https://example.com/archive"},
					{Name: archiveName + ".sha256sum", URL: "https://example.com/sum"},
				},
			},
		}
		u.downloader = &fakeAssetDownloader{files: map[string][]byte{
			"https://example.com/archive": archiveData,
			"https://example.com/sum":     sumData,
		}}

		res, err := u.Update(context.Background(), container.UpdateRequest{RestartPolicy: container.RestartPolicyNever})
		if err != nil {
			t.Fatalf("Update failed: %v", err)
		}
		if !res.ChecksumVerified || res.Restarted {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
}

func TestUpdaterVerifyAndExtractSecurityRejections(t *testing.T) {
	withUpdaterRuntime(t, "linux", "amd64")
	archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"

	runCase := func(t *testing.T, digest string, archiveData []byte, wantStage string) {
		t.Helper()
		dir := t.TempDir()
		binPath := filepath.Join(dir, "sing-box")
		_ = os.WriteFile(binPath, []byte("original"), 0755)
		u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
		u.releaseClient = &fakeReleaseClient{
			release: &tools.GitHubRelease{
				TagName: "v1.14.8",
				Assets: []tools.GitHubAsset{
					{Name: archiveName, URL: "https://example.com/a.tar.gz", Digest: digest},
				},
			},
		}
		u.downloader = &fakeAssetDownloader{files: map[string][]byte{"https://example.com/a.tar.gz": archiveData}}

		_, err := u.Update(context.Background(), container.UpdateRequest{})
		if err == nil {
			t.Fatalf("expected error in stage %q, got nil", wantStage)
		}
		var uf *ErrUpdateFailed
		if !errors.As(err, &uf) || uf.Stage != wantStage {
			t.Fatalf("error = %v, want stage %q", err, wantStage)
		}
		got, _ := os.ReadFile(binPath)
		if string(got) != "original" {
			t.Fatalf("original binary altered to %q", string(got))
		}
	}

	goodArchive := buildTestTarGz(t, tarEntrySpec{name: "sing-box", content: []byte("ok")})
	runCase(t, "sha256:"+strings.Repeat("0", 64), goodArchive, "verify")
	runCase(t, "sha512:"+strings.Repeat("a", 128), goodArchive, "verify")

	traversalArchive := buildTestTarGz(t, tarEntrySpec{name: "../sing-box", content: []byte("evil")})
	runCase(t, "sha256:"+sha256Hex(traversalArchive), traversalArchive, "extract")

	absArchive := buildTestTarGz(t, tarEntrySpec{name: "/usr/bin/sing-box", content: []byte("evil")})
	runCase(t, "sha256:"+sha256Hex(absArchive), absArchive, "extract")

	symlinkArchive := buildTestTarGz(t, tarEntrySpec{name: "sing-box", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"})
	runCase(t, "sha256:"+sha256Hex(symlinkArchive), symlinkArchive, "extract")

	missingBinArchive := buildTestTarGz(t, tarEntrySpec{name: "README.md", content: []byte("no binary")})
	runCase(t, "sha256:"+sha256Hex(missingBinArchive), missingBinArchive, "extract")
}

func TestUpdaterRestartFailureRollbacksAndConcurrentSerialize(t *testing.T) {
	withUpdaterRuntime(t, "linux", "amd64")
	archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
	archiveData := buildTestTarGz(t, tarEntrySpec{name: "pkg/sing-box", content: []byte("new-bin")})
	digest := "sha256:" + sha256Hex(archiveData)

	for _, tc := range []struct {
		name        string
		pc          *fakeProcessCtrl
		failRB      bool
		wantRBError bool
	}{
		{"start_error_rollbacks", &fakeProcessCtrl{startErr: errors.New("boom start")}, false, false},
		{"ready_error_rollbacks", &fakeProcessCtrl{readyErr: errors.New("not ready")}, false, false},
		{"stop_error_rollbacks", &fakeProcessCtrl{stopErr: errors.New("cant stop")}, false, false},
		{"rollback_double_failure", &fakeProcessCtrl{startErr: errors.New("boom start")}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binPath := filepath.Join(dir, "sing-box")
			if err := os.WriteFile(binPath, []byte("old-bin"), 0755); err != nil {
				t.Fatalf("write old-bin: %v", err)
			}
			u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir, ReadinessTimeout: 200 * time.Millisecond})
			u.releaseClient = &fakeReleaseClient{
				release: &tools.GitHubRelease{
					TagName: "v1.14.8",
					Assets:  []tools.GitHubAsset{{Name: archiveName, URL: "https://example.com/a", Digest: digest}},
				},
			}
			u.downloader = &fakeAssetDownloader{files: map[string][]byte{"https://example.com/a": archiveData}}
			tc.pc.running.Store(true)
			u.SetProcessController(tc.pc)
			if tc.failRB {
				u.swapper = &failingRollbackSwapper{inner: tools.NewBinarySwapper(), rollbackErr: errors.New("rb failed")}
			}

			_, err := u.Update(context.Background(), container.UpdateRequest{})
			if !errors.Is(err, ErrRestartFailed) {
				t.Fatalf("expected ErrRestartFailed, got %v", err)
			}
			if tc.wantRBError {
				if !strings.Contains(err.Error(), "rollback failed") {
					t.Fatalf("expected rollback failure details in %q", err.Error())
				}
			} else {
				got, _ := os.ReadFile(binPath)
				if string(got) != "old-bin" {
					t.Fatalf("binary not rolled back: got %q", string(got))
				}
			}
		})
	}

	// Concurrent Update calls should serialize safely without failing.
	dir := t.TempDir()
	binPath := filepath.Join(dir, "sing-box")
	_ = os.WriteFile(binPath, []byte("old-bin"), 0755)
	u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir})
	u.releaseClient = &fakeReleaseClient{
		release: &tools.GitHubRelease{
			TagName: "v1.14.8",
			Assets:  []tools.GitHubAsset{{Name: archiveName, URL: "https://example.com/a", Digest: digest}},
		},
	}
	u.downloader = &fakeAssetDownloader{files: map[string][]byte{"https://example.com/a": archiveData}}

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := u.Update(context.Background(), container.UpdateRequest{RestartPolicy: container.RestartPolicyNever})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Update failed: %v", err)
		}
	}
}

type diskBinaryAwareProcessCtrl struct {
	binPath  string
	failBody string
	failMode string // "start" or "ready"
	running  atomic.Bool
	starts   atomic.Int32
	stops    atomic.Int32
}

func (p *diskBinaryAwareProcessCtrl) Start() error {
	p.starts.Add(1)
	if p.failMode == "start" {
		data, _ := os.ReadFile(p.binPath)
		if string(data) == p.failBody {
			return errors.New("new binary start boom")
		}
	}
	p.running.Store(true)
	return nil
}

func (p *diskBinaryAwareProcessCtrl) Stop() error {
	p.stops.Add(1)
	p.running.Store(false)
	return nil
}

func (p *diskBinaryAwareProcessCtrl) IsRunning() bool { return p.running.Load() }

func (p *diskBinaryAwareProcessCtrl) WaitReady(_ context.Context) error {
	if p.failMode == "ready" {
		data, _ := os.ReadFile(p.binPath)
		if string(data) == p.failBody {
			return errors.New("new binary never ready")
		}
	}
	return nil
}

func TestUpdaterRollbackRestartsPreviousBinary(t *testing.T) {
	withUpdaterRuntime(t, "linux", "amd64")
	archiveName := "sing-box-1.14.8-linux-amd64.tar.gz"
	archiveData := buildTestTarGz(t, tarEntrySpec{name: "pkg/sing-box", content: []byte("new-bin")})
	digest := "sha256:" + sha256Hex(archiveData)

	for _, failMode := range []string{"start", "ready"} {
		t.Run("restart_old_after_"+failMode+"_failure", func(t *testing.T) {
			dir := t.TempDir()
			binPath := filepath.Join(dir, "sing-box")
			if err := os.WriteFile(binPath, []byte("old-bin"), 0755); err != nil {
				t.Fatalf("write old-bin: %v", err)
			}
			u, _ := NewUpdater(UpdaterConfig{BinaryPath: binPath, DownloadDir: dir, ReadinessTimeout: 200 * time.Millisecond})
			u.releaseClient = &fakeReleaseClient{
				release: &tools.GitHubRelease{
					TagName: "v1.14.8",
					Assets:  []tools.GitHubAsset{{Name: archiveName, URL: "https://example.com/a", Digest: digest}},
				},
			}
			u.downloader = &fakeAssetDownloader{files: map[string][]byte{"https://example.com/a": archiveData}}

			pc := &diskBinaryAwareProcessCtrl{
				binPath:  binPath,
				failBody: "new-bin",
				failMode: failMode,
			}
			pc.running.Store(true)
			u.SetProcessController(pc)

			_, err := u.Update(context.Background(), container.UpdateRequest{})
			if !errors.Is(err, ErrRestartFailed) {
				t.Fatalf("expected ErrRestartFailed, got %v", err)
			}
			got, _ := os.ReadFile(binPath)
			if string(got) != "old-bin" {
				t.Fatalf("binary not rolled back: got %q", string(got))
			}
			if !pc.IsRunning() {
				t.Fatal("expected previously running process restarted with rolled-back binary")
			}
			if pc.starts.Load() != 2 {
				t.Fatalf("starts = %d, want 2 (failed new + restarted old)", pc.starts.Load())
			}
		})
	}
}

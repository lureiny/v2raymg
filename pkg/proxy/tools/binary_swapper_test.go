package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestSwapAtomic_TargetMissing_NoFakeBackup covers finding #3: when the target
// binary does not exist (first install), SwapAtomic must return an empty backup
// path — not a non-existent ".bak" — so a later Rollback does not strand the
// freshly-installed binary.
func TestSwapAtomic_TargetMissing_NoFakeBackup(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "app") // does NOT exist
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("NEW"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := NewBinarySwapper()
	backup, err := s.SwapAtomic(bin, src)
	if err != nil {
		t.Fatalf("SwapAtomic: %v", err)
	}
	if backup != "" {
		t.Fatalf("backup path must be empty when the target did not exist, got %q", backup)
	}
	if b, _ := os.ReadFile(bin); string(b) != "NEW" {
		t.Fatal("new binary was not installed at the target path")
	}

	// Rollback with the (empty) backup must NOT destroy the installed binary.
	_ = s.Rollback(bin, backup) // returns an error, but must preserve the binary
	if b, err := os.ReadFile(bin); err != nil || string(b) != "NEW" {
		t.Fatalf("rollback stranded the binary: err=%v content=%q", err, string(b))
	}
	if _, err := os.Stat(bin + ".new"); err == nil {
		t.Error("binary was moved to .new and stranded")
	}
}

// TestSwapAtomic_RollbackRestoresOld guards the happy path: with a real previous
// binary, Rollback restores it.
func TestSwapAtomic_RollbackRestoresOld(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("NEW"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := NewBinarySwapper()
	backup, err := s.SwapAtomic(bin, src)
	if err != nil || backup == "" {
		t.Fatalf("expected a real backup path, err=%v backup=%q", err, backup)
	}
	if b, _ := os.ReadFile(bin); string(b) != "NEW" {
		t.Fatal("new binary not installed")
	}
	if err := s.Rollback(bin, backup); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "OLD" {
		t.Fatalf("rollback did not restore the old binary, got %q", string(b))
	}
}

func TestSwapAtomic_EXDEVFallback_SuccessAndRollbackPreserved(t *testing.T) {
	dstDir := t.TempDir()
	srcDir := t.TempDir()

	bin := filepath.Join(dstDir, "xray")
	if err := os.WriteFile(bin, []byte("OLD-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "xray-new")
	if err := os.WriteFile(src, []byte("NEW-BINARY-PAYLOAD"), 0o751); err != nil {
		t.Fatal(err)
	}

	s := &BinarySwapper{
		renameFn: func(oldp, newp string) error {
			if filepath.Dir(oldp) != filepath.Dir(newp) {
				return &os.LinkError{Op: "rename", Old: oldp, New: newp, Err: syscall.EXDEV}
			}
			return os.Rename(oldp, newp)
		},
	}

	backup, err := s.SwapAtomic(bin, src)
	if err != nil {
		t.Fatalf("SwapAtomic across EXDEV failed: %v", err)
	}
	if backup != bin+".bak" {
		t.Fatalf("backup = %q, want %q", backup, bin+".bak")
	}

	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "NEW-BINARY-PAYLOAD" {
		t.Fatalf("installed binary content = (%q, %v), want NEW-BINARY-PAYLOAD", string(got), err)
	}
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if info.Mode().Perm() != 0o751 {
		t.Fatalf("installed binary mode = %o, want 0751", info.Mode().Perm())
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("expected source %q to be removed after EXDEV move swap, stat err=%v", src, err)
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in dstDir: %s", ent.Name())
		}
	}

	// Rollback must still restore the old binary.
	if err := s.Rollback(bin, backup); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "OLD-BINARY" {
		t.Fatalf("Rollback restored %q, want OLD-BINARY", string(b))
	}
}

func TestSwapAtomic_EXDEVFallback_ErrorCleansTempAndRestoresBackup(t *testing.T) {
	dstDir := t.TempDir()
	srcDir := t.TempDir()

	bin := filepath.Join(dstDir, "xray")
	if err := os.WriteFile(bin, []byte("OLD-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "xray-new")
	if err := os.WriteFile(src, []byte("NEW-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}

	renameErr := errors.New("simulated same-dir rename failure")
	s := &BinarySwapper{
		renameFn: func(oldp, newp string) error {
			if filepath.Dir(oldp) != filepath.Dir(newp) {
				return &os.LinkError{Op: "rename", Old: oldp, New: newp, Err: syscall.EXDEV}
			}
			// Fail only when renaming the staging temp file onto dst.
			if strings.Contains(filepath.Base(oldp), ".tmp-") {
				return renameErr
			}
			return os.Rename(oldp, newp)
		},
	}

	if _, err := s.SwapAtomic(bin, src); !errors.Is(err, renameErr) {
		t.Fatalf("expected simulated rename error, got: %v", err)
	}
	// Old binary must be restored from backup.
	if b, err := os.ReadFile(bin); err != nil || string(b) != "OLD-BINARY" {
		t.Fatalf("old binary not restored on EXDEV failure: content=%q err=%v", string(b), err)
	}
	// Staging temp file must be cleaned up.
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in dstDir after failure: %s", ent.Name())
		}
	}
}

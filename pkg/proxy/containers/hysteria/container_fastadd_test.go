package hysteria

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFastAddInbound_LegacyPath_Regression ensures Phase 5's mihomo hy2 work
// did not disturb the hysteria container's pre-existing FastAddInbound contract:
//
//   - Only the canonical defaultInboundTag ("hysteria-default") is accepted.
//   - The params map is intentionally ignored — hy2 protocol-level config
//     (password/obfs/up/down/...) lives in the container's HysteriaConfig
//     rather than per-inbound, and stage 5 is explicit about not changing
//     this. Phase 5 routed all new hy2 work through the mihomo container
//     instead, so the hysteria container stays a single-inbound legacy shape.
//   - inboundEnabled flips to true on success.
func TestFastAddInbound_LegacyPath_Regression(t *testing.T) {
	hc, err := NewHysteriaContainer(HysteriaConfig{
		Listen: "127.0.0.1",
		Port:   9443,
	})
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}

	// Default tag with no params should succeed (Phase 5 baseline).
	if err := hc.FastAddInbound(defaultInboundTag, nil); err != nil {
		t.Fatalf("FastAddInbound(default, nil): %v", err)
	}
	if !hc.inboundEnabled {
		t.Fatal("inboundEnabled should be true after FastAddInbound")
	}

	// Default tag with arbitrary params should still succeed; params are ignored.
	if err := hc.FastAddInbound(defaultInboundTag, map[string]any{
		"protocol":                "hysteria2",
		"port":                    uint32(443),
		"password":                "ignored-by-design",
		"obfs":                    "salamander",
		"this_key_does_not_exist": "and that's fine",
	}); err != nil {
		t.Fatalf("FastAddInbound(default, params): %v", err)
	}

	// Non-default tag rejected.
	if err := hc.FastAddInbound("some-other-tag", nil); err == nil {
		t.Fatal("FastAddInbound with non-default tag should be rejected")
	}
}

func TestFastAddInbound_CleansUpScratchCerts(t *testing.T) {
	dir := t.TempDir()
	hc, err := NewHysteriaContainer(HysteriaConfig{
		Listen:   "127.0.0.1",
		Port:     9443,
		CertFile: filepath.Join(dir, "cfg-cert.pem"),
		KeyFile:  filepath.Join(dir, "cfg-key.pem"),
	})
	if err != nil {
		t.Fatalf("NewHysteriaContainer: %v", err)
	}
	defer hc.Close()

	hcSibling, err := NewHysteriaContainer(HysteriaConfig{
		Listen: "127.0.0.1",
		Port:   9444,
	})
	if err != nil {
		t.Fatalf("NewHysteriaContainer sibling: %v", err)
	}
	defer hcSibling.Close()

	scratchDir := hc.CertScratchDir()
	if scratchDir == "" || filepath.Clean(scratchDir) == filepath.Clean(os.TempDir()) {
		t.Fatalf("expected exclusive non-TempDir CertScratchDir, got %q", scratchDir)
	}
	if siblingScratch := hcSibling.CertScratchDir(); siblingScratch == "" || siblingScratch == scratchDir {
		t.Fatalf("expected distinct CertScratchDir per container: %q vs %q", scratchDir, siblingScratch)
	}

	selfCert := filepath.Join(scratchDir, "ss-cert.pem")
	selfKey := filepath.Join(scratchDir, "ss-key.pem")
	if err := os.WriteFile(selfCert, []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selfKey, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fails because non-default tag: scratch self_signed certs inside CertScratchDir must be cleaned up.
	err = hc.FastAddInbound("not-default", map[string]any{
		"cert_source":     "self_signed",
		"cert_file":       selfCert,
		"certificateFile": selfCert,
		"key_file":        selfKey,
		"keyFile":         selfKey,
	})
	if err == nil {
		t.Fatal("expected error on non-default tag")
	}
	if _, err := os.Stat(selfCert); !os.IsNotExist(err) {
		t.Fatalf("expected self_signed scratch cert %s removed on failure, err=%v", selfCert, err)
	}
	if _, err := os.Stat(selfKey); !os.IsNotExist(err) {
		t.Fatalf("expected self_signed scratch key %s removed on failure, err=%v", selfKey, err)
	}

	// Sibling container / caller-supplied PEM paths outside hc.CertScratchDir() must NEVER be removed.
	siblingCert := filepath.Join(dir, "pem-deadbeef-cert.pem")
	siblingKey := filepath.Join(dir, "pem-deadbeef-key.pem")
	if err := os.WriteFile(siblingCert, []byte("sibling-cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingKey, []byte("sibling-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = hc.FastAddInbound("not-default", map[string]any{
		"cert_source": "pem",
		"cert_file":   siblingCert,
		"key_file":    siblingKey,
	})
	if err == nil {
		t.Fatal("expected error on non-default tag")
	}
	if _, err := os.Stat(siblingCert); err != nil {
		t.Fatalf("sibling/caller PEM cert outside CertScratchDir must not be removed: %v", err)
	}
	if _, err := os.Stat(siblingKey); err != nil {
		t.Fatalf("sibling/caller PEM key outside CertScratchDir must not be removed: %v", err)
	}

	// Container-configured CertFile/KeyFile must NEVER be removed even if inside scratchDir.
	hcProtected, err := NewHysteriaContainer(HysteriaConfig{
		Listen:   "127.0.0.1",
		Port:     9445,
		CertFile: filepath.Join(scratchDir, "protected-cfg-cert.pem"),
		KeyFile:  filepath.Join(scratchDir, "protected-cfg-key.pem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hcProtected.Close()
	protScratch := hcProtected.CertScratchDir()
	hcProtected.mu.Lock()
	hcProtected.cfg.CertFile = filepath.Join(protScratch, "protected-cfg-cert.pem")
	hcProtected.cfg.KeyFile = filepath.Join(protScratch, "protected-cfg-key.pem")
	hcProtected.mu.Unlock()
	_ = os.WriteFile(hcProtected.cfg.CertFile, []byte("cfg-cert"), 0o600)
	_ = os.WriteFile(hcProtected.cfg.KeyFile, []byte("cfg-key"), 0o600)
	_ = hcProtected.FastAddInbound("not-default", map[string]any{
		"cert_source": "pem",
		"cert_file":   hcProtected.cfg.CertFile,
		"key_file":    hcProtected.cfg.KeyFile,
	})
	if _, err := os.Stat(hcProtected.cfg.CertFile); err != nil {
		t.Fatalf("container-configured CertFile must not be removed: %v", err)
	}
	if _, err := os.Stat(hcProtected.cfg.KeyFile); err != nil {
		t.Fatalf("container-configured KeyFile must not be removed: %v", err)
	}

	// External cert_source="file" must NEVER be removed even if inside scratchDir.
	extCert := filepath.Join(scratchDir, "ext-cert.pem")
	extKey := filepath.Join(scratchDir, "ext-key.pem")
	_ = os.WriteFile(extCert, []byte("cert"), 0o600)
	_ = os.WriteFile(extKey, []byte("key"), 0o600)
	err = hc.FastAddInbound("not-default", map[string]any{
		"cert_source": "file",
		"cert_file":   extCert,
		"key_file":    extKey,
	})
	if err == nil {
		t.Fatal("expected error on non-default tag")
	}
	if _, err := os.Stat(extCert); err != nil {
		t.Fatalf("external cert_file should not be removed: %v", err)
	}
	if _, err := os.Stat(extKey); err != nil {
		t.Fatalf("external key_file should not be removed: %v", err)
	}
}

package params

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// ---------- fakes ----------

type fakeCertMgr struct {
	records map[string]*CertRecord
}

func (f *fakeCertMgr) GetCert(d string) *CertRecord {
	if f.records == nil {
		return nil
	}
	return f.records[d]
}

// ---------- credential fill ----------

func TestFillDefaults_VMess_FillsMissingUUID(t *testing.T) {
	p := map[string]any{}
	if err := FillDefaults(p, "vmess", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	got, _ := p["uuid"].(string)
	if _, err := uuid.Parse(got); err != nil {
		t.Fatalf("uuid not a valid UUIDv4 (%q): %v", got, err)
	}
}

func TestFillDefaults_VMess_KeepsExistingUUID(t *testing.T) {
	existing := uuid.NewString()
	p := map[string]any{"uuid": existing}
	if err := FillDefaults(p, "vmess", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["uuid"] != existing {
		t.Fatalf("existing uuid overwritten: got %q want %q", p["uuid"], existing)
	}
}

func TestFillDefaults_Shadowsocks_DefaultsPasswordAndCipher(t *testing.T) {
	p := map[string]any{}
	if err := FillDefaults(p, "shadowsocks", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	pw, _ := p["password"].(string)
	if pw == "" {
		t.Fatalf("password not filled")
	}
	if p["cipher"] != "2022-blake3-aes-256-gcm" {
		t.Fatalf("cipher default mismatch: got %v", p["cipher"])
	}
	if p["method"] != "2022-blake3-aes-256-gcm" {
		t.Fatalf("method alias default mismatch: got %v", p["method"])
	}
}

func TestFillDefaults_Shadowsocks_2022CipherProducesBase64Password(t *testing.T) {
	// SIP022 ciphers require a raw-key-material password encoded as standard
	// base64; a hex string is NOT a valid key for these ciphers.
	for _, tc := range []struct {
		cipher  string
		wantLen int
	}{
		{"2022-blake3-aes-256-gcm", 32},
		{"2022-blake3-aes-128-gcm", 16},
		{"2022-blake3-chacha20-poly1305", 32},
	} {
		t.Run(tc.cipher, func(t *testing.T) {
			p := map[string]any{"cipher": tc.cipher}
			if err := FillDefaults(p, "shadowsocks", nil, ""); err != nil {
				t.Fatalf("FillDefaults: %v", err)
			}
			if p["method"] != tc.cipher {
				t.Fatalf("method alias mismatch: got %v want %s", p["method"], tc.cipher)
			}
			pw, _ := p["password"].(string)
			if pw == "" {
				t.Fatalf("password not filled for %s", tc.cipher)
			}
			raw, err := base64.StdEncoding.DecodeString(pw)
			if err != nil {
				t.Fatalf("cipher %s: generated password %q is not valid standard base64: %v", tc.cipher, pw, err)
			}
			if len(raw) != tc.wantLen {
				t.Fatalf("cipher %s: decoded key length = %d, want %d", tc.cipher, len(raw), tc.wantLen)
			}
		})
	}
}

func TestFillDefaults_Shadowsocks_RejectsClassicCiphers(t *testing.T) {
	for _, classic := range []string{
		"aes-256-gcm",
		"aes-128-gcm",
		"chacha20-ietf-poly1305",
		"xchacha20-ietf-poly1305",
		"plain",
	} {
		t.Run(classic, func(t *testing.T) {
			p := map[string]any{"cipher": classic}
			err := FillDefaults(p, "shadowsocks", nil, "")
			if err == nil {
				t.Fatalf("expected classic cipher %q to be rejected", classic)
			}
			if !strings.Contains(err.Error(), "SS-2022-only") {
				t.Fatalf("error should mention SS-2022-only, got: %v", err)
			}
		})
	}
}

func TestFillDefaults_Shadowsocks_MethodCipherAliasesAndKeyValidation(t *testing.T) {
	t.Run("method alias populates cipher and 16B key", func(t *testing.T) {
		p := map[string]any{"method": "2022-blake3-aes-128-gcm"}
		if err := FillDefaults(p, "shadowsocks", nil, ""); err != nil {
			t.Fatalf("FillDefaults: %v", err)
		}
		if p["cipher"] != "2022-blake3-aes-128-gcm" || p["method"] != "2022-blake3-aes-128-gcm" {
			t.Fatalf("alias sync mismatch: cipher=%v method=%v", p["cipher"], p["method"])
		}
		pw, _ := p["password"].(string)
		raw, err := base64.StdEncoding.DecodeString(pw)
		if err != nil || len(raw) != 16 {
			t.Fatalf("expected 16B base64 password, got %q (len=%d, err=%v)", pw, len(raw), err)
		}
	})

	t.Run("conflicting cipher and method rejected without overwriting", func(t *testing.T) {
		p := map[string]any{
			"cipher": "2022-blake3-aes-128-gcm",
			"method": "2022-blake3-aes-256-gcm",
		}
		err := FillDefaults(p, "shadowsocks", nil, "")
		if err == nil || !strings.Contains(err.Error(), "conflicting") {
			t.Fatalf("expected conflicting alias error, got: %v", err)
		}
		if p["cipher"] != "2022-blake3-aes-128-gcm" || p["method"] != "2022-blake3-aes-256-gcm" {
			t.Fatalf("caller values must not be overwritten: %+v", p)
		}
	})

	t.Run("valid caller-supplied SS-2022 key preserved", func(t *testing.T) {
		key32 := base64.StdEncoding.EncodeToString(make([]byte, 32))
		p := map[string]any{
			"cipher":   "2022-blake3-chacha20-poly1305",
			"password": key32,
		}
		if err := FillDefaults(p, "shadowsocks", nil, ""); err != nil {
			t.Fatalf("FillDefaults: %v", err)
		}
		if p["password"] != key32 {
			t.Fatalf("caller password overwritten: got %v want %v", p["password"], key32)
		}
	})

	t.Run("invalid or wrong-length SS-2022 password rejected", func(t *testing.T) {
		key16 := base64.StdEncoding.EncodeToString(make([]byte, 16))
		for _, tc := range []struct {
			name   string
			cipher string
			pw     string
		}{
			{"non-base64", "2022-blake3-aes-256-gcm", "not-base64!"},
			{"too-short", "2022-blake3-aes-256-gcm", key16},
			{"too-long-for-128", "2022-blake3-aes-128-gcm", base64.StdEncoding.EncodeToString(make([]byte, 32))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := map[string]any{"cipher": tc.cipher, "password": tc.pw}
				if err := FillDefaults(p, "shadowsocks", nil, ""); err == nil {
					t.Fatalf("expected invalid SS-2022 key rejected for %s", tc.name)
				}
			})
		}
	})
}

func TestFillDefaults_Shadowsocks_SS_Alias(t *testing.T) {
	p := map[string]any{}
	if err := FillDefaults(p, "ss", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["cipher"] != "2022-blake3-aes-256-gcm" {
		t.Fatalf("ss alias should default cipher; got %v", p["cipher"])
	}
}

func TestFillDefaults_VLess_FillsMissingUUID(t *testing.T) {
	// Phase 1 (plan T-M-P1-10): vless now shares vmess's credential path
	// so parseVLESS's "uuid required" contract holds even when the caller
	// only supplies {protocol: vless, port: N}.
	p := map[string]any{}
	if err := FillDefaults(p, "vless", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	got, _ := p["uuid"].(string)
	if _, err := uuid.Parse(got); err != nil {
		t.Fatalf("vless uuid not a valid UUIDv4 (%q): %v", got, err)
	}
}

func TestFillDefaults_VLess_KeepsExistingUUID(t *testing.T) {
	existing := uuid.NewString()
	p := map[string]any{"uuid": existing}
	if err := FillDefaults(p, "vless", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["uuid"] != existing {
		t.Fatalf("existing uuid overwritten: got %q want %q", p["uuid"], existing)
	}
}

// ---------- trojan TLS gate ----------

func TestFillDefaults_Trojan_NoCertSource_Rejected(t *testing.T) {
	p := map[string]any{}
	err := FillDefaults(p, "trojan", nil, "")
	if err == nil {
		t.Fatalf("trojan without cert source must error")
	}
	// Password still fills even if TLS resolve fails? No — TLS check runs
	// after credential fill. Password should be present, then the error
	// originates from resolveCertSource. Assert the error mentions the
	// available sources so users know what to provide.
	if !strings.Contains(err.Error(), "cert_file") ||
		!strings.Contains(err.Error(), "domain") ||
		!strings.Contains(err.Error(), "self_signed") {
		t.Fatalf("error message should enumerate cert sources, got: %v", err)
	}
}

func TestFillDefaults_TrojanReality_DoesNotRequireCertSource(t *testing.T) {
	p := map[string]any{
		"protocol":              "trojan",
		"security":              "reality",
		"password":              "p",
		"reality_target":        "www.microsoft.com:443",
		"reality_server_names":  []string{"www.microsoft.com"},
		"reality_private_key":   "priv",
		"reality_public_key":    "pub",
		"reality_short_ids":     []string{"aabbccddeeff0011"},
		"grpc_service_name":     "TrojanTunnel",
		"utls_fingerprint":      "chrome",
		"skip_cert_verify":      true,
		"unrelated_passthrough": "kept",
	}
	if err := FillDefaults(p, "trojan", nil, t.TempDir()); err != nil {
		t.Fatalf("trojan+reality must not require cert source: %v", err)
	}
	if _, ok := p["cert_file"]; ok {
		t.Fatalf("trojan+reality should not materialise cert_file: %+v", p)
	}
	if p["password"] != "p" {
		t.Fatalf("existing password overwritten: %v", p["password"])
	}
}

// ---------- cert source 1: explicit paths ----------

func TestFillDefaults_Trojan_CertFileKeyFile_PassThrough(t *testing.T) {
	p := map[string]any{
		"cert_file": "/abs/cert.pem",
		"key_file":  "/abs/key.pem",
	}
	if err := FillDefaults(p, "trojan", nil, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["cert_file"] != "/abs/cert.pem" || p["key_file"] != "/abs/key.pem" {
		t.Fatalf("explicit paths must pass through unchanged")
	}
}

func TestFillDefaults_Trojan_UnpairedCertFileRejected(t *testing.T) {
	p := map[string]any{"cert_file": "/abs/cert.pem"}
	if err := FillDefaults(p, "trojan", nil, ""); err == nil {
		t.Fatalf("cert_file alone must be rejected")
	}
}

// ---------- cert source 2: PEM content ----------

func TestFillDefaults_Trojan_PEMContent_WrittenToScratch(t *testing.T) {
	dir := t.TempDir()
	// Use a valid-looking PEM block so the file content round-trips —
	// FillDefaults doesn't validate the PEM, but using real-shaped data
	// catches "we accidentally wrote the wrong string" bugs.
	certPEM, keyPEM, err := generateSelfSignedPEM("unit-test-cn")
	if err != nil {
		t.Fatalf("generate test cert: %v", err)
	}
	p := map[string]any{
		"certificate": certPEM,
		"key":         keyPEM,
	}
	if err := FillDefaults(p, "trojan", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	cf, _ := p["cert_file"].(string)
	kf, _ := p["key_file"].(string)
	if cf == "" || kf == "" {
		t.Fatalf("cert_file/key_file not populated: %v", p)
	}
	if !strings.HasPrefix(cf, dir) || !strings.HasPrefix(kf, dir) {
		t.Fatalf("cert files not under scratchDir: cf=%s kf=%s dir=%s", cf, kf, dir)
	}
	got, err := os.ReadFile(cf)
	if err != nil {
		t.Fatalf("read cert file: %v", err)
	}
	if string(got) != certPEM {
		t.Fatalf("cert content mismatch")
	}
}

func TestFillDefaults_Trojan_PEM_Unpaired_Rejected(t *testing.T) {
	p := map[string]any{"certificate": "just the cert"}
	err := FillDefaults(p, "trojan", nil, t.TempDir())
	if err == nil {
		t.Fatalf("unpaired certificate must be rejected")
	}
	p = map[string]any{"key": "just the key"}
	err = FillDefaults(p, "trojan", nil, t.TempDir())
	if err == nil {
		t.Fatalf("unpaired key must be rejected")
	}
}

func TestFillDefaults_Trojan_PEM_Idempotent(t *testing.T) {
	// Same PEM content → same file names (hashShort-based), so a second
	// fill doesn't multiply scratch files. This matters when FastAddInbound
	// is replayed during Restore.
	dir := t.TempDir()
	certPEM, keyPEM, _ := generateSelfSignedPEM("idem")
	p1 := map[string]any{"certificate": certPEM, "key": keyPEM}
	p2 := map[string]any{"certificate": certPEM, "key": keyPEM}
	if err := FillDefaults(p1, "trojan", nil, dir); err != nil {
		t.Fatal(err)
	}
	if err := FillDefaults(p2, "trojan", nil, dir); err != nil {
		t.Fatal(err)
	}
	if p1["cert_file"] != p2["cert_file"] {
		t.Fatalf("same PEM should hash to same cert_file: %v vs %v", p1["cert_file"], p2["cert_file"])
	}
}

// ---------- cert source 3: domain via CertManager ----------

func TestFillDefaults_Trojan_Domain_Resolved(t *testing.T) {
	mgr := &fakeCertMgr{records: map[string]*CertRecord{
		"example.com": {CertFile: "/cm/example.com/cert.pem", KeyFile: "/cm/example.com/key.pem"},
	}}
	p := map[string]any{"domain": "example.com"}
	if err := FillDefaults(p, "trojan", mgr, ""); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["cert_file"] != "/cm/example.com/cert.pem" {
		t.Fatalf("cert_file not from cert manager: %v", p["cert_file"])
	}
	if p["key_file"] != "/cm/example.com/key.pem" {
		t.Fatalf("key_file not from cert manager: %v", p["key_file"])
	}
}

func TestFillDefaults_Trojan_Domain_NoCertMgr_Rejected(t *testing.T) {
	p := map[string]any{"domain": "example.com"}
	err := FillDefaults(p, "trojan", nil, "")
	if err == nil || !strings.Contains(err.Error(), "CertManager") {
		t.Fatalf("domain without CertManager must produce a clear error; got: %v", err)
	}
}

func TestFillDefaults_Trojan_Domain_NotFound_Rejected(t *testing.T) {
	mgr := &fakeCertMgr{records: map[string]*CertRecord{}}
	p := map[string]any{"domain": "missing.example.com"}
	err := FillDefaults(p, "trojan", mgr, "")
	if err == nil || !strings.Contains(err.Error(), "no certificate found") {
		t.Fatalf("missing domain must error with clear message; got: %v", err)
	}
}

// ---------- cert source 4: self-signed ----------

func TestFillDefaults_Trojan_SelfSigned_GeneratesFiles(t *testing.T) {
	dir := t.TempDir()
	p := map[string]any{"self_signed": true, "server_name": "unit.example"}
	if err := FillDefaults(p, "trojan", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	cf, _ := p["cert_file"].(string)
	kf, _ := p["key_file"].(string)
	if cf == "" || kf == "" {
		t.Fatalf("self-signed did not populate cert_file/key_file")
	}
	if filepath.Dir(cf) != dir {
		t.Fatalf("self-signed cert not under scratchDir")
	}
	// Files must actually exist and be non-empty.
	if info, err := os.Stat(cf); err != nil || info.Size() == 0 {
		t.Fatalf("self-signed cert missing/empty: %v", err)
	}
	if info, err := os.Stat(kf); err != nil || info.Size() == 0 {
		t.Fatalf("self-signed key missing/empty: %v", err)
	}
}

func TestFillDefaults_Trojan_SelfSigned_DefaultCN(t *testing.T) {
	dir := t.TempDir()
	p := map[string]any{"self_signed": true}
	if err := FillDefaults(p, "trojan", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	cf, _ := p["cert_file"].(string)
	if !strings.Contains(cf, "localhost") {
		t.Fatalf("default CN should land in file name: %s", cf)
	}
}

// ---------- cert source priority ----------

func TestFillDefaults_Trojan_PathsWinOverPEM(t *testing.T) {
	dir := t.TempDir()
	// Caller gave both paths and PEM — paths win, PEM untouched and no
	// scratch file written.
	p := map[string]any{
		"cert_file":   "/trusted/cert.pem",
		"key_file":    "/trusted/key.pem",
		"certificate": "IGNORED",
		"key":         "IGNORED",
	}
	if err := FillDefaults(p, "trojan", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["cert_file"] != "/trusted/cert.pem" {
		t.Fatalf("paths should take priority, got %v", p["cert_file"])
	}
	// scratchDir should be empty since we didn't materialise anything.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("no scratch files should be written when paths win; got %d", len(entries))
	}
}

// ---------- non-TLS protocols ----------

func TestFillDefaults_VMess_NoCertRequired(t *testing.T) {
	// vmess is TLS-optional at the v2raymg layer (mihomo listener type
	// vmess doesn't require cert); resolveCertSource must not fire.
	p := map[string]any{}
	if err := FillDefaults(p, "vmess", nil, ""); err != nil {
		t.Fatalf("vmess should not require a cert source; got: %v", err)
	}
}

func TestFillDefaults_Shadowsocks_NoCertRequired(t *testing.T) {
	p := map[string]any{}
	if err := FillDefaults(p, "shadowsocks", nil, ""); err != nil {
		t.Fatalf("shadowsocks should not require a cert source; got: %v", err)
	}
}

func TestFillDefaults_NilParamsRejected(t *testing.T) {
	if err := FillDefaults(nil, "vmess", nil, ""); err == nil {
		t.Fatalf("nil params must error")
	}
}

// ---------- new protocol credential fill (plan T-M-P0-04) ----------

func TestFillDefaults_Hysteria2_FillsPassword(t *testing.T) {
	// Hy2 also requires TLS, so give it a cert source to exercise the
	// credential path in isolation.
	dir := t.TempDir()
	p := map[string]any{"self_signed": true, "server_name": "hy2.example"}
	if err := FillDefaults(p, "hysteria2", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	pw, _ := p["password"].(string)
	if pw == "" {
		t.Fatalf("hy2 password not filled")
	}
}

func TestFillDefaults_Hysteria2_KeepsExistingPassword(t *testing.T) {
	dir := t.TempDir()
	p := map[string]any{"password": "caller-secret", "self_signed": true}
	if err := FillDefaults(p, "hysteria2", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["password"] != "caller-secret" {
		t.Fatalf("password overwritten: %v", p["password"])
	}
}

func TestFillDefaults_Hysteria2_TLSRequired(t *testing.T) {
	// No cert source → must error via needsTLS → resolveCertSource gate.
	p := map[string]any{}
	if err := FillDefaults(p, "hysteria2", nil, ""); err == nil {
		t.Fatalf("hy2 without cert source must error (needsTLS)")
	}
}

func TestFillDefaults_TUIC_FillsUUIDAndPassword(t *testing.T) {
	dir := t.TempDir()
	p := map[string]any{"self_signed": true, "server_name": "tuic.example"}
	if err := FillDefaults(p, "tuic", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	id, _ := p["uuid"].(string)
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("tuic uuid not a valid UUID: %q (%v)", id, err)
	}
	pw, _ := p["password"].(string)
	if pw == "" {
		t.Fatalf("tuic password not filled")
	}
}

func TestFillDefaults_TUIC_KeepsCallerValues(t *testing.T) {
	dir := t.TempDir()
	existing := uuid.NewString()
	p := map[string]any{
		"uuid":        existing,
		"password":    "caller-pw",
		"self_signed": true,
	}
	if err := FillDefaults(p, "tuic", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	if p["uuid"] != existing || p["password"] != "caller-pw" {
		t.Fatalf("caller values overwritten: %+v", p)
	}
}

func TestFillDefaults_TUIC_TLSRequired(t *testing.T) {
	if err := FillDefaults(map[string]any{}, "tuic", nil, ""); err == nil {
		t.Fatalf("tuic without cert source must error (needsTLS)")
	}
}

func TestFillDefaults_AnyTLS_FillsPassword(t *testing.T) {
	dir := t.TempDir()
	p := map[string]any{"self_signed": true, "server_name": "anytls.example"}
	if err := FillDefaults(p, "anytls", nil, dir); err != nil {
		t.Fatalf("FillDefaults: %v", err)
	}
	pw, _ := p["password"].(string)
	if pw == "" {
		t.Fatalf("anytls password not filled")
	}
}

func TestFillDefaults_AnyTLS_TLSRequired(t *testing.T) {
	if err := FillDefaults(map[string]any{}, "anytls", nil, ""); err == nil {
		t.Fatalf("anytls without cert source must error (needsTLS)")
	}
}

// ---------- D4-1: self-signed path traversal & sanitization ----------

func TestFillDefaults_SelfSigned_SanitizesMaliciousCommonNames(t *testing.T) {
	cases := []struct {
		name string
		cn   string
	}{
		{"traversal", "../../../outside"},
		{"backslash_traversal", `..\..\outside`},
		{"wildcard", "*.example.com"},
		{"slash_injection", "evil.com/sub\\path"},
		{"spaces_and_nul", "bad name\x00.example"},
		{"dots_only", "..."},
	}

	seenCertBases := make(map[string]string)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scratchDir := t.TempDir()
			p := map[string]any{
				"self_signed": true,
				"server_name": tc.cn,
			}
			if err := FillDefaults(p, "trojan", nil, scratchDir); err != nil {
				t.Fatalf("FillDefaults(%q): %v", tc.cn, err)
			}
			cf, _ := p["cert_file"].(string)
			kf, _ := p["key_file"].(string)
			if cf == "" || kf == "" {
				t.Fatalf("expected cert_file/key_file populated")
			}
			if p["certificateFile"] != cf || p["keyFile"] != kf {
				t.Fatalf("aliases not synced: cf=%v/%v kf=%v/%v", cf, p["certificateFile"], kf, p["keyFile"])
			}

			// Assert files stay strictly inside scratchDir.
			for _, f := range []string{cf, kf} {
				if filepath.Dir(f) != filepath.Clean(scratchDir) {
					t.Fatalf("file %q escaped scratchDir %q", f, scratchDir)
				}
				rel, err := filepath.Rel(filepath.Clean(scratchDir), f)
				if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
					t.Fatalf("filepath.Rel(%q, %q) = (%q, %v)", scratchDir, f, rel, err)
				}
				base := filepath.Base(f)
				if strings.ContainsAny(base, `/\ *`+"\x00") || strings.Contains(base, "..") {
					t.Fatalf("unsafe filename %q for CN %q", base, tc.cn)
				}
			}

			// Verify original commonName is preserved inside X.509 cert metadata.
			pemBytes, err := os.ReadFile(cf)
			if err != nil {
				t.Fatalf("read cert: %v", err)
			}
			block, _ := pem.Decode(pemBytes)
			if block == nil {
				t.Fatalf("invalid PEM in %s", cf)
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatalf("ParseCertificate: %v", err)
			}
			if cert.Subject.CommonName != tc.cn {
				t.Errorf("X.509 CommonName = %q, want %q", cert.Subject.CommonName, tc.cn)
			}

			// Ensure scrubbed prefix differs across distinct malicious CNs.
			base := filepath.Base(cf)
			prefix := base[:strings.LastIndex(base[:len(base)-len("-cert.pem")], "-")]
			if prev, dup := seenCertBases[prefix]; dup {
				t.Errorf("scrubbed prefix %q collided between %q and %q", prefix, prev, tc.cn)
			}
			seenCertBases[prefix] = tc.cn
		})
	}
}

func TestFillDefaults_SelfSigned_ScrubbedWildcardsDoNotCollide(t *testing.T) {
	a := sanitizeCertLabel("*.example.com")
	b := sanitizeCertLabel("?.example.com")
	c := sanitizeCertLabel("example.com")
	if a == b || a == c || b == c {
		t.Fatalf("labels should be distinct: a=%q b=%q c=%q", a, b, c)
	}
	if !strings.HasPrefix(a, "example.com-") || c != "example.com" {
		t.Fatalf("unexpected labels: wildcard=%q plain=%q", a, c)
	}
}

// ---------- D3-3 / D4-7: Cert aliases and non-TLS self-signed guard ----------

func TestFillDefaults_CertFileAliases(t *testing.T) {
	t.Run("certificateFile_keyFile_populates_snake_case", func(t *testing.T) {
		dir := t.TempDir()
		p := map[string]any{
			"certificateFile": "/abs/cert.pem",
			"keyFile":         "/abs/key.pem",
			"self_signed":     true, // explicit paths must win without writing self-signed
		}
		if err := FillDefaults(p, "trojan", nil, dir); err != nil {
			t.Fatalf("FillDefaults: %v", err)
		}
		if p["cert_file"] != "/abs/cert.pem" || p["key_file"] != "/abs/key.pem" {
			t.Fatalf("snake_case aliases missing: %+v", p)
		}
		if p["cert_source"] != "file" {
			t.Fatalf("cert_source = %v, want file", p["cert_source"])
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Fatalf("expected no scratch files when explicit paths supplied, got %d", len(entries))
		}
	})

	t.Run("cert_file_key_file_populates_camel_case", func(t *testing.T) {
		p := map[string]any{
			"cert_file": "/abs/cert.pem",
			"key_file":  "/abs/key.pem",
		}
		if err := FillDefaults(p, "trojan", nil, ""); err != nil {
			t.Fatalf("FillDefaults: %v", err)
		}
		if p["certificateFile"] != "/abs/cert.pem" || p["keyFile"] != "/abs/key.pem" {
			t.Fatalf("camelCase aliases missing: %+v", p)
		}
	})

	t.Run("conflicting_cert_aliases_rejected", func(t *testing.T) {
		p := map[string]any{
			"cert_file":       "/a/cert.pem",
			"certificateFile": "/b/cert.pem",
			"key_file":        "/a/key.pem",
		}
		err := FillDefaults(p, "trojan", nil, "")
		if err == nil || !strings.Contains(err.Error(), "conflicting") {
			t.Fatalf("expected conflicting error, got: %v", err)
		}
		if p["cert_file"] != "/a/cert.pem" || p["certificateFile"] != "/b/cert.pem" {
			t.Fatalf("caller values must not be overwritten")
		}
	})
}

func TestFillDefaults_NonTLSSkipsSelfSignedGeneration(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		params   map[string]any
	}{
		{
			name:     "shadowsocks_with_self_signed_and_tls",
			protocol: "shadowsocks",
			params:   map[string]any{"self_signed": true, "security": "tls"},
		},
		{
			name:     "ss_with_self_signed",
			protocol: "ss",
			params:   map[string]any{"self_signed": true},
		},
		{
			name:     "vless_security_none_with_self_signed",
			protocol: "vless",
			params:   map[string]any{"security": "none", "self_signed": true},
		},
		{
			name:     "vless_security_reality_with_self_signed",
			protocol: "vless",
			params:   map[string]any{"security": "reality", "self_signed": true},
		},
		{
			name:     "vmess_security_none_with_self_signed",
			protocol: "vmess",
			params:   map[string]any{"security": "none", "self_signed": true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := FillDefaults(tc.params, tc.protocol, nil, dir); err != nil {
				t.Fatalf("FillDefaults: %v", err)
			}
			if _, ok := tc.params["cert_file"]; ok {
				t.Fatalf("non-TLS inbound should not get cert_file: %+v", tc.params)
			}
			if _, ok := tc.params["certificateFile"]; ok {
				t.Fatalf("non-TLS inbound should not get certificateFile: %+v", tc.params)
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Fatalf("stray self-signed files written for non-TLS inbound: %v", entries)
			}
		})
	}
}

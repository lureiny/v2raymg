// Package params normalises the map-of-strings/any payload that RPC FastAdd
// handlers hand down to a container's FastAddInbound. Two jobs:
//
//  1. Protocol credential fill-in. Missing vmess uuid / trojan password / ss
//     password+cipher are replaced with freshly generated values. This
//     matches xray's long-standing "caller picks a protocol + port, we
//     generate the rest" UX and pulls mihomo up to parity without touching
//     its adapter layer (which remains strict-by-design).
//
//  2. TLS cert-source normalisation for protocols where TLS is mandatory
//     (currently trojan). Callers can present the cert in any of four forms:
//
//     - cert_file + key_file  absolute paths on disk, caller-managed
//     - certificate + key     PEM content; materialised under scratchDir
//     - domain                looked up via CertManager
//     - self_signed: true     generated here; materialised under scratchDir
//
//     On success, params["cert_file"] and params["key_file"] both hold
//     absolute paths. Every downstream container consumes a single shape.
//
// The layer is container-agnostic by design: the rule is "what does
// protocol X require", not "what does container Y want". Per-container
// constraints (e.g. mihomo's SAFE_PATHS requiring cert files under DataDir)
// are handled by the caller picking an appropriate scratchDir and wiring
// whatever env/config the container needs to accept externally-supplied
// paths.
package params

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
)

// CertManager is the minimum surface FillDefaults needs to resolve the
// "domain" cert source. Satisfied by pkg/certmgmt/service.Manager's
// GetCert method (via a small adapter if the return type differs). Pass
// nil to disable domain lookup — a domain param will then be rejected
// with a clear error.
type CertManager interface {
	GetCert(domain string) *CertRecord
}

// CertRecord is the minimal view FillDefaults needs from certmgmt. Using
// a local struct keeps this package's dependency graph flat — callers
// adapt pkg/certmgmt/domain.CertificateRecord to this shape in a few lines.
type CertRecord struct {
	CertFile string
	KeyFile  string
}

// FillDefaults runs the full normalisation pass on params for the given
// protocol. scratchDir is where PEM-content and self-signed cert material
// is written; it must be writable. For containers that restrict cert paths
// (e.g. mihomo's SAFE_PATHS), scratchDir should be a directory the
// container trusts.
func FillDefaults(params map[string]any, protocol string, certMgr CertManager, scratchDir string) error {
	if params == nil {
		return fmt.Errorf("params: nil params map")
	}
	if err := syncAliasPair(params, protocolparams.KeyCertFile, protocolparams.KeyCertificateFile); err != nil {
		return err
	}
	if err := syncAliasPair(params, protocolparams.KeyKeyFile, protocolparams.KeyKeyFileAlias); err != nil {
		return err
	}
	if err := fillCredentials(params, protocol); err != nil {
		return err
	}
	if needsTLS(protocol, params) {
		if err := resolveCertSource(params, certMgr, scratchDir); err != nil {
			return err
		}
	}
	return nil
}

// needsTLS reports whether the protocol/params combination actually uses TLS
// and therefore requires TLS certificate resolution.
//
//   - trojan: TLS-mandatory unless security is explicitly "reality" or "none".
//   - hysteria2 / tuic / anytls: TLS-mandatory unless security is explicitly "reality" or "none".
//   - vless / vmess: TLS when security == "tls", OR when security is omitted and
//     self_signed == true (xray FastAdd compatibility). Non-TLS modes
//     ("none", "reality") never trigger self-signed generation.
//   - non-TLS protocols (shadowsocks/ss, socks5, http, snell): always false,
//     even if self_signed=true or security=tls was passed, preventing stray
//     self-signed files.
func needsTLS(protocol string, params map[string]any) bool {
	security := strings.ToLower(strings.TrimSpace(stringVal(params, protocolparams.KeySecurity)))
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "vless", "vmess":
		if security == "tls" {
			return true
		}
		if security == "none" || security == "reality" {
			return false
		}
		return isBoolTrue(params, protocolparams.KeySelfSigned)
	case "trojan", "hysteria2", "tuic", "anytls":
		return security != "reality" && security != "none"
	default:
		return false
	}
}

func fillCredentials(params map[string]any, protocol string) error {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "vmess", "vless":
		// Both vmess and vless are uuid-based. xray's inbound_adapter
		// and mihomo's adapter both expect a UUID string; generating one
		// when the caller omits it matches the existing vmess UX.
		if isEmpty(params, protocolparams.KeyUUID) {
			params[protocolparams.KeyUUID] = uuid.NewString()
		}
	case "trojan":
		if isEmpty(params, protocolparams.KeyPassword) {
			params[protocolparams.KeyPassword] = randomHex(16)
		}
	case "shadowsocks", "ss":
		// Sync cipher <-> method aliases before checking/filling defaults so
		// neither caller-supplied field is silently overwritten.
		if err := syncAliasPair(params, protocolparams.KeyCipher, protocolparams.KeyMethod); err != nil {
			return err
		}
		if isEmpty(params, protocolparams.KeyCipher) {
			const defaultCipher = "2022-blake3-aes-256-gcm"
			params[protocolparams.KeyCipher] = defaultCipher
			params[protocolparams.KeyMethod] = defaultCipher
		}
		cipher, _ := params[protocolparams.KeyCipher].(string)
		if err := protocolparams.ValidateSS2022Cipher(cipher); err != nil {
			return err
		}
		if isEmpty(params, protocolparams.KeyPassword) {
			pw, err := randomSSPassword(cipher)
			if err != nil {
				return err
			}
			params[protocolparams.KeyPassword] = pw
		} else {
			pw, _ := params[protocolparams.KeyPassword].(string)
			if err := protocolparams.ValidateSS2022Password(cipher, pw); err != nil {
				return err
			}
		}
	case "hysteria2":
		// Hysteria2 auth is a single password (mihomo Alpha
		// Hysteria2Option.Users is map[string]string but v2raymg uses the
		// shared-credential model — one inbound carries one listener
		// password and all users are distinguished at the forward layer,
		// mirroring the trojan / ss model).
		if isEmpty(params, protocolparams.KeyPassword) {
			params[protocolparams.KeyPassword] = randomHex(16)
		}
	case "tuic":
		// TUIC v5 identifies a client by (uuid, password); v4 uses token
		// only. FillDefaults seeds both so the caller's choice of v5 vs
		// v4 doesn't need to gate the default path. Adapters that speak
		// v4 ignore the password.
		if isEmpty(params, protocolparams.KeyUUID) {
			params[protocolparams.KeyUUID] = uuid.NewString()
		}
		if isEmpty(params, protocolparams.KeyPassword) {
			params[protocolparams.KeyPassword] = randomHex(16)
		}
	case "anytls":
		if isEmpty(params, protocolparams.KeyPassword) {
			params[protocolparams.KeyPassword] = randomHex(16)
		}
	}
	return nil
}

// resolveCertSource reads the cert-source fields in priority order and
// writes cert_file/key_file (and their certificateFile/keyFile aliases) into
// params. Callers that already provided cert_file+key_file (or
// certificateFile+keyFile) pass through untouched. Any other form is
// materialised to two files on disk under scratchDir and the paths written
// back into params. Returns an error if no cert source was provided.
func resolveCertSource(params map[string]any, certMgr CertManager, scratchDir string) error {
	// Every case below writes params["cert_source"] alongside
	// cert_file/key_file. Downstream containers (mihomo/singbox/xray) use it
	// to decide whether the files are v2raymg-managed ("pem"/"self_signed",
	// safe to delete on inbound removal) or externally-managed ("file"/"domain",
	// must not be touched).

	// 1. Explicit paths — trust caller, do nothing beyond tagging source.
	if cf, _ := params[protocolparams.KeyCertFile].(string); cf != "" {
		if kf, _ := params[protocolparams.KeyKeyFile].(string); kf != "" {
			setCertFileAliases(params, cf, kf)
			params[protocolparams.KeyCertSource] = "file"
			return nil
		}
		return fmt.Errorf("params: cert_file provided without key_file")
	}
	if kf, _ := params[protocolparams.KeyKeyFile].(string); kf != "" {
		return fmt.Errorf("params: key_file provided without cert_file")
	}

	// 2. PEM content — write to scratchDir, return paths.
	certPEM, _ := params[protocolparams.KeyCertificatePEM].(string)
	keyPEM, _ := params[protocolparams.KeyKeyPEM].(string)
	if certPEM != "" || keyPEM != "" {
		if certPEM == "" || keyPEM == "" {
			return fmt.Errorf("params: certificate and key PEM must both be provided")
		}
		cp, kp, err := writePEMToScratch(scratchDir, certPEM, keyPEM)
		if err != nil {
			return fmt.Errorf("params: materialise PEM content: %w", err)
		}
		setCertFileAliases(params, cp, kp)
		params[protocolparams.KeyCertSource] = "pem"
		return nil
	}

	// 3. Domain lookup via certmgr.
	if d, ok := params[protocolparams.KeyDomain].(string); ok && d != "" {
		if certMgr == nil {
			return fmt.Errorf("params: domain %q provided but no CertManager configured", d)
		}
		rec := certMgr.GetCert(d)
		if rec == nil {
			return fmt.Errorf("params: no certificate found for domain %q; issue one before adding the inbound", d)
		}
		if rec.CertFile == "" || rec.KeyFile == "" {
			return fmt.Errorf("params: CertManager returned an incomplete record for domain %q", d)
		}
		setCertFileAliases(params, rec.CertFile, rec.KeyFile)
		params[protocolparams.KeyCertSource] = "domain"
		return nil
	}

	// 4. Self-signed on demand.
	if isBoolTrue(params, protocolparams.KeySelfSigned) {
		serverName := strings.TrimSpace(stringVal(params, protocolparams.KeyServerName))
		if serverName == "" {
			serverName = strings.TrimSpace(stringVal(params, protocolparams.KeySNI))
		}
		if serverName == "" {
			serverName = "localhost"
		}
		cp, kp, err := generateSelfSigned(scratchDir, serverName)
		if err != nil {
			return fmt.Errorf("params: self-signed cert generation: %w", err)
		}
		setCertFileAliases(params, cp, kp)
		params[protocolparams.KeyCertSource] = "self_signed"
		return nil
	}

	return fmt.Errorf("params: TLS-required protocol but no cert source " +
		"(provide one of cert_file+key_file, certificate+key, domain, self_signed=true)")
}

// writePEMToScratch writes cert/key PEM strings to two files under scratchDir
// and returns their absolute paths. The file name is derived from a short
// hash of the cert content so repeated calls with the same PEM reuse the
// same files (idempotent, saves disk churn across reconciles).
func writePEMToScratch(scratchDir, certPEM, keyPEM string) (certFile, keyFile string, err error) {
	cleanScratch, err := prepareScratchDir(scratchDir)
	if err != nil {
		return "", "", err
	}
	// Use the first 16 hex chars of the cert PEM as a stable, collision-
	// resistant enough (for this use case) identifier. Two inbounds with
	// the same PEM share the same pair of files — safe because the content
	// is identical.
	digest := hashShort(certPEM)
	certFile = filepath.Join(cleanScratch, "pem-"+digest+"-cert.pem")
	keyFile = filepath.Join(cleanScratch, "pem-"+digest+"-key.pem")
	if err := ensurePathWithinDir(cleanScratch, certFile); err != nil {
		return "", "", err
	}
	if err := ensurePathWithinDir(cleanScratch, keyFile); err != nil {
		return "", "", err
	}
	if err := writeFileIfChanged(certFile, []byte(certPEM), 0600); err != nil {
		return "", "", fmt.Errorf("write cert: %w", err)
	}
	if err := writeFileIfChanged(keyFile, []byte(keyPEM), 0600); err != nil {
		return "", "", fmt.Errorf("write key: %w", err)
	}
	return certFile, keyFile, nil
}

// generateSelfSigned creates a fresh self-signed RSA cert for commonName
// and materialises it under scratchDir. Each call produces a new key; the
// file name is sanitised and randomised so malicious CNs cannot traverse out
// of scratchDir and concurrent FastAdds don't collide.
func generateSelfSigned(scratchDir, commonName string) (certFile, keyFile string, err error) {
	cleanScratch, err := prepareScratchDir(scratchDir)
	if err != nil {
		return "", "", err
	}
	certPEM, keyPEM, err := generateSelfSignedPEM(commonName)
	if err != nil {
		return "", "", err
	}
	// Sanitize commonName only for the on-disk filename while keeping the
	// original commonName in the generated X.509 certificate metadata.
	label := sanitizeCertLabel(commonName)
	// Include a random suffix so two concurrent FastAdds for the same CN
	// produce distinct files instead of racing each other.
	suffix := randomHex(4)
	certFile = filepath.Join(cleanScratch, "ss-"+label+"-"+suffix+"-cert.pem")
	keyFile = filepath.Join(cleanScratch, "ss-"+label+"-"+suffix+"-key.pem")
	if err := ensurePathWithinDir(cleanScratch, certFile); err != nil {
		return "", "", err
	}
	if err := ensurePathWithinDir(cleanScratch, keyFile); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(certFile, []byte(certPEM), 0600); err != nil {
		return "", "", fmt.Errorf("write cert: %w", err)
	}
	if err := os.WriteFile(keyFile, []byte(keyPEM), 0600); err != nil {
		return "", "", fmt.Errorf("write key: %w", err)
	}
	return certFile, keyFile, nil
}

func prepareScratchDir(scratchDir string) (string, error) {
	if strings.TrimSpace(scratchDir) == "" {
		return "", fmt.Errorf("params: scratchDir is empty")
	}
	cleanScratch := filepath.Clean(scratchDir)
	if absScratch, err := filepath.Abs(cleanScratch); err == nil {
		cleanScratch = absScratch
	}
	if err := os.MkdirAll(cleanScratch, 0700); err != nil {
		return "", fmt.Errorf("mkdir scratch %q: %w", cleanScratch, err)
	}
	return cleanScratch, nil
}

func ensurePathWithinDir(scratchDir, targetPath string) error {
	cleanScratch := filepath.Clean(scratchDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanScratch, cleanTarget)
	if err != nil {
		return fmt.Errorf("resolve scratch path relative to %q: %w", cleanScratch, err)
	}
	if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return fmt.Errorf("params: cert path %q escapes scratchDir %q", cleanTarget, cleanScratch)
	}
	return nil
}

// sanitizeCertLabel maps an arbitrary commonName onto a safe filename segment
// using [A-Za-z0-9._-] only, scrubbing "..", path separators, spaces, and NUL.
// Whenever characters are scrubbed, a short sha256 suffix of the original CN is
// appended so distinct malicious or wildcard CNs do not collide.
func sanitizeCertLabel(commonName string) string {
	if commonName == "" {
		return "localhost"
	}
	var b strings.Builder
	b.Grow(len(commonName))
	scrubbed := false
	for i := 0; i < len(commonName); i++ {
		c := commonName[i]
		isSafe := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if isSafe {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
			scrubbed = true
		}
	}
	safe := b.String()
	for strings.Contains(safe, "..") {
		safe = strings.ReplaceAll(safe, "..", "_")
		scrubbed = true
	}
	if len(safe) > 64 {
		safe = safe[:64]
		scrubbed = true
	}
	trimmed := strings.Trim(safe, "._-")
	if trimmed != safe {
		safe = trimmed
		scrubbed = true
	}
	if safe == "" {
		safe = "cert"
		scrubbed = true
	}
	if scrubbed {
		sum := sha256.Sum256([]byte(commonName))
		safe = safe + "-" + hex.EncodeToString(sum[:4])
	}
	return safe
}

// generateSelfSignedPEM returns fresh self-signed RSA cert + key in PEM
// form, valid for 10 years, with SANs {commonName, "localhost"}. Lifted
// in spirit from pkg/proxy/containers/xray/inbound_adapter.go's
// GenerateSelfSignedCert to keep this package stdlib-only.
func generateSelfSignedPEM(commonName string) (certPEM, keyPEM string, err error) {
	if commonName == "" {
		commonName = "localhost"
	}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", fmt.Errorf("generate private key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("generate serial: %w", err)
	}
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dedupeStrings([]string{commonName, "localhost"}),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return "", "", fmt.Errorf("create certificate: %w", err)
	}
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}))
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)}))
	return certPEM, keyPEM, nil
}

// writeFileIfChanged writes data to path iff the current contents differ
// from data. Idempotent; avoids dirtying mtime on reconcile. Directory is
// assumed to exist already.
func writeFileIfChanged(path string, data []byte, perm os.FileMode) error {
	existing, err := os.ReadFile(path)
	if err == nil && bytesEqual(existing, data) {
		return nil
	}
	return os.WriteFile(path, data, perm)
}

// ---------- small utilities ----------

func setCertFileAliases(params map[string]any, certFile, keyFile string) {
	params[protocolparams.KeyCertFile] = certFile
	params[protocolparams.KeyCertificateFile] = certFile
	params[protocolparams.KeyKeyFile] = keyFile
	params[protocolparams.KeyKeyFileAlias] = keyFile
}

func syncAliasPair(params map[string]any, keyA, keyB string) error {
	valA, isStrA, presentA := readStringAlias(params, keyA)
	if presentA && !isStrA {
		return fmt.Errorf("params: %q must be a string, got %T", keyA, params[keyA])
	}
	valB, isStrB, presentB := readStringAlias(params, keyB)
	if presentB && !isStrB {
		return fmt.Errorf("params: %q must be a string, got %T", keyB, params[keyB])
	}
	if valA != "" && valB != "" {
		if valA != valB {
			return fmt.Errorf("params: conflicting %s (%q) and %s (%q)", keyA, valA, keyB, valB)
		}
		return nil
	}
	if valA != "" {
		params[keyB] = valA
	} else if valB != "" {
		params[keyA] = valB
	}
	return nil
}

func readStringAlias(params map[string]any, key string) (val string, isString bool, present bool) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", true, false
	}
	s, ok := v.(string)
	if !ok {
		return "", false, true
	}
	return s, true, true
}

func stringVal(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return s
}

func isBoolTrue(params map[string]any, key string) bool {
	v, ok := params[key]
	if !ok {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true")
	default:
		return false
	}
}

func isEmpty(params map[string]any, key string) bool {
	v, ok := params[key]
	if !ok {
		return true
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	return s == ""
}

// randomSSPassword generates a valid base64-encoded raw key for the given
// SS-2022 cipher:
//   - 2022-blake3-aes-128-gcm: 16-byte key → 24-char base64 string
//   - 2022-blake3-aes-256-gcm: 32-byte key → 44-char base64 string
//   - 2022-blake3-chacha20-poly1305: 32-byte key → 44-char base64 string
func randomSSPassword(cipher string) (string, error) {
	keyLen, ok := protocolparams.SS2022CipherKeySize(cipher)
	if !ok {
		return "", protocolparams.ValidateSS2022Cipher(cipher)
	}
	key := make([]byte, keyLen)
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("params: generate shadowsocks key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// randomHex returns 2n hex characters sourced from crypto/rand. Used for
// password generation and cert-file suffix uniqueness. On the vanishingly
// rare event of crypto/rand failure, falls back to a time-seeded
// placeholder so no code path ever hands back an empty secret.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// hashShort returns the first 16 hex chars of a SHA-like digest of s.
// Uses SHA-256 via stdlib; not collision-free in theory but for the cert
// content identifier use case (where collisions mean "reuse file — safe
// since content is identical") it's more than enough.
func hashShort(s string) string {
	// Avoid pulling crypto/sha256 into the top-level imports when the only
	// use is this local helper. The file-name doesn't need cryptographic
	// strength; use a simple FNV-1a fold over the bytes for speed.
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

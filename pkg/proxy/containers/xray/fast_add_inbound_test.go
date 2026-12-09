// Package xray provides Xray container implementation.
package xray

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	certmgmtdomain "github.com/lureiny/v2raymg/pkg/certmgmt/domain"
	"github.com/lureiny/v2raymg/pkg/proxy/containers/xray/profilegen"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	errs "github.com/lureiny/v2raymg/pkg/proxy/errors"
	"github.com/lureiny/v2raymg/pkg/xrayapi/types"
)

func TestFastAddInbound_TagRequired(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test empty tag
	err = exec.FastAddInbound("", map[string]any{"protocol": "vmess"})
	if err == nil {
		t.Fatal("expected error for empty tag")
	}

	// Should return FastAddInboundFailed error
	if !errs.HasCode(err, errs.ErrFastAddInboundFailed) {
		t.Errorf("expected ErrFastAddInboundFailed, got: %v", err)
	}
}

func TestFastAddInbound_ProtocolRequired(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test missing protocol
	err = exec.FastAddInbound("test-inbound", map[string]any{})
	if err == nil {
		t.Fatal("expected error for missing protocol")
	}

	// Should return ProtocolRequired error
	if !errs.HasCode(err, errs.ErrFastAddInboundProtocolRequired) {
		t.Errorf("expected ErrFastAddInboundProtocolRequired, got: %v", err)
	}
}

func TestFastAddInbound_InvalidProtocol(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test invalid protocol
	err = exec.FastAddInbound("test-inbound", map[string]any{"protocol": "invalid"})
	if err == nil {
		t.Fatal("expected error for invalid protocol")
	}

	// Should return FastAddInboundFailed error
	if !errs.HasCode(err, errs.ErrFastAddInboundFailed) {
		t.Errorf("expected ErrFastAddInboundFailed, got: %v", err)
	}
}

func TestFastAddInbound_Shadowsocks_MissingParams(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test shadowsocks without method - should now use default method
	err := exec.FastAddInbound("test-ss-default", map[string]any{
		"protocol": "shadowsocks",
	})
	// Now succeeds with auto-generated method and password
	if err != nil {
		t.Errorf("expected success with auto-generated method/password, got: %v", err)
	}

	// Test shadowsocks without password - should now auto-generate
	err = exec.FastAddInbound("test-ss-nopwd", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
	})
	// Now succeeds with auto-generated password
	if err != nil {
		t.Errorf("expected success with auto-generated password, got: %v", err)
	}
}

func TestFastAddInbound_Shadowsocks_InvalidMethod(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test invalid shadowsocks method
	err = exec.FastAddInbound("test-ss", map[string]any{
		"protocol": "shadowsocks",
		"method":   "invalid-method",
		"password": "test-password",
	})
	if err == nil {
		t.Fatal("expected error for invalid shadowsocks method")
	}

	// Should return FastAddInboundFailed error
	if !errs.HasCode(err, errs.ErrFastAddInboundFailed) {
		t.Errorf("expected ErrFastAddInboundFailed, got: %v", err)
	}
}

func TestFastAddInbound_Success_VMess(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test successful vmess inbound
	err := exec.FastAddInbound("test-vmess", map[string]any{
		"protocol": "vmess",
		"port":     uint32(10001),
		"security": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added
	in, err := exec.GetInboundConfig("test-vmess")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	if in.Protocol() != contracts.ProtocolVMess {
		t.Errorf("protocol = %v, want %v", in.Protocol(), contracts.ProtocolVMess)
	}

	if in.Port() != 10001 {
		t.Errorf("port = %v, want %v", in.Port(), 10001)
	}

	if in.ListenAddr() != "127.0.0.1" {
		t.Errorf("listen = %v, want %v", in.ListenAddr(), "127.0.0.1")
	}
}

func TestFastAddInbound_Success_VLess(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test successful vless inbound
	err := exec.FastAddInbound("test-vless", map[string]any{
		"protocol": "vless",
		"security": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added
	in, err := exec.GetInboundConfig("test-vless")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	if in.Protocol() != contracts.ProtocolVLess {
		t.Errorf("protocol = %v, want %v", in.Protocol(), contracts.ProtocolVLess)
	}
}

func TestFastAddInbound_Success_Trojan(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test successful trojan inbound (auto-generates password)
	err := exec.FastAddInbound("test-trojan", map[string]any{
		"protocol": "trojan",
		"security": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added
	in, err := exec.GetInboundConfig("test-trojan")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	if in.Protocol() != contracts.ProtocolTrojan {
		t.Errorf("protocol = %v, want %v", in.Protocol(), contracts.ProtocolTrojan)
	}
}

func TestFastAddInbound_Success_Shadowsocks(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test successful shadowsocks inbound
	err := exec.FastAddInbound("test-ss", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
		// password omitted — auto-generated by FastAddInbound
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added
	in, err := exec.GetInboundConfig("test-ss")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	if in.Protocol() != contracts.ProtocolShadowsocks {
		t.Errorf("protocol = %v, want %v", in.Protocol(), contracts.ProtocolShadowsocks)
	}
}

func TestFastAddInbound_DefaultValues(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test with minimal params - should use defaults (self_signed to satisfy TLS cert requirement)
	err := exec.FastAddInbound("test-defaults", map[string]any{
		"protocol":    "vmess",
		"self_signed": true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound with defaults
	in, err := exec.GetInboundConfig("test-defaults")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	// The port must come from the shared allocator, not a private xray-local
	// pool. newTestPortClaimer's range is what proves it went through the
	// authority rather than some fallback path: a port outside it means
	// something is choosing ports behind the allocator's back again.
	if in.Port() < 24000 || in.Port() > 24999 {
		t.Errorf("port = %v, expected one drawn from the shared allocator (24000-24999)", in.Port())
	}

	// Cast to XrayInbound to check security and transport
	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}

	// Security should default to TLS for non-SS
	if xrayIn.Security() != contracts.SecurityTLS {
		t.Errorf("security = %v, want %v (default for non-ss)", xrayIn.Security(), contracts.SecurityTLS)
	}

	// Transport should default to TCP
	if xrayIn.Transport() != contracts.TransportTCP {
		t.Errorf("transport = %v, want %v (default)", xrayIn.Transport(), contracts.TransportTCP)
	}

	// Listen should default to 127.0.0.1
	if in.ListenAddr() != "127.0.0.1" {
		t.Errorf("listen = %v, want %v (default)", in.ListenAddr(), "127.0.0.1")
	}
}

func TestFastAddInbound_SecurityDefaultForSS(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test shadowsocks - security should default to none
	err := exec.FastAddInbound("secdef-ss-default", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
		// password omitted — auto-generated
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	in, err := exec.GetInboundConfig("secdef-ss-default")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	// Cast to XrayInbound to check security
	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}

	// Security should default to none for SS
	if xrayIn.Security() != contracts.SecurityNone {
		t.Errorf("security = %v, want %v (default for shadowsocks)", xrayIn.Security(), contracts.SecurityNone)
	}
}

func TestFastAddInbound_OverrideDefaults(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test overriding defaults
	err := exec.FastAddInbound("test-override", map[string]any{
		"protocol":  "vmess",
		"port":      uint32(20000),
		"listen":    "127.0.0.1",
		"security":  "none",
		"transport": "ws",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	in, err := exec.GetInboundConfig("test-override")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	if in.Port() != 20000 {
		t.Errorf("port = %v, want %v", in.Port(), 20000)
	}
	if in.ListenAddr() != "127.0.0.1" {
		t.Errorf("listen = %v, want %v", in.ListenAddr(), "127.0.0.1")
	}

	// Cast to XrayInbound to check security and transport
	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}

	if xrayIn.Security() != contracts.SecurityNone {
		t.Errorf("security = %v, want %v", xrayIn.Security(), contracts.SecurityNone)
	}
	if xrayIn.Transport() != contracts.TransportWS {
		t.Errorf("transport = %v, want %v", xrayIn.Transport(), contracts.TransportWS)
	}
}

func TestFastAddInbound_DuplicateTag(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Add first inbound
	err := exec.FastAddInbound("test-dup", map[string]any{
		"protocol": "vmess",
		"security": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Try to add duplicate
	err = exec.FastAddInbound("test-dup", map[string]any{
		"protocol": "vmess",
		"security": "none",
	})
	if err == nil {
		t.Fatal("expected error for duplicate tag")
	}

	// Should return InboundAlreadyExists error
	if !errs.HasCode(err, errs.ErrInboundAlreadyExists) {
		t.Errorf("expected ErrInboundAlreadyExists, got: %v", err)
	}
}

func TestFastAddInbound_PortValidation(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Test with port below valid range
	err = exec.FastAddInbound("test-port-low", map[string]any{
		"protocol": "vmess",
		"port":     uint32(50),
	})
	if err == nil {
		t.Fatal("expected error for port below valid range")
	}

	// Test with port above valid range
	err = exec.FastAddInbound("test-port-high", map[string]any{
		"protocol": "vmess",
		"port":     uint32(70000),
	})
	if err == nil {
		t.Fatal("expected error for port above valid range")
	}
}

func TestFastAddInbound_ListInbound(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Add multiple inbounds
	_ = exec.FastAddInbound("test-1", map[string]any{"protocol": "vmess", "security": "none"})
	_ = exec.FastAddInbound("test-2", map[string]any{"protocol": "vless", "security": "none"})
	_ = exec.FastAddInbound("test-3", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
		// password omitted — auto-generated
	})

	// List all inbounds
	inbounds := exec.ListInboundConfigs()
	if len(inbounds) != 3 {
		t.Errorf("expected 3 inbounds, got %d", len(inbounds))
	}

	// Verify tags
	tags := make(map[string]bool)
	for _, in := range inbounds {
		tags[in.Tag()] = true
	}

	if !tags["test-1"] || !tags["test-2"] || !tags["test-3"] {
		t.Error("expected all tags to be present")
	}
}

func TestFastAddInbound_TLS_RequiresCert(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}

	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// No cert params, no domain, no self_signed → must return ErrCertRequired
	err = exec.FastAddInbound("test-tls-no-cert", map[string]any{
		"protocol": "vmess",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errs.HasCode(err, errs.ErrCertRequired) {
		t.Errorf("expected ErrCertRequired, got: %v", err)
	}
}

func TestFastAddInbound_TLS_CustomCert(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Generate temp cert/key files (xray needs real PEM files to load the inbound)
	certFile, keyFile := generateTempSelfSignedCert(t)

	// Test with custom certificate
	err := exec.FastAddInbound("test-tls-custom", map[string]any{
		"protocol":        "vmess",
		"security":        "tls",
		"certificateFile": certFile,
		"keyFile":         keyFile,
		"server_name":     "example.com",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added
	in, err := exec.GetInboundConfig("test-tls-custom")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}
	if xrayIn.Security() != contracts.SecurityTLS {
		t.Errorf("security = %v, want %v", xrayIn.Security(), contracts.SecurityTLS)
	}
}

func TestFastAddInbound_TLS_ExplicitNone(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test with security=none - should NOT generate cert
	err := exec.FastAddInbound("test-no-tls", map[string]any{
		"protocol": "vmess",
		"security": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added with no security
	in, err := exec.GetInboundConfig("test-no-tls")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}
	if xrayIn.Security() != contracts.SecurityNone {
		t.Errorf("security = %v, want %v", xrayIn.Security(), contracts.SecurityNone)
	}
}

func TestFastAddInbound_SS_NoTLSRequired(t *testing.T) {
	exec := newIntegrationExecutor(t)

	// Test Shadowsocks - should default to security=none, no cert needed
	err := exec.FastAddInbound("test-ss-no-tls", map[string]any{
		"protocol": "shadowsocks",
		"method":   "2022-blake3-aes-256-gcm",
		// password omitted — auto-generated
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify inbound was added with no security (not TLS)
	in, err := exec.GetInboundConfig("test-ss-no-tls")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}

	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}
	if xrayIn.Security() != contracts.SecurityNone {
		t.Errorf("security = %v, want %v (SS should default to none)", xrayIn.Security(), contracts.SecurityNone)
	}
}

// mockCertManager implements CertManagerGetter for testing.
type mockCertManager struct {
	record *certmgmtdomain.CertificateRecord
}

func (m *mockCertManager) GetCert(domain string) *certmgmtdomain.CertificateRecord {
	return m.record
}

func TestFastAddInbound_TLS_SelfSigned(t *testing.T) {
	exec := newIntegrationExecutor(t)

	err := exec.FastAddInbound("test-tls-selfsigned", map[string]any{
		"protocol":    "vmess",
		"self_signed": true,
	})
	if err != nil {
		t.Fatalf("expected success with self_signed=true, got: %v", err)
	}

	in, err := exec.GetInboundConfig("test-tls-selfsigned")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}
	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}
	if xrayIn.Security() != contracts.SecurityTLS {
		t.Errorf("security = %v, want %v", xrayIn.Security(), contracts.SecurityTLS)
	}
}

func TestFastAddInbound_TLS_DomainNoCertManager(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
	}
	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// domain provided but no certManager set → ErrCertRequired
	err = exec.FastAddInbound("test-tls-domain-nocm", map[string]any{
		"protocol": "vmess",
		"domain":   "example.com",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errs.HasCode(err, errs.ErrCertRequired) {
		t.Errorf("expected ErrCertRequired, got: %v", err)
	}
}

func TestFastAddInbound_TLS_DomainCertNotFound(t *testing.T) {
	cfg := ExecutorConfig{
		PortClaimer:    newTestPortClaimer(t),
		BinaryPath:     "/usr/bin/xray",
		ConfigFilePath: "/etc/xray/config.json",
		CertManager:    &mockCertManager{record: nil},
	}
	exec, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	err = exec.FastAddInbound("test-tls-domain-notfound", map[string]any{
		"protocol": "vmess",
		"domain":   "example.com",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errs.HasCode(err, errs.ErrCertNotFound) {
		t.Errorf("expected ErrCertNotFound, got: %v", err)
	}
}

func TestFastAddInbound_TLS_DomainCertFound(t *testing.T) {
	// Generate a temp self-signed cert/key for testing.
	certFile, keyFile := generateTempSelfSignedCert(t)

	exec := newIntegrationExecutorWith(t, func(cfg *ExecutorConfig) {
		cfg.CertManager = &mockCertManager{
			record: &certmgmtdomain.CertificateRecord{
				Domain:   "example.com",
				CertFile: certFile,
				KeyFile:  keyFile,
			},
		}
	})

	err := exec.FastAddInbound("test-tls-domain-found", map[string]any{
		"protocol": "vmess",
		"domain":   "example.com",
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}

	in, err := exec.GetInboundConfig("test-tls-domain-found")
	if err != nil {
		t.Fatalf("failed to get inbound: %v", err)
	}
	xrayIn, ok := in.(*XrayInbound)
	if !ok {
		t.Fatal("failed to cast to XrayInbound")
	}
	if xrayIn.Security() != contracts.SecurityTLS {
		t.Errorf("security = %v, want %v", xrayIn.Security(), contracts.SecurityTLS)
	}
	// Verify cert paths were injected from CertManager
	if xrayIn.extra["cert_file"] != certFile {
		t.Errorf("cert_file = %v, want %v", xrayIn.extra["cert_file"], certFile)
	}
	if xrayIn.extra["key_file"] != keyFile {
		t.Errorf("key_file = %v, want %v", xrayIn.extra["key_file"], keyFile)
	}
}

func TestFastAddInbound_D3_3_Aliases_Cleanup_And_SS2022Only(t *testing.T) {
	t.Run("cert_file/key_file aliases are honored without overwriting by self_signed", func(t *testing.T) {
		certFile, keyFile := generateTempSelfSignedCert(t)
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("alias-certs", map[string]any{
			"protocol":    "vmess",
			"security":    "tls",
			"cert_file":   certFile,
			"key_file":    keyFile,
			"self_signed": true,
			"port":        36560,
		})
		if err != nil {
			t.Fatalf("FastAddInbound: %v", err)
		}
		in := mustXrayInbound(t, exec, "alias-certs")
		if len(in.tempCertFiles) != 0 {
			t.Fatalf("expected external cert_file not marked temp cleanup, got %v", in.tempCertFiles)
		}
		if in.extra["cert_file"] != certFile || in.extra["key_file"] != keyFile {
			t.Fatalf("cert_file/key_file overwritten: got (%v, %v), want (%s, %s)", in.extra["cert_file"], in.extra["key_file"], certFile, keyFile)
		}
	})

	t.Run("self_signed cert_source from FillDefaults cleans up scratch files on failure and removal", func(t *testing.T) {
		dir := t.TempDir()
		certFile := filepath.Join(dir, "ss-fill-cert.pem")
		keyFile := filepath.Join(dir, "ss-fill-key.pem")
		_ = os.WriteFile(certFile, []byte("cert"), 0o600)
		_ = os.WriteFile(keyFile, []byte("key"), 0o600)

		h := newChainTestHarness(t, false)
		h.mu.Lock()
		h.failAddInbErr = errs.New(errs.ErrInternal, "grpc fail")
		h.mu.Unlock()
		exec := h.newExecutor(t, "", "")

		err := exec.FastAddInbound("ss-cleanup", map[string]any{
			"protocol":        "vless",
			"security":        "tls",
			"cert_source":     "self_signed",
			"cert_file":       certFile,
			"certificateFile": certFile,
			"key_file":        keyFile,
			"keyFile":         keyFile,
			"port":            36561,
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if _, statErr := os.Stat(certFile); !os.IsNotExist(statErr) {
			t.Fatalf("expected self_signed certFile %s cleaned up on rollback, err=%v", certFile, statErr)
		}
		if _, statErr := os.Stat(keyFile); !os.IsNotExist(statErr) {
			t.Fatalf("expected self_signed keyFile %s cleaned up on rollback, err=%v", keyFile, statErr)
		}
	})

	t.Run("cipher alias supported and classic SS / invalid keys rejected", func(t *testing.T) {
		h := newChainTestHarness(t, false)
		exec := h.newExecutor(t, "", "")

		key16 := base64.StdEncoding.EncodeToString([]byte("1234567890abcdef"))
		if err := exec.FastAddInbound("ss-cipher-alias", map[string]any{
			"protocol": "shadowsocks",
			"cipher":   "2022-blake3-aes-128-gcm",
			"password": key16,
			"port":     36562,
		}); err != nil {
			t.Fatalf("SS-2022 cipher alias failed: %v", err)
		}
		in := mustXrayInbound(t, exec, "ss-cipher-alias")
		if in.extra["method"] != "2022-blake3-aes-128-gcm" {
			t.Fatalf("method = %v, want 2022-blake3-aes-128-gcm", in.extra["method"])
		}

		for _, bad := range []map[string]any{
			{"protocol": "shadowsocks", "method": "aes-256-gcm", "password": "secret"},
			{"protocol": "shadowsocks", "cipher": "chacha20-ietf-poly1305", "password": "secret"},
			{"protocol": "shadowsocks", "method": "2022-blake3-aes-256-gcm", "password": key16}, // 16B for 32B cipher
		} {
			if err := exec.FastAddInbound("ss-bad", bad); err == nil {
				t.Fatalf("expected rejection for %v", bad)
			}
		}
	})
}

func TestFastAddInbound_D3_5_PEMAndSkipCertVerifyRestoreRoundtrip(t *testing.T) {
	certPEM, keyPEM, err := GenerateSelfSignedCert("pem.example.com")
	if err != nil {
		t.Fatal(err)
	}

	h := newChainTestHarness(t, false)
	exec1 := h.newExecutor(t, "", "")
	if err := exec1.FastAddInbound("pem-skip", map[string]any{
		"protocol":         "vless",
		"security":         "tls",
		"server_name":      "pem.example.com",
		"certificate":      certPEM,
		"key":              keyPEM,
		"skip_cert_verify": true,
		"port":             36563,
	}); err != nil {
		t.Fatalf("FastAddInbound PEM: %v", err)
	}

	in1 := mustXrayInbound(t, exec1, "pem-skip")
	if len(in1.tempCertFiles) != 2 {
		t.Fatalf("expected 2 tempCertFiles for pem, got %v", in1.tempCertFiles)
	}
	if v, _ := in1.extra["skip_cert_verify"].(bool); !v {
		t.Fatalf("expected skip_cert_verify=true before restart, got %v", in1.extra)
	}

	// Simulate restart: wipe runtime temp cert files, clear mock gRPC & port claimer.
	for _, f := range in1.tempCertFiles {
		_ = os.Remove(f)
	}
	h.mu.Lock()
	clear(h.grpcInbounds)
	h.mu.Unlock()
	h.fm.ReleasePort(36563)

	exec2 := h.newExecutor(t, "", "")
	if err := exec2.Restore(context.Background()); err != nil {
		t.Fatalf("Restore PEM inbound failed: %v", err)
	}
	in2 := mustXrayInbound(t, exec2, "pem-skip")
	if len(in2.tempCertFiles) != 2 {
		t.Fatalf("expected 2 fresh tempCertFiles after PEM Restore, got %v", in2.tempCertFiles)
	}
	for _, f := range in2.tempCertFiles {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("restored PEM temp file %s missing: %v", f, err)
		}
	}
	if v, _ := in2.extra["skip_cert_verify"].(bool); !v {
		t.Fatalf("expected skip_cert_verify=true restored via extractNativeExtra, got %v", in2.extra)
	}
	spec := contracts.SubscriptionSpec{
		Protocol:   contracts.ProtocolVLess,
		Host:       "pem.example.com",
		Port:       36563,
		Password:   in2.DefaultClientUUID(),
		Extensions: buildSubscriptionExtensions(in2, contracts.UserSpec{Username: "u1"}),
	}
	uri, err := generateURI(spec)
	if err != nil || !strings.Contains(uri, "insecure=1") {
		t.Fatalf("expected restored subscription URI to include insecure=1, got uri=%q err=%v", uri, err)
	}
}

func TestRestore_D3_11_SyncStaticInboundsFromXrayProtoWithoutAddInbound(t *testing.T) {
	h := newChainTestHarness(t, false)
	staticJSON := []byte(`{
		"tag": "static-vless-ws",
		"protocol": "vless",
		"listen": "0.0.0.0",
		"port": 36564,
		"settings": {
			"clients": [{"id": "33333333-3333-4333-8333-333333333333"}],
			"decryption": "none"
		},
		"streamSettings": {
			"network": "ws",
			"security": "none",
			"wsSettings": {"path": "/static-ws", "headers": {"Host": "static.example.com"}}
		}
	}`)
	pbInbound, err := types.ParseInboundConfig(staticJSON)
	if err != nil {
		t.Fatalf("ParseInboundConfig: %v", err)
	}
	h.mu.Lock()
	h.grpcInbounds["static-vless-ws"] = pbInbound
	h.events = nil
	h.mu.Unlock()

	exec := h.newExecutor(t, "", "")
	if err := exec.Restore(context.Background()); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for _, ev := range h.snapshotEvents() {
		if strings.HasPrefix(ev, "grpc:AddInbound:") {
			t.Fatalf("syncInboundsFromXrayLocked must NOT call AddInbound for already-running xray inbound: %v", h.snapshotEvents())
		}
	}
	in := mustXrayInbound(t, exec, "static-vless-ws")
	if in.Protocol() != contracts.ProtocolVLess || in.Port() != 36564 || in.Transport() != contracts.TransportWS {
		t.Fatalf("unexpected synced inbound: proto=%v port=%d transport=%v", in.Protocol(), in.Port(), in.Transport())
	}
	if in.extra["ws_path"] != "/static-ws" || in.extra["ws_host"] != "static.example.com" {
		t.Fatalf("unexpected synced extra: %v", in.extra)
	}
	if rec, err := h.storeMgr.InboundStore().Get("static-vless-ws"); err != nil || rec == nil {
		t.Fatalf("expected synced static inbound persisted to InboundStore, rec=%v err=%v", rec, err)
	}
}

func TestFastAddInbound_D3_12_TransportNone_VMessUUID_SSSecurity_RealityShortID(t *testing.T) {
	certFile, keyFile := generateTempSelfSignedCert(t)
	privKey, pubKey, err := profilegen.GenerateRealityKeyPairWithPublic()
	if err != nil {
		t.Fatal(err)
	}
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")

	// 1. security=none preserves ws_path / ws_host.
	if err := exec.FastAddInbound("vless-ws-none", map[string]any{
		"protocol":  "vless",
		"security":  "none",
		"transport": "ws",
		"ws_path":   "/plain-ws",
		"ws_host":   "plain.example.com",
		"port":      36565,
	}); err != nil {
		t.Fatalf("FastAddInbound vless-ws-none: %v", err)
	}
	in1 := mustXrayInbound(t, exec, "vless-ws-none")
	if in1.extra["ws_path"] != "/plain-ws" || in1.extra["ws_host"] != "plain.example.com" {
		t.Fatalf("security=none dropped ws params: %v", in1.extra)
	}

	// 2. VMess+TLS honors caller-specified uuid.
	wantUUID := "44444444-4444-4444-8444-444444444444"
	if err := exec.FastAddInbound("vmess-tls-uuid", map[string]any{
		"protocol":    "vmess",
		"security":    "tls",
		"uuid":        wantUUID,
		"server_name": "vmess.example.com",
		"cert_file":   certFile,
		"key_file":    keyFile,
		"port":        36566,
	}); err != nil {
		t.Fatalf("FastAddInbound vmess-tls-uuid: %v", err)
	}
	in2 := mustXrayInbound(t, exec, "vmess-tls-uuid")
	if in2.DefaultClientUUID() != wantUUID {
		t.Fatalf("VMess+TLS UUID = %q, want caller %q", in2.DefaultClientUUID(), wantUUID)
	}

	// 3. Shadowsocks preserves security=tls + ws_path / grpc_service_name.
	if err := exec.FastAddInbound("ss-ws-tls", map[string]any{
		"protocol":    "shadowsocks",
		"transport":   "ws",
		"ws_path":     "/ss-ws",
		"security":    "tls",
		"server_name": "ss.example.com",
		"cert_file":   certFile,
		"key_file":    keyFile,
		"port":        36567,
	}); err != nil {
		t.Fatalf("FastAddInbound ss-ws-tls: %v", err)
	}
	in3 := mustXrayInbound(t, exec, "ss-ws-tls")
	if in3.Security() != contracts.SecurityTLS || in3.extra["ws_path"] != "/ss-ws" {
		t.Fatalf("SS dropped security/ws_path: sec=%v extra=%v", in3.Security(), in3.extra)
	}

	// 4. Reality single reality_short_id is normalized cleanly.
	if err := exec.FastAddInbound("vless-reality-single-sid", map[string]any{
		"protocol":             "vless",
		"security":             "reality",
		"reality_target":       "www.microsoft.com:443",
		"reality_server_names": []string{"www.microsoft.com"},
		"reality_short_id":     "deadbeefcafebabe",
		"reality_private_key":  privKey,
		"reality_public_key":   pubKey,
		"port":                 36568,
	}); err != nil {
		t.Fatalf("FastAddInbound vless-reality-single-sid: %v", err)
	}
	in4 := mustXrayInbound(t, exec, "vless-reality-single-sid")
	if sids, _ := in4.extra["reality_short_ids"].([]string); len(sids) != 1 || sids[0] != "deadbeefcafebabe" {
		t.Fatalf("reality_short_ids = %v, want [deadbeefcafebabe]", in4.extra["reality_short_ids"])
	}
}

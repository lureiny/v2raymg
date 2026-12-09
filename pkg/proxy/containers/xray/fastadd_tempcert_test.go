package xray

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeTempCertPair materializes a fake cert/key pair on disk, like
// params.FillDefaults does before handing params to FastAddInbound.
func writeTempCertPair(t *testing.T, prefix string) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile = filepath.Join(dir, prefix+"-cert.pem")
	keyFile = filepath.Join(dir, prefix+"-key.pem")
	require.NoError(t, os.WriteFile(certFile, []byte("cert"), 0o600))
	require.NoError(t, os.WriteFile(keyFile, []byte("key"), 0o600))
	return certFile, keyFile
}

func tempCertParams(protocol, source, certFile, keyFile string, port uint32) map[string]any {
	return map[string]any{
		"protocol":        protocol,
		"security":        "tls",
		"cert_source":     source,
		"cert_file":       certFile,
		"certificateFile": certFile,
		"key_file":        keyFile,
		"keyFile":         keyFile,
		"port":            port,
	}
}

func requireGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		_, err := os.Stat(p)
		require.True(t, os.IsNotExist(err), "expected %s removed, stat err=%v", p, err)
	}
}

func requireExists(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		_, err := os.Stat(p)
		require.NoError(t, err, "expected %s to still exist", p)
	}
}

func TestFastAddInbound_EarlyFailureCleansPrepopulatedTempCerts(t *testing.T) {
	for _, source := range []string{"self_signed", "pem"} {
		source := source

		t.Run(source+"/port below 100", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")
			certFile, keyFile := writeTempCertPair(t, "low-port")

			err := exec.FastAddInbound("early-low-port", tempCertParams("vless", source, certFile, keyFile, 50))
			require.Error(t, err)
			requireGone(t, certFile, keyFile)
			assertNoInbound(t, exec, "early-low-port")
		})

		t.Run(source+"/duplicate tag", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")

			liveCert, liveKey := writeTempCertPair(t, "live")
			require.NoError(t, exec.FastAddInbound("early-dup", tempCertParams("vless", source, liveCert, liveKey, 36710)))
			requireExists(t, liveCert, liveKey)

			dupCert, dupKey := writeTempCertPair(t, "dup")
			err := exec.FastAddInbound("early-dup", tempCertParams("vless", source, dupCert, dupKey, 36711))
			require.Error(t, err)
			requireGone(t, dupCert, dupKey)
			// The committed inbound's own files must be untouched.
			requireExists(t, liveCert, liveKey)
		})

		t.Run(source+"/invalid tag", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")
			certFile, keyFile := writeTempCertPair(t, "bad-tag")

			err := exec.FastAddInbound("bad tag!", tempCertParams("vless", source, certFile, keyFile, 36712))
			require.Error(t, err)
			requireGone(t, certFile, keyFile)
		})
	}
}

func TestFastAddInbound_EarlyFailureKeepsSharedLivePEMFiles(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")

	// A committed inbound owns the (hash-named, shareable) PEM scratch pair.
	sharedCert, sharedKey := writeTempCertPair(t, "shared")
	require.NoError(t, exec.FastAddInbound("shared-live", tempCertParams("vless", "pem", sharedCert, sharedKey, 36720)))
	live := mustXrayInbound(t, exec, "shared-live")
	require.Equal(t, []string{sharedCert, sharedKey}, live.tempCertFiles)

	t.Run("duplicate tag", func(t *testing.T) {
		err := exec.FastAddInbound("shared-live", tempCertParams("vless", "pem", sharedCert, sharedKey, 36721))
		require.Error(t, err)
		requireExists(t, sharedCert, sharedKey)
	})

	t.Run("port below 100 under another tag", func(t *testing.T) {
		err := exec.FastAddInbound("shared-low-port", tempCertParams("vless", "pem", sharedCert, sharedKey, 50))
		require.Error(t, err)
		requireExists(t, sharedCert, sharedKey)
	})

	t.Run("later rejection after cert pre-detection", func(t *testing.T) {
		p := tempCertParams("vless", "pem", sharedCert, sharedKey, 36722)
		p["security"] = "bogus"
		require.Error(t, exec.FastAddInbound("shared-bad-sec", p))
		requireExists(t, sharedCert, sharedKey)
	})

	t.Run("removing one sharer keeps files until the last owner is removed", func(t *testing.T) {
		require.NoError(t, exec.FastAddInbound("shared-second", tempCertParams("vless", "pem", sharedCert, sharedKey, 36723)))

		require.NoError(t, exec.RemoveInboundConfig("shared-live"))
		requireExists(t, sharedCert, sharedKey)

		require.NoError(t, exec.RemoveInboundConfig("shared-second"))
		requireGone(t, sharedCert, sharedKey)
	})
}

func TestFastAddInbound_RejectedAfterPortClaimCleansTempCerts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(p map[string]any)
		proto  string
	}{
		{"invalid security", func(p map[string]any) { p["security"] = "bogus" }, "vless"},
		{"socks5 with tls", func(p map[string]any) {}, "socks5"},
	}
	for _, source := range []string{"self_signed", "pem"} {
		for _, tc := range cases {
			source, tc := source, tc
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				h := newChainTestHarness(t, false)
				exec := h.newExecutor(t, "", "")
				certFile, keyFile := writeTempCertPair(t, "rejected")

				p := tempCertParams(tc.proto, source, certFile, keyFile, 36730)
				tc.mutate(p)
				require.Error(t, exec.FastAddInbound("rejected-after-claim", p))
				requireGone(t, certFile, keyFile)
				assertNoInbound(t, exec, "rejected-after-claim")
			})
		}
	}
}

func TestFastAddInbound_ExternalFileCertNotRemovedOnEarlyFailure(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")
	certFile, keyFile := writeTempCertPair(t, "external")

	// cert_source "file" / unset means the caller manages the files.
	for _, source := range []string{"file", "domain", ""} {
		p := tempCertParams("vless", source, certFile, keyFile, 50)
		require.Error(t, exec.FastAddInbound("external-early", p))
		requireExists(t, certFile, keyFile)
	}
}

func TestCleanupUncommittedTempCertFiles_SkipsEmptyAndReferenced(t *testing.T) {
	h := newChainTestHarness(t, false)
	exec := h.newExecutor(t, "", "")

	liveCert, liveKey := writeTempCertPair(t, "live")
	exec.inboundsMu.Lock()
	exec.inbounds["live"] = &XrayInbound{tag: "live", tempCertFiles: []string{liveCert, liveKey}}
	exec.inbounds["nil-entry"] = nil
	exec.inboundsMu.Unlock()

	orphanCert, orphanKey := writeTempCertPair(t, "orphan")

	assert.NotPanics(t, func() {
		exec.cleanupUncommittedTempCertFiles()
		exec.cleanupUncommittedTempCertFiles("", liveCert, orphanCert, "", liveKey, orphanKey)
	})
	requireExists(t, liveCert, liveKey)
	requireGone(t, orphanCert, orphanKey)
}

func TestFastAddInbound_NonTLSSuccessRemovesUnusedPrepopulatedTempCerts(t *testing.T) {
	key16 := base64.StdEncoding.EncodeToString([]byte("1234567890abcdef"))

	for _, source := range []string{"self_signed", "pem"} {
		source := source

		t.Run(source+"/shadowsocks", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")
			certFile, keyFile := writeTempCertPair(t, "ss")

			p := tempCertParams("shadowsocks", source, certFile, keyFile, 36740)
			delete(p, "security") // shadowsocks defaults to security=none
			p["method"] = "2022-blake3-aes-128-gcm"
			p["password"] = key16
			require.NoError(t, exec.FastAddInbound("nontls-ss", p))

			in := mustXrayInbound(t, exec, "nontls-ss")
			require.Empty(t, in.tempCertFiles, "non-TLS inbound must not adopt unused cert files")
			requireGone(t, certFile, keyFile)
		})

		t.Run(source+"/vmess security none", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")
			certFile, keyFile := writeTempCertPair(t, "vmess-none")

			p := tempCertParams("vmess", source, certFile, keyFile, 36741)
			p["security"] = "none"
			require.NoError(t, exec.FastAddInbound("nontls-vmess", p))

			require.Empty(t, mustXrayInbound(t, exec, "nontls-vmess").tempCertFiles)
			requireGone(t, certFile, keyFile)
		})

		t.Run(source+"/shared files still tracked by a live TLS inbound survive", func(t *testing.T) {
			h := newChainTestHarness(t, false)
			exec := h.newExecutor(t, "", "")
			sharedCert, sharedKey := writeTempCertPair(t, "shared-nontls")

			require.NoError(t, exec.FastAddInbound("tls-owner", tempCertParams("vless", source, sharedCert, sharedKey, 36742)))
			require.Equal(t, []string{sharedCert, sharedKey}, mustXrayInbound(t, exec, "tls-owner").tempCertFiles)

			p := tempCertParams("vmess", source, sharedCert, sharedKey, 36743)
			p["security"] = "none"
			require.NoError(t, exec.FastAddInbound("nontls-sharer", p))
			requireExists(t, sharedCert, sharedKey)

			require.NoError(t, exec.RemoveInboundConfig("nontls-sharer"))
			requireExists(t, sharedCert, sharedKey)
			require.NoError(t, exec.RemoveInboundConfig("tls-owner"))
			requireGone(t, sharedCert, sharedKey)
		})
	}
}

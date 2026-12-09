package certmgmtlego

import (
	"fmt"
	"os"
	"sync"
)

// dnsGlobalMu serializes all DNS challenge operations in this process.
// DNS providers read credentials from environment variables; concurrent mutations
// of the same env vars from multiple goroutines would produce a data race.
var dnsGlobalMu sync.Mutex

// WithDNSCredentials acquires the global DNS lock, temporarily sets the provided
// environment variables, calls fn, and then restores the original values.
// All DNS provider construction and certificate operations that depend on the
// env-var credentials must be performed inside fn.
//
// This function also sets LEGO_DISABLE_CNAME_SUPPORT=true to prevent lego from
// following CNAME records during DNS-01 challenge, which can cause unintended
// deletion of non-TXT records (see https://github.com/go-acme/lego/issues/XXXX).
func WithDNSCredentials(creds map[string]string, fn func() error) error {
	dnsGlobalMu.Lock()
	defer dnsGlobalMu.Unlock()

	type origEnv struct {
		val string
		set bool
	}

	// Save original values (including whether each key was set) so we can restore them.
	// +1 for LEGO_DISABLE_CNAME_SUPPORT
	originals := make(map[string]origEnv, len(creds)+1)
	for k := range creds {
		v, ok := os.LookupEnv(k)
		originals[k] = origEnv{val: v, set: ok}
	}
	v, ok := os.LookupEnv("LEGO_DISABLE_CNAME_SUPPORT")
	originals["LEGO_DISABLE_CNAME_SUPPORT"] = origEnv{val: v, set: ok}

	// Restore original values on all exit paths (including error and panic).
	defer func() {
		for k, orig := range originals {
			if orig.set {
				_ = os.Setenv(k, orig.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}()

	// Set credentials.
	for k, v := range creds {
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("setenv %q: %w", k, err)
		}
	}

	// Disable CNAME following to prevent DNS record deletion bugs.
	if err := os.Setenv("LEGO_DISABLE_CNAME_SUPPORT", "true"); err != nil {
		return fmt.Errorf("setenv %q: %w", "LEGO_DISABLE_CNAME_SUPPORT", err)
	}

	return fn()
}

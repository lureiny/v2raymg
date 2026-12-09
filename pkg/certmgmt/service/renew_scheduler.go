package certmgmtservice

import (
	"context"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
)

// renewCheckInterval is how often auto-renew scans stored certificates for
// expiry. The scan is purely local (read NotAfter + compare), so it is cheap
// and intentionally NOT configurable. The renewal *lead time* (how long before
// expiry to start renewing) is the configurable knob — see Config.RenewBeforeHours.
const renewCheckInterval = time.Minute

const (
	renewInitialBackoff = 5 * time.Minute
	renewMaxBackoff     = 6 * time.Hour
)

type renewBackoffEntry struct {
	failures    int
	nextAttempt time.Time
}

func renewBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return renewInitialBackoff
	}
	d := renewInitialBackoff
	for i := 1; i < failures; i++ {
		if d >= renewMaxBackoff/2 {
			return renewMaxBackoff
		}
		d *= 2
	}
	if d > renewMaxBackoff {
		return renewMaxBackoff
	}
	return d
}

// StartAutoRenew starts a background goroutine that scans certificates for
// expiry and renews those inside the renewal window. It returns immediately and
// exits when ctx is cancelled. The scan interval defaults to renewCheckInterval
// (1 minute); cycleSeconds>0 overrides it (used by tests).
func (m *Manager) StartAutoRenew(ctx context.Context, cycleSeconds int64) {
	interval := renewCheckInterval
	if cycleSeconds > 0 {
		interval = time.Duration(cycleSeconds) * time.Second
	}
	// Startup heartbeat so the running process visibly confirms auto-renew is
	// alive, on which interval, and with what renewal lead time.
	log.Info("certmgmt: auto-renew started", "interval", interval, "lead", m.cfg.renewBeforeDuration())
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			m.runRenewCycle(ctx)

			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
}

// RunRenewCycleForTest is an exported wrapper for runRenewCycle, for use in tests.
func (m *Manager) RunRenewCycleForTest(ctx context.Context) {
	m.runRenewCycle(ctx)
}

// runRenewCycle iterates over all stored certificates and renews those close to expiry.
func (m *Manager) runRenewCycle(ctx context.Context) {
	records := m.ListCerts()
	emptyChallenge := strings.TrimSpace(m.cfg.Challenge.Type) == ""

	for _, record := range records {
		if ctx.Err() != nil {
			return
		}
		// Imported certs are managed externally (no ACME resource/account to renew
		// against); skip them so auto-renew doesn't fail on them every cycle.
		if record.ObtainedBy == "imported" {
			continue
		}
		if emptyChallenge {
			m.renewMu.Lock()
			if m.warnedEmptyChall == nil {
				m.warnedEmptyChall = make(map[string]bool)
			}
			firstWarn := !m.warnedEmptyChall[record.Domain]
			if firstWarn {
				m.warnedEmptyChall[record.Domain] = true
			}
			m.renewMu.Unlock()
			if firstWarn {
				log.Warn("certmgmt: auto-renew skipped because cert_mgmt.challenge.type is empty", "domain", record.Domain)
			}
			continue
		}

		now := m.now()
		m.renewMu.Lock()
		entry, hasBackoff := m.renewBackoff[record.Domain]
		m.renewMu.Unlock()
		if hasBackoff && now.Before(entry.nextAttempt) {
			continue
		}

		renewed, err := m.RenewDomain(ctx, record.Domain)
		if err != nil {
			failNow := m.now()
			m.renewMu.Lock()
			if m.renewBackoff == nil {
				m.renewBackoff = make(map[string]renewBackoffEntry)
			}
			e := m.renewBackoff[record.Domain]
			e.failures++
			backoff := renewBackoffDuration(e.failures)
			e.nextAttempt = failNow.Add(backoff)
			m.renewBackoff[record.Domain] = e
			m.renewMu.Unlock()

			log.Error("certmgmt: auto-renew failed",
				"domain", record.Domain,
				"failures", e.failures,
				"backoff", backoff,
				"nextAttempt", e.nextAttempt.Format(time.RFC3339),
				"err", err)
			continue
		}

		m.renewMu.Lock()
		delete(m.renewBackoff, record.Domain)
		m.renewMu.Unlock()

		// renewed != nil only when a certificate was actually replaced this cycle
		// (nil,nil means "not yet due"). Files are overwritten in place at the same
		// path; whether the new cert takes effect without a restart depends on the
		// specific proxy core's own file hot-reload (xray/mihomo reload from disk;
		// hysteria's container Reload is a no-op, so it relies on the hysteria
		// binary re-reading the cert). No container restart is issued here.
		if renewed != nil {
			log.Info("certmgmt: auto-renew renewed in place",
				"domain", renewed.Domain,
				"notAfter", renewed.NotAfter.Format(time.RFC3339))
		}
	}
}

package certmgmtservice_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/certmgmt/domain"
	certmgmtservice "github.com/lureiny/v2raymg/pkg/certmgmt/service"
	pkglog "github.com/lureiny/v2raymg/pkg/log"
)

// writeMeta writes a CertificateRecord .meta.json file into basePath/certificates/.
func writeMeta(t *testing.T, basePath string, record *domain.CertificateRecord) {
	t.Helper()
	dir := filepath.Join(basePath, "certificates")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	name := record.Domain + ".meta.json"
	raw, err := json.MarshalIndent(record, "", "\t")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
		t.Fatalf("write meta: %v", err)
	}
}

// trackingIssuer counts Renew calls per domain.
type trackingIssuer struct {
	mu      context.Context // unused but satisfies interface
	renewed map[string]int
}

func newTrackingIssuer() *trackingIssuer {
	return &trackingIssuer{renewed: make(map[string]int)}
}

func (ti *trackingIssuer) Issue(ctx context.Context, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	return nil, nil
}

func (ti *trackingIssuer) Renew(ctx context.Context, record *domain.CertificateRecord, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	ti.renewed[record.Domain]++
	return record, nil
}

func (ti *trackingIssuer) Revoke(ctx context.Context, record *domain.CertificateRecord) error {
	return nil
}

func TestRenewScheduler_TriggerCondition(t *testing.T) {
	basePath := t.TempDir()

	// Certificate expiring in 10 days → should be renewed (< 30-day threshold).
	soonDomain := "soon.example.com"
	writeMeta(t, basePath, &domain.CertificateRecord{
		Domain:   soonDomain,
		NotAfter: time.Now().Add(10 * 24 * time.Hour),
	})

	// Certificate expiring in 60 days → should NOT be renewed (> 30-day threshold).
	laterDomain := "later.example.com"
	writeMeta(t, basePath, &domain.CertificateRecord{
		Domain:   laterDomain,
		NotAfter: time.Now().Add(60 * 24 * time.Hour),
	})

	tracker := newTrackingIssuer()
	cfg := certmgmtservice.Config{
		Email:           "test@example.com",
		Path:            basePath,
		RenewBeforeDays: 30,
		Challenge: certmgmtservice.ChallengeConfig{
			Type: "http01",
		},
	}
	mgr := certmgmtservice.NewManagerWithIssuer(cfg, tracker)

	// Run exactly one renew cycle.
	ctx := context.Background()
	mgr.RunRenewCycleForTest(ctx)

	if tracker.renewed[soonDomain] < 1 {
		t.Errorf("%q should have been renewed (expiring in 10 days), but Renew was not called", soonDomain)
	}
	if tracker.renewed[laterDomain] != 0 {
		t.Errorf("%q should NOT have been renewed (expiring in 60 days), but Renew was called %d time(s)",
			laterDomain, tracker.renewed[laterDomain])
	}
}

type scriptedIssuer struct {
	mu      sync.Mutex
	calls   int
	results []error
}

func (s *scriptedIssuer) Issue(ctx context.Context, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	return nil, nil
}

func (s *scriptedIssuer) Renew(ctx context.Context, record *domain.CertificateRecord, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx < len(s.results) && s.results[idx] != nil {
		return nil, s.results[idx]
	}
	return &domain.CertificateRecord{
		Domain:   record.Domain,
		NotAfter: record.NotAfter.Add(90 * 24 * time.Hour),
	}, nil
}

func (s *scriptedIssuer) Revoke(ctx context.Context, record *domain.CertificateRecord) error {
	return nil
}

func TestRenewScheduler_ExponentialBackoffCapAndReset(t *testing.T) {
	basePath := t.TempDir()
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	const dom = "backoff.example.com"
	writeMeta(t, basePath, &domain.CertificateRecord{
		Domain:     dom,
		NotAfter:   now.Add(1 * time.Hour),
		ObtainedBy: "dns01",
	})

	errBoom := errors.New("acme rate error")
	// 9 failures (to test cap at 6h), then 1 success, then 1 failure (must reset to 5m).
	issuer := &scriptedIssuer{
		results: []error{
			errBoom, // fail 1 -> 5m
			errBoom, // fail 2 -> 10m
			errBoom, // fail 3 -> 20m
			errBoom, // fail 4 -> 40m
			errBoom, // fail 5 -> 80m
			errBoom, // fail 6 -> 160m
			errBoom, // fail 7 -> 320m
			errBoom, // fail 8 -> 360m (6h cap, raw would be 640m)
			errBoom, // fail 9 -> 360m (stays capped at 6h)
			nil,     // success -> resets backoff
			errBoom, // fail 1 after reset -> 5m again
		},
	}

	mgr := certmgmtservice.NewManagerWithIssuer(certmgmtservice.Config{
		Email:            "test@example.com",
		Path:             basePath,
		RenewBeforeHours: 48,
		Challenge:        certmgmtservice.ChallengeConfig{Type: "http01"},
	}, issuer)
	mgr.SetNowFuncForTest(getNow)

	ctx := context.Background()
	expectedBackoffs := []time.Duration{
		5 * time.Minute,
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		80 * time.Minute,
		160 * time.Minute,
		320 * time.Minute,
		6 * time.Hour,
		6 * time.Hour,
	}

	for i, wantBackoff := range expectedBackoffs {
		mgr.RunRenewCycleForTest(ctx)
		if issuer.calls != i+1 {
			t.Fatalf("step %d: expected %d calls, got %d", i, i+1, issuer.calls)
		}

		// Just before backoff expires: must skip.
		advance(wantBackoff - time.Second)
		mgr.RunRenewCycleForTest(ctx)
		if issuer.calls != i+1 {
			t.Fatalf("step %d: expected skip before %s elapsed, but Renew was called", i, wantBackoff)
		}

		// At exact backoff boundary: next cycle will attempt.
		advance(time.Second)
	}

	// Next cycle succeeds and resets backoff.
	mgr.RunRenewCycleForTest(ctx)
	if issuer.calls != len(expectedBackoffs)+1 {
		t.Fatalf("expected success call count %d, got %d", len(expectedBackoffs)+1, issuer.calls)
	}

	// Next cycle fails again -> backoff must have reset to initial 5m, not 6h.
	mgr.RunRenewCycleForTest(ctx)
	wantCalls := len(expectedBackoffs) + 2
	if issuer.calls != wantCalls {
		t.Fatalf("expected post-reset failure call count %d, got %d", wantCalls, issuer.calls)
	}

	advance(4 * time.Minute)
	mgr.RunRenewCycleForTest(ctx)
	if issuer.calls != wantCalls {
		t.Fatalf("expected skip at 4m after reset, got %d calls", issuer.calls)
	}

	advance(1 * time.Minute)
	mgr.RunRenewCycleForTest(ctx)
	if issuer.calls != wantCalls+1 {
		t.Fatalf("expected retry at 5m after reset, got %d calls", issuer.calls)
	}
}

func TestRenewScheduler_EmptyChallengeTypeWarnsOnceAndSkips(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := pkglog.Default()
	pkglog.SetDefault(pkglog.New(pkglog.WithLevel(pkglog.LevelWarn), pkglog.WithOutput(&logBuf)))
	defer pkglog.SetDefault(prevLogger)

	basePath := t.TempDir()
	const dom = "empty-challenge.example.com"
	writeMeta(t, basePath, &domain.CertificateRecord{
		Domain:     dom,
		NotAfter:   time.Now().Add(1 * time.Hour),
		ObtainedBy: "dns01",
	})

	tracker := newTrackingIssuer()
	mgr := certmgmtservice.NewManagerWithIssuer(certmgmtservice.Config{
		Email:            "test@example.com",
		Path:             basePath,
		RenewBeforeHours: 24,
		Challenge:        certmgmtservice.ChallengeConfig{Type: ""},
	}, tracker)

	ctx := context.Background()
	for i := 0; i < 4; i++ {
		mgr.RunRenewCycleForTest(ctx)
	}

	if tracker.renewed[dom] != 0 {
		t.Fatalf("expected 0 Renew calls when challenge.type is empty, got %d", tracker.renewed[dom])
	}
	warnCount := strings.Count(logBuf.String(), "cert_mgmt.challenge.type is empty")
	if warnCount != 1 {
		t.Fatalf("expected exactly 1 WARN log for empty challenge.type, got %d; output:\n%s", warnCount, logBuf.String())
	}
}

package certmgmtservice

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/certmgmt/domain"
)

// blockingIssuer blocks inside Issue until released, holding the Manager's
// per-domain lock so a concurrent AddCertificates can be observed waiting.
type blockingIssuer struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingIssuer) Issue(ctx context.Context, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	close(b.entered)
	<-b.release
	return &domain.CertificateRecord{Domain: req.Domains[0], NotAfter: time.Now().Add(90 * 24 * time.Hour)}, nil
}
func (b *blockingIssuer) Renew(ctx context.Context, r *domain.CertificateRecord, req domain.IssueRequest) (*domain.CertificateRecord, error) {
	return r, nil
}
func (b *blockingIssuer) Revoke(ctx context.Context, r *domain.CertificateRecord) error { return nil }

// TestAddCertificates_SerializedWithDomainLock covers finding #2: AddCertificates
// must take the same per-domain lock as Issue/RenewDomain. With Issue blocking
// while it holds the lock, a concurrent AddCertificates for the same domain must
// block until Issue completes.
func TestAddCertificates_SerializedWithDomainLock(t *testing.T) {
	bi := &blockingIssuer{entered: make(chan struct{}), release: make(chan struct{})}
	mgr := NewManagerWithIssuer(Config{
		Email:     "test@example.com",
		Path:      t.TempDir(),
		Challenge: ChallengeConfig{Type: "http01"},
	}, bi)

	go func() { _, _ = mgr.Issue(context.Background(), []string{"example.com"}) }()
	<-bi.entered // Issue now holds the example.com lock

	addDone := make(chan error, 1)
	go func() {
		addDone <- mgr.AddCertificates("example.com", []byte("KEYDATA"), []byte("CERTDATA"))
	}()

	// AddCertificates must be blocked on the domain lock, not complete.
	select {
	case <-addDone:
		t.Fatal("AddCertificates completed while Issue held the domain lock (not serialized)")
	case <-time.After(150 * time.Millisecond):
	}

	close(bi.release) // let Issue finish and drop the lock
	select {
	case err := <-addDone:
		// It may still fail parsing the fake cert; we only care that it UNBLOCKED.
		_ = err
	case <-time.After(2 * time.Second):
		t.Fatal("AddCertificates did not proceed after the lock was released")
	}
}

func generateTestKeyPairPEM(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestAddCertificates_Validation(t *testing.T) {
	mgr := NewManager(Config{Path: t.TempDir()})
	cert1, key1 := generateTestKeyPairPEM(t, "one.example.com")
	_, key2 := generateTestKeyPairPEM(t, "two.example.com")

	if err := mgr.AddCertificates("", key1, cert1); err == nil {
		t.Fatal("expected error for empty domain")
	}
	if err := mgr.AddCertificates("   ", key1, cert1); err == nil {
		t.Fatal("expected error for whitespace-only domain")
	}
	if err := mgr.AddCertificates("one.example.com", key2, cert1); err == nil {
		t.Fatal("expected error for mismatched cert and keypair")
	}
	if err := mgr.AddCertificates("one.example.com", key1, cert1); err != nil {
		t.Fatalf("expected valid matching keypair to succeed, got: %v", err)
	}
	if _, _, ok := mgr.GetCertFiles("one.example.com"); !ok {
		t.Fatal("expected saved certificate files to be retrievable via GetCertFiles")
	}
}

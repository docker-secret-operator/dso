//go:build unix

package cli

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/audit/integrity"
	"github.com/docker-secret-operator/dso/internal/auditgate"
)

// Credentials that are unreadable for a moment at startup must not leave the
// agent restricted until it is restarted.
func TestAttachIntegrityRetriesAfterAStartupFailure(t *testing.T) {
	dir, path := foundationState(t)
	gate, teardown, err := openAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: path})
	if err != nil {
		t.Fatal(err)
	}
	sink := gate.Sink()
	if err := sink.MarkIntegrityActivated([16]byte{1}, [16]byte{2}); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	cred := filepath.Join(dir, "cred.json")
	if err := integrity.Initialize(audit.IntegrityStatePath(path), integrity.Activation{
		LedgerID: checkpoint.ID{1}, ActivationID: checkpoint.ID{2}, Key: pub, Policy: checkpoint.PolicyStrict,
		MaxAgeSeconds: 600, MaxRecords: 5, Backend: &evidence.S3Config{
			Endpoint: "http://127.0.0.1:1", Region: "r", Bucket: "b", CredentialsFile: cred},
	}); err != nil {
		t.Fatal(err)
	}

	old := integrityRetryMin
	integrityRetryMin = 10 * time.Millisecond
	t.Cleanup(func() { integrityRetryMin = old })
	core, logs := observer.New(zap.InfoLevel)
	stop := attachIntegrity(zap.New(core), sink, path, teardown)
	defer stop()
	const established = "Audit integrity enforcement established after retry"
	if logs.FilterMessage(established).Len() != 0 {
		t.Fatal("established without credentials")
	}
	if err := os.WriteFile(cred, []byte(`{"access_key_id":"a","secret_access_key":"b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for logs.FilterMessage(established).Len() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("never retried")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

//go:build unix

package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/audit/evidence/s3test"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

type anchorSigner struct{ k ed25519.PrivateKey }

func (s anchorSigner) PublicKey() ed25519.PublicKey { return s.k.Public().(ed25519.PublicKey) }
func (s anchorSigner) Sign(_ context.Context, m []byte) ([]byte, error) {
	return ed25519.Sign(s.k, m), nil
}

// A verifier without trusted state must be able to start from a later
// checkpoint: listing from number 1 stops working once the history is long.
func TestIntegrityVerifyFromASuppliedCheckpoint(t *testing.T) {
	signer := anchorSigner{ed25519.NewKeyFromSeed(make([]byte, 32))}
	ledger := checkpoint.ID{1}
	c := &checkpoint.Checkpoint{LedgerID: ledger, ActivationID: checkpoint.ID{2}, LifecycleID: checkpoint.ID{3},
		Number: 30000, Previous: checkpoint.Hash{4}, LedgerSchema: 2, Policy: checkpoint.PolicyStrict,
		MaxAgeSeconds: 600, MaxUnanchored: 5, Kind: checkpoint.KindPeriodic}
	if err := c.Sign(context.Background(), signer); err != nil {
		t.Fatal(err)
	}
	srv := s3test.New()
	defer srv.Close()
	dir := securefstest.TempDir(t)
	cred := filepath.Join(dir, "cred.json")
	if err := os.WriteFile(cred, []byte(`{"access_key_id":"a","secret_access_key":"b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := evidence.NewS3(evidence.S3Config{Endpoint: srv.URL, Region: "r", Bucket: "evidence", CredentialsFile: cred, PathStyle: true, Prefix: "dso"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ledger, c.Number, data); err != nil {
		t.Fatal(err)
	}

	state := filepath.Join(dir, "verifier", "trusted.json")
	run := func(extra ...string) error {
		cmd := newIntegrityVerifyCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"--endpoint", srv.URL, "--region", "r", "--bucket", "evidence", "--path-style",
			"--credentials-file", cred, "--ledger-id", hex.EncodeToString(ledger[:]), "--max-age", "1h",
			"--public-key", hex.EncodeToString(signer.PublicKey()), "--trusted-state", state}, extra...))
		return cmd.Execute()
	}
	d := c.Digest()
	good := "30000=" + hex.EncodeToString(d[:])
	if err := run("--trusted-checkpoint", "30000="+strings.Repeat("0", 64)); err == nil {
		t.Fatal("a wrong digest verified")
	}
	if err := run("--trusted-checkpoint", good); err != nil {
		t.Fatal(err)
	}
	// Trusted state now exists: the flag must not move it backwards.
	if err := run("--trusted-checkpoint", "29999="+hex.EncodeToString(d[:])); err == nil || !strings.Contains(err.Error(), "behind") {
		t.Fatalf("%v", err)
	}
}

//go:build dsosynthetic && dsotest

package centralsvc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

const centralSynthetic = "synthetic-central-value-91c2"

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// authorizingWriter installs a disposable writer (v2 when asked) and returns the verified secret records.
func authorizingWriter(t *testing.T, v2 bool) func() []string {
	t.Helper()
	dir := t.TempDir()
	must(os.Chmod(dir, 0o700))
	p := filepath.Join(dir, "audit.jsonl")
	must(audit.InitializeLedger(p))
	d, err := audit.OpenSynthetic(p, nil)
	must(err)
	if v2 {
		must(audit.ActivateSyntheticV2(d))
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{})
	must(err)
	rec.Start()
	audit.SetDurable(d)
	secretEnforced(t)
	t.Cleanup(func() { audit.SetDurable(nil) })
	return func() []string {
		must(rec.Close(context.Background()))
		audit.SetDurable(nil)
		recs, err := audit.ReadVerified(p)
		must(err)
		_ = d.Close()
		if raw, _ := os.ReadFile(p); strings.Contains(string(raw), centralSynthetic) {
			t.Fatal("value in the ledger")
		}
		var out []string
		for _, r := range recs {
			if r.Event == audit.SecretAuthorizationEvent || r.Event == audit.SecretOutcomeEvent {
				out = append(out, r.Status+" "+r.Container+" "+r.Provider+" "+r.Secret)
			}
		}
		return out
	}
}

func seeded(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	_, err := e.svc.CreateProject(ctx, "alpha", "Alpha")
	must(err)
	_, err = e.svc.CreateEnvironment(ctx, "alpha", "prod", "Prod")
	must(err)
	must(e.svc.CreateSecret(ctx, "alpha", "prod", "db", []byte(centralSynthetic), "a", ""))
	_, err = e.svc.AddVersion(ctx, "alpha", "prod", "db", []byte("second"), "a", "")
	must(err)
	return e
}

func TestSecretEnforced_CentralReadAndRollbackAreAuthorized(t *testing.T) {
	e := seeded(t)
	done := authorizingWriter(t, true)
	v, err := e.svc.GetValue(ctx, "alpha", "prod", "db", 1)
	if err != nil || string(v.Plaintext) != centralSynthetic {
		t.Fatal(err)
	}
	n, err := e.svc.RollbackSecret(ctx, "alpha", "prod", "db", 1, "operator", "")
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if _, err := e.svc.GetValue(ctx, "alpha", "prod", "absent", 0); err == nil {
		t.Fatal("scope mismatch accepted")
	}
	if _, err := e.svc.RollbackSecret(ctx, "alpha", "prod", "db", 99, "operator", ""); err == nil {
		t.Fatal("missing version accepted")
	}
	got := strings.Join(done(), "\n")
	for _, want := range []string{
		"authorized central:get v1 central/alpha/prod db", "acquired central:get v1 central/alpha/prod db",
		"authorized central:rollback from v1 central/alpha/prod db", "delivered central:rollback from v1 central/alpha/prod db",
		"acquisition_failed central:get v0 central/alpha/prod absent",
		"acquisition_failed central:rollback from v99 central/alpha/prod db",
	} {
		if !strings.Contains(got, want) {
			t.Fatal("missing", want, "in\n", got)
		}
	}
}

func TestSecretEnforced_CentralRefusedWriterTouchesNothing(t *testing.T) {
	e := seeded(t)
	done := authorizingWriter(t, false) // cannot authorize
	if v, err := e.svc.GetValue(ctx, "alpha", "prod", "db", 1); !errors.Is(err, audit.ErrSecretNotAuthorized) || v.Plaintext != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RollbackSecret(ctx, "alpha", "prod", "db", 1, "operator", ""); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal(err)
	}
	if m, err := e.svc.ListSecrets(ctx, "alpha", "prod"); err != nil || m[0].LatestVersion != 2 {
		t.Fatal(err, m)
	}
	if r := done(); len(r) != 0 {
		t.Fatal(r)
	}
}

// A rollback whose store transaction fails is not known to be a no-op to the authorization: it is recorded as
// unknown and nothing retries it.
func TestSecretEnforced_CentralRollbackStoreFailureIsUnknown(t *testing.T) {
	e := seeded(t)
	done := authorizingWriter(t, true)
	svc := New(failingAuditStore{Store: e.st}, e.svc.keys, nil)
	if _, err := svc.RollbackSecret(ctx, "alpha", "prod", "db", 1, "operator", ""); err == nil {
		t.Fatal("success reported")
	}
	if got := strings.Join(done(), "\n"); strings.Count(got, "unknown central:rollback from v1") != 1 {
		t.Fatal(got)
	}
}

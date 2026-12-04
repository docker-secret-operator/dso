//go:build dsosynthetic && dsotest

package centralsvc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/crypto"
)

type countingKeys struct {
	crypto.KeyProvider
	n *atomic.Int64
}

func (c countingKeys) Unwrap(ctx context.Context, w, aad []byte) ([]byte, error) {
	c.n.Add(1)
	return c.KeyProvider.Unwrap(ctx, w, aad)
}

func (c countingKeys) Wrap(ctx context.Context, p, aad []byte) ([]byte, error) {
	c.n.Add(1)
	return c.KeyProvider.Wrap(ctx, p, aad)
}

func mutations(s *Service) map[string]func() error {
	second := func(_ any, err error) error { return err }
	return map[string]func() error{
		"create-project":     func() error { return second(s.CreateProject(ctx, "beta", "Beta")) },
		"create-environment": func() error { return second(s.CreateEnvironment(ctx, "alpha", "dev", "Dev")) },
		"create-secret":      func() error { return s.CreateSecret(ctx, "alpha", "prod", "api", []byte(centralSynthetic), "a", "") },
		"add-version": func() error {
			return second(s.AddVersion(ctx, "alpha", "prod", "db", []byte(centralSynthetic), "a", ""))
		},
		"disable-version":    func() error { return s.DisableVersion(ctx, "alpha", "prod", "db", 1, "a") },
		"delete-secret":      func() error { return s.DeleteSecret(ctx, "alpha", "prod", "db", "a") },
		"rename-project":     func() error { return s.RenameProject(ctx, "alpha", "gamma", "G", "a") },
		"rename-environment": func() error { return s.RenameEnvironment(ctx, "alpha", "prod", "live", "L", "a") },
		"delete-environment": func() error { return s.DeleteEnvironment(ctx, "alpha", "prod", "a") },
		"delete-project":     func() error { return s.DeleteProject(ctx, "alpha", "a") },
	}
}

func rowDigest(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var out string
	for _, q := range []string{
		`SELECT group_concat(id||slug) FROM projects`, `SELECT group_concat(id||slug) FROM environments`,
		`SELECT count(*)||':'||ifnull(sum(deleted_at IS NOT NULL),0) FROM secrets`, `SELECT count(*)||':'||ifnull(sum(disabled_at IS NOT NULL),0) FROM secret_versions`,
		`SELECT count(*) FROM audit_events`, `SELECT count(*) FROM store_meta`,
	} {
		var v sql.NullString
		if err := db.QueryRow(q).Scan(&v); err != nil {
			t.Fatal(q, err)
		}
		out += v.String + "|"
	}
	return out
}

// Without an authorization no mutation touches the store or uses a key (OD-D49).
func TestSecretEnforced_EveryCentralMutationNeedsAuthorizationFirst(t *testing.T) {
	e := seeded(t)
	before := rowDigest(t, e.dbPath)
	var used atomic.Int64
	svc := New(e.st, countingKeys{e.svc.keys, &used}, nil)
	done := authorizingWriter(t, false) // cannot authorize
	for name, run := range mutations(svc) {
		if err := run(); !errors.Is(err, audit.ErrSecretNotAuthorized) {
			t.Error(name, "ran without authorization:", err)
		}
	}
	if n := used.Load(); n != 0 {
		t.Error("a key was used before authorization:", n)
	}
	if after := rowDigest(t, e.dbPath); after != before {
		t.Fatalf("store changed:\n%s\n%s", before, after)
	}
	if r := done(); len(r) != 0 {
		t.Fatal(r)
	}
}

// Each mutation is authorized for its own operation and scope, and its outcome recorded once.
func TestSecretEnforced_CentralMutationsAreRecordedWithTheirScope(t *testing.T) {
	e := seeded(t)
	done := authorizingWriter(t, true)
	m := mutations(e.svc)
	for _, name := range []string{"create-project", "create-environment", "create-secret", "add-version", "disable-version", "delete-secret", "rename-environment"} {
		if err := m[name](); err != nil {
			t.Fatal(name, err)
		}
	}
	// a project that still has environments is not deleted: no cascade is authorized or performed
	if err := e.svc.DeleteProject(ctx, "alpha", "a"); err == nil {
		t.Fatal("cascading delete")
	}
	got := strings.Join(done(), "\n")
	for _, want := range []string{
		"delivered central:create-project central/beta/- *", "delivered central:create-environment central/alpha/dev *",
		"delivered central:create-secret central/alpha/prod api", "delivered central:add-version central/alpha/prod db",
		"delivered central:disable-version v1 central/alpha/prod db", "delivered central:delete-secret central/alpha/prod db",
		"delivered central:rename-environment to live central/alpha/prod *", "unknown central:delete-project central/alpha/- *",
	} {
		if strings.Count(got, want) != 1 {
			t.Error("want exactly one:", want, "\n", got)
		}
	}
}

func TestSecretEnforced_CentralMutationStoreFailureIsUnknown(t *testing.T) {
	e := seeded(t)
	done := authorizingWriter(t, true)
	svc := New(failingAuditStore{Store: e.st}, e.svc.keys, nil)
	if _, err := svc.AddVersion(ctx, "alpha", "prod", "db", []byte(centralSynthetic), "a", ""); err == nil {
		t.Fatal("success reported")
	}
	if got := strings.Join(done(), "\n"); strings.Count(got, "unknown central:add-version central/alpha/prod db") != 1 {
		t.Fatal(got)
	}
}

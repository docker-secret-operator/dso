//go:build dsotest

package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/centralsvc"
	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

type lcStore struct{ db, key string }

func (s lcStore) flags() []string {
	return []string{"--db", s.db, "--key-provider", "file", "--key-file", s.key}
}

func (s lcStore) run(args ...string) (string, error) {
	return centralCommand(append(args, s.flags()...)...)
}

// lcNew builds a store at the given number of migrations, with one project wrapped by its key and no binding.
// migrations 0 means the current schema.
func lcNew(t *testing.T, migrations int) lcStore {
	t.Helper()
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	s := lcStore{db: filepath.Join(securefstest.TempDir(t), "c.db"), key: filepath.Join(securefstest.TempDir(t), "root.key")}
	if _, err := crypto.InstallKeyFile(s.key); err != nil {
		t.Fatal(err)
	}
	kp, err := crypto.NewFileKeyProvider(s.key)
	if err != nil {
		t.Fatal(err)
	}
	all, err := sqlite.EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if migrations > 0 {
		all = all[:migrations]
	}
	ctx := context.Background()
	st, err := sqlite.Open(ctx, s.db, sqlite.Options{Migrations: all})
	if err != nil {
		t.Fatal(err)
	}
	dek, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	aad, err := crypto.DEKAAD("p1", kp.ID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := kp.Wrap(ctx, dek, aad)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "p1", Slug: "alpha", WrappedDEK: wrapped, DEKKeyID: kp.ID()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s lcStore) schema(t *testing.T) (version, bindings int) {
	t.Helper()
	st, err := sqlite.Open(context.Background(), s.db, sqlite.Options{KeepSchema: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	version, err = st.SchemaVersion(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if version >= 2 {
		m, err := st.ListMeta(context.Background(), "binding.")
		if err != nil {
			t.Fatal(err)
		}
		bindings = len(m)
	}
	return version, bindings
}

func lcHash(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func latestSchema(t *testing.T) int {
	t.Helper()
	v, err := sqlite.LatestSchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Reads and ordinary mutations on an older or unbound store refuse and change nothing.
func TestCentralLifecycle_OrdinaryCommandsNeverMigrateOrAdopt(t *testing.T) {
	for name, migrations := range map[string]int{"older": 1, "unbound": 0} {
		s := lcNew(t, migrations)
		before := lcHash(t, s.db)
		for _, args := range [][]string{
			{"project", "list"}, {"environment", "list", "alpha"}, {"secret", "list", "alpha", "prod"},
			{"secret", "versions", "alpha", "prod", "db"}, {"project", "create", "beta"}, {"project", "delete", "alpha"},
		} {
			if _, err := s.run(args...); !errors.Is(err, centralsvc.ErrSchemaNotCurrent) {
				t.Error(name, args, "was not refused:", err)
			}
		}
		if lcHash(t, s.db) != before {
			t.Fatal(name, "store modified")
		}
	}
}

// Backup of an older store leaves its schema, binding and records alone.
func TestCentralLifecycle_BackupOfAnOlderStoreDoesNotChangeIt(t *testing.T) {
	s := lcNew(t, 1)
	out := filepath.Join(securefstest.TempDir(t), "b.db")
	if _, err := centralCommand("backup", "--db", s.db, "--out", out); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.db, out} {
		if v, _ := (lcStore{db: path}).schema(t); v != 1 {
			t.Fatal(path, v)
		}
	}
	if m, _ := filepath.Glob(s.db + ".pre-migration-*"); len(m) != 0 {
		t.Fatal(m)
	}
}

// Without an authorization, migrate, adopt, backup, init and restore change and export nothing.
func TestSecretEnforced_CentralLifecycleNeedsAuthorization(t *testing.T) {
	older, unbound := lcNew(t, 1), lcNew(t, 0)
	fresh := lcStore{db: filepath.Join(securefstest.TempDir(t), "new.db"), key: filepath.Join(securefstest.TempDir(t), "new.key")}
	out := filepath.Join(securefstest.TempDir(t), "b.db")
	cand := filepath.Join(securefstest.TempDir(t), "cand.db")
	if _, err := centralCommand("backup", "--db", unbound.db, "--out", cand); err != nil {
		t.Fatal(err)
	}
	h1, h2 := lcHash(t, older.db), lcHash(t, unbound.db)
	secretEnforced(t)
	audit.SetDurable(nil) // no writer: nothing can authorize
	for name, err := range map[string]error{
		"migrate": second(older.run("migrate")),
		"adopt":   second(unbound.run("adopt")),
		"backup":  second(centralCommand("backup", "--db", older.db, "--out", out)),
		"init":    second(fresh.run("init")),
		"restore": second(unbound.run("restore", "--from", cand, "--force")),
	} {
		if !errors.Is(err, audit.ErrSecretNotAuthorized) {
			t.Error(name, "ran without authorization:", err)
		}
	}
	if lcHash(t, older.db) != h1 || lcHash(t, unbound.db) != h2 {
		t.Fatal("a store changed")
	}
	for _, p := range []string{out, fresh.db, fresh.key} {
		if _, err := os.Stat(p); err == nil {
			t.Fatal("created without authorization:", p)
		}
	}
	if m, _ := filepath.Glob(older.db + ".pre-migration-*"); len(m) != 0 {
		t.Fatal("an export happened:", m)
	}
}

func second(_ string, err error) error { return err }

func TestCentralLifecycle_ExplicitMigrateThenAdopt(t *testing.T) {
	s := lcNew(t, 1)
	if _, err := s.run("migrate"); err != nil {
		t.Fatal(err)
	}
	if v, b := s.schema(t); v != latestSchema(t) || b != 0 {
		t.Fatal("migrate must not adopt:", v, b)
	}
	if m, _ := filepath.Glob(s.db + ".pre-migration-v1-*.bak"); len(m) != 1 {
		t.Fatal("pre-migration copy:", m)
	}
	// a different key cannot adopt
	other := lcStore{db: s.db, key: lcNew(t, 0).key}
	if _, err := other.run("adopt"); !errors.Is(err, centralsvc.ErrWrongRootKey) {
		t.Fatal(err)
	}
	if _, b := s.schema(t); b != 0 {
		t.Fatal("bound by the wrong key")
	}
	if _, err := s.run("adopt"); err != nil {
		t.Fatal(err)
	}
	if _, b := s.schema(t); b != 3 {
		t.Fatal("not bound", b)
	}
	// a conflicting binding is never overwritten
	if _, err := other.run("adopt"); !errors.Is(err, centralsvc.ErrWrongRootKey) {
		t.Fatal(err)
	}
	if _, err := other.run("migrate"); !errors.Is(err, centralsvc.ErrWrongRootKey) {
		t.Fatal(err)
	}
	if out, err := s.run("project", "list"); err != nil || !strings.Contains(out, "alpha") {
		t.Fatal(err, out)
	}
}

func TestCentralLifecycle_RestoreOverAnUnrelatedStoreIsRefused(t *testing.T) {
	active, mine := lcNew(t, 0), lcNew(t, 0)
	for _, s := range []lcStore{active, mine} {
		if _, err := s.run("adopt"); err != nil {
			t.Fatal(err)
		}
	}
	cand := filepath.Join(securefstest.TempDir(t), "cand.db")
	if _, err := centralCommand("backup", "--db", mine.db, "--out", cand); err != nil {
		t.Fatal(err)
	}
	before := lcHash(t, active.db)
	target := lcStore{db: active.db, key: mine.key}
	if _, err := target.run("restore", "--from", cand, "--force"); !errors.Is(err, centralsvc.ErrWrongRootKey) {
		t.Fatal("restored over an unrelated store:", err)
	}
	if lcHash(t, active.db) != before {
		t.Fatal("active store changed")
	}
}

// Beside a running agent (or a socket that cannot be talked to) mutations and lifecycle commands refuse and
// never fall back to standalone execution.
func TestCentralLifecycle_OfflineOnlyBesideAnAgentSocket(t *testing.T) {
	s := lcNew(t, 0)
	if _, err := s.run("adopt"); err != nil {
		t.Fatal(err)
	}
	before := lcHash(t, s.db)
	dir, err := os.MkdirTemp("", "lc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	t.Setenv("DSO_SOCKET_PATH", sock)
	real := centralAuthority
	centralAuthority = func() (func(), error) { t.Error("standalone ownership was attempted"); return func() {}, nil }
	t.Cleanup(func() { centralAuthority = real })
	for _, args := range [][]string{{"project", "create", "beta"}, {"project", "delete", "alpha"}, {"adopt"}, {"migrate"}} {
		if _, err := s.run(args...); err == nil {
			t.Error(args, "ran beside an agent socket")
		}
	}
	if lcHash(t, s.db) != before {
		t.Fatal("store changed")
	}
}

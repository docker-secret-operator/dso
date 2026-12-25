package cli

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// A standalone value request on an older store is refused before it is opened: nothing is migrated, adopted or
// authorized.
func TestCentralValueCommands_NeverMigrateAnOlderStore(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(securefstest.TempDir(t), "c.db")
	key := filepath.Join(securefstest.TempDir(t), "root.key")
	if _, err := crypto.InstallKeyFile(key); err != nil {
		t.Fatal(err)
	}
	all, err := sqlite.EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, db, sqlite.Options{Migrations: all[:1]})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "p-old", Slug: "alpha", WrappedDEK: []byte("wrapped"), DEKKeyID: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	sum := func() [32]byte {
		b, err := os.ReadFile(db)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	before := sum()
	for name, args := range map[string][]string{
		"get":      {"secret", "get", "alpha", "prod", "db", "--reveal"},
		"rollback": {"secret", "rollback", "alpha", "prod", "db", "1"},
	} {
		cmd := NewCentralCmd()
		cmd.SetArgs(append(args, "--db", db, "--key-provider", "file", "--key-file", key))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "not current") {
			t.Errorf("%s: want a not-current refusal, got %v", name, err)
		}
		if sum() != before {
			t.Fatalf("%s modified the store", name)
		}
	}
}

// Current schema, a project wrapped by the configured key, no binding: only the binding rule can refuse it.
func TestCentralValueCommands_NeverAdoptAnUnboundStoreWithProjects(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(securefstest.TempDir(t), "c.db")
	key := filepath.Join(securefstest.TempDir(t), "root.key")
	if _, err := crypto.InstallKeyFile(key); err != nil {
		t.Fatal(err)
	}
	kp, err := crypto.NewFileKeyProvider(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, db, sqlite.Options{})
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
	for name, args := range map[string][]string{
		"get":      {"secret", "get", "alpha", "prod", "db", "--reveal"},
		"rollback": {"secret", "rollback", "alpha", "prod", "db", "1"},
	} {
		cmd := NewCentralCmd()
		cmd.SetArgs(append(args, "--db", db, "--key-provider", "file", "--key-file", key))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "never adopts") {
			t.Errorf("%s: want a binding refusal, got %v", name, err)
		}
		st, err := sqlite.Open(ctx, db, sqlite.Options{NoMigrate: true})
		if err != nil {
			t.Fatal(err)
		}
		m, err := st.ListMeta(ctx, "binding.")
		_ = st.Close()
		if err != nil || len(m) != 0 {
			t.Fatalf("%s adopted the store: %d %v", name, len(m), err)
		}
	}
}

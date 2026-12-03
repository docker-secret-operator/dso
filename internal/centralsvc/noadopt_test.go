package centralsvc

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// The open path itself, without the earlier file inspection: even if a store changes after that inspection, a
// value request neither migrates it nor adopts it.
func TestValueOpen_NeverMigratesOrAdopts(t *testing.T) {
	dir := securefstest.TempDir(t)
	key := filepath.Join(securefstest.TempDir(t), "root.key")
	if _, err := crypto.InstallKeyFile(key); err != nil {
		t.Fatal(err)
	}
	kp, err := crypto.NewFileKeyProvider(key)
	if err != nil {
		t.Fatal(err)
	}
	all, err := sqlite.EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}

	older := filepath.Join(dir, "older.db")
	st, err := sqlite.Open(ctx, older, sqlite.Options{Migrations: all[:1]})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if _, err := sqlite.Open(ctx, older, sqlite.Options{NoMigrate: true}); !errors.Is(err, sqlite.ErrSchemaNotCurrent) {
		t.Fatal("older store opened:", err)
	}
	st, err = sqlite.Open(ctx, older, sqlite.Options{Migrations: all[:1]})
	if err != nil {
		t.Fatal("the store was migrated by the refused open:", err)
	}
	if v, err := st.SchemaVersion(ctx); err != nil || v != 1 {
		t.Fatal(v, err)
	}
	_ = st.Close()

	missing := filepath.Join(dir, "missing.db")
	if _, err := sqlite.Open(ctx, missing, sqlite.Options{NoMigrate: true}); err == nil {
		t.Fatal("a missing store was created")
	}

	unbound := filepath.Join(dir, "unbound.db")
	st, err = sqlite.Open(ctx, unbound, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	dek, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := kp.Wrap(ctx, dek, mustAAD(t)(crypto.DEKAAD("p1", kp.ID(), 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, store.Project{ID: "p1", Slug: "alpha", WrappedDEK: wrapped, DEKKeyID: kp.ID()}); err != nil {
		t.Fatal(err)
	}
	svc := New(st, kp, nil)
	svc.NoAdopt = true
	if err := svc.Bind(ctx); !errors.Is(err, ErrSchemaNotCurrent) {
		t.Fatal("an unbound store was adopted:", err)
	}
	if m, err := st.ListMeta(ctx, "binding."); err != nil || len(m) != 0 {
		t.Fatal("binding written:", len(m), err)
	}
	svc.NoAdopt = false // control: the same store is adoptable by an administrative open
	if err := svc.Bind(ctx); err != nil {
		t.Fatal(err)
	}
}

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func deleteFixture(t *testing.T) (*Vault, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DSO_MASTER_KEY", "")
	if err := InitDefault(); err != nil {
		t.Fatal(err)
	}
	v, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range [][2]string{{"app", "a"}, {"app", "b"}, {"other", "a"}} {
		if err := v.Set(k[0], k[1], "synthetic-"+k[0]+k[1]); err != nil {
			t.Fatal(err)
		}
	}
	return v, filepath.Join(os.Getenv("HOME"), ".dso", "vault.enc")
}

func reload(t *testing.T) *Vault {
	t.Helper()
	v, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDelete_RemovesOnlyTheNamedSecret(t *testing.T) {
	v, file := deleteFixture(t)
	if err := v.Delete("app", "a"); err != nil {
		t.Fatal(err)
	}
	r := reload(t)
	if _, err := r.Get("app", "a"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal(err)
	}
	for _, k := range [][2]string{{"app", "b"}, {"other", "a"}} {
		if s, err := r.Get(k[0], k[1]); err != nil || s.Value != "synthetic-"+k[0]+k[1] {
			t.Fatal(k, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(file))
	for _, e := range entries {
		if strings.Contains(e.Name(), "tmp") {
			t.Fatal("temporary file left:", e.Name())
		}
	}
}

func TestDelete_MissingSecretLeavesTheFileUntouched(t *testing.T) {
	v, file := deleteFixture(t)
	before, _ := os.ReadFile(file)
	for _, k := range [][2]string{{"app", "zz"}, {"nope", "a"}} {
		if err := v.Delete(k[0], k[1]); !errors.Is(err, ErrSecretNotFound) {
			t.Fatal(k, err)
		}
	}
	if after, _ := os.ReadFile(file); string(after) != string(before) {
		t.Fatal("file rewritten")
	}
	for _, k := range [][2]string{{"", "a"}, {"app", ""}, {"..", "a"}, {"app", "../a"}} {
		if err := v.Delete(k[0], k[1]); err == nil {
			t.Fatal("accepted", k)
		}
	}
}

func TestDelete_PersistenceFailureIsNotSuccess(t *testing.T) {
	v, _ := deleteFixture(t)
	orig := renameFile
	renameFile = func(string, string) error { return errors.New("injected") }
	err := v.Delete("app", "a")
	renameFile = orig
	if err == nil || IsCommitted(err) {
		t.Fatal("pre-commit failure misreported:", err)
	}
	if _, err := reload(t).Get("app", "a"); err != nil {
		t.Fatal("secret lost on a failed delete:", err)
	}
	if _, err := v.Get("app", "a"); err != nil {
		t.Fatal("memory diverged:", err)
	}
	origSync := syncDir
	syncDir = func(string) error { return errors.New("injected") }
	err = v.Delete("app", "a")
	syncDir = origSync
	if !IsCommitted(err) {
		t.Fatal("unconfirmed durability must be reported as committed-uncertain:", err)
	}
	if _, err := reload(t).Get("app", "a"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal(err)
	}
}

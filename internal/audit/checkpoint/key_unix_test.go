//go:build unix

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

func TestKeyLifecycle(t *testing.T) {
	dir := securefstest.TempDir(t)
	path := filepath.Join(dir, "keys", "ckpt.key")
	if _, err := LoadFileSigner(path, KeyID{1}); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("loading created a key")
	}
	pub, err := GenerateKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKeyFile(path); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("second generation: %v", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("the key was replaced")
	}
	if es, _ := os.ReadDir(filepath.Dir(path)); len(es) != 1 {
		t.Fatalf("temporary files remain: %v", es)
	}
	s, err := LoadFileSigner(path, KeyIDOf(pub))
	if err != nil {
		t.Fatal(err)
	}
	c := first(t, s)
	if _, err := Verify(Input{LedgerID: ID{1}, Keys: nil, Chain: testChain(2)}, []*Checkpoint{c}); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("no trust configured: %v", err)
	}
	if _, err := LoadFileSigner(path, KeyID{9}); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("substitution: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFileSigner(path, KeyIDOf(pub)); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("readable key: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(keyHeader+"zz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFileSigner(path, KeyIDOf(pub)); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("corrupt: %v", err)
	}
}

func TestKeyDirectorySyncFailureIsNotSuccess(t *testing.T) {
	path := filepath.Join(securefstest.TempDir(t), "ckpt.key")
	orig := syncKeyDir
	t.Cleanup(func() { syncKeyDir = orig })
	boom := errors.New("injected")
	syncKeyDir = func(string) error { return boom }
	if pub, err := GenerateKeyFile(path); !errors.Is(err, boom) || pub != nil {
		t.Fatalf("%v", err)
	}
	syncKeyDir = orig
	if _, err := GenerateKeyFile(path); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("retry replaced the installed key: %v", err)
	}
}

//go:build unix

package crypto

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyInstall_DirectorySyncFailureIsNotSuccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	orig := syncKeyDir
	t.Cleanup(func() { syncKeyDir = orig })
	boom := errors.New("injected directory sync failure")
	syncKeyDir = func(string) error { return boom }
	path := filepath.Join(dir, "root.key")
	err := installExclusive(path, []byte("material"))
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "durability is unconfirmed") {
		t.Fatalf("%v", err)
	}
	// The file is installed: it must not be silently replaced by a retry.
	syncKeyDir = orig
	if err := installExclusive(path, []byte("other")); err == nil {
		t.Fatal("a retry replaced the installed key")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "material" {
		t.Fatalf("%q %v", b, err)
	}
}

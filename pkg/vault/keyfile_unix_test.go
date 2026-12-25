//go:build unix

package vault

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMasterKeyFile_UnsafeIsRefusedNotRepaired(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".dso")
	for _, err := range []error{os.Chmod(home, 0o700), os.Mkdir(dir, 0o700)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("DSO_MASTER_KEY", "")
	key := filepath.Join(dir, "master.key")
	if err := os.WriteFile(key, []byte("k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := getMasterKey(); err != nil || got != "k" {
		t.Fatalf("safe key: %q %v", got, err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := getMasterKey(); err == nil {
		t.Fatal("accepted a world-readable key")
	}
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode was repaired: %v %v", fi, err)
	}
	real := filepath.Join(dir, "real")
	for _, err := range []error{os.Chmod(key, 0o600), os.Rename(key, real), os.Symlink(real, key)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := getMasterKey(); err == nil {
		t.Fatal("followed a symlinked key")
	}
}

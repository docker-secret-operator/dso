//go:build unix

package vault

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVaultOperationsRefuseGroupWritableDirectory(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("DSO_MASTER_KEY", "")
	if err := InitDefault(); err != nil {
		t.Fatal(err)
	}
	v, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(home, ".dso"), 0o770); err != nil {
		t.Fatal(err)
	}
	// The environment key removes the key-file check, leaving the directory check.
	t.Setenv("DSO_MASTER_KEY", v.masterKey)
	if _, err := LoadDefault(); err == nil {
		t.Error("load accepted")
	}
	if err := InitDefault(); err == nil {
		t.Error("init accepted")
	}
	if err := v.Set("p", "k", "v"); err == nil {
		t.Error("write accepted")
	}
	if err := v.Save(); err == nil {
		t.Error("save accepted")
	}
}

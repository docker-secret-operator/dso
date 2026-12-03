//go:build unix

package vault

import (
	"os"
	"syscall"
	"testing"
)

func TestCreationUnderUmask0002_Vault(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("DSO_MASTER_KEY", "")
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	if err := InitDefault(); err != nil {
		t.Fatal(err)
	}
	v, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Set("p", "k", "v"); err != nil {
		t.Fatal(err)
	}
}

//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCreationUnderUmask0002_SocketDirectory(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	if err := prepareSocketPath(filepath.Join(base, "run", "dso", "a.sock"), 0o750); err != nil {
		t.Fatal(err)
	}
}

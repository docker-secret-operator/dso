//go:build unix

package audit

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// What DSO creates itself must pass its own checks under umask 0002.
func TestCreationUnderUmask0002_AuditState(t *testing.T) {
	base := t.TempDir()
	must(t, os.Chmod(base, 0o700))
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	p := filepath.Join(base, "new", "state", "audit.jsonl")
	must(t, InitializeLedger(p))
	d, err := openWith(p, openOptions{})
	must(t, err)
	must(t, d.Close())
}

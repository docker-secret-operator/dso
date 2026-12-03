//go:build unix

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The pre-upgrade layout: a group-writable parent of the state directory.
func TestOpenRefusesGroupWritableParentWithGuidance(t *testing.T) {
	parent := filepath.Join(ownedDir(t), "lib")
	p := filepath.Join(parent, "state", "audit.jsonl")
	must(t, os.MkdirAll(filepath.Dir(p), 0o700))
	prepareState(p)
	must(t, os.Chmod(parent, 0o770))
	d, err := openWith(p, openOptions{})
	if err == nil {
		_ = d.Close()
		t.Fatal("opened below a group-writable parent")
	}
	if !errors.Is(err, ErrAuditUnsafePath) || !strings.Contains(err.Error(), "docker dso repair permissions") {
		t.Fatalf("%v", err)
	}
	if fi, err := os.Stat(parent); err != nil || fi.Mode().Perm() != 0o770 {
		t.Fatal("the parent was changed")
	}
}

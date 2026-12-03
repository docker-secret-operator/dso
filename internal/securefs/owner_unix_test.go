//go:build unix

package securefs

import (
	"os"
	"path/filepath"
	"testing"
)

// The owner checks are exercised by changing who "the current user" is, which
// does not need a second account. Root stays trusted, so the files must not be
// root's.
func TestWrongOwnerIsRefused(t *testing.T) {
	dir := private(t)
	p := filepath.Join(dir, "f")
	put(t, p, "x")
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	real, orig := os.Geteuid(), currentUID
	currentUID = func() int { return real + 1 }
	t.Cleanup(func() { currentUID = orig })
	if CheckOpenFile(f, p) == nil {
		t.Error("accepted another account's file")
	}
	if CheckOwnedNotShared(f) == nil {
		t.Error("accepted another account's companion")
	}
	if real != 0 && CheckDirChain(dir) == nil {
		t.Error("accepted another account's directory")
	}
}

//go:build unix

package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompanionsAndReplacementAreRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "c.db")
	victim := filepath.Join(dir, "victim")
	for _, p := range []string{db, victim} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkCompanions(db); err != nil {
		t.Fatalf("no companions: %v", err)
	}
	for _, sfx := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Symlink(victim, db+sfx); err != nil {
			t.Fatal(err)
		}
		if checkCompanions(db) == nil {
			t.Errorf("accepted a linked %s", sfx)
		}
		if err := os.Remove(db + sfx); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db+sfx, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(db+sfx, 0o666); err != nil {
			t.Fatal(err)
		}
		if checkCompanions(db) == nil {
			t.Errorf("accepted a world-writable %s", sfx)
		}
		if err := os.Remove(db + sfx); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Lstat(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameDatabase(db, before); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(victim, db); err != nil {
		t.Fatal(err)
	}
	if sameDatabase(db, before) == nil {
		t.Fatal("replacement not detected")
	}
}

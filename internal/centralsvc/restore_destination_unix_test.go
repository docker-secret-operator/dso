//go:build unix

package centralsvc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// restoreFixture is a private directory holding an active file and a candidate.
func restoreFixture(t *testing.T) (dir, db, cand string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, cand = filepath.Join(dir, "c.db"), filepath.Join(dir, "candidate")
	for p, body := range map[string]string{db: "old", cand: "new"} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, db, cand
}

func wantContent(t *testing.T, p, want string) {
	t.Helper()
	if b, err := os.ReadFile(p); err != nil || string(b) != want {
		t.Fatalf("%s: %q %v, want %q", p, b, err, want)
	}
}

func wantNoTemp(t *testing.T, db string) {
	t.Helper()
	if m, _ := filepath.Glob(db + ".restoring-*"); len(m) != 0 {
		t.Fatalf("temporary files remain: %v", m)
	}
}

func TestReplaceDatabase_RenameFailureKeepsThePreviousFile(t *testing.T) {
	_, db, cand := restoreFixture(t)
	orig := restoreRename
	t.Cleanup(func() { restoreRename = orig })
	boom := errors.New("injected rename failure")
	restoreRename = func(string, string) error { return boom }
	err := replaceDatabaseFile(db, cand)
	var ue *unconfirmedDurabilityError
	if !errors.Is(err, boom) || errors.As(err, &ue) {
		t.Fatalf("%v", err)
	}
	wantContent(t, db, "old")
	wantNoTemp(t, db)
}

func TestReplaceDatabase_DirectorySyncFailureIsUnconfirmedNotSuccess(t *testing.T) {
	_, db, cand := restoreFixture(t)
	orig := restoreSyncDir
	t.Cleanup(func() { restoreSyncDir = orig })
	calls := 0
	restoreSyncDir = func(string) error { calls++; return errors.New("injected directory sync failure") }
	err := replaceDatabaseFile(db, cand)
	var ue *unconfirmedDurabilityError
	if !errors.As(err, &ue) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	wantContent(t, db, "new") // the rename happened; it is not undone or retried
	wantNoTemp(t, db)
}

func TestReplaceDatabase_DestinationCannotRedirectTheWrite(t *testing.T) {
	dir, db, cand := restoreFixture(t)
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{os.Remove(db), os.Symlink(victim, db)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = replaceDatabaseFile(db, cand) // replaces the link itself or refuses
	wantContent(t, victim, "keep")

	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(db, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := replaceDatabaseFile(db, cand); err == nil {
		t.Fatal("replaced a directory")
	}
	wantNoTemp(t, db)

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := replaceDatabaseFile(filepath.Join(dir, "other.db"), cand); err == nil {
		t.Fatal("wrote into a world-writable directory")
	}
}

func TestReplaceDatabase_LinkedCandidateIsRefused(t *testing.T) {
	dir, db, cand := restoreFixture(t)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(cand, link); err != nil {
		t.Fatal(err)
	}
	if err := replaceDatabaseFile(db, link); err == nil {
		t.Fatal("followed a linked candidate")
	}
	wantContent(t, db, "old")
	wantNoTemp(t, db)
}

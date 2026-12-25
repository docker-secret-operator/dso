//go:build unix

package centralsvc

// Destination safety of the replacement step Restore uses (sqlite/displace.go).
// The test names are required by scripts/qualify-security.sh.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// destinationFixture is a private directory holding an active file and a candidate.
func destinationFixture(t *testing.T) (dir, db, cand string) {
	t.Helper()
	dir = securefstest.TempDir(t)
	db, cand = filepath.Join(dir, "c.db"), filepath.Join(dir, "candidate")
	for p, body := range map[string]string{db: "old", cand: "new"} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, db, cand
}

func replaceForTest(t *testing.T, db, cand string, opts ...sqlite.DisplaceOption) error {
	t.Helper()
	lock, err := sqlite.AcquireExclusiveCentralLock(db, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	repl, err := lock.PrepareReplacement(db, cand)
	if err != nil {
		return err
	}
	defer func() { _ = repl.Abandon() }()
	baseline, err := lock.BaselineAfterClose(db)
	if err != nil {
		return err
	}
	_, err = lock.ReplaceActiveDatabase(db, repl, baseline, opts...)
	return err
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
	_, db, cand := destinationFixture(t)
	// Removing the prepared file makes the install rename fail.
	err := replaceForTest(t, db, cand, sqlite.WithBeforeInstall(func() {
		m, _ := filepath.Glob(db + ".restoring-*")
		if len(m) != 1 || os.Remove(m[0]) != nil {
			t.Fatalf("prepared file: %v", m)
		}
	}))
	var ide *sqlite.InstallDurabilityError
	if err == nil || errors.As(err, &ide) {
		t.Fatalf("%v", err)
	}
	wantContent(t, db, "old")
	wantNoTemp(t, db)
}

func TestReplaceDatabase_DirectorySyncFailureIsUnconfirmedNotSuccess(t *testing.T) {
	_, db, cand := destinationFixture(t)
	installed := false
	err := replaceForTest(t, db, cand,
		sqlite.WithBeforeInstall(func() { installed = true }),
		sqlite.WithSyncDirForTesting(func(string) error {
			if installed {
				return errors.New("injected directory sync failure")
			}
			return nil
		}))
	var ide *sqlite.InstallDurabilityError
	if !errors.As(err, &ide) {
		t.Fatalf("%v", err)
	}
	wantContent(t, db, "new") // the install happened; it is not undone
	wantNoTemp(t, db)
}

func TestReplaceDatabase_DestinationCannotRedirectTheWrite(t *testing.T) {
	dir, db, cand := destinationFixture(t)
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{os.Remove(db), os.Symlink(victim, db)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := replaceForTest(t, db, cand); err == nil {
		t.Fatal("replaced through a link")
	}
	wantContent(t, victim, "keep")

	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(db, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := replaceForTest(t, db, cand); err == nil {
		t.Fatal("replaced a directory")
	}
	wantNoTemp(t, db)

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.db")
	if err := replaceForTest(t, other, cand); err == nil {
		t.Fatal("wrote into a world-writable directory")
	}
}

func TestReplaceDatabase_LinkedCandidateIsRefused(t *testing.T) {
	dir, db, cand := destinationFixture(t)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(cand, link); err != nil {
		t.Fatal(err)
	}
	if err := replaceForTest(t, db, link); err == nil {
		t.Fatal("followed a linked candidate")
	}
	wantContent(t, db, "old")
	wantNoTemp(t, db)
}

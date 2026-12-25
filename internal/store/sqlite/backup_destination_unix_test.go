//go:build unix

package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func privateDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestBackup_UnsafeDestinationsAreRefusedAndUntouched(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(privateDir(t), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	dir := privateDir(t)
	victim := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link, subdir := filepath.Join(dir, "link"), filepath.Join(dir, "sub")
	open := filepath.Join(dir, "open")
	for _, err := range []error{os.Symlink(victim, link), os.Mkdir(subdir, 0o700), os.Mkdir(open, 0o700), os.Chmod(open, 0o777), os.Symlink(open, filepath.Join(dir, "toopen"))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, dest := range map[string]string{
		"existing file": victim, "symlink": link, "directory": subdir,
		"writable parent": filepath.Join(open, "b"), "link to writable parent": filepath.Join(dir, "toopen", "b"),
	} {
		if got, err := s.Backup(ctx, dest); err == nil || got != "" {
			t.Errorf("%s: backup accepted (%q, %v)", name, got, err)
		}
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("unrelated file changed: %q %v", b, err)
	}
	if es, _ := os.ReadDir(open); len(es) != 0 {
		t.Fatalf("something was written to the unsafe directory: %v", es)
	}
}

func TestBackup_FileSyncFailureLeavesNoBackup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(privateDir(t), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	orig := syncBackupFile
	t.Cleanup(func() { syncBackupFile = orig })
	boom := errors.New("injected file sync failure")
	syncBackupFile = func(string) error { return boom }
	dest := filepath.Join(privateDir(t), "b.db")
	if got, err := s.Backup(ctx, dest); !errors.Is(err, boom) || got != "" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("an unsynced backup was left behind: %v", err)
	}
}

func TestMigrationBackup_SyncFailuresStopTheMigration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(privateDir(t), "c.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	v, err := s.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f, d := syncBackupFile, syncBackupDir
	t.Cleanup(func() { syncBackupFile, syncBackupDir = f, d })
	boom := errors.New("injected sync failure")
	for name, arm := range map[string]func(){
		"file":      func() { syncBackupFile = func(string) error { return boom } },
		"directory": func() { syncBackupDir = func(string) error { return boom } },
	} {
		syncBackupFile, syncBackupDir = f, d
		arm()
		if _, err := s.backupBeforeMigration(ctx, s.Path(), v); !errors.Is(err, boom) {
			t.Errorf("%s sync failure: %v", name, err)
		}
	}
}

func TestSidecarsCreatedBySQLiteArePrivate(t *testing.T) {
	path := filepath.Join(privateDir(t), "c.db")
	s, err := Open(context.Background(), path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, sfx := range []string{"-wal", "-shm"} {
		fi, err := os.Lstat(path + sfx)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v", sfx, fi.Mode())
		}
	}
}

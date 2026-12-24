package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

// Restore moves the database aside while it holds the exclusive lock: an Open racing it must not
// create an empty file in that window.
func TestOpen_CreatesNothingWhileTheDatabaseIsExclusivelyLocked(t *testing.T) {
	path := filepath.Join(securefstest.TempDir(t), "c.db")
	lock, err := AcquireExclusiveCentralLock(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if _, err := Open(context.Background(), path, Options{LockTimeout: 100 * time.Millisecond}); !errors.Is(err, ErrCentralLockBusy) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a database file was created without the lock: %v", err)
	}
}

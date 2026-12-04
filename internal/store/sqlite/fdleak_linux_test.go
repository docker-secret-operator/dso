package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openUnder counts this process's descriptors on files below prefix, so the
// runtime's own descriptors do not matter. Linux only (/proc/self/fd).
func openUnder(t *testing.T, prefix string) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(target, prefix) {
			n++
		}
	}
	return n
}

func assertNoLeak(t *testing.T, dir string, op func()) {
	t.Helper()
	// "/" is where an anchor walk starts, so ancestors are counted separately.
	root := func() int {
		es, _ := os.ReadDir("/proc/self/fd")
		n := 0
		for _, e := range es {
			if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && (target == "/" || target == filepath.Dir(dir)) {
				n++
			}
		}
		return n
	}
	before, beforeRoot := openUnder(t, dir), root()
	for i := 0; i < 200; i++ {
		op()
	}
	if after, afterRoot := openUnder(t, dir), root(); after != before || afterRoot != beforeRoot {
		t.Fatalf("descriptors grew: below %d -> %d, ancestors %d -> %d", before, after, beforeRoot, afterRoot)
	}
}

func TestCentralStoreRefusalsDoNotLeakDescriptors(t *testing.T) {
	dir := privateDir(t)
	db := filepath.Join(dir, "c.db")
	s, err := Open(context.Background(), db, Options{LockMode: LockExclusive})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	other := filepath.Join(dir, "other.db")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(db, other+"-wal"); err != nil {
		t.Fatal(err)
	}
	assertNoLeak(t, dir, func() {
		if l, err := acquireCentralLock(db, LockShared, time.Millisecond); err == nil {
			_ = l.Close()
			t.Fatal("the held lock was taken")
		}
		if err := checkCompanions(other); err == nil {
			t.Fatal("accepted a linked companion")
		}
		if s2, err := Open(context.Background(), other, Options{}); err == nil {
			_ = s2.Close()
			t.Fatal("opened beside a linked companion")
		}
	})
}

// A waiter must not end up holding a lock on a file that lost its name.
func TestCentralLockReplacedWhileWaitingIsRefused(t *testing.T) {
	dir := privateDir(t)
	db := filepath.Join(dir, "c.db")
	held, err := acquireCentralLock(db, LockExclusive, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	lock := centralLockPath(db)
	done := make(chan error, 1)
	go func() {
		l, err := acquireCentralLock(db, LockExclusive, 20*time.Second)
		if err == nil {
			_ = l.Close()
		}
		done <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); openUnder(t, lock) < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the waiter never opened the lock file")
		}
	}
	for _, err := range []error{os.WriteFile(lock+".new", nil, 0o600), os.Rename(lock+".new", lock), held.Close()} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "was replaced") {
		t.Fatalf("%v", err)
	}
}

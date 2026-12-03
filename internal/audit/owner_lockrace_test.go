//go:build unix

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Regression tests for the lock-file open sequence: concurrent non-exclusive O_CREAT could fail
// with ENOENT (observed on macOS). Creation is now exclusive, and an existing lock is only ever
// opened, never recreated.

func lockHandle(t *testing.T, dir string) *dirHandle {
	t.Helper()
	h, err := openDirHandle(dir)
	must(t, err)
	t.Cleanup(h.close)
	return h
}

func inodeOf(t *testing.T, path string) fileID {
	t.Helper()
	fi, err := os.Lstat(path)
	must(t, err)
	id, _, _, ok := idOf(fi)
	if !ok {
		t.Fatal("no identity")
	}
	return id
}

func TestLockOpen_ContenderCreatesBetweenLookupAndCreate(t *testing.T) {
	dir := ownedDir(t)
	lp := filepath.Join(dir, lockFileName)
	h := lockHandle(t, dir)
	var contender fileID
	h.lockFault = func(step string) error {
		if step == "lock_create" {
			must(t, os.WriteFile(lp, nil, 0o600))
			contender = inodeOf(t, lp)
		}
		return nil
	}
	f, id, err := acquireOwnershipAt(h)
	must(t, err)
	defer releaseOwnership(f)
	if contender == (fileID{}) || id != contender || inodeOf(t, lp) != contender {
		t.Fatalf("the contender's lock file must be used unchanged: %v %v", contender, id)
	}
}

func TestLockOpen_VanishingLockFailsWithoutRetryLoop(t *testing.T) {
	dir := ownedDir(t)
	lp := filepath.Join(dir, lockFileName)
	h := lockHandle(t, dir)
	calls := 0
	h.lockFault = func(step string) error {
		switch step {
		case "lock_create":
			calls++
			must(t, os.WriteFile(lp, nil, 0o600))
		case "lock_reopen":
			calls++
			must(t, os.Remove(lp))
		}
		return nil
	}
	if f, _, err := acquireOwnershipAt(h); !errors.Is(err, ErrAuditInterference) {
		releaseOwnership(f)
		t.Fatalf("want interference, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
	if _, err := os.Lstat(lp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nothing may recreate the vanished lock: %v", err)
	}
}

func TestLockOpen_FaultBeforeCreateLeavesNothing(t *testing.T) {
	dir := ownedDir(t)
	h := lockHandle(t, dir)
	h.lockFault = func(string) error { return errCrash }
	if _, _, err := acquireOwnershipAt(h); !errors.Is(err, errCrash) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, lockFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed contender created the lock: %v", err)
	}
}

func TestLockOpen_SymlinkRefused(t *testing.T) {
	dir := ownedDir(t)
	target := filepath.Join(dir, "elsewhere")
	must(t, os.Symlink(target, filepath.Join(dir, lockFileName)))
	if _, _, err := acquireOwnershipAt(lockHandle(t, dir)); !errors.Is(err, ErrAuditUnsafePath) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("followed the link: %v", err)
	}
}

func TestLockOpen_FailedContendersPreserveOwnerLock(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	must(t, initializeLedger(p, openOptions{}))
	owner, err := openDurable(p, openOptions{})
	must(t, err)
	defer func() { _ = owner.Close() }()
	before := inodeOf(t, filepath.Join(dir, lockFileName))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				err := initializeLedger(p, openOptions{})
				if !errors.Is(err, ErrAuditAlreadyInitialized) {
					t.Errorf("init against an owner: %v", err)
				}
				return
			}
			if d, err := openDurable(p, openOptions{}); !errors.Is(err, ErrAuditLocked) {
				if d != nil {
					_ = d.Close()
				}
				t.Errorf("second writer: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if inodeOf(t, filepath.Join(dir, lockFileName)) != before {
		t.Fatal("the owner's lock inode changed")
	}
	must(t, owner.Append("auth_login", "u", "", "", "", "success"))
}

func TestLockOpen_InitializationRacingStartupHasOneWriter(t *testing.T) {
	for round := 0; round < 20; round++ {
		dir := ownedDir(t)
		p := filepath.Join(dir, "audit.jsonl")
		var wg sync.WaitGroup
		var mu sync.Mutex
		inits := 0
		var writers []*DurableSink
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i%2 == 0 {
					err := initializeLedger(p, openOptions{})
					mu.Lock()
					defer mu.Unlock()
					switch {
					case err == nil:
						inits++
					case errors.Is(err, ErrAuditLocked), errors.Is(err, ErrAuditAlreadyInitialized):
					default:
						t.Errorf("init: %v", err)
					}
					return
				}
				d, err := openDurable(p, openOptions{})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					writers = append(writers, d) // held until the round ends
				case errors.Is(err, ErrAuditLocked), errors.Is(err, ErrAuditNotInitialized):
				default:
					t.Errorf("start: %v", err)
				}
			}(i)
		}
		wg.Wait()
		// A starter may take the lock before any initializer does only when the marker exists,
		// so at most one initialization wins and at most one writer is alive.
		if inits > 1 || len(writers) > 1 {
			t.Fatalf("round %d: inits=%d writers=%d", round, inits, len(writers))
		}
		for _, d := range writers {
			must(t, d.Close())
		}
	}
}

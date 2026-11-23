//go:build unix

package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// lockFileName is the advisory lock that makes one process the only writer of the ledger.
const lockFileName = "audit.lock"

// fileID identifies an open or stat'ed file for the paired lstat/fstat swap checks.
type fileID struct{ dev, ino uint64 }

func idOf(fi os.FileInfo) (fileID, uint64, uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, 0, 0, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, uint64(st.Nlink), uint32(st.Uid), true // #nosec G115 -- identity values only
}

// checkStateDir creates dir (0700) when missing and requires a real directory, not a symlink,
// owned by the process user or root, and not group/other-writable.
func checkStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a real directory", ErrAuditUnsafePath, dir)
	}
	_, _, uid, ok := idOf(fi)
	if !ok {
		return fmt.Errorf("%w: cannot read the owner of %s", ErrAuditUnsafePath, dir)
	}
	if uid != uint32(os.Geteuid()) && uid != 0 { // #nosec G115 -- uid fits
		return fmt.Errorf("%w: %s is owned by uid %d", ErrAuditUnsafePath, dir, uid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %s is writable by group or others (mode %o)", ErrAuditUnsafePath, dir, fi.Mode().Perm())
	}
	return nil
}

// requireOwnedRegular checks an open file: regular, one link, owned by the process user,
// and (for the lock and the ledger alike) not accessible to group or other.
func requireOwnedRegular(f *os.File, path string) (fileID, error) {
	fi, err := f.Stat()
	if err != nil {
		return fileID{}, err
	}
	id, nlink, uid, ok := idOf(fi)
	if !ok || !fi.Mode().IsRegular() {
		return fileID{}, fmt.Errorf("%w: %s is not a regular file", ErrAuditUnsafePath, path)
	}
	if nlink != 1 {
		return fileID{}, fmt.Errorf("%w: %s has %d links", ErrAuditUnsafePath, path, nlink)
	}
	if uid != uint32(os.Geteuid()) { // #nosec G115 -- uid fits
		return fileID{}, fmt.Errorf("%w: %s is owned by uid %d, not the process user", ErrAuditUnsafePath, path, uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fileID{}, fmt.Errorf("audit file %s must not be accessible to group or other (mode %o)", path, fi.Mode().Perm())
	}
	return id, nil
}

// samePathAsFD fails unless path (not following a final symlink) is the very file f has open.
func samePathAsFD(f *os.File, path string, want fileID) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: %s changed while opening: %v", ErrAuditUnsafePath, path, err)
	}
	got, _, _, ok := idOf(fi)
	if !ok || got != want || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s was replaced while opening", ErrAuditUnsafePath, path)
	}
	return nil
}

// acquireOwnership takes the exclusive, non-blocking, process-lifetime lock on dir/audit.lock.
// It creates and mutates nothing but the lock file itself. A lock held elsewhere is ErrAuditLocked.
func acquireOwnership(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600) // #nosec G304 -- fixed name in the checked state directory
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s is a symbolic link", ErrAuditUnsafePath, path)
		}
		return nil, fmt.Errorf("audit: opening lock file: %w", err)
	}
	id, err := requireOwnedRegular(f, path)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { // #nosec G115 -- small fd
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("%w (%s)", ErrAuditLocked, path)
		}
		return nil, fmt.Errorf("audit: locking %s: %w", path, err)
	}
	if err := samePathAsFD(f, path, id); err != nil { // replaced between open and lock
		releaseOwnership(f)
		return nil, err
	}
	return f, nil
}

// releaseOwnership drops the lock and closes its descriptor.
func releaseOwnership(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) // #nosec G115 -- small fd
	_ = f.Close()
}

// openLedger opens dir/audit.jsonl for the owner: no symlinks, append-only descriptor, created only now
// (the caller holds the ownership lock).
func openLedger(path string) (*os.File, fileID, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600) // #nosec G304 -- operator-configured state path
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fileID{}, fmt.Errorf("%w: %s is a symbolic link", ErrAuditUnsafePath, path)
		}
		return nil, fileID{}, err
	}
	id, err := requireOwnedRegular(f, path)
	if err == nil {
		err = samePathAsFD(f, path, id)
	}
	if err != nil {
		_ = f.Close()
		return nil, fileID{}, err
	}
	return f, id, nil
}

// descriptorIs reports whether f still refers to the file identified by id.
func descriptorIs(f interface{ Stat() (os.FileInfo, error) }, id fileID) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	got, _, _, ok := idOf(fi)
	return ok && got == id
}

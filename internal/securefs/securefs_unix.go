//go:build unix

// Package securefs verifies that files holding key material or the central
// database sit in locations an unprivileged local user cannot tamper with.
//
// File-mode checks alone are not enough: a 0400 key file in a directory that
// another user can write to can simply be unlinked and replaced by theirs.
// These helpers therefore also walk the directory chain.
//
// Guarantees and limits (unix only):
//   - every directory traversed on the way to the file must be owned by the
//     current user or root and must not be writable by group or others; a
//     sticky world-writable directory (like /tmp) is accepted only as an
//     ANCESTOR, never as the immediate parent;
//   - symlinks in the path are followed one at a time, and the directory that
//     CONTAINS each link is checked as well as the target chain, so a link
//     planted in a writable directory is rejected;
//   - the leaf file is opened with O_NOFOLLOW and judged on the open file
//     descriptor (fstat), not on the path;
//   - Dir anchors and OpenPrivateFile resolve on descriptors; CheckDirChain
//     alone is a check before use, and SQLite itself opens its database by path.
//     Nothing here protects against root or the current user.
//
// Different directories are NOT different volumes and nothing here tests for
// separate storage.
package securefs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Supported reports whether this platform can perform the checks. Where it is
// false callers must fail closed.
const Supported = true

// NoFollow makes an open fail on a final symbolic link. It is zero where the
// platform has no such flag.
const NoFollow = syscall.O_NOFOLLOW

// currentUID is overridden by tests to simulate directories owned by someone else.
var currentUID = os.Geteuid

const maxSymlinkDepth = 16

func trustedOwner(uid uint32) bool {
	return uid == 0 || int(uid) == currentUID()
}

// CheckDirChain verifies every directory from the root down to dir (inclusive).
// dir is the immediate parent of the sensitive file and is held to the strict
// rule; its ancestors may be sticky and world-writable. It is a check before
// use: callers that go on to open or change files should hold the Dir instead.
func CheckDirChain(dir string) error {
	d, err := OpenDir(dir)
	if err != nil {
		return err
	}
	return d.Close()
}

// OpenPrivateFile anchors the parent directory, then opens the file relative to
// it without following a final symlink and verifies, on the open descriptor, that
// it is a regular file owned by the current user with no group/other access.
func OpenPrivateFile(path string) (*os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	d, err := OpenDir(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return d.OpenPrivate(filepath.Base(abs))
}

// OpenRegularNoFollow opens path read-only for a bounded, non-blocking read of
// a database companion file (-wal/-shm). It never follows a final symlink
// (O_NOFOLLOW) and never blocks on a FIFO or device (O_NONBLOCK, which makes
// opening a FIFO for reading return immediately), and it verifies on the open
// descriptor that the file is a regular file, so the type check and the open
// refer to the same object (no check-then-open gap). It does NOT apply the
// owner/mode rules of OpenPrivateFile: SQLite creates companions with the
// database's own mode. A missing file returns an error satisfying
// os.IsNotExist. The caller must close the file.
func OpenRegularNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- no-follow, non-blocking; the descriptor is verified to be a regular file below
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("securefs: %s is a symbolic link; refusing to follow it", path)
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("securefs: %s is not a regular file", path)
	}
	return f, nil
}

// CheckOwnedNotShared requires an open file to belong to the current user and
// not be writable by group or others.
func CheckOwnedNotShared(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != currentUID() {
		return fmt.Errorf("securefs: %s is not owned by the current user", f.Name())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("securefs: %s is writable by group or others (mode %04o)", f.Name(), fi.Mode().Perm())
	}
	return nil
}

// CheckOpenFile applies the file rules to an already-open descriptor.
func CheckOpenFile(f *os.File, path string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("securefs: %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("securefs: %s has mode %04o; it must not be accessible by group or others (chmod 600 %s)",
			path, fi.Mode().Perm(), path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != currentUID() {
		return fmt.Errorf("securefs: %s is not owned by the current user", path)
	}
	return nil
}

// ReadPrivateFile is OpenPrivateFile plus a bounded read.
func ReadPrivateFile(path string, limit int64) ([]byte, error) {
	f, err := OpenPrivateFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() > limit {
		return nil, fmt.Errorf("securefs: %s is larger than %d bytes", path, limit)
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// EnsureDir creates dir (and parents) with mode 0700 when missing, then
// verifies the whole chain. It never changes the mode of an existing directory.
func EnsureDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return fmt.Errorf("creating directory %s: %w", abs, err)
	}
	return CheckDirChain(abs)
}

// CreateExclusive creates path with the given mode, failing if anything
// (including a symbolic link) already exists there.
func CreateExclusive(path string, mode os.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, mode) // #nosec G304 -- exclusive create with O_NOFOLLOW; callers pass operator-configured paths
}

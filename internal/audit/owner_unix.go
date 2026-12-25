//go:build unix

package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/docker-secret-operator/dso/internal/securefs"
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

// dirPolicy is the single security policy for the audit state directory: a real directory (not a
// symlink or other type), owned by the process user or root, and not writable by group or others.
func dirPolicy(fi os.FileInfo, dir string) (fileID, error) {
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fileID{}, fmt.Errorf("%w: %s is not a real directory", ErrAuditUnsafePath, dir)
	}
	id, _, uid, ok := idOf(fi)
	if !ok {
		return fileID{}, fmt.Errorf("%w: cannot read the owner of %s", ErrAuditUnsafePath, dir)
	}
	if uid != uint32(os.Geteuid()) && uid != 0 { // #nosec G115 -- uid fits
		return fileID{}, fmt.Errorf("%w: %s is owned by uid %d", ErrAuditUnsafePath, dir, uid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fileID{}, fmt.Errorf("%w: %s is writable by group or others (mode %o)", ErrAuditUnsafePath, dir, fi.Mode().Perm())
	}
	return id, nil
}

// checkStateDir creates dir (0700) when missing and requires dirPolicy to hold.
func checkStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	_, err = dirPolicy(fi, dir)
	return err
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

// ---- directory handle: every file operation is relative to a retained directory descriptor ----

// dirHandle retains an open descriptor of the state directory together with the identity it had
// when it passed dirPolicy. The ledger and the lock are opened and re-checked relative to this
// descriptor, so a later swap of the path (or of a parent) cannot redirect them.
type dirHandle struct {
	f    *os.File
	id   fileID
	path string
	// fault is an instance-local test seam consulted before each step of a state-file operation
	// (nil in production); returning errCrash stops the operation exactly there.
	fault func(step string) error
	// lockFault is the same kind of seam for the lock-file open sequence, kept separate so it does
	// not appear in the durability step order observed through fault.
	lockFault func(step string) error
}

func (h *dirHandle) lockHit(step string) error {
	if h.lockFault != nil {
		return h.lockFault(step)
	}
	return nil
}

// openDirHandle opens dir without following a final symlink, applies dirPolicy to the OPEN
// descriptor and requires the path to still name that same directory.
func openDirHandle(dir string) (*dirHandle, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("%w: %s is not a real directory", ErrAuditUnsafePath, dir)
		}
		return nil, fmt.Errorf("audit: opening state directory: %w", err)
	}
	h := &dirHandle{f: os.NewFile(uintptr(fd), dir), path: dir} // #nosec G115 -- fd fits
	fi, err := h.f.Stat()
	if err != nil {
		h.close()
		return nil, err
	}
	id, err := dirPolicy(fi, dir)
	if err != nil {
		h.close()
		return nil, err
	}
	h.id = id
	// The parents must not let another account swap the state directory either.
	if err := securefs.CheckDirChain(dir); err != nil {
		h.close()
		return nil, fmt.Errorf("%w: %v. Another account could replace the audit state. "+
			"For an installation upgraded from a build that created /var/lib/dso 0770: sudo docker dso repair permissions", ErrAuditUnsafePath, err)
	}
	if err := h.pathStillNamesDir(); err != nil {
		h.close()
		return nil, err
	}
	return h, nil
}

func (h *dirHandle) close() {
	if h != nil && h.f != nil {
		_ = h.f.Close()
	}
}

// pathStillNamesDir fails unless the directory path (not following a final symlink) still
// resolves to the directory this handle holds.
func (h *dirHandle) pathStillNamesDir() error {
	fi, err := os.Lstat(h.path)
	if err != nil {
		return fmt.Errorf("%w: state directory %s is gone: %v", ErrAuditInterference, h.path, err)
	}
	got, _, _, ok := idOf(fi)
	if !ok || got != h.id || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: state directory %s was replaced or renamed", ErrAuditInterference, h.path)
	}
	return nil
}

// verify re-applies dirPolicy to the retained descriptor and re-checks the path binding.
func (h *dirHandle) verify() error {
	fi, err := h.f.Stat()
	if err != nil {
		return fmt.Errorf("%w: cannot stat the state directory: %v", ErrAuditInterference, err)
	}
	id, err := dirPolicy(fi, h.path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAuditInterference, err)
	}
	if id != h.id {
		return fmt.Errorf("%w: state directory identity changed", ErrAuditInterference)
	}
	return h.pathStillNamesDir()
}

// statAt stats name relative to the directory descriptor, never following a final symlink.
func (h *dirHandle) statAt(name string) (unix.Stat_t, error) {
	var st unix.Stat_t
	err := unix.Fstatat(int(h.f.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) // #nosec G115 -- small fd
	return st, err
}

// openAt opens name relative to the directory descriptor, refusing a final symlink.
func (h *dirHandle) openAt(name string, flags int, perm uint32) (*os.File, error) {
	fd, err := unix.Openat(int(h.f.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm) // #nosec G115 -- small fd
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(h.path, name)), nil // #nosec G115 -- fd fits
}

// samePathAt fails unless name, looked up relative to the directory descriptor without following
// a final symlink, is the file identified by want.
func (h *dirHandle) samePathAt(name string, want fileID) error {
	st, err := h.statAt(name)
	if err != nil {
		return fmt.Errorf("%w: %s changed while opening: %v", ErrAuditUnsafePath, name, err)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || (fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}) != want { // #nosec G115 -- identity only
		return fmt.Errorf("%w: %s was replaced while opening", ErrAuditUnsafePath, name)
	}
	return nil
}

// ---- ownership ----------------------------------------------------------------------------

// acquireOwnershipAt takes the exclusive, non-blocking, process-lifetime lock on audit.lock inside
// the retained directory. It creates and mutates nothing but the lock file itself. A lock held
// elsewhere is ErrAuditLocked. It returns the lock file and its identity.
func acquireOwnershipAt(h *dirHandle) (*os.File, fileID, error) {
	path := filepath.Join(h.path, lockFileName)
	f, err := openLockFileAt(h)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fileID{}, fmt.Errorf("%w: %s is a symbolic link", ErrAuditUnsafePath, path)
		}
		return nil, fileID{}, fmt.Errorf("audit: opening lock file: %w", err)
	}
	id, err := requireOwnedRegular(f, path)
	if err != nil {
		_ = f.Close()
		return nil, fileID{}, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { // #nosec G115 -- small fd
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fileID{}, fmt.Errorf("%w (%s)", ErrAuditLocked, path)
		}
		return nil, fileID{}, fmt.Errorf("audit: locking %s: %w", path, err)
	}
	if err := h.samePathAt(lockFileName, id); err != nil { // replaced between open and lock
		releaseOwnership(f)
		return nil, fileID{}, err
	}
	return f, id, nil
}

// openLockFileAt opens audit.lock, creating it only exclusively. Concurrent non-exclusive O_CREAT
// opens of one name can fail with ENOENT on macOS, so the sequence is: open the existing file;
// when absent, create it with O_EXCL; when another contender created it first, open that one. The
// lock file is never unlinked, so a third failure means something removed it: that is reported as
// interference, without retrying and without recreating it.
func openLockFileAt(h *dirHandle) (*os.File, error) {
	f, err := h.openAt(lockFileName, os.O_RDWR, 0)
	if !errors.Is(err, unix.ENOENT) {
		return f, err
	}
	if err := h.lockHit("lock_create"); err != nil {
		return nil, err
	}
	f, err = h.openAt(lockFileName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if !errors.Is(err, unix.EEXIST) {
		return f, err
	}
	if err := h.lockHit("lock_reopen"); err != nil {
		return nil, err
	}
	f, err = h.openAt(lockFileName, os.O_RDWR, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, fmt.Errorf("%w: %s disappeared while being opened", ErrAuditInterference, lockFileName)
	}
	return f, err
}

// acquireOwnership is acquireOwnershipAt for a directory path, releasing its own directory handle
// (the lock descriptor keeps the lock). Retained for callers that only need the lock.
func acquireOwnership(dir string) (*os.File, error) {
	h, err := openDirHandle(dir)
	if err != nil {
		return nil, err
	}
	defer h.close()
	f, _, err := acquireOwnershipAt(h)
	return f, err
}

// releaseOwnership drops the lock and closes its descriptor.
func releaseOwnership(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) // #nosec G115 -- small fd
	_ = f.Close()
}

// requireAppendMode fails unless f was opened O_APPEND, so every write lands at end-of-file
// regardless of the descriptor position: a truncate can never leave a sparse hole and a write can
// never overwrite a committed record.
func requireAppendMode(f *os.File, path string) error {
	fl, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	if err != nil {
		return fmt.Errorf("audit: reading descriptor flags of %s: %w", path, err)
	}
	if fl&unix.O_APPEND == 0 {
		return fmt.Errorf("%w: %s is not open in append mode", ErrAuditUnsafePath, path)
	}
	return nil
}

// openLedgerAt opens name in the retained directory for the owner: no symlinks, append-only
// descriptor, created only now (the caller holds the ownership lock).
func openLedgerAt(h *dirHandle, name string, create bool) (*os.File, fileID, error) {
	path := filepath.Join(h.path, name)
	flags := os.O_RDWR | os.O_APPEND
	if create {
		flags |= os.O_CREATE // only the first-initialization path may create the ledger (H2-C)
	}
	f, err := h.openAt(name, flags, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fileID{}, fmt.Errorf("%w: %s is a symbolic link", ErrAuditUnsafePath, path)
		}
		return nil, fileID{}, err
	}
	id, err := requireOwnedRegular(f, path)
	if err == nil {
		err = requireAppendMode(f, path)
	}
	if err == nil {
		err = h.samePathAt(name, id)
	}
	if err != nil {
		_ = f.Close()
		return nil, fileID{}, err
	}
	return f, id, nil
}

// ---- runtime ownership guard -------------------------------------------------------------

// ownerGuard re-validates, before every append and around every rollback, that the ledger and the
// lock are still exactly the files the sink took ownership of and that nothing has touched the
// ledger behind the writer's back. It holds the directory descriptor for the sink's whole life.
type ownerGuard struct {
	dir    *dirHandle
	ledger string // base name of the ledger inside dir
	lockID fileID
}

func newOwnerGuard(h *dirHandle, ledgerName string, lockID fileID) *ownerGuard {
	return &ownerGuard{dir: h, ledger: ledgerName, lockID: lockID}
}

func (g *ownerGuard) close() {
	if g != nil {
		g.dir.close()
	}
}

type statter interface{ Stat() (os.FileInfo, error) }

// checkFile verifies one open file against the captured identity and the directory entry.
func (g *ownerGuard) checkFile(f statter, name string, want fileID) (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("%w: cannot stat %s: %v", ErrAuditInterference, name, err)
	}
	id, nlink, uid, ok := idOf(fi)
	switch {
	case !ok || !fi.Mode().IsRegular():
		return 0, fmt.Errorf("%w: %s is not a regular file", ErrAuditInterference, name)
	case id != want:
		return 0, fmt.Errorf("%w: descriptor of %s is not the owned file", ErrAuditInterference, name)
	case nlink != 1:
		return 0, fmt.Errorf("%w: %s has %d links", ErrAuditInterference, name, nlink)
	case uid != uint32(os.Geteuid()): // #nosec G115 -- uid fits
		return 0, fmt.Errorf("%w: %s is owned by uid %d", ErrAuditInterference, name, uid)
	case fi.Mode().Perm()&0o077 != 0:
		return 0, fmt.Errorf("%w: %s is accessible to group or other (mode %o)", ErrAuditInterference, name, fi.Mode().Perm())
	}
	if err := g.dir.samePathAt(name, want); err != nil {
		return 0, fmt.Errorf("%w: %s no longer names the owned file (renamed, unlinked, replaced or symlinked)", ErrAuditInterference, name)
	}
	return fi.Size(), nil
}

// verify requires: the state directory still passes its policy and binds to its path; the lock is
// still the owned lock; the ledger is still the owned ledger; and the ledger is exactly
// expectSize bytes (any other size is an external append or truncation).
func (g *ownerGuard) verify(ledger statter, ledgerID fileID, lock statter, expectSize int64) error {
	if g == nil {
		return fmt.Errorf("%w: no ownership guard", ErrAuditInterference)
	}
	if err := g.dir.verify(); err != nil {
		return err
	}
	size, err := g.checkFile(ledger, g.ledger, ledgerID)
	if err != nil {
		return err
	}
	if size != expectSize {
		return fmt.Errorf("%w: ledger is %d bytes, expected %d (external append or truncation)", ErrAuditInterference, size, expectSize)
	}
	if _, err := g.checkFile(lock, lockFileName, g.lockID); err != nil {
		return err
	}
	return nil
}

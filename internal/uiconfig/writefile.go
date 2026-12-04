package uiconfig

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

// maxConfigBytes bounds every read of the configuration file.
const maxConfigBytes = 4 << 20

var (
	// ErrConcurrentModification is returned when the file changed between planning and replacing it.
	ErrConcurrentModification = errors.New("the configuration file changed while it was being updated; nothing was written")
	// ErrVerifyFailed is returned when the replaced file is not what was written. The backup remains.
	ErrVerifyFailed = errors.New("the configuration file did not verify after it was written")
)

// FileOps are the operations WriteConfig performs on the filesystem, injectable so tests
// can force failures and concurrent modification. DefaultFileOps is the production set.
type FileOps struct {
	Rename  func(oldpath, newpath string) error
	FChown  func(f *os.File, uid, gid int) error
	SyncDir func(dir string) error
	Now     func() time.Time
	// BeforeRename, when set, runs after the temporary file is complete and before the
	// final check-and-rename. Tests use it to simulate a concurrent edit.
	BeforeRename func(path string)
}

// DefaultFileOps returns the production operations.
func DefaultFileOps() FileOps {
	return FileOps{
		Rename: os.Rename,
		FChown: func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) },
		SyncDir: func(dir string) error {
			d, err := os.Open(dir) // #nosec G304 -- the directory of the configuration file being replaced
			if err != nil {
				return err
			}
			defer func() { _ = d.Close() }()
			return d.Sync()
		},
		Now: time.Now,
	}
}

// WriteState says what is on disk after WriteConfig returns. It exists so a caller
// never has to guess from an error string whether the configuration changed.
type WriteState int

const (
	// StateUnchanged: the update failed BEFORE the file was replaced; the original is in place.
	StateUnchanged WriteState = iota
	// StateReplaced: the new content is in place and was read back and verified. A
	// *DurabilityError may accompany it: the replacement happened, but the directory
	// fsync that makes the rename durable could not be confirmed.
	StateReplaced
	// StateRestored: the file was replaced, failed verification, and the original was restored.
	StateRestored
	// StateIndeterminate: the file was replaced, failed verification, and restoring the
	// original also failed. The content on disk is not known to be either version; the
	// backup holds the original.
	StateIndeterminate
)

func (s WriteState) String() string {
	switch s {
	case StateUnchanged:
		return "unchanged"
	case StateReplaced:
		return "replaced"
	case StateRestored:
		return "restored"
	default:
		return "indeterminate"
	}
}

// Written describes the outcome of WriteConfig, whether or not it returned an error.
type Written struct {
	BackupPath string // the pre-change copy (mode 0600); never removed by this package
	State      WriteState
}

// DurabilityError is returned (with Written.State == StateReplaced) when the new
// configuration is in place and verified but syncing the directory failed. The file HAS
// changed; callers must not report it as unchanged, and must not claim the change is
// durable.
type DurabilityError struct{ Err error }

func (e *DurabilityError) Error() string {
	return "the new configuration is in place and verified, but its durability could not be confirmed (directory sync failed): " + e.Err.Error()
}
func (e *DurabilityError) Unwrap() error { return e.Err }

type fileID struct {
	uid, gid int
	mode     os.FileMode
}

func idOf(fi os.FileInfo) (fileID, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, errors.New("file ownership is not available on this platform")
	}
	return fileID{uid: int(st.Uid), gid: int(st.Gid), mode: fi.Mode().Perm()}, nil
}

// ReadConfig reads the configuration without following a symlink and only if it is a
// regular file, bounded to maxConfigBytes.
func ReadConfig(path string) ([]byte, error) {
	f, err := securefs.OpenRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxConfigBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxConfigBytes)
	}
	return b, nil
}

func sum(b []byte) [32]byte { return sha256.Sum256(b) }

// WriteConfig replaces the file at path (whose content the caller read as orig) with
// updated, safely:
//
//  1. the file must still be a regular file holding exactly orig;
//  2. a 0600 backup of orig is created exclusively and fsynced -- it is never deleted here;
//  3. the new content goes to a temporary file in the SAME directory, with the original
//     owner, group and permission bits (failing, not silently changing ownership, if they
//     cannot be applied), fsynced;
//  4. immediately before the rename the file is re-checked against orig; a concurrent edit
//     aborts the update (ErrConcurrentModification) and leaves that edit in place;
//  5. the temporary file is renamed over the original (atomic) and the directory fsynced;
//  6. the result is read back and compared; on a mismatch the original is restored.
//
// Whatever fails, the original file is either untouched or restored.
func WriteConfig(path string, orig, updated []byte, ops FileOps) (Written, error) {
	if ops.Rename == nil || ops.FChown == nil || ops.SyncDir == nil || ops.Now == nil {
		d := DefaultFileOps()
		if ops.Rename == nil {
			ops.Rename = d.Rename
		}
		if ops.FChown == nil {
			ops.FChown = d.FChown
		}
		if ops.SyncDir == nil {
			ops.SyncDir = d.SyncDir
		}
		if ops.Now == nil {
			ops.Now = d.Now
		}
	}

	fi, err := os.Lstat(path)
	if err != nil {
		return Written{State: StateUnchanged}, err
	}
	if !fi.Mode().IsRegular() {
		return Written{State: StateUnchanged}, fmt.Errorf("%s is not a regular file (a symbolic link or special file); refusing to replace it", path)
	}
	id, err := idOf(fi)
	if err != nil {
		return Written{State: StateUnchanged}, err
	}
	cur, err := ReadConfig(path)
	if err != nil {
		return Written{State: StateUnchanged}, err
	}
	if sum(cur) != sum(orig) {
		return Written{State: StateUnchanged}, ErrConcurrentModification
	}

	dir := filepath.Dir(path)
	backup, err := writeBackup(path, orig, ops)
	if err != nil {
		return Written{State: StateUnchanged}, fmt.Errorf("could not create the backup, so nothing was changed: %w", err)
	}

	tmpName, err := writeTemp(dir, filepath.Base(path), updated, id, ops)
	if err != nil {
		return Written{BackupPath: backup, State: StateUnchanged}, err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	if ops.BeforeRename != nil {
		ops.BeforeRename(path)
	}
	if err := recheck(path, orig, id); err != nil {
		return Written{BackupPath: backup, State: StateUnchanged}, err
	}
	if err := ops.Rename(tmpName, path); err != nil {
		return Written{BackupPath: backup, State: StateUnchanged}, fmt.Errorf("could not replace the configuration file: %w", err)
	}
	renamed = true
	syncErr := ops.SyncDir(dir)

	if verr := verifyWritten(path, updated, id); verr != nil {
		if rerr := restore(path, orig, id, ops); rerr != nil {
			return Written{BackupPath: backup, State: StateIndeterminate}, fmt.Errorf("%w (%v); restoring the original also failed (%v): restore it manually from %s", ErrVerifyFailed, verr, rerr, backup)
		}
		return Written{BackupPath: backup, State: StateRestored}, fmt.Errorf("%w (%v); the original was restored", ErrVerifyFailed, verr)
	}
	if syncErr != nil {
		return Written{BackupPath: backup, State: StateReplaced}, &DurabilityError{Err: syncErr}
	}
	return Written{BackupPath: backup, State: StateReplaced}, nil
}

func recheck(path string, orig []byte, id fileID) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ErrConcurrentModification
	}
	now, err := idOf(fi)
	if err != nil || now != id {
		return ErrConcurrentModification
	}
	cur, err := ReadConfig(path)
	if err != nil || sum(cur) != sum(orig) {
		return ErrConcurrentModification
	}
	return nil
}

func verifyWritten(path string, want []byte, id fileID) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	got, err := idOf(fi)
	if err != nil {
		return err
	}
	if got != id {
		return fmt.Errorf("ownership or mode changed (now uid=%d gid=%d mode=%04o)", got.uid, got.gid, got.mode)
	}
	b, err := ReadConfig(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(b, want) {
		return errors.New("the content read back differs from what was written")
	}
	return nil
}

// writeTemp writes data to a new file in dir carrying id's owner, group and mode.
func writeTemp(dir, base string, data []byte, id fileID, ops FileOps) (string, error) {
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("could not create a temporary file next to the configuration: %w", err)
	}
	name := tmp.Name()
	fail := func(err error) (string, error) {
		_ = tmp.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	ti, err := tmp.Stat()
	if err != nil {
		return fail(err)
	}
	if cur, err := idOf(ti); err != nil || cur.uid != id.uid || cur.gid != id.gid {
		if err := ops.FChown(tmp, id.uid, id.gid); err != nil {
			return fail(fmt.Errorf("cannot give the new file the original owner and group (uid %d, gid %d), so the update was not applied: %w", id.uid, id.gid, err))
		}
	}
	if err := tmp.Chmod(id.mode); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// writeBackup creates <path>.bak-<UTC> (0600, exclusive, fsynced) holding orig.
func writeBackup(path string, orig []byte, ops FileOps) (string, error) {
	stamp := ops.Now().UTC().Format("20060102T150405Z")
	for n := 0; n < 100; n++ {
		name := fmt.Sprintf("%s.bak-%s", path, stamp)
		if n > 0 {
			name = fmt.Sprintf("%s-%d", name, n)
		}
		f, err := securefs.CreateExclusive(name, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		werr := func() error {
			if err := f.Chmod(0o600); err != nil {
				return err
			}
			if _, err := f.Write(orig); err != nil {
				return err
			}
			return f.Sync()
		}()
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(name) // an incomplete backup is not a backup
			return "", werr
		}
		return name, nil
	}
	return "", errors.New("no free backup file name")
}

func restore(path string, orig []byte, id fileID, ops FileOps) error {
	name, err := writeTemp(filepath.Dir(path), filepath.Base(path), orig, id, ops)
	if err != nil {
		return err
	}
	if err := ops.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return ops.SyncDir(filepath.Dir(path))
}

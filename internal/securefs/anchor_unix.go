//go:build unix

package securefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Dir is a trusted directory anchor: an open descriptor for a directory whose
// whole chain was verified component by component on descriptors. Files opened
// through it are relative to that descriptor, so replacing or relinking a parent
// after OpenDir cannot redirect them. It does not establish that the directory
// is still reachable at its original path, does not check mount boundaries, and
// does not protect against root or the account running the process.
type Dir struct {
	fd   int
	path string
}

// OpenDir resolves path from the root one component at a time. Every directory
// must be owned by root or the current user and not writable by group or others
// (sticky world-writable is accepted for ancestors only). A symbolic link is
// followed only if the link is owned by root or the current user and the
// directory holding it passed the same checks.
func OpenDir(path string) (*Dir, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("securefs: resolving %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	cur, err := unix.Open("/", dirWalkFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("securefs: %w", &os.PathError{Op: "open", Path: "/", Err: err})
	}
	defer func() {
		if cur >= 0 {
			_ = unix.Close(cur)
		}
	}()
	todo, done, links := split(abs), "/", 0
	for len(todo) > 0 {
		name := todo[0]
		todo = todo[1:]
		if name == "." {
			continue
		}
		next := filepath.Join(done, name) // done holds no links, so ".." is exact here
		var st unix.Stat_t
		if err := unix.Fstatat(cur, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, fmt.Errorf("securefs: %w", &os.PathError{Op: "lstat", Path: next, Err: err})
		}
		if uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
			if links++; links > maxSymlinkDepth {
				return nil, fmt.Errorf("securefs: too many symbolic links resolving %s", abs)
			}
			if !trustedOwner(st.Uid) {
				return nil, fmt.Errorf("securefs: symbolic link %s is owned by uid %d, which is neither root nor the current user", next, st.Uid)
			}
			target, err := readlinkat(cur, name)
			if err != nil {
				return nil, fmt.Errorf("securefs: %w", &os.PathError{Op: "readlink", Path: next, Err: err})
			}
			// The target is not cleaned lexically: "a/.." means the parent of
			// whatever "a" resolves to, so every component is walked.
			todo = append(split(target), todo...)
			if filepath.IsAbs(target) {
				root, err := unix.Open("/", dirWalkFlags, 0)
				if err != nil {
					return nil, fmt.Errorf("securefs: %w", &os.PathError{Op: "open", Path: "/", Err: err})
				}
				_ = unix.Close(cur)
				cur, done = root, "/"
			}
			continue
		}
		fd, err := unix.Openat(cur, name, dirWalkFlags, 0)
		if err != nil {
			if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
				return nil, fmt.Errorf("securefs: %s is not a directory", next)
			}
			return nil, fmt.Errorf("securefs: %w", &os.PathError{Op: "open", Path: next, Err: err})
		}
		_ = unix.Close(cur)
		cur, done = fd, next
		if err := checkDirFD(cur, next, len(todo) == 0); err != nil {
			return nil, err
		}
	}
	// The strict rule applies to whatever the walk ended on, including through "..".
	if done != "/" {
		if err := checkDirFD(cur, done, true); err != nil {
			return nil, err
		}
	}
	d := &Dir{fd: cur, path: abs}
	cur = -1 // owned by the anchor now
	return d, nil
}

func split(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == filepath.Separator })
}

func readlinkat(dirfd int, name string) (string, error) {
	buf := make([]byte, 4096)
	n, err := unix.Readlinkat(dirfd, name, buf)
	if err != nil {
		return "", err
	}
	if n >= len(buf) {
		return "", unix.ENAMETOOLONG
	}
	return string(buf[:n]), nil
}

func checkDirFD(fd int, path string, strict bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("securefs: cannot determine ownership of %s: %w", path, err)
	}
	mode := uint32(st.Mode)
	if mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("securefs: %s is not a directory", path)
	}
	if !trustedOwner(st.Uid) {
		return fmt.Errorf("securefs: directory %s is owned by uid %d, which is neither root nor the current user; "+
			"another account could replace files in it", path, st.Uid)
	}
	if mode&0o022 != 0 && (strict || mode&unix.S_ISVTX == 0) {
		return fmt.Errorf("securefs: directory %s is writable by group or others (mode %04o); files in it could be replaced "+
			"(fix: chmod go-w %s)", path, mode&0o777, path)
	}
	return nil
}

// Close releases the anchor.
func (d *Dir) Close() error { return unix.Close(d.fd) }

// Path is the path the anchor was opened with, for messages only.
func (d *Dir) Path() string { return d.path }

func (d *Dir) name(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, filepath.Separator) {
		return "", fmt.Errorf("securefs: %q is not a single file name", name)
	}
	return filepath.Join(d.path, name), nil
}

// OpenPrivate opens a private regular file of this directory for reading,
// without following a final symbolic link.
func (d *Dir) OpenPrivate(name string) (*os.File, error) {
	full, err := d.name(name)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(d.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("securefs: %s is a symbolic link; refusing to follow it", full)
		}
		return nil, &os.PathError{Op: "open", Path: full, Err: err}
	}
	f := os.NewFile(uintptr(fd), full) // #nosec G115 -- a descriptor returned by openat
	if err := CheckOpenFile(f, full); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

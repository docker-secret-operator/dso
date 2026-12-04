//go:build unix

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// RemoveOwnedSocket unlinks path only if it is a Unix socket owned by root or the
// current user. An absent path is not an error. Anything else is left in place.
func RemoveOwnedSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if fi.Mode()&os.ModeSocket == 0 || !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) {
		return fmt.Errorf("refusing to remove %s: it is not a socket owned by this agent", path)
	}
	return os.Remove(path)
}

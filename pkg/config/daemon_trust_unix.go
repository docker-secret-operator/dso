//go:build unix

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// daemonUID is replaced by tests to simulate another account's file.
var daemonUID = os.Geteuid

// CheckDaemonTrust refuses a configuration file the agent must not obey: not a
// regular file, owned by an account other than root or the agent's, or writable
// by everyone. A missing file is left to the loader. Group write is only
// reported by PermissionAdvisory, because existing installations have it.
func CheckDaemonTrust(path string) error {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return fmt.Errorf("config file %s is not a regular file", path)
	}
	if st.Uid != 0 && int(st.Uid) != daemonUID() {
		return fmt.Errorf("config file %s is owned by uid %d, which is neither root nor the agent's user", path, st.Uid)
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("config file %s is writable by everyone (mode %04o); fix: chmod o-w %s", path, fi.Mode().Perm(), path)
	}
	return nil
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// The privilege boundary of `docker dso ui enable|disable`.
//
// When the configuration is root-owned the command can re-run ITSELF under sudo, after
// explicit consent. That only makes sense if root will be running code a non-root user
// cannot have tampered with, so before even offering it the command establishes that:
//
//   - the executable it would run, AFTER resolving every symlink, is a regular file owned
//     by root that no group or other user (and not the invoking user, e.g. via an ACL)
//     can write; and so is every directory from / down to it;
//   - `sudo` is a trusted absolute path found in a fixed list -- never looked up through
//     PATH -- and passes the same check.
//
// When trust cannot be established nothing is elevated: the user gets the exact command to
// run themselves. The path actually passed to sudo is the resolved one that was checked,
// and because every component of it is root-only, nothing can change it between the check
// and the exec; the plan is nevertheless re-verified immediately before running.

// trustFS is the filesystem view the trust check needs, injectable so tests can describe
// ownership and permissions that a non-root test run could not create.
type trustFS struct {
	evalSymlinks func(string) (string, error)
	// lstat returns the file mode and owning uid WITHOUT following a final symlink.
	lstat func(string) (os.FileMode, uint32, error)
	// writableByMe reports whether the invoking user can write the path (this catches ACL
	// and group grants that the mode bits alone do not show).
	writableByMe func(string) bool
}

func realTrustFS() trustFS {
	return trustFS{
		evalSymlinks: filepath.EvalSymlinks,
		lstat: func(p string) (os.FileMode, uint32, error) {
			fi, err := os.Lstat(p)
			if err != nil {
				return 0, 0, err
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok {
				return 0, 0, errors.New("file ownership is not available on this platform")
			}
			return fi.Mode(), st.Uid, nil
		},
		writableByMe: func(p string) bool { return unix.Access(p, unix.W_OK) == nil },
	}
}

func untrusted(p, why string) error {
	return fmt.Errorf("%s is not trusted to run as root: %s", p, why)
}

// checkRootTrusted returns the symlink-resolved absolute path of p if the file and every
// directory above it are root-owned and not writable by group, others or the invoking
// user. Anything else, including an unresolvable path, is refused.
func checkRootTrusted(fsys trustFS, p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", untrusted(p, "it is not an absolute path")
	}
	real, err := fsys.evalSymlinks(p)
	if err != nil {
		return "", untrusted(p, "its path could not be resolved")
	}
	real = filepath.Clean(real)
	if !filepath.IsAbs(real) {
		return "", untrusted(p, "it does not resolve to an absolute path")
	}

	mode, uid, err := fsys.lstat(real)
	switch {
	case err != nil:
		return "", untrusted(real, "it could not be inspected")
	case !mode.IsRegular():
		return "", untrusted(real, "it is not a regular file")
	case uid != 0:
		return "", untrusted(real, fmt.Sprintf("it is owned by uid %d, not root", uid))
	case mode.Perm()&0o022 != 0:
		return "", untrusted(real, fmt.Sprintf("it is writable by group or other users (mode %04o)", mode.Perm()))
	case fsys.writableByMe(real):
		return "", untrusted(real, "the invoking user can write to it")
	}

	for dir := filepath.Dir(real); ; dir = filepath.Dir(dir) {
		dmode, duid, err := fsys.lstat(dir)
		switch {
		case err != nil:
			return "", untrusted(real, fmt.Sprintf("its directory %s could not be inspected", dir))
		case !dmode.IsDir():
			return "", untrusted(real, fmt.Sprintf("%s is not a plain directory", dir))
		case duid != 0:
			return "", untrusted(real, fmt.Sprintf("its directory %s is owned by uid %d, not root", dir, duid))
		case dmode.Perm()&0o022 != 0:
			return "", untrusted(real, fmt.Sprintf("its directory %s is writable by group or other users (mode %04o)", dir, dmode.Perm()))
		case fsys.writableByMe(dir):
			return "", untrusted(real, fmt.Sprintf("the invoking user can write to its directory %s", dir))
		}
		if dir == "/" || dir == filepath.Dir(dir) {
			break
		}
	}
	return real, nil
}

// sudoCandidates is the fixed list of absolute paths sudo is looked for in. PATH is never consulted.
var sudoCandidates = []string{"/usr/bin/sudo", "/usr/local/bin/sudo", "/bin/sudo", "/usr/sbin/sudo"}

func trustedSudo(fsys trustFS) (string, error) {
	var first error
	for _, c := range sudoCandidates {
		if _, _, err := fsys.lstat(c); err != nil {
			continue // not there
		}
		real, err := checkRootTrusted(fsys, c)
		if err == nil {
			return real, nil
		}
		if first == nil {
			first = err
		}
	}
	if first != nil {
		return "", fmt.Errorf("sudo was found but is not trusted: %w", first)
	}
	return "", errors.New("sudo was not found in " + strings.Join(sudoCandidates, ", "))
}

type elevationPlan struct{ sudo, exe string }

// planElevation establishes that both sudo and this executable may be trusted to run as root.
func planElevation(fsys trustFS, executable func() (string, error)) (elevationPlan, error) {
	exe, err := executable()
	if err != nil {
		return elevationPlan{}, errors.New("this executable's own path could not be determined")
	}
	realExe, err := checkRootTrusted(fsys, exe)
	if err != nil {
		return elevationPlan{}, err
	}
	sudo, err := trustedSudo(fsys)
	if err != nil {
		return elevationPlan{}, err
	}
	return elevationPlan{sudo: sudo, exe: realExe}, nil
}

// elevatedArgv is the complete argument vector the elevated child receives. The config
// path is ALWAYS explicit, so a different HOME or working directory under sudo can never
// make the child edit a different file than the one the user was told about.
func elevatedArgv(cfgPath, sub string, flags []string) []string {
	argv := []string{"--config", cfgPath, "ui", sub}
	return append(argv, flags...)
}

// shellQuote renders one argument for DISPLAY in a command the user will copy. It is never
// used to build a command that this program runs.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// manualCommand is the exact command a user can run themselves, in the required docker dso form.
func manualCommand(cfgPath, sub string, flags []string) string {
	parts := []string{"sudo", "docker", "dso"}
	args := elevatedArgv(cfgPath, sub, flags)
	if cfgPath == systemConfigPath { // the default: no need to spell it out
		args = args[2:]
	}
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

// childEnv is the only environment handed to sudo: no variable of the user's can influence
// the elevated run (sudoers applies its own env_reset on top).
func childEnv() []string {
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	for _, k := range []string{"TERM", "LANG", "LC_ALL"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// runElevated executes `sudo -- exe argv...` attached to the given terminal streams. It does
// no trust checking itself; callers pass a plan from planElevation.
func runElevated(ctx context.Context, sudo, exe string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	// #nosec G204 -- sudo and exe are absolute paths that passed checkRootTrusted; argv holds only fixed flags and user-chosen paths, never a secret, and is not interpreted by a shell.
	c := exec.CommandContext(ctx, sudo, append([]string{"--", exe}, argv...)...)
	c.Env = childEnv()
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return 1, err
	}
	return 0, nil
}

// sudoRerun re-verifies the plan immediately before running it and refuses if it changed.
func sudoRerun(ctx context.Context, plan elevationPlan, argv []string) (int, error) {
	again, err := planElevation(realTrustFS(), os.Executable)
	if err != nil || again != plan {
		return 1, errors.New("the executable or sudo changed after it was checked; not elevating")
	}
	return runElevated(ctx, plan.sudo, plan.exe, argv, os.Stdin, os.Stdout, os.Stderr)
}

package uiconfig

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

const (
	// BcryptCost is the cost for new Web UI password hashes (the documented value; the
	// older helper webuiauth.HashPassword uses bcrypt's default of 10).
	BcryptCost = 12
	// GeneratedPasswordLength characters drawn uniformly from a 57-symbol alphabet is
	// about 163 bits of entropy.
	GeneratedPasswordLength = 28
	// MinSuppliedPasswordLength applies to passwords the operator provides.
	MinSuppliedPasswordLength = 12
	// maxPasswordBytes is bcrypt's input limit.
	maxPasswordBytes = 72
	maxInputBytes    = 4096

	// passwordAlphabet omits look-alike characters (0/O, 1/l/I) so a displayed password
	// can be typed reliably.
	passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
)

// GeneratePassword returns a uniformly random password. r is crypto/rand.Reader in
// production. Bytes outside the largest multiple of the alphabet size are rejected so
// there is no modulo bias.
func GeneratePassword(r io.Reader) ([]byte, error) {
	n := len(passwordAlphabet)
	limit := 256 - (256 % n)
	out := make([]byte, 0, GeneratedPasswordLength)
	buf := make([]byte, 64)
	for len(out) < GeneratedPasswordLength {
		if _, err := io.ReadFull(r, buf); err != nil {
			Wipe(out)
			return nil, fmt.Errorf("could not read random bytes: %w", err)
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out = append(out, passwordAlphabet[int(b)%n])
			if len(out) == GeneratedPasswordLength {
				break
			}
		}
	}
	return out, nil
}

// RandomReader is the production randomness source.
var RandomReader io.Reader = rand.Reader

// ValidateSuppliedPassword checks an operator-provided password without ever echoing it.
func ValidateSuppliedPassword(pw []byte) error {
	switch {
	case len(pw) < MinSuppliedPasswordLength:
		return fmt.Errorf("the password must be at least %d characters", MinSuppliedPasswordLength)
	case len(pw) > maxPasswordBytes:
		return fmt.Errorf("the password must be at most %d bytes (bcrypt's limit)", maxPasswordBytes)
	case !utf8.Valid(pw) || bytes.ContainsAny(pw, "\x00\r\n"):
		return errors.New("the password must be valid text without NUL or line breaks")
	}
	return nil
}

// HashPassword returns a bcrypt hash at the given cost. Errors never include the password.
func HashPassword(pw []byte, cost int) (string, error) {
	if len(pw) > maxPasswordBytes {
		return "", fmt.Errorf("the password must be at most %d bytes (bcrypt's limit)", maxPasswordBytes)
	}
	h, err := bcrypt.GenerateFromPassword(pw, cost)
	if err != nil {
		return "", errors.New("could not hash the password")
	}
	return string(h), nil
}

func trimOneNewline(b []byte) []byte {
	switch {
	case bytes.HasSuffix(b, []byte("\r\n")):
		return b[:len(b)-2]
	case bytes.HasSuffix(b, []byte("\n")):
		return b[:len(b)-1]
	}
	return b
}

// ReadPasswordStdin reads a password from a pipe: exactly one trailing newline is removed.
func ReadPasswordStdin(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, errors.New("could not read the password from standard input")
	}
	if len(b) > maxInputBytes {
		return nil, errors.New("the password input is too long")
	}
	b = trimOneNewline(b)
	if len(b) == 0 {
		return nil, errors.New("no password was provided on standard input")
	}
	return b, nil
}

// PasswordFileOwners returns the uids a password file may belong to: the effective user
// and root; and, when this process is root and was started by sudo, the invoking user
// (SUDO_UID, set by sudo itself), so `sudo docker dso ui enable --password-file ~/pw`
// works for the user's own 0600 file. Any other owner is refused: a file someone else
// created, in a shared directory, would let them choose the dashboard password.
func PasswordFileOwners() []int {
	owners := []int{os.Geteuid(), 0}
	if os.Geteuid() == 0 {
		if v := os.Getenv("SUDO_UID"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				owners = append(owners, n)
			}
		}
	}
	return owners
}

// CheckPasswordFileMeta applies the password-file policy to an OPENED file's metadata:
// a regular file, no permission bits for group or others (so 0600 or 0400), and an
// allowed owner. It never sees the contents.
func CheckPasswordFileMeta(mode os.FileMode, uid int, owners []int) error {
	if !mode.IsRegular() {
		return errors.New("the password file is not a regular file")
	}
	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("the password file is accessible by group or other users (mode %04o); restrict it with chmod 600 and retry", mode.Perm())
	}
	for _, o := range owners {
		if uid == o {
			return nil
		}
	}
	return errors.New("the password file must be owned by you (the invoking user) or by root")
}

// ReadPasswordFile reads a password from a file that passes CheckPasswordFileMeta. The
// file is opened without following symlinks and the checks run on the opened descriptor,
// so the file inspected is the file read (no swap between check and read).
func ReadPasswordFile(path string) ([]byte, error) {
	return ReadPasswordFileFor(path, PasswordFileOwners())
}

// ReadPasswordFileFor is ReadPasswordFile with an explicit owner policy (for tests).
func ReadPasswordFileFor(path string, owners []int) ([]byte, error) {
	f, err := securefs.OpenRegularNoFollow(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open the password file: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, errors.New("cannot inspect the password file")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("file ownership is not available on this platform")
	}
	if err := CheckPasswordFileMeta(fi.Mode(), int(st.Uid), owners); err != nil {
		return nil, fmt.Errorf("%w (%s)", err, path)
	}
	return ReadPasswordStdin(f)
}

// Wipe overwrites b. Best effort: Go may have copied the data, but this shortens the
// lifetime of the buffers we control.
func Wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

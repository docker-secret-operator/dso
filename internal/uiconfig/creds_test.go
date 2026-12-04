package uiconfig

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestGeneratePassword_LengthAlphabetAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		pw, err := GeneratePassword(RandomReader)
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) < 24 || len(pw) != GeneratedPasswordLength {
			t.Fatalf("length %d", len(pw))
		}
		for _, c := range pw {
			if !strings.ContainsRune(passwordAlphabet, rune(c)) {
				t.Fatalf("character %q outside the alphabet", c)
			}
		}
		if strings.ContainsAny(string(pw), "0OIl1") {
			t.Fatal("look-alike character generated")
		}
		if seen[string(pw)] {
			t.Fatal("duplicate password")
		}
		seen[string(pw)] = true
	}
}

func TestGeneratePassword_RejectionSamplingHasNoModuloBias(t *testing.T) {
	// 0xFF is outside the largest multiple of the alphabet size and must be skipped, not wrapped.
	r := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{0xFF}, 64)), bytes.NewReader(bytes.Repeat([]byte{0x00}, 64)))
	pw, err := GeneratePassword(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(pw) != strings.Repeat(string(passwordAlphabet[0]), GeneratedPasswordLength) {
		t.Fatalf("rejected bytes leaked into the password: %q", pw)
	}
	// Every symbol is reachable and roughly equally likely.
	counts := map[byte]int{}
	for i := 0; i < 2000; i++ {
		pw, _ := GeneratePassword(RandomReader)
		for _, c := range pw {
			counts[c]++
		}
	}
	if len(counts) != len(passwordAlphabet) {
		t.Fatalf("only %d of %d symbols seen", len(counts), len(passwordAlphabet))
	}
	exp := 2000 * GeneratedPasswordLength / len(passwordAlphabet)
	for c, n := range counts {
		if n < exp*8/10 || n > exp*12/10 {
			t.Fatalf("symbol %q count %d far from expected %d", c, n, exp)
		}
	}
}

func TestGeneratePassword_RandomnessFailureIsAnErrorWithoutPartialOutput(t *testing.T) {
	pw, err := GeneratePassword(bytes.NewReader([]byte{1, 2, 3}))
	if err == nil || pw != nil {
		t.Fatalf("pw=%q err=%v", pw, err)
	}
}

func TestValidateSuppliedPassword(t *testing.T) {
	for name, pw := range map[string]string{
		"too short": "short", "too long": strings.Repeat("a", 73), "newline": "abcdefghijkl\nm", "nul": "abcdefghijkl\x00m", "bad utf8": "abcdefghijk\xff\xfe",
	} {
		err := ValidateSuppliedPassword([]byte(pw))
		if err == nil {
			t.Errorf("%s must be rejected", name)
		} else if strings.Contains(err.Error(), pw) && len(pw) > 5 {
			t.Errorf("%s: the error echoes the password", name)
		}
	}
	if err := ValidateSuppliedPassword([]byte("a-reasonable-pass")); err != nil {
		t.Fatal(err)
	}
}

func TestHashPassword_CostAndNoEcho(t *testing.T) {
	h, err := HashPassword([]byte("correct horse battery"), BcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := bcrypt.Cost([]byte(h)); c != 12 || BcryptCost != 12 {
		t.Fatalf("cost %d", c)
	}
	if bcrypt.CompareHashAndPassword([]byte(h), []byte("correct horse battery")) != nil || !IsBcryptShape(h) {
		t.Fatal("hash does not verify")
	}
	if _, err := HashPassword(bytes.Repeat([]byte("p"), 80), 4); err == nil || strings.Contains(err.Error(), "pppp") {
		t.Fatalf("%v", err)
	}
	if _, err := HashPassword([]byte("x"), 99); err == nil || strings.Contains(err.Error(), "x") && len(err.Error()) < 3 {
		t.Fatal("an invalid cost must fail cleanly")
	}
}

func TestReadPasswordStdin(t *testing.T) {
	for in, want := range map[string]string{"s3cret-value-1\n": "s3cret-value-1", "s3cret-value-1\r\n": "s3cret-value-1", "s3cret-value-1": "s3cret-value-1", "two words here\n": "two words here"} {
		got, err := ReadPasswordStdin(strings.NewReader(in))
		if err != nil || string(got) != want {
			t.Fatalf("%q -> %q %v", in, got, err)
		}
	}
	if _, err := ReadPasswordStdin(strings.NewReader("\n")); err == nil {
		t.Fatal("empty input must fail")
	}
	if _, err := ReadPasswordStdin(strings.NewReader(strings.Repeat("a", maxInputBytes+5))); err == nil {
		t.Fatal("oversized input must fail")
	}
	if _, err := ReadPasswordStdin(errReader{}); err == nil || strings.Contains(err.Error(), "boom") {
		t.Fatalf("%v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func pwFile(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("a-file-password-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// Real filesystem: only owner-only files are accepted.
func TestReadPasswordFile_AcceptsOnlyOwnerOnlyModes(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []os.FileMode{0o600, 0o400} {
		got, err := ReadPasswordFile(pwFile(t, dir, "ok"+mode.String(), mode))
		if err != nil || string(got) != "a-file-password-1" {
			t.Fatalf("%v: %q %v", mode, got, err)
		}
	}
	for _, mode := range []os.FileMode{0o640, 0o660, 0o604, 0o644, 0o666, 0o610, 0o601} {
		p := pwFile(t, dir, "bad"+mode.String(), mode)
		got, err := ReadPasswordFile(p)
		if err == nil || got != nil {
			t.Fatalf("mode %04o must be rejected (got %q)", mode, got)
		}
		if !strings.Contains(err.Error(), "group or other") || strings.Contains(err.Error(), "a-file-password-1") {
			t.Fatalf("mode %04o: error %q", mode, err)
		}
	}
}

// Real filesystem + an injected owner policy: a file owned by someone the policy does not
// allow is refused (the real uid of the file is this test's user, so excluding it simulates
// "a file another user created").
func TestReadPasswordFile_WrongOwnerIsRefused(t *testing.T) {
	p := pwFile(t, t.TempDir(), "mine", 0o600)
	got, err := ReadPasswordFileFor(p, []int{os.Geteuid() + 12345, 0})
	if err == nil || got != nil || !strings.Contains(err.Error(), "owned by you") {
		t.Fatalf("got %q err %v", got, err)
	}
	if _, err := ReadPasswordFileFor(p, []int{os.Geteuid()}); err != nil {
		t.Fatalf("own file with the own uid allowed must work: %v", err)
	}
}

// Metadata policy, including cases a non-root test run cannot create on disk.
func TestCheckPasswordFileMeta_Policy(t *testing.T) {
	const me, other = 1000, 4242
	cases := []struct {
		name  string
		mode  os.FileMode
		uid   int
		owner []int
		ok    bool
	}{
		{"own 0600", 0o600, me, []int{me, 0}, true},
		{"own 0400", 0o400, me, []int{me, 0}, true},
		{"root-owned 0600 is allowed", 0o600, 0, []int{me, 0}, true},
		{"root-owned 0400, running as root", 0o400, 0, []int{0, 0}, true},
		{"invoking user's file, running as root via sudo", 0o600, me, []int{0, 0, me}, true},
		{"someone else's 0600", 0o600, other, []int{me, 0}, false},
		{"group-readable", 0o640, me, []int{me, 0}, false},
		{"group-writable", 0o620, me, []int{me, 0}, false},
		{"world-readable", 0o644, me, []int{me, 0}, false},
		{"directory", os.ModeDir | 0o700, me, []int{me, 0}, false},
		{"symlink mode bits", os.ModeSymlink | 0o777, me, []int{me, 0}, false},
		{"fifo", os.ModeNamedPipe | 0o600, me, []int{me, 0}, false},
		{"device", os.ModeDevice | 0o600, me, []int{me, 0}, false},
	}
	for _, c := range cases {
		err := CheckPasswordFileMeta(c.mode, c.uid, c.owner)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestPasswordFileOwners_SudoUIDOnlyHonouredWhenRoot(t *testing.T) {
	t.Setenv("SUDO_UID", "31337")
	owners := PasswordFileOwners()
	has := func(u int) bool {
		for _, o := range owners {
			if o == u {
				return true
			}
		}
		return false
	}
	if !has(os.Geteuid()) || !has(0) {
		t.Fatalf("owners %v must include the effective user and root", owners)
	}
	if os.Geteuid() != 0 && has(31337) {
		t.Fatalf("SUDO_UID must be ignored by a non-root process: %v", owners)
	}
	if os.Geteuid() == 0 && !has(31337) {
		t.Fatalf("root started by sudo should accept the invoking user's file: %v", owners)
	}
}

func TestReadPasswordFile_SymlinkNonRegularAndMissingAreRefused(t *testing.T) {
	dir := t.TempDir()
	target := pwFile(t, dir, "target", 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPasswordFile(link); err == nil {
		t.Fatal("a symlink must be refused")
	}
	if _, err := ReadPasswordFile(dir); err == nil {
		t.Fatal("a directory must be refused")
	}
	if _, err := ReadPasswordFile("/dev/null"); err == nil {
		t.Fatal("a character device must be refused")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("cannot create a fifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := ReadPasswordFile(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a fifo must be refused")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reading a fifo blocked instead of being refused")
	}
	if _, err := ReadPasswordFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing file must fail")
	}
}

func TestReadPasswordFile_ErrorsNeverContainTheContents(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pw")
	if err := os.WriteFile(p, []byte("SUPER-SECRET-FILE-CONTENT-9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(p, 0o644)
	_, err := ReadPasswordFile(p)
	if err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
		t.Fatalf("%v", err)
	}
	_ = os.Chmod(p, 0o600)
	_, err = ReadPasswordFileFor(p, []int{os.Geteuid() + 1})
	if err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
		t.Fatalf("%v", err)
	}
}

func TestWipe(t *testing.T) {
	b := []byte("secret-material")
	Wipe(b)
	if !bytes.Equal(b, make([]byte, len(b))) {
		t.Fatal("not wiped")
	}
}

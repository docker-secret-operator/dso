//go:build unix

package securefs

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func anchor(t *testing.T) (*Dir, string) {
	t.Helper()
	p := filepath.Join(private(t), "d")
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDir(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, p
}

func put(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDir_ParentSubstitutionDoesNotRedirect(t *testing.T) {
	d, p := anchor(t)
	put(t, filepath.Join(p, "k"), "original")
	moved := p + ".moved"
	if err := os.Rename(p, moved); err != nil {
		t.Fatal(err)
	}
	attacker := private(t)
	put(t, filepath.Join(attacker, "k"), "attacker")
	if err := os.Symlink(attacker, p); err != nil {
		t.Fatal(err)
	}
	f, err := d.OpenPrivate("k")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if b, err := io.ReadAll(f); err != nil || string(b) != "original" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestDir_RefusesLinkLeafAndBadNames(t *testing.T) {
	d, p := anchor(t)
	victim := filepath.Join(private(t), "victim")
	put(t, victim, "v")
	if err := os.Symlink(victim, filepath.Join(p, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "", ".", "..", "a/b"} {
		if f, err := d.OpenPrivate(name); err == nil {
			_ = f.Close()
			t.Errorf("opened %q", name)
		}
	}
}

func TestDir_UnsafeFileModeIsRefusedNotRepaired(t *testing.T) {
	d, p := anchor(t)
	f := filepath.Join(p, "k")
	put(t, f, "k")
	if err := os.Chmod(f, 0o644); err != nil {
		t.Fatal(err)
	}
	if h, err := d.OpenPrivate("k"); err == nil {
		_ = h.Close()
		t.Fatal("opened a world-readable file")
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o644 {
		t.Fatal("mode was changed")
	}
}

func TestOpenDir_RefusesWritableParent(t *testing.T) {
	base := private(t)
	open := filepath.Join(base, "open")
	if err := os.MkdirAll(filepath.Join(open, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if d, err := OpenDir(filepath.Join(open, "d")); err == nil {
		_ = d.Close()
		t.Fatal("accepted a chain through a writable directory")
	}
}

// private is a temporary directory whose mode does not depend on the umask.
func private(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// A ".." after a link in a link target is the parent of the link's destination,
// not of the link. The walk must inspect what the kernel would resolve.
func TestOpenDir_DotDotInLinkTargetFollowsTheKernel(t *testing.T) {
	base := private(t)
	open, deep := filepath.Join(base, "open"), filepath.Join(base, "open", "deep")
	for _, err := range []error{
		os.MkdirAll(deep, 0o700), os.Mkdir(filepath.Join(base, "data"), 0o700),
		os.Mkdir(filepath.Join(open, "data"), 0o700), os.Chmod(open, 0o777),
		os.Symlink(deep, filepath.Join(base, "cur")),
		os.Symlink("cur/../data", filepath.Join(base, "link")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Lexically this is base/data (safe); really it is base/open/data.
	if d, err := OpenDir(filepath.Join(base, "link")); err == nil {
		_ = d.Close()
		t.Fatal("verified a directory other than the one the path resolves to")
	}
}

func TestOpenPrivateFile_SearchOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS != "linux" {
		t.Skip("needs an unprivileged Linux user")
	}
	dir := private(t)
	put(t, filepath.Join(dir, "k"), "v")
	if err := os.Chmod(dir, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	f, err := OpenPrivateFile(filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

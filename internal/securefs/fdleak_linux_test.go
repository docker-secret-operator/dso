package securefs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openUnder counts this process's descriptors on files below prefix, so the
// runtime's own descriptors do not matter. Linux only (/proc/self/fd).
func openUnder(t *testing.T, prefix string) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(target, prefix) {
			n++
		}
	}
	return n
}

func assertNoLeak(t *testing.T, dir string, op func()) {
	t.Helper()
	// "/" is where an anchor walk starts, so ancestors are counted separately.
	root := func() int {
		es, _ := os.ReadDir("/proc/self/fd")
		n := 0
		for _, e := range es {
			if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && (target == "/" || target == filepath.Dir(dir)) {
				n++
			}
		}
		return n
	}
	before, beforeRoot := openUnder(t, dir), root()
	for i := 0; i < 200; i++ {
		op()
	}
	if after, afterRoot := openUnder(t, dir), root(); after != before || afterRoot != beforeRoot {
		t.Fatalf("descriptors grew: below %d -> %d, ancestors %d -> %d", before, after, beforeRoot, afterRoot)
	}
}

func TestNoDescriptorLeak(t *testing.T) {
	dir := private(t)
	good, wide, link, open := filepath.Join(dir, "good"), filepath.Join(dir, "wide"), filepath.Join(dir, "link"), filepath.Join(dir, "open")
	put(t, good, "x")
	put(t, wide, "x")
	for _, err := range []error{os.Chmod(wide, 0o644), os.Symlink(good, link), os.Mkdir(open, 0o700), os.Chmod(open, 0o777)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertNoLeak(t, dir, func() {
		for _, p := range []string{good, wide, link, filepath.Join(dir, "missing"), filepath.Join(good, "x")} {
			if f, err := OpenPrivateFile(p); err == nil {
				_ = f.Close()
			}
		}
		_ = CheckDirChain(open)
		_ = CheckDirChain(good)
		orig := currentUID
		currentUID = func() int { return os.Geteuid() + 1 }
		_, _ = OpenPrivateFile(good)
		currentUID = orig
	})
}

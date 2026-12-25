package audit

import (
	"os"
	"strings"
	"testing"
)

// Repeated refusals to open an audit state must not accumulate descriptors.
func TestRefusedAuditOpensDoNotLeakDescriptors(t *testing.T) {
	d, dir, p := h1aSink(t)
	defer func() { _ = d.Close() }()
	count := func() (n int) {
		es, err := os.ReadDir("/proc/self/fd")
		must(t, err)
		for _, e := range es {
			if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(target, dir) {
				n++
			}
		}
		return n
	}
	before := count()
	for i := 0; i < 100; i++ {
		if d2, err := openWith(p, openOptions{}); err == nil { // the first writer holds the lock
			_ = d2.Close()
			t.Fatal("a second writer opened")
		}
		if _, err := ReadVerified(dir + "/missing"); err == nil {
			t.Fatal("read a missing ledger")
		}
	}
	if after := count(); after != before {
		t.Fatalf("descriptors grew from %d to %d", before, after)
	}
}

//go:build unix

package audit

import (
	"os"
	"testing"
)

func ledgerInode(t *testing.T, p string) fileID {
	t.Helper()
	fi, err := os.Lstat(p)
	must(t, err)
	id, _, _, ok := idOf(fi)
	if !ok {
		t.Fatal("no file identity")
	}
	return id
}

// While a sink is open it holds the ledger's descriptor, so the inode cannot be
// freed and reused: a replacement is always detected.
func TestLedgerReplacedWhileOpenIsFenced(t *testing.T) {
	d, _, p := h1aSink(t)
	old := ledgerInode(t, p)
	b, err := os.ReadFile(p)
	must(t, err)
	must(t, os.Remove(p))
	must(t, os.WriteFile(p, b, 0o600))
	if ledgerInode(t, p) == old {
		t.Fatal("an inode that is still open was reused")
	}
	requireFenced(t, d, p)
}

// KNOWN LIMITATION, characterized rather than fixed (tracked for M2-B/G025).
// Between process lifecycles the ledger identity is (device, inode). A filesystem
// may give a new file the inode just freed (ext4 does so immediately), and a
// replacement that agrees with the recorded checkpoint is then accepted. This
// needs write access to the ledger directory. Skips where the inode is not
// reused (tmpfs), so it depends on the filesystem under TMPDIR.
func TestKnownLimitation_ReusedInodeReplacementIsAccepted(t *testing.T) {
	d, _, p := h1aSink(t)
	must(t, d.Close())
	old := ledgerInode(t, p)
	b, err := os.ReadFile(p)
	must(t, err)
	must(t, os.Remove(p))
	must(t, os.WriteFile(p, b, 0o600))
	if ledgerInode(t, p) != old {
		t.Skip("this filesystem did not reuse the inode")
	}
	d2, err := openWith(p, openOptions{})
	if err != nil {
		t.Fatalf("the limitation no longer reproduces; update the documentation: %v", err)
	}
	must(t, d2.Close())
}

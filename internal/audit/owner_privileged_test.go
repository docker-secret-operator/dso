//go:build unix

package audit

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Wrong-owner tests. They must change file ownership, so they need root; without it they SKIP and are
// UNVERIFIED, never "passed". Run them with `make test-audit-privileged` (sudo) or in a privileged CI job
// (see docs/design/audit-writer-concurrency-design.md, section 15). They never weaken the ownership checks:
// the production code path is exercised exactly as in a real deployment.

const (
	unprivUID = 20001 // the "agent" user in the helper process
	otherUID  = 54321 // a different user who must not own the agent's audit files
)

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED: wrong-owner tests need root (run `make test-audit-privileged`)")
	}
}

func chown(t *testing.T, path string, uid int) {
	t.Helper()
	if err := os.Chown(path, uid, uid); err != nil {
		t.Fatal(err)
	}
}

func digest(t *testing.T, path string) (string, int64, int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return "absent", 0, 0
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	_, _ = io.Copy(h, f)
	fi, _ := f.Stat()
	return fmt.Sprintf("%x", h.Sum(nil)), fi.Size(), fi.ModTime().UnixNano()
}

// privBase makes a root-owned, traversable (0755) base directory for the helper to reach.
func privBase(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "dso-audit-owner-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o755); err != nil {
		t.Fatal(err)
	}
	guardPrivate(t, d)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// initState prepares a synthetic, explicitly initialized state in dir (owned by the test process), so that a
// later open reaches the ownership condition under test instead of stopping at "not initialized".
func initState(t *testing.T, dir string) (ledger, lock, marker string) {
	t.Helper()
	ledger = filepath.Join(dir, "audit.jsonl")
	if err := InitializeLedger(ledger); err != nil {
		t.Fatalf("fixture initialization: %v", err)
	}
	return ledger, filepath.Join(dir, lockFileName), filepath.Join(dir, stateFileName)
}

// requireOwnerRefusal asserts that the refusal is the OWNER condition, not some other unsafe-path reason.
func requireOwnerRefusal(t *testing.T, err error, uid int) {
	t.Helper()
	if !errors.Is(err, ErrAuditUnsafePath) || !strings.Contains(err.Error(), fmt.Sprintf("owned by uid %d", uid)) {
		t.Fatalf("want an ErrAuditUnsafePath refusal for ownership by uid %d, got %v", uid, err)
	}
}

// handOver gives the whole synthetic state to the agent user.
func handOver(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		chown(t, p, unprivUID)
	}
}

// ---- root process: the files are owned by someone else ----------------------------------------

func TestWrongOwner_RootProcessRefusesALockFileOwnedByAnotherUser(t *testing.T) {
	needRoot(t)
	base := privBase(t)
	dir := filepath.Join(base, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	led, lock, marker := initState(t, dir)
	chown(t, lock, otherUID)
	h, sz, mt := digest(t, lock)
	lh, lsz, lmt := digest(t, led)
	mh, msz, mmt := digest(t, marker)
	_, err := OpenDurable(led)
	requireOwnerRefusal(t, err, otherUID)
	if h2, sz2, mt2 := digest(t, lock); h != h2 || sz != sz2 || mt != mt2 {
		t.Fatal("the refused open modified the lock file")
	}
	if h2, sz2, mt2 := digest(t, led); lh != h2 || lsz != sz2 || lmt != mt2 {
		t.Fatal("the ledger was modified although ownership was refused")
	}
	if h2, sz2, mt2 := digest(t, marker); mh != h2 || msz != sz2 || mmt != mt2 {
		t.Fatal("the marker was modified although ownership was refused")
	}
}

func TestWrongOwner_RootProcessRefusesALedgerOwnedByAnotherUserAndReleasesTheLock(t *testing.T) {
	needRoot(t)
	base := privBase(t)
	dir := filepath.Join(base, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	led, _, _ := initState(t, dir)
	if err := os.WriteFile(led, []byte("existing evidence\n"), 0o600); err != nil { // same file, new content
		t.Fatal(err)
	}
	chown(t, led, otherUID)
	h, sz, mt := digest(t, led)
	_, err := OpenDurable(led)
	requireOwnerRefusal(t, err, otherUID)
	if h2, sz2, mt2 := digest(t, led); h != h2 || sz != sz2 || mt != mt2 {
		t.Fatal("the refused open modified (or truncated) the foreign-owned ledger")
	}
	// the failed open must not leave the lock held
	lf, err := acquireOwnership(dir)
	if err != nil {
		t.Fatalf("lock still held after a refused open: %v", err)
	}
	releaseOwnership(lf)
}

// ---- unprivileged helper process: the agent user finds root-owned files ------------------------

func TestWrongOwnerHelper(t *testing.T) {
	path := os.Getenv("AUDIT_OWNER_HELPER_LEDGER")
	if path == "" {
		t.Skip("helper process only")
	}
	_, err := OpenDurable(path)
	switch {
	case err == nil:
		fmt.Println("OPENED")
	case errors.Is(err, ErrAuditUnsafePath):
		fmt.Println("REFUSED-UNSAFE", err)
	default:
		fmt.Println("OTHER", err)
	}
}

func runAsAgentUser(t *testing.T, base, ledger string) string {
	t.Helper()
	bin := filepath.Join(base, "audit.test")
	src, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, src, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestWrongOwnerHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "AUDIT_OWNER_HELPER_LEDGER="+ledger)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: unprivUID, Gid: unprivUID}}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	return string(out)
}

func TestWrongOwner_AgentUserRefusesRootOwnedLockFile(t *testing.T) {
	needRoot(t)
	base := privBase(t)
	dir := filepath.Join(base, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	led, lock, marker := initState(t, dir)
	handOver(t, dir, led, marker)                 // the agent owns its state ...
	if err := os.Chmod(lock, 0o666); err != nil { // ... but the lock is root's, and openable by the agent
		t.Fatal(err)
	}
	h, sz, mt := digest(t, lock)
	out := runAsAgentUser(t, base, led)
	if !strings.Contains(out, "REFUSED-UNSAFE") || !strings.Contains(out, "owned by uid 0") {
		t.Fatalf("the agent user must refuse a root-owned lock file:\n%s", out)
	}
	if h2, sz2, mt2 := digest(t, lock); h != h2 || sz != sz2 || mt != mt2 {
		t.Fatal("the lock file was modified")
	}
}

func TestWrongOwner_AgentUserRefusesRootOwnedLedger(t *testing.T) {
	needRoot(t)
	base := privBase(t)
	dir := filepath.Join(base, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	led, lock, marker := initState(t, dir)
	handOver(t, dir, lock, marker)                                                  // everything but the ledger belongs to the agent
	if err := os.WriteFile(led, []byte("existing evidence\n"), 0o666); err != nil { // same file, new content
		t.Fatal(err)
	}
	if err := os.Chmod(led, 0o666); err != nil {
		t.Fatal(err)
	}
	h, sz, mt := digest(t, led)
	out := runAsAgentUser(t, base, led)
	if !strings.Contains(out, "REFUSED-UNSAFE") || !strings.Contains(out, "owned by uid 0") {
		t.Fatalf("the agent user must refuse a root-owned ledger:\n%s", out)
	}
	if h2, sz2, mt2 := digest(t, led); h != h2 || sz != sz2 || mt != mt2 {
		t.Fatal("the root-owned ledger was modified or truncated")
	}
}

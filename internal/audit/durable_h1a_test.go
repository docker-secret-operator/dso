//go:build unix

package audit

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// must fails the test at once if a fixture or interference step failed: a security test must never
// continue silently with a setup that did not happen.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	must(t, err)
	return string(b)
}

func appendRaw(t *testing.T, p, text string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, err = f.WriteString(text)
	must(t, err)
	must(t, f.Close())
}

// H1-A: runtime ownership verification, partial-write-aware rollback and permanent fencing.
// All fixtures are disposable temporary directories.

func h1aSink(t *testing.T) (*DurableSink, string, string) {
	t.Helper()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Append("auth_login", "one", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	return d, dir, p
}

func fileSize(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// requireFenced asserts the next Append is refused with interference, writes nothing, and the sink is
// permanently Broken, no longer owned, and still holds its ownership lock descriptor.
func requireFenced(t *testing.T, d *DurableSink, watch ...string) {
	t.Helper()
	sizes := map[string]int64{}
	for _, w := range watch {
		sizes[w] = fileSize(t, w)
	}
	err := d.Append("auth_login", "after", "", "", "", "success")
	if !errors.Is(err, ErrAuditBroken) || !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("want ErrAuditBroken+ErrAuditInterference, got %v", err)
	}
	cause := d.reasonText()
	for w, s := range sizes {
		if fileSize(t, w) != s {
			t.Fatalf("%s changed after a refused append", w)
		}
	}
	// Contract: Owned is physical retention (descriptors held until Close); Healthy is the only authorization.
	st := CurrentDurableStatusFor(d)
	if st.Healthy || st.BrokenReason == "" || !st.Owned {
		t.Fatalf("a fenced sink must be Broken/unhealthy while still physically owned: %+v", st)
	}
	if d.lock == nil || d.guard == nil {
		t.Fatal("ownership descriptors must be retained until Close")
	}
	if err := d.Append("auth_login", "again", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("Broken must stay terminal, got %v", err)
	}
	if d.reasonText() != cause {
		t.Fatal("the first failure cause must be preserved")
	}
}

// ---- startup policy -------------------------------------------------------------------------

func TestH1A_RefusesInsecureDirectoryAtStartup(t *testing.T) {
	dir := ownedDir(t)
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := testOpen(filepath.Join(dir, "audit.jsonl")); !errors.Is(err, ErrAuditUnsafePath) {
		t.Fatalf("group-writable directory: %v", err)
	}
}

func TestH1A_RefusesSymlinkedDirectoryAtStartup(t *testing.T) {
	real := ownedDir(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := testOpen(filepath.Join(link, "audit.jsonl")); !errors.Is(err, ErrAuditUnsafePath) {
		t.Fatalf("symlinked directory: %v", err)
	}
}

func TestH1A_RefusesInsecureLockAndLedgerAtStartup(t *testing.T) {
	dir := ownedDir(t)
	lock := filepath.Join(dir, lockFileName)
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := testOpen(filepath.Join(dir, "audit.jsonl")); err == nil {
		t.Fatal("lock file with mode 0644 must be refused")
	}
	if err := os.Chmod(lock, 0o600); err != nil {
		t.Fatal(err)
	}
	led := filepath.Join(dir, "audit.jsonl")
	if err := os.WriteFile(led, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := testOpen(led); err == nil {
		t.Fatal("ledger with mode 0640 must be refused")
	}
	// refusal leaves no held lock
	if lf, err := acquireOwnership(dir); err != nil {
		t.Fatalf("lock still held after a refused open: %v", err)
	} else {
		releaseOwnership(lf)
	}
}

func TestH1A_LedgerIsOpenedInAppendMode(t *testing.T) {
	plain, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }()
	if err := requireAppendMode(plain, "x"); !errors.Is(err, ErrAuditUnsafePath) {
		t.Fatalf("a non-append descriptor must be refused, got %v", err)
	}
	d, _, _ := h1aSink(t)
	if err := requireAppendMode(d.f.(*os.File), "ledger"); err != nil {
		t.Fatalf("the sink's ledger must be append-only: %v", err)
	}
}

// ---- interference before append ---------------------------------------------------------------

func TestH1A_FencesWhenLedgerReplaced(t *testing.T) {
	d, dir, p := h1aSink(t)
	moved := p + ".moved"
	if err := os.Rename(p, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, p, moved)
	_ = dir
}

func TestH1A_FencesWhenLedgerUnlinked(t *testing.T) {
	d, _, p := h1aSink(t)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d)
	if _, err := os.Stat(p); err == nil {
		t.Fatal("a fenced writer must not recreate the ledger")
	}
}

func TestH1A_FencesWhenLockReplacedAndDocumentsSecondWriterLimit(t *testing.T) {
	d, dir, p := h1aSink(t)
	lock := filepath.Join(dir, lockFileName)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Documented limitation: advisory flock cannot stop a second process from locking the REPLACEMENT inode.
	d2, err := testOpen(p)
	if err != nil {
		t.Fatalf("the replacement-inode lock is acquirable (known limitation), got %v", err)
	}
	_ = d2.Close()
	// ...but the first writer detects the substitution and fences itself before writing again.
	requireFenced(t, d, p)
}

func TestH1A_FencesWhenStateDirectoryRenamedOrReplaced(t *testing.T) {
	d, dir, p := h1aSink(t)
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, filepath.Join(moved, "audit.jsonl"))
	_ = p

	d2, dir2, p2 := h1aSink(t)
	moved2 := dir2 + ".moved"
	if err := os.Rename(dir2, moved2); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d2, filepath.Join(moved2, "audit.jsonl"))
	if _, err := os.Stat(p2); err == nil {
		t.Fatal("nothing may be written into the replacement directory")
	}
}

func TestH1A_FencesWhenStateDirectoryBecomesInsecure(t *testing.T) {
	d, dir, p := h1aSink(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // restore so TempDir cleanup can remove it
	requireFenced(t, d, p)
}

func TestH1A_FencesOnPermissionChange(t *testing.T) {
	for _, which := range []string{"audit.jsonl", lockFileName} {
		d, dir, p := h1aSink(t)
		if err := os.Chmod(filepath.Join(dir, which), 0o644); err != nil {
			t.Fatal(err)
		}
		requireFenced(t, d, p)
	}
}

func TestH1A_FencesOnHardLink(t *testing.T) {
	d, dir, p := h1aSink(t)
	if err := os.Link(p, filepath.Join(dir, "extra-link")); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, p)
	d2, dir2, p2 := h1aSink(t)
	if err := os.Link(filepath.Join(dir2, lockFileName), filepath.Join(dir2, "lock-link")); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d2, p2)
}

func TestH1A_FencesOnSymlinkSubstitution(t *testing.T) {
	d, _, p := h1aSink(t)
	real := p + ".real"
	if err := os.Rename(p, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, p); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, real)
}

func TestH1A_FencesOnExternalAppendAndTruncation(t *testing.T) {
	d, _, p := h1aSink(t)
	appendRaw(t, p, "{\"seq\":99}\n")
	requireFenced(t, d, p)

	d2, _, p2 := h1aSink(t)
	if err := os.Truncate(p2, d2.off-7); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d2, p2)

	d3, _, p3 := h1aSink(t)
	if err := os.Truncate(p3, 0); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d3, p3)
}

func TestH1A_BrokenStaysTerminalEvenIfInterferenceIsUndone(t *testing.T) {
	d, dir, p := h1aSink(t)
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, p)
	if err := os.Chmod(p, 0o600); err != nil { // "repair" the interference
		t.Fatal(err)
	}
	before := fileSize(t, p)
	if err := d.Append("auth_login", "later", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("a fenced writer must never recover by itself: %v", err)
	}
	if fileSize(t, p) != before || CurrentDurableStatusFor(d).Healthy {
		t.Fatal("fenced writer wrote or reported healthy")
	}
	// the original lock is still held: a second open is refused until controlled shutdown
	if _, err := testOpen(filepath.Join(dir, "audit.jsonl")); !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("lock descriptor must be retained while Broken, got %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d2, err := testOpen(p)
	if err != nil {
		t.Fatalf("after controlled Close a new writer may be opened: %v", err)
	}
	_ = d2.Close()
}

// CurrentDurableStatusFor reads one sink's health the way CurrentDurableStatus does.
func CurrentDurableStatusFor(d *DurableSink) DurableStatus { return d.status() }

// ---- partial writes and rollback ----------------------------------------------------------

// partialFile writes only k bytes of the next record. With nilErr it reports success (a short write
// with a nil error); otherwise an ENOSPC error. hook runs after the partial bytes are written.
type partialFile struct {
	*os.File
	arm       bool
	k         func(n int) int
	nilErr    bool
	hook      func()
	failSync  bool // fail the next Sync
	syncAfter bool // fail Syncs issued after a Truncate (rollback durability)
	truncated bool

	ops      []string             // recorded operation sequence
	seekFail bool                 // fail every Seek
	syncHook func()               // runs at the start of every Sync
	syncDone func()               // runs after a Sync that succeeded
	badN     func(recLen int) int // when set, the armed Write reports this impossible count instead
}

func (f *partialFile) Stat() (os.FileInfo, error) {
	f.ops = append(f.ops, "stat")
	return f.File.Stat()
}

func (f *partialFile) Seek(off int64, whence int) (int64, error) {
	f.ops = append(f.ops, "seek")
	if f.seekFail {
		return 0, syscall.EIO
	}
	return f.File.Seek(off, whence)
}

func (f *partialFile) Write(b []byte) (int, error) {
	f.ops = append(f.ops, "write")
	if !f.arm {
		return f.File.Write(b)
	}
	f.arm = false
	k := f.k(len(b))
	n := 0
	if k > 0 {
		var err error
		n, err = f.File.Write(b[:k])
		if err != nil {
			return n, err
		}
	}
	if f.hook != nil {
		f.hook()
	}
	if f.badN != nil {
		return f.badN(len(b)), nil
	}
	if f.nilErr {
		return n, nil
	}
	return n, syscall.ENOSPC
}

func (f *partialFile) Sync() error {
	f.ops = append(f.ops, "sync")
	if f.syncHook != nil {
		f.syncHook()
	}
	if f.failSync {
		f.failSync = false
		return syscall.EIO
	}
	if f.syncAfter && f.truncated {
		return syscall.EIO
	}
	err := f.File.Sync()
	if err == nil && f.syncDone != nil {
		f.syncDone()
	}
	return err
}

func (f *partialFile) Truncate(n int64) error {
	f.ops = append(f.ops, "truncate")
	f.truncated = true
	return f.File.Truncate(n)
}

func TestH1A_PartialWriteAtEveryOffsetIsRolledBackSyncedAndVerified(t *testing.T) {
	cases := map[string]func(int) int{
		"zero bytes":      func(int) int { return 0 },
		"one byte":        func(int) int { return 1 },
		"mid record":      func(n int) int { return n / 2 },
		"len minus 1":     func(n int) int { return n - 1 },
		"two bytes short": func(n int) int { return n - 2 },
	}
	for name, k := range cases {
		t.Run(name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			committed := d.off
			pf := &partialFile{File: d.f.(*os.File), arm: true, k: k}
			d.f = pf
			if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("got %v", err)
			}
			if d.broken != nil {
				t.Fatalf("a clean rollback must not break the sink: %v", d.broken)
			}
			if sz := fileSize(t, p); sz != committed || d.off != committed {
				t.Fatalf("size %d off %d, want %d", sz, d.off, committed)
			}
			if pos, _ := d.f.Seek(0, io.SeekCurrent); pos != committed {
				t.Fatalf("descriptor position %d, want %d", pos, committed)
			}
			if err := d.Append("auth_login", "three", "", "", "", "success"); err != nil {
				t.Fatalf("append after rollback: %v", err)
			}
			recs := verifyContinuous(t, p, 2)
			if len(recs) != 2 || recs[1].User != "three" || recs[1].Seq != 2 {
				t.Fatalf("%+v", recs)
			}
		})
	}
}

func TestH1A_ShortWriteWithNilErrorIsAFailedAppend(t *testing.T) {
	d, _, p := h1aSink(t)
	committed := d.off
	d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n - 3 }, nilErr: true}
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("a short write with nil error must fail the append, got %v", err)
	}
	if d.seq != 1 || d.off != committed || fileSize(t, p) != committed {
		t.Fatal("a failed append must not advance seq/offset or leave bytes")
	}
	if err := d.Append("auth_login", "three", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	verifyContinuous(t, p, 2)
}

func TestH1A_SyncFailureRollsBackDurablyAndFencesTheWriter(t *testing.T) {
	// OD-N10: the first fsync failure rolls the record back (evidence-preserving) AND permanently fences.
	d, _, p := h1aSink(t)
	committed := d.off
	d.f = &partialFile{File: d.f.(*os.File), failSync: true}
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.EIO) || !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("got %v", err)
	}
	if fileSize(t, p) != committed || d.broken == nil {
		t.Fatal("sync failure must roll back and fence the writer")
	}
	if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("a fenced writer must reject later appends, got %v", err)
	}
	verifyContinuous(t, p, 1)
}

func TestH1A_RollbackSyncFailureFencesTheWriter(t *testing.T) {
	d, _, p := h1aSink(t)
	d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }, syncAfter: true}
	if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
		t.Fatal("expected failure")
	}
	if d.broken == nil {
		t.Fatal("a rollback that cannot be made durable must break the sink")
	}
	size := fileSize(t, p)
	if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("got %v", err)
	}
	if fileSize(t, p) != size {
		t.Fatal("a broken sink wrote")
	}
}

func TestH1A_RollbackTruncateFailureBreaksWithoutFurtherWrites(t *testing.T) {
	d, _, p := h1aSink(t)
	d.f = &truncFailFile{File: d.f.(*os.File), failWrite: syscall.EIO, failTrunc: true}
	if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
		t.Fatal("expected the append to fail")
	}
	if d.broken == nil {
		t.Fatal("expected Broken")
	}
	size := fileSize(t, p)
	if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) || fileSize(t, p) != size {
		t.Fatalf("broken writer must refuse and not write: %v", err)
	}
}

func TestH1A_InterferenceDuringRollbackFencesWithoutTruncating(t *testing.T) {
	cases := map[string]func(t *testing.T, p string){
		"external append":   func(t *testing.T, p string) { appendRaw(t, p, "EXTERNAL-EVIDENCE\n") },
		"external truncate": func(t *testing.T, p string) { must(t, os.Truncate(p, 3)) },
		"ledger replaced": func(t *testing.T, p string) {
			must(t, os.Rename(p, p+".old"))
			must(t, os.WriteFile(p, []byte("REPLACEMENT\n"), 0o600))
		},
	}
	for name, interfere := range cases {
		t.Run(name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			old := p + ".old"
			pf := &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
			var origAfter, replAfter string
			pf.hook = func() {
				interfere(t, p)
				if name == "ledger replaced" {
					origAfter = readAll(t, old) // the writer's descriptor still points here (partial append included)
				} else {
					origAfter = readAll(t, p)
				}
				replAfter = readAll(t, p)
			}
			d.f = pf
			if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
				t.Fatal("expected failure")
			}
			if d.broken == nil || CurrentDurableStatusFor(d).Healthy {
				t.Fatal("interference during rollback must fence the writer")
			}
			if r := d.reasonText(); strings.Contains(r, "rollback refused") {
				t.Fatalf("the FIRST cause (the interference itself) must be preserved, got the later wrapper: %s", r)
			}
			// neither the original nor the replacement may have changed since the interference
			if name == "ledger replaced" {
				if readAll(t, old) != origAfter || readAll(t, p) != replAfter {
					t.Fatal("rollback modified the original or the replacement ledger")
				}
				if !strings.Contains(origAfter, `"seq":1`) || len(origAfter) <= int(d.off) {
					t.Fatal("the original ledger must still hold its committed record and the partial append")
				}
			} else if readAll(t, p) != origAfter {
				t.Fatal("rollback truncated or rewrote an externally modified ledger")
			}
			if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
				t.Fatalf("got %v", err)
			}
			if name == "ledger replaced" {
				if readAll(t, old) != origAfter || readAll(t, p) != replAfter {
					t.Fatal("a broken writer wrote to a ledger")
				}
			}
		})
	}
}

// ---- lifecycle and compatibility -------------------------------------------------------------

func TestH1A_CloseReleasesEverythingAndIsSafeTwice(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	_ = d.Close() // must not panic
	if err := d.Append("auth_login", "x", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("append after Close must be refused: %v", err)
	}
	d2, err := testOpen(p)
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	defer func() { _ = d2.Close() }()
	if d2.seq != 1 {
		t.Fatalf("v1 ledger must continue: seq %d", d2.seq)
	}
}

func TestH1A_HealthyWriterAppendsManyRecordsWithoutFalseFencing(t *testing.T) {
	d, _, p := h1aSink(t)
	for i := 0; i < 200; i++ {
		if err := d.Append("auth_login", "u", "", "", "", "success"); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	verifyContinuous(t, p, 201)
	if d.broken != nil || !d.retained() {
		t.Fatal("a healthy, untouched writer must never be fenced")
	}
}

// ---- H1A-R1 ------------------------------------------------------------------------------------

// F02: an impossible write count is untrustworthy: fence, never roll back with it, keep the bytes.
func TestH1AR1_ImpossibleWriteCountFencesWithoutRollback(t *testing.T) {
	for name, tc := range map[string]struct {
		k func(int) int
		n func(int) int
	}{
		"negative":       {func(int) int { return 0 }, func(int) int { return -1 }},
		"larger":         {func(int) int { return 0 }, func(l int) int { return l + 1 }},
		"larger partial": {func(l int) int { return l / 2 }, func(l int) int { return l + 7 }},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			committed := d.off
			pf := &partialFile{File: d.f.(*os.File), arm: true, k: tc.k}
			pf.badN = tc.n // computed from the real record length
			d.f = pf
			err := d.Append("auth_login", "two", "", "", "", "success")
			if !errors.Is(err, ErrAuditBroken) {
				t.Fatalf("an impossible byte count must fence the writer, got %v", err)
			}
			for _, op := range pf.ops {
				if op == "truncate" {
					t.Fatal("rollback was attempted with an untrustworthy byte count")
				}
			}
			if d.seq != 1 || d.off != committed {
				t.Fatal("state advanced after an invalid write")
			}
			if name != "larger partial" && fileSize(t, p) != committed {
				t.Fatal("no bytes should have been written")
			}
			before := readAll(t, p)
			if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) || readAll(t, p) != before {
				t.Fatal("a fenced writer must stay terminal and write nothing")
			}
			if CurrentDurableStatusFor(d).Healthy || d.lock == nil {
				t.Fatal("must be unhealthy with descriptors retained")
			}
		})
	}
}

// F03: every terminal failure follows one contract: Broken, unhealthy, Owned (physical) until Close,
// first cause preserved, all later appends rejected without writing.
func TestH1AR1_EveryRollbackFailureIsTheSameTerminalFence(t *testing.T) {
	cases := map[string]func(pf *partialFile, p string, t *testing.T){
		"truncate fails": func(pf *partialFile, p string, t *testing.T) {},
		"seek fails":     func(pf *partialFile, p string, t *testing.T) { pf.seekFail = true },
		"sync fails":     func(pf *partialFile, p string, t *testing.T) { pf.syncAfter = true },
		"verification fails after truncate": func(pf *partialFile, p string, t *testing.T) {
			pf.syncHook = func() { // interference between the rollback truncate and its final verification
				if pf.truncated {
					appendRaw(t, p, "X")
				}
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			var f auditFile
			if name == "truncate fails" {
				f = &truncFailFile{File: d.f.(*os.File), failWrite: syscall.EIO, failTrunc: true}
			} else {
				pf := &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
				setup(pf, p, t)
				f = pf
			}
			d.f = f
			if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
				t.Fatal("expected failure")
			}
			st := CurrentDurableStatusFor(d)
			if st.BrokenReason == "" || st.Healthy || !st.Owned || d.lock == nil || d.guard == nil {
				t.Fatalf("contract violated: %+v", st)
			}
			first := st.BrokenReason
			before := readAll(t, p)
			for i := 0; i < 2; i++ {
				if err := d.Append("auth_login", "later", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
					t.Fatalf("append %d: %v", i, err)
				}
			}
			if readAll(t, p) != before {
				t.Fatal("a broken writer wrote")
			}
			if CurrentDurableStatusFor(d).BrokenReason != first {
				t.Fatal("first cause not preserved")
			}
		})
	}
}

// F05: a successful rollback performs exactly verify, truncate, seek, sync, verify, position check.
func TestH1AR1_RollbackOrderIsVerifyTruncateSeekSyncVerifyPosition(t *testing.T) {
	d, _, p := h1aSink(t)
	pf := &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
	d.f = pf
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("got %v", err)
	}
	want := []string{"stat", "write", "stat", "truncate", "seek", "sync", "stat", "seek"}
	if strings.Join(pf.ops, ",") != strings.Join(want, ",") {
		t.Fatalf("operation order\n got %v\nwant %v", pf.ops, want)
	}
	if d.broken != nil {
		t.Fatalf("clean rollback must not break: %v", d.broken)
	}
	verifyContinuous(t, p, 1)
}

// ---- F01: startup protection ---------------------------------------------------------------------

// startupFixture builds a ledger with two records plus a torn tail, closed, ready to reopen.
func startupFixture(t *testing.T) (dir, p string) {
	t.Helper()
	dir = ownedDir(t)
	p = filepath.Join(dir, "audit.jsonl")
	d, err := testOpen(p)
	must(t, err)
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	must(t, d.Append("auth_login", "two", "", "", "", "success"))
	must(t, d.Close())
	appendRaw(t, p, `{"seq":3,"time":"torn`)
	return dir, p
}

// openHooked opens with an instance-local hook (no package-global state).
func openHooked(p string, hook func(stage string)) (*DurableSink, error) {
	return testOpenWith(p, openOptions{hook: hook})
}

func TestH1AR1_StartupInterferenceNeverTruncatesOrWrites(t *testing.T) {
	cases := map[string]func(t *testing.T, dir, p string){
		"ledger replaced": func(t *testing.T, dir, p string) {
			must(t, os.Rename(p, p+".orig"))
			must(t, os.WriteFile(p, []byte("REPLACEMENT\n"), 0o600))
		},
		"lock replaced": func(t *testing.T, dir, p string) {
			l := filepath.Join(dir, lockFileName)
			must(t, os.Remove(l))
			must(t, os.WriteFile(l, nil, 0o600))
		},
		"directory replaced": func(t *testing.T, dir, p string) {
			must(t, os.Rename(dir, dir+".orig"))
			must(t, os.Mkdir(dir, 0o700))
		},
		"external append":   func(t *testing.T, dir, p string) { appendRaw(t, p, "EXTERNAL\n") },
		"external truncate": func(t *testing.T, dir, p string) { must(t, os.Truncate(p, 10)) },
	}
	for name, interfere := range cases {
		for _, stage := range []string{"scanned"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				dir, p := startupFixture(t)
				origDir := dir
				orig := p
				switch name {
				case "directory replaced":
					orig = filepath.Join(dir+".orig", "audit.jsonl")
				case "ledger replaced":
					orig = p + ".orig"
				}
				var origBefore string
				sizeBefore := readAll(t, p)
				d, err := openHooked(p, func(s string) {
					if s == stage {
						interfere(t, origDir, p)
					}
				})
				if err == nil {
					_ = d.Close()
					t.Fatal("startup must be refused when the files change during startup")
				}
				if !errors.Is(err, ErrAuditInterference) {
					t.Fatalf("want ErrAuditInterference, got %v", err)
				}
				// the torn tail of the ORIGINAL ledger must NOT have been truncated
				origBefore = sizeBefore
				if name == "external truncate" {
					origBefore = sizeBefore[:10]
				}
				if name == "external append" {
					origBefore = sizeBefore + "EXTERNAL\n"
				}
				if got := readAll(t, orig); got != origBefore {
					t.Fatalf("original ledger was modified during a refused startup:\n got %q\nwant %q", got, origBefore)
				}
				if name == "ledger replaced" && readAll(t, p) != "REPLACEMENT\n" {
					t.Fatal("the replacement ledger was modified")
				}
				if name == "directory replaced" {
					if _, err := os.Stat(filepath.Join(dir, "audit.jsonl")); err == nil {
						t.Fatal("startup wrote into the replacement directory")
					}
				}
			})
		}
	}
}

func TestH1AR1_StartupInterferenceAfterTruncationIsRefused(t *testing.T) {
	_, p := startupFixture(t)
	if d, err := openHooked(p, func(s string) {
		if s == "truncated" {
			must(t, os.Rename(p, p+".orig"))
			must(t, os.WriteFile(p, nil, 0o600))
		}
	}); err == nil {
		_ = d.Close()
		t.Fatal("interference after the permitted truncation must be detected")
	} else if !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("got %v", err)
	}
	// the permitted truncation is still the existing behaviour: the torn tail is gone from the original
	if recs, err := ReadVerified(p + ".orig"); err != nil || len(recs) != 2 {
		t.Fatalf("original must hold exactly its two verified records: %d %v", len(recs), err)
	}
	if b := readAll(t, p+".orig"); strings.Contains(b, "torn") {
		t.Fatal("the permitted torn-tail truncation did not happen")
	}
}

func TestH1AR1_StartupWithoutInterferenceStillDropsTheTornTailAndContinues(t *testing.T) {
	_, p := startupFixture(t)
	d, err := testOpen(p)
	must(t, err)
	defer func() { _ = d.Close() }()
	must(t, d.Append("auth_login", "three", "", "", "", "success"))
	if recs := verifyContinuous(t, p, 3); len(recs) != 3 {
		t.Fatalf("%d records", len(recs))
	}
}

func TestH1AR1_CleanTailIsNotTruncated(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := testOpen(p)
	must(t, err)
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	must(t, d.Close())
	stages := []string{}
	d2, err := openHooked(p, func(s string) { stages = append(stages, s) })
	must(t, err)
	must(t, d2.Close())
	if strings.Join(stages, ",") != "opened,scanned,marker_checked,lifecycle_active" {
		t.Fatalf("a clean ledger needs no startup mutation, stages=%v", stages)
	}
}

// H1-F06: interference between opening and scanning refuses startup BEFORE the scan happens.
func TestH1BF06_PreScanVerificationRefusesBeforeTheScan(t *testing.T) {
	dir, p := startupFixture(t)
	var stages []string
	d, err := openHooked(p, func(s string) {
		stages = append(stages, s)
		if s == "opened" { // after open, before the pre-scan verification
			must(t, os.Rename(p, p+".orig"))
			must(t, os.WriteFile(p, []byte("REPLACEMENT\n"), 0o600))
		}
	})
	if err == nil {
		_ = d.Close()
		t.Fatal("startup must be refused")
	}
	if !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("got %v", err)
	}
	if strings.Join(stages, ",") != "opened" {
		t.Fatalf("the chain scan must not run after pre-scan interference; stages=%v", stages)
	}
	if !strings.Contains(readAll(t, p+".orig"), "torn") || readAll(t, p) != "REPLACEMENT\n" {
		t.Fatal("files must be untouched")
	}
	_ = dir
}

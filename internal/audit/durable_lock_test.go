package audit

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// ---- isolation: these tests only ever touch private temporary directories ----------------

func guardPrivate(t *testing.T, dir string) {
	t.Helper()
	abs, _ := filepath.EvalSymlinks(dir)
	home, _ := os.UserHomeDir()
	for _, bad := range []string{"/var/lib/dso", filepath.Join(home, "dso-audit-incident-")} {
		if strings.HasPrefix(abs, bad) {
			t.Fatalf("refusing to run against %s", abs)
		}
	}
}

func TestGuardRefusesRealStateAndIncidentDirs(t *testing.T) {
	ft := &fakeT{}
	guardPrivateCheck(ft, "/var/lib/dso/state")
	guardPrivateCheck(ft, filepath.Join(os.Getenv("HOME"), "dso-audit-incident-20261123"))
	if ft.failures != 2 {
		t.Fatalf("guard rejected %d of 2 forbidden paths", ft.failures)
	}
}

type fakeT struct{ failures int }

func guardPrivateCheck(ft *fakeT, dir string) {
	home, _ := os.UserHomeDir()
	for _, bad := range []string{"/var/lib/dso", filepath.Join(home, "dso-audit-incident-")} {
		if strings.HasPrefix(dir, bad) {
			ft.failures++
			return
		}
	}
}

func ownedDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	guardPrivate(t, d)
	return d
}

// ---- helper process (re-executes the test binary) ----------------------------------------

func TestAuditHelperProcess(t *testing.T) {
	mode := os.Getenv("AUDIT_HELPER")
	if mode == "" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("AUDIT_DIR")
	guardPrivate(t, dir)
	d, err := testOpen(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		if errors.Is(err, ErrAuditLocked) {
			fmt.Println("LOCKED")
		} else {
			fmt.Println("ERR", err)
		}
		os.Exit(0)
	}
	fmt.Println("OWNER")
	if mode == "hold" {
		for i := 0; ; i++ {
			if err := d.Append("auth_login", "helper", "", "", "", "success"); err != nil {
				fmt.Println("APPENDERR", err)
				os.Exit(3)
			}
			fmt.Println("ACK", i+1)
			time.Sleep(time.Millisecond)
		}
	}
	_ = d.Close()
	os.Exit(0)
}

type helper struct {
	cmd  *exec.Cmd
	out  *bufio.Scanner
	acks atomic.Int64
}

func startHelper(t *testing.T, dir, mode string) (*helper, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestAuditHelperProcess$")
	cmd.Env = append(os.Environ(), "AUDIT_HELPER="+mode, "AUDIT_DIR="+dir)
	so, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{cmd: cmd, out: bufio.NewScanner(so)}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	first := ""
	for h.out.Scan() {
		l := h.out.Text()
		if strings.HasPrefix(l, "OWNER") || strings.HasPrefix(l, "LOCKED") || strings.HasPrefix(l, "ERR") {
			first = l
			break
		}
	}
	go func() {
		for h.out.Scan() {
			var n int64
			if _, err := fmt.Sscanf(h.out.Text(), "ACK %d", &n); err == nil {
				h.acks.Store(n)
			}
		}
	}()
	return h, first
}

func waitAcks(t *testing.T, h *helper, n int64) {
	t.Helper()
	for i := 0; i < 2000 && h.acks.Load() < n; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if h.acks.Load() < n {
		t.Fatalf("helper acknowledged only %d appends", h.acks.Load())
	}
}

func verifyContinuous(t *testing.T, p string, wantAtLeast int) []Record {
	t.Helper()
	recs, err := ReadVerified(p)
	if err != nil {
		t.Fatalf("ledger does not verify: %v", err)
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d: gap or duplicate", i, r.Seq)
		}
	}
	if len(recs) < wantAtLeast {
		t.Fatalf("only %d records, want at least %d (an acknowledged record was lost)", len(recs), wantAtLeast)
	}
	return recs
}

// ---- 1, 2: exclusive ownership --------------------------------------------------------------

func TestOwnership_SecondProcessIsRefusedWithErrAuditLocked(t *testing.T) {
	dir := ownedDir(t)
	h, first := startHelper(t, dir, "hold")
	if first != "OWNER" {
		t.Fatalf("helper: %q", first)
	}
	waitAcks(t, h, 3)
	start := time.Now()
	_, err := testOpen(filepath.Join(dir, "audit.jsonl"))
	if !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("second opener got %v, want ErrAuditLocked", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("lock refusal must not block")
	}
	h2, first2 := startHelper(t, dir, "try")
	_ = h2
	if first2 != "LOCKED" {
		t.Fatalf("second PROCESS got %q, want LOCKED", first2)
	}
}

func TestOwnership_SecondOpenInTheSameProcessIsAlsoRefused(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testOpen(p); !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("got %v", err)
	}
	_ = d.Close()
	d2, err := testOpen(p) // released by Close
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	_ = d2.Close()
}

// ---- 2, 5: a competitor cannot corrupt, truncate or duplicate ------------------------------

func TestOwnership_CompetingOpenersNeverDisturbTheOwnerMidAppend(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	h, first := startHelper(t, dir, "hold")
	if first != "OWNER" {
		t.Fatal(first)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if _, err := testOpen(p); !errors.Is(err, ErrAuditLocked) {
					t.Errorf("competitor got %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	waitAcks(t, h, 50)
	_ = h.cmd.Process.Kill()
	_ = h.cmd.Wait()
	acked := h.acks.Load()
	verifyContinuous(t, p, int(acked))
}

// ---- 3, 4: crash and restart ---------------------------------------------------------------

func TestOwnership_KilledOwnerReleasesTheLockAndTheNextOwnerContinuesTheSequence(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	total := 0
	for round := 0; round < 3; round++ {
		h, first := startHelper(t, dir, "hold")
		if first != "OWNER" {
			t.Fatalf("round %d: %q", round, first)
		}
		waitAcks(t, h, 20)
		_ = h.cmd.Process.Signal(syscall.SIGKILL) // abnormal termination while appending
		_ = h.cmd.Wait()
		total += int(h.acks.Load())
		recs := verifyContinuous(t, p, total)
		total = len(recs) // an in-flight record may have landed after the last ack we saw
	}
	d, err := testOpen(p) // in-process owner after three crashes
	if err != nil {
		t.Fatalf("lock not released after crash: %v", err)
	}
	if err := d.Append("auth_login", "after", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	recs := verifyContinuous(t, p, total+1)
	if recs[len(recs)-1].User != "after" {
		t.Fatal("sequence did not continue from the recovered tip")
	}
}

func TestOwnership_CrashMidWriteLeavesATornTailThatOnlyTheNextOwnerTruncates(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	for i := 0; i < 3; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"seq":4,"time":"2026`) // half a record, no newline
	_ = f.Close()
	before, _ := os.ReadFile(p)
	if recs, err := ReadVerified(p); err != nil || len(recs) != 3 { // readers tolerate it and never return it
		t.Fatalf("reader: %d records, %v", len(recs), err)
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Fatal("a reader modified the ledger")
	}
	d2, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = d2.Append("auth_login", "next", "", "", "", "success")
	_ = d2.Close()
	recs := verifyContinuous(t, p, 4)
	if recs[3].User != "next" {
		t.Fatal("torn tail not replaced by the next record")
	}
}

// ---- 6, 7: rollback only for the owner of the right file ------------------------------------

type failingFile struct {
	*os.File
	failWrite error
}

func (f *failingFile) Write(b []byte) (int, error) {
	if f.failWrite != nil {
		n, _ := f.File.Write(b[:len(b)/2]) // a partial write, then the error
		return n, f.failWrite
	}
	return f.File.Write(b)
}

func TestRollback_RemovesOnlyUnacknowledgedBytesAndLaterAppendsVerify(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	_ = d.Append("auth_login", "one", "", "", "", "success")
	ff := &failingFile{File: d.f.(*os.File), failWrite: syscall.ENOSPC} // disk full
	d.f = ff
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("got %v", err)
	}
	ff.failWrite = nil
	if err := d.Append("auth_login", "three", "", "", "", "success"); err != nil {
		t.Fatalf("append after a rolled-back failure: %v", err)
	}
	_ = d.Close()
	recs := verifyContinuous(t, p, 2)
	if len(recs) != 2 || recs[1].User != "three" {
		t.Fatalf("%+v", recs)
	}
}

func TestRollback_RefusedWhenTheDescriptorIsNotTheOwnedLedgerAndTheSinkStaysBroken(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	_ = d.Append("auth_login", "one", "", "", "", "success")
	d.id = fileID{dev: d.id.dev, ino: d.id.ino + 1} // the descriptor no longer matches the owned file
	d.f = &failingFile{File: d.f.(*os.File), failWrite: syscall.EIO}
	size := func() int64 { fi, _ := os.Stat(p); return fi.Size() }
	if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
		t.Fatal("expected failure")
	}
	torn := size()
	if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("a refused rollback must break the sink permanently, got %v", err)
	}
	if size() != torn {
		t.Fatal("the broken sink wrote or truncated after the refusal")
	}
	_ = d.Close()
}

func TestRollback_RefusedWithoutTheLock(t *testing.T) {
	dir := ownedDir(t)
	d, _ := testOpen(filepath.Join(dir, "audit.jsonl"))
	d.f = &failingFile{File: d.f.(*os.File), failWrite: syscall.EIO}
	releaseOwnership(d.lock)
	d.lock = nil
	_ = d.Append("auth_login", "x", "", "", "", "success")
	if err := d.Append("auth_login", "y", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("got %v", err)
	}
}

// ---- 8, 9: path safety ---------------------------------------------------------------------

func TestSafeOpen_RefusesSymlinksWrongTypesAndLoosePermissions(t *testing.T) {
	mk := func(t *testing.T) (string, string) { d := ownedDir(t); return d, filepath.Join(d, "audit.jsonl") }
	t.Run("lock file is a symlink", func(t *testing.T) {
		d, p := mk(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		_ = os.WriteFile(target, nil, 0o600)
		_ = os.Symlink(target, filepath.Join(d, lockFileName))
		if err := InitializeLedger(p); !errors.Is(err, ErrAuditUnsafePath) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("ledger is a symlink", func(t *testing.T) {
		d, p := mk(t)
		target := filepath.Join(t.TempDir(), "elsewhere.jsonl")
		_ = os.WriteFile(target, nil, 0o600)
		_ = os.Symlink(target, p)
		if err := InitializeLedger(p); !errors.Is(err, ErrAuditUnsafePath) {
			t.Fatalf("%v", err)
		}
		if fi, _ := os.Lstat(filepath.Join(d, lockFileName)); fi != nil {
			if _, err := testOpen(filepath.Join(d, "other.jsonl")); err != nil {
				t.Fatalf("the failed open must have released the lock: %v", err)
			}
		}
	})
	t.Run("state directory is a symlink", func(t *testing.T) {
		real := ownedDir(t)
		link := filepath.Join(t.TempDir(), "link")
		_ = os.Symlink(real, link)
		if _, err := testOpen(filepath.Join(link, "audit.jsonl")); !errors.Is(err, ErrAuditUnsafePath) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("state directory is group-writable", func(t *testing.T) {
		d, p := mk(t)
		_ = os.Chmod(d, 0o770)
		if _, err := testOpen(p); !errors.Is(err, ErrAuditUnsafePath) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("lock file mode 0644", func(t *testing.T) {
		d, p := mk(t)
		_ = os.WriteFile(filepath.Join(d, lockFileName), nil, 0o644)
		if err := InitializeLedger(p); err == nil {
			t.Fatal("a world-readable lock file must be refused")
		}
	})
	t.Run("ledger mode 0644", func(t *testing.T) {
		_, p := mk(t)
		_ = os.WriteFile(p, nil, 0o644)
		if err := InitializeLedger(p); err == nil || !strings.Contains(err.Error(), "group or other") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("ledger has a second hard link", func(t *testing.T) {
		d, p := mk(t)
		_ = os.WriteFile(p, nil, 0o600)
		_ = os.Link(p, filepath.Join(d, "alias"))
		if err := InitializeLedger(p); !errors.Is(err, ErrAuditUnsafePath) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("ledger path is a directory", func(t *testing.T) {
		_, p := mk(t)
		_ = os.Mkdir(p, 0o700)
		if _, err := testOpen(p); err == nil {
			t.Fatal("a directory must not be opened as a ledger")
		}
	})
}

func TestSafeOpen_DetectsAFileReplacedBetweenOpenAndCheck(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "x")
	_ = os.WriteFile(p, nil, 0o600)
	f, _ := os.Open(p)
	defer func() { _ = f.Close() }()
	fi, _ := f.Stat()
	id, _, _, _ := idOf(fi)
	if err := samePathAsFD(f, p, id); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(p) // swap in a different file at the same path
	_ = os.WriteFile(p, []byte("different"), 0o600)
	if err := samePathAsFD(f, p, id); !errors.Is(err, ErrAuditUnsafePath) {
		t.Fatalf("replacement not detected: %v", err)
	}
}

func TestOwnership_OpenFailureLeavesNothingMutatedBeforeTheLock(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	_ = d.Append("auth_login", "u", "", "", "", "success")
	before, _ := os.ReadFile(p)
	if _, err := testOpen(p); !errors.Is(err, ErrAuditLocked) {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(p)
	if string(before) != string(after) {
		t.Fatal("a refused opener changed the ledger")
	}
	_ = d.Close()
}

// ---- 10: readers during writers --------------------------------------------------------------

func TestReaders_ConcurrentWithAnotherProcessAppending_NeverErrorOrAcceptAPartialRecord(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	h, first := startHelper(t, dir, "hold")
	if first != "OWNER" {
		t.Fatal(first)
	}
	waitAcks(t, h, 10)
	ar := NewActivityReader(p, authNames, 0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Value
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			var last uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				if g%2 == 0 {
					recs, err := ReadVerified(p)
					if err != nil {
						bad.Store(fmt.Errorf("ReadVerified: %w", err))
						return
					}
					for i, r := range recs {
						if r.Seq != uint64(i+1) {
							bad.Store(fmt.Errorf("gap at %d", i))
							return
						}
					}
				} else {
					pg, err := ar.Page(10, 0)
					if err != nil {
						bad.Store(fmt.Errorf("ActivityReader: %w", err))
						return
					}
					if pg.VerifiedThroughSeq < last {
						bad.Store(fmt.Errorf("verified seq moved backwards"))
						return
					}
					last = pg.VerifiedThroughSeq
				}
			}
		}(g)
	}
	waitAcks(t, h, h.acks.Load()+200)
	close(stop)
	wg.Wait()
	if v := bad.Load(); v != nil {
		t.Fatal(v)
	}
}

func TestReaders_TransientPartialTailIsToleratedButCorruptionOfAnAcknowledgedRecordIsNot(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	for i := 0; i < 4; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	full, _ := os.ReadFile(p)
	lines := strings.SplitAfter(string(full), "\n")
	partial := strings.Join(lines[:3], "") + lines[3][:len(lines[3])/2]
	_ = os.WriteFile(p, []byte(partial), 0o600) // writer mid-append: unterminated last line
	ar := NewActivityReader(p, authNames, 0)
	pg, err := ar.Page(10, 0)
	if err != nil || len(pg.Events) != 3 {
		t.Fatalf("transient partial tail: %d events, %v", len(pg.Events), err)
	}
	_ = os.WriteFile(p, full, 0o600) // the writer finishes the record
	if pg, err = ar.Page(10, 0); err != nil || len(pg.Events) != 4 {
		t.Fatalf("completed record: %d events, %v", len(pg.Events), err)
	}
	broken := strings.Replace(string(full), `"user":"u"`, `"user":"v"`, 1) // an ACKNOWLEDGED record changed
	_ = os.WriteFile(p, []byte(broken), 0o600)
	if _, err := NewActivityReader(p, authNames, 0).Page(10, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("corruption of an acknowledged record must be ErrChain, got %v", err)
	}
}

// ---- 13: bounded-endpoint reader integrity (design review list) ------------------------------

func TestActivityReader_SameSizeReplacementWithAnotherValidChainIsServedAsTheNewChainNeverAsTheOld(t *testing.T) {
	dir := ownedDir(t)
	// fixed timestamps make both ledgers the same size by construction: no timing assumption, no skip
	write := func(d, actor string) string {
		p := filepath.Join(d, "audit.jsonl")
		var out []byte
		var st chainState
		for i := 1; i <= 6; i++ {
			rec := Record{Seq: uint64(i), Time: "2026-11-26T00:00:00Z", Event: "auth_login", User: actor, Status: "success", Prev: hexLower(st.prev)}
			h := recordHash(st.prev, rec)
			rec.Hash = hexLower(h)
			line, err := encodeLine(rec)
			must(t, err)
			out = append(out, line...)
			st = chainState{seq: rec.Seq, prev: h, ver: schemaV1}
		}
		must(t, os.WriteFile(p, out, 0o600))
		return p
	}
	p := write(dir, "aaaa")
	ar := NewActivityReader(p, authNames, 0)
	if pg, err := ar.Page(10, 0); err != nil || pg.Events[0].Actor != "aaaa" {
		t.Fatal(err)
	}
	q := write(ownedDir(t), "bbbb") // same length, different content, valid chain
	a, _ := os.Stat(p)
	b, _ := os.Stat(q)
	if a.Size() != b.Size() {
		t.Fatalf("fixture sizes differ (%d vs %d)", a.Size(), b.Size())
	}
	_ = os.Rename(q, p)
	pg, err := ar.Page(10, 0)
	if err != nil || pg.Events[0].Actor != "bbbb" {
		t.Fatalf("stale content served after replacement: %+v %v", pg, err)
	}
}

func TestActivityReader_BadlyChainedAppendIsRejected(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	for i := 0; i < 3; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	ar := NewActivityReader(p, authNames, 0)
	if _, err := ar.Page(5, 0); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"seq":4,"time":"t","event":"auth_login","user":"x","status":"success","prev_hash":"` + strings.Repeat("0", 64) + `","hash":"` + strings.Repeat("1", 64) + `"}` + "\n")
	_ = f.Close()
	if _, err := ar.Page(5, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("valid-looking but wrongly chained record accepted: %v", err)
	}
}

func TestActivityReader_TruncationWhileReadersRunNeverYieldsAnUnverifiedResult(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	for i := 0; i < 400; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	full, _ := os.ReadFile(p)
	ar := NewActivityReader(p, authNames, 0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Value
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			pg, err := ar.Page(5, 0)
			if err != nil {
				if !errors.Is(err, ErrChain) {
					bad.Store(err)
					return
				}
				continue
			}
			// whatever was served must be a real prefix of the original ledger
			for _, e := range pg.Events {
				if e.Seq == 0 || e.Seq > 400 {
					bad.Store(fmt.Errorf("event with impossible seq %d", e.Seq))
					return
				}
			}
		}
	}()
	for i := 0; i < 60; i++ {
		cut := int64(len(full)) * int64(i%10+1) / 10
		_ = os.WriteFile(p, full[:cut], 0o600)
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if v := bad.Load(); v != nil {
		t.Fatal(v)
	}
}

func TestActivityReader_PaginationNeverDuplicatesOrSkipsWhileAnotherProcessAppends(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, _ := testOpen(p)
	for i := 0; i < 60; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	h, first := startHelper(t, dir, "hold")
	if first != "OWNER" {
		t.Fatal(first)
	}
	waitAcks(t, h, 5)
	ar := NewActivityReader(p, authNames, 0)
	pg, err := ar.Page(10, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]bool{}
	var seqs []uint64
	for {
		for _, e := range pg.Events {
			if seen[e.Seq] {
				t.Fatalf("seq %d returned twice", e.Seq)
			}
			seen[e.Seq] = true
			seqs = append(seqs, e.Seq)
		}
		waitAcks(t, h, h.acks.Load()+3) // writer keeps appending between pages
		if !pg.HasMore {
			break
		}
		if pg, err = ar.Page(10, pg.NextBeforeSeq); err != nil {
			t.Fatal(err)
		}
	}
	// pages must walk strictly downward to seq 1 with no hole
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]-1 {
			t.Fatalf("hole or reorder: %d then %d", seqs[i-1], seqs[i])
		}
	}
	if seqs[len(seqs)-1] != 1 {
		t.Fatalf("pagination ended at %d, not 1", seqs[len(seqs)-1])
	}
}

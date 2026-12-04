//go:build unix

package audit

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// H2-B: OD-N10 strict fsync fail-stop and the H2A-F01..F05 corrections. Deterministic seams only.

// ---- OD-N10 ---------------------------------------------------------------------------------------

type snapshotState struct {
	seq uint64
	off int64
	ver int
}

func stateOf(d *DurableSink) (s snapshotState, prev [32]byte) {
	return snapshotState{d.seq, d.off, d.ver}, d.prev
}

func TestODN10_SyncFailureFencesTheWriterWhateverTheRollbackAchieves(t *testing.T) {
	type tc struct {
		name     string
		setup    func(t *testing.T, d *DurableSink, p string)
		ev       Event
		outcome  Outcome
		wantRoll ReasonCode // RollbackReasonCode
		shrinks  bool       // the file is rolled back to the committed size
	}
	cases := []tc{
		{"sync fails, durable rollback", func(t *testing.T, d *DurableSink, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true}
		}, evCrit("two"), OutcomeFailed, ReasonNone, true},
		{"sync fails, rollback sync fails", func(t *testing.T, d *DurableSink, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true, syncAfter: true}
		}, evCrit("two"), OutcomeUnknown, ReasonRollbackFailed, true},
		{"sync fails, interference before rollback", func(t *testing.T, d *DurableSink, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true, syncHook: func() { appendRaw(t, p, "X\n") }}
		}, evCrit("two"), OutcomeUnknown, ReasonRollbackFailed, false},
		{"sync fails on an informational event", func(t *testing.T, d *DurableSink, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true}
		}, evInfo("two"), OutcomeFailed, ReasonNone, true},
		{"sync fails on a protective event", func(t *testing.T, d *DurableSink, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true}
		}, evProt("two"), OutcomeFailed, ReasonNone, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			committed := fileSize(t, p)
			before, prevHash := stateOf(d)
			c.setup(t, d, p)
			res, err := d.AppendEvent(c.ev)
			if res.Outcome == OutcomeDurable {
				t.Fatal("an initial fsync failure must never return Durable")
			}
			if res.Outcome != c.outcome {
				t.Fatalf("outcome %v want %v (%+v)", res.Outcome, c.outcome, res)
			}
			if !errors.Is(err, ErrAuditBroken) || !errors.Is(err, syscall.EIO) {
				t.Fatalf("error compatibility: want ErrAuditBroken wrapping the sync error, got %v", err)
			}
			st := d.status()
			if st.State != StateBroken || st.Healthy || st.TerminalReasonCode != ReasonSyncFailed {
				t.Fatalf("the sync failure must be the terminal cause: %+v", st)
			}
			if st.RollbackReasonCode != c.wantRoll {
				t.Fatalf("rollback diagnostic %q want %q", st.RollbackReasonCode, c.wantRoll)
			}
			if after, ph := stateOf(d); after != before || ph != prevHash {
				t.Fatalf("committed seq/hash/offset must not advance: %+v -> %+v", before, after)
			}
			if c.shrinks && fileSize(t, p) != committed {
				t.Fatalf("rollback expected: size %d want %d", fileSize(t, p), committed)
			}
			if !c.shrinks && fileSize(t, p) <= committed {
				t.Fatal("interference during rollback must preserve every byte (no truncation)")
			}
			// permanent: no retry, no reopen, nothing written
			size := fileSize(t, p)
			for i := 0; i < 3; i++ {
				r2, err2 := d.AppendEvent(evCrit("retry"))
				if r2.Outcome != OutcomeNotStarted || r2.Reason != ReasonWriterBroken || !errors.Is(err2, ErrAuditBroken) {
					t.Fatalf("%+v %v", r2, err2)
				}
			}
			if fileSize(t, p) != size {
				t.Fatal("a fenced writer wrote")
			}
			// the first cause is preserved across the later rejections
			if st2 := d.status(); st2.TerminalReasonCode != ReasonSyncFailed || st2.ReasonCode != st.ReasonCode || st2.IncidentID != st.IncidentID {
				t.Fatalf("first cause overwritten: %+v", st2)
			}
		})
	}
}

// ---- H2A-F01: mandatory asynchronous loss accounting ------------------------------------------------

func TestF01_AsyncRejectionPathsRecordMandatoryLossExactlyOnce(t *testing.T) {
	big := strings.Repeat("x", MaxEventFieldBytes+1)
	cases := []struct {
		name      string
		submit    func(e *recEnv) Admission
		want      Admission
		lost      uint64
		unclass   uint64
		reason    ReasonCode
		degraded  bool
		prestart  bool
		closeFirs bool
	}{
		{"oversize protective", func(e *recEnv) Admission {
			return e.rec.Enqueue(Event{Kind: "auth_logout", User: big, Status: "success"})
		}, AdmissionRejectedOversize, 1, 0, ReasonPayloadTooLarge, true, false, false},
		{"oversize outcome", func(e *recEnv) Admission { return e.rec.Enqueue(Event{Kind: "rotate", User: big, Status: "success"}) }, AdmissionRejectedOversize, 1, 0, ReasonPayloadTooLarge, true, false, false},
		{"oversize important", func(e *recEnv) Admission {
			return e.rec.Enqueue(Event{Kind: "auth_login", User: big, Status: "failure"})
		}, AdmissionRejectedOversize, 1, 0, ReasonPayloadTooLarge, true, false, false},
		{"unregistered", func(e *recEnv) Admission { return e.rec.Enqueue(Event{Kind: "mystery", User: "u", Status: "s"}) }, AdmissionRejectedUnclassified, 1, 1, ReasonUnclassified, true, false, false},
		{"critical via async interface", func(e *recEnv) Admission { return e.rec.Enqueue(evCrit("c")) }, AdmissionRejectedWrongClass, 1, 0, ReasonWrongClass, true, false, false},
		{"closing", func(e *recEnv) Admission { return e.rec.Enqueue(evProt("p")) }, AdmissionRejectedClosing, 1, 0, ReasonClosing, true, false, true},
		{"not running", func(e *recEnv) Admission { return e.rec.Enqueue(evProt("p")) }, AdmissionRejectedNotRunning, 1, 0, ReasonNotRunning, true, true, false},
		{"informational oversize is counter-only", func(e *recEnv) Admission {
			return e.rec.Enqueue(Event{Kind: "test_notification_sent", User: big, Status: "success"})
		}, AdmissionRejectedOversize, 0, 0, ReasonNone, false, false, false},
		{"informational closing is counter-only", func(e *recEnv) Admission { return e.rec.Enqueue(evInfo("i")) }, AdmissionRejectedClosing, 0, 0, ReasonNone, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newRecEnv(t, RecorderOptions{}, !c.prestart)
			if c.closeFirs {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				must(t, e.rec.Close(ctx))
			}
			if got := c.submit(e); got != c.want {
				t.Fatalf("admission %v want %v", got, c.want)
			}
			st := e.sink.status()
			if st.LostEvents != c.lost || st.UnclassifiedEvents != c.unclass || (st.State == StateDegraded) != c.degraded {
				t.Fatalf("%+v", st)
			}
			if c.degraded && st.ReasonCode != c.reason {
				t.Fatalf("reason %q want %q", st.ReasonCode, c.reason)
			}
			if !c.degraded && st.DroppedEvents != 1 {
				t.Fatalf("a best-effort loss is counted once: %+v", st)
			}
			if c.degraded && st.DroppedEvents != 1 {
				t.Fatalf("exactly one drop per rejection (no double counting): %+v", st)
			}
		})
	}
}

func TestF01_PreActionCriticalRejectionIsNotAnIncident(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, false) // not running: a Critical request is refused, authorization never occurred
	r := e.rec.RecordCritical(context.Background(), evCrit("c"))
	if r.Outcome != OutcomeNotStarted || r.Reason != ReasonNotRunning || r.Authorizes() {
		t.Fatalf("%+v", r)
	}
	big := evCrit(strings.Repeat("x", MaxEventFieldBytes+1))
	if r := e.rec.RecordCritical(context.Background(), big); r.Reason != ReasonPayloadTooLarge || r.Authorizes() {
		t.Fatalf("%+v", r)
	}
	if st := e.sink.status(); st.State != StateHealthy || st.LostEvents != 0 || st.RejectedEvents != 2 {
		t.Fatalf("a refused authorization is counted as a rejection and is not a mandatory loss: %+v", st)
	}
}

func TestF01_DirectAppendNotStartedForPostActionEventsIsALoss(t *testing.T) {
	// Critical NotStarted = authorization that never occurred (rejected, healthy); every other mandatory class
	// describes an action that already happened (lost, Degraded). Informational is counter-only.
	for _, c := range []struct {
		ev      Event
		lost    uint64
		rej     uint64
		state   AuditState
		dropped uint64
	}{
		{evCrit("c"), 0, 1, StateHealthy, 0},
		{evProt("p"), 1, 0, StateDegraded, 0},
		{evOut("o"), 1, 0, StateDegraded, 0},
		{evImp("i"), 1, 0, StateDegraded, 0},
		{evInfo("n"), 0, 0, StateHealthy, 1},
	} {
		d, _, _ := h1aSink(t)
		must(t, d.Close())
		res, err := d.AppendEvent(c.ev)
		if err == nil || res.Outcome != OutcomeNotStarted {
			t.Fatalf("%+v %v", res, err)
		}
		st := d.status()
		if st.LostEvents != c.lost || st.RejectedEvents != c.rej || st.State != c.state || st.DroppedEvents != c.dropped {
			t.Fatalf("%v: %+v", c.ev, st)
		}
	}
	// a Broken writer: post-action events are counted as lost too
	d, _, p := h1aSink(t)
	appendRaw(t, p, "X\n")
	_, _ = d.AppendEvent(evCrit("trip"))
	if res, _ := d.AppendEvent(evProt("p")); res.Outcome != OutcomeNotStarted {
		t.Fatalf("%+v", res)
	}
	if st := d.status(); st.LostEvents != 1 || st.State != StateBroken {
		t.Fatalf("%+v", st)
	}
}

func TestF01_NoDoubleCountingAcrossRecorderAndSinkLayers(t *testing.T) {
	// async protective event whose append fails: exactly one loss
	e := newRecEnv(t, RecorderOptions{}, false)
	e.sink.f = &partialFile{File: e.g.File, arm: true, k: func(n int) int { return n / 2 }}
	e.rec.Start()
	if e.rec.Enqueue(evProt("p")) != AdmissionAdmitted {
		t.Fatal("admission")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if st := e.sink.status(); st.LostEvents != 1 || st.UnknownEvents != 0 || st.DroppedEvents != 0 {
		t.Fatalf("%+v", st)
	}
	// critical in-flight timeout followed by a late FAILURE: one Unknown, no Lost
	e2 := newRecEnv(t, RecorderOptions{}, true)
	ff := &gatedFail{gatedSync: e2.g}
	e2.sink.f = ff
	e2.g.blocking.Store(true)
	cctx, ccancel := context.WithCancel(context.Background())
	res := make(chan Result, 1)
	go func() { res <- e2.rec.RecordCritical(cctx, evCrit("x")) }()
	<-e2.g.entered
	ccancel()
	if r := <-res; r.Outcome != OutcomeUnknown {
		t.Fatalf("%+v", r)
	}
	e2.g.free()
	waitFor(t, "late failure", func() bool { return e2.rec.Status().LateFailure == 1 })
	if st := e2.sink.status(); st.UnknownEvents != 1 || st.LostEvents != 0 {
		t.Fatalf("a late completion must not be counted twice: %+v", st)
	}
}

// gatedFail blocks like gatedSync and then fails every Sync.
type gatedFail struct{ *gatedSync }

func (g *gatedFail) Sync() error {
	if g.blocking.Load() {
		g.entered <- struct{}{}
		<-g.release
	}
	return syscall.EIO
}

// ---- H2A-F02: retained memory -----------------------------------------------------------------------

func strPtr(s string) uintptr { return uintptr(unsafe.Pointer(unsafe.StringData(s))) }

func TestF02_AdmittedPayloadsAreOwnedCopiesNotSubstrings(t *testing.T) {
	big := strings.Repeat("y", 8<<20)
	base := strPtr(big)
	inBig := func(s string) bool { p := strPtr(s); return p >= base && p < base+uintptr(len(big)) }
	e := newRecEnv(t, RecorderOptions{}, false)
	gate := make(chan struct{})
	e.rec.hookGate = func() { <-gate } // the worker waits here, so admitted requests stay queued
	e.rec.Start()
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	ev := Event{Kind: "auth_logout", Status: "success", User: big[:100], Provider: big[200:300], Secret: big[400:500], Container: big[600:700]}
	if a := e.rec.Enqueue(ev); a != AdmissionAdmitted {
		t.Fatal(a)
	}
	e.rec.mu.Lock()
	var q *request
	if len(e.rec.prot) > 0 {
		q = e.rec.prot[0]
	}
	e.rec.mu.Unlock()
	if q != nil {
		for _, s := range []string{q.ev.User, q.ev.Provider, q.ev.Secret, q.ev.Container} {
			if inBig(s) {
				t.Fatal("a queued field aliases the caller's huge backing allocation")
			}
		}
	}
	// Critical path as well (unit-level: cloneEvent is the single choke point)
	c := cloneEvent(Event{Kind: big[:5], User: big[10:20], Status: big[30:40], OperationID: big[50:60], IncidentID: big[70:80], Reason: ReasonCode(big[90:95])})
	for _, s := range []string{c.Kind, c.User, c.Status, c.OperationID, c.IncidentID, string(c.Reason)} {
		if inBig(s) {
			t.Fatal("cloneEvent aliases its input")
		}
	}
	// terminal error text is bounded and owned too
	if got := boundText(big); len(got) != maxTerminalText || inBig(got) {
		t.Fatalf("len=%d", len(got))
	}
}

func TestF02_QueueSlotsAreClearedOnPopCancelAndDrain(t *testing.T) {
	mk := func() *Recorder {
		d, _, _ := h1aSink(t)
		r, err := NewRecorder(d, RecorderOptions{CriticalCap: 4, ProtectiveCap: 4, BackgroundCap: 4})
		must(t, err)
		return r
	}
	slotsNil := func(q []*request) bool {
		for _, s := range q[len(q):cap(q)] {
			if s != nil {
				return false
			}
		}
		return true
	}
	// pop
	r := mk()
	r.mu.Lock()
	r.prot = append(r.prot, &request{ev: evProt("a")}, &request{ev: evProt("b")}, &request{ev: evProt("c")})
	r.nextLocked() // crit empty: takes from prot (round-robin skips empty queues)
	ok := slotsNil(r.prot) && len(r.prot) == 2
	r.mu.Unlock()
	if !ok {
		t.Fatal("pop left a stale pointer in the backing array")
	}
	// drain / shutdown cancellation
	r.mu.Lock()
	r.crit = append(r.crit, &request{ev: evCrit("x"), sync: true, res: make(chan Result, 1)})
	r.bg = append(r.bg, &request{ev: evImp("y")})
	r.mu.Unlock()
	r.cancelQueued()
	r.mu.Lock()
	ok = slotsNil(r.crit) && slotsNil(r.prot) && slotsNil(r.bg) && len(r.crit)+len(r.prot)+len(r.bg) == 0
	r.mu.Unlock()
	if !ok {
		t.Fatal("cancelQueued left stale pointers")
	}
	// caller cancellation before start (RecordCritical removal path)
	e := newRecEnv(t, RecorderOptions{CriticalCap: 4}, false)
	gate := make(chan struct{})
	e.rec.hookGate = func() { <-gate }
	e.rec.Start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	go func() { done <- e.rec.RecordCritical(ctx, evCrit("c")) }()
	waitFor(t, "queued", func() bool { return e.rec.Status().CriticalDepth == 1 })
	cancel()
	res := <-done
	if res.Outcome != OutcomeNotStarted {
		t.Fatalf("%+v", res)
	}
	e.rec.mu.Lock()
	ok = slotsNil(e.rec.crit) && len(e.rec.crit) == 0
	e.rec.mu.Unlock()
	close(gate)
	if !ok {
		t.Fatal("RecordCritical cancellation left a stale pointer")
	}
}

func TestF02_DiagnosticsAndTerminalTextAreBounded(t *testing.T) {
	d, _, p := h1aSink(t)
	d.f = &partialFile{File: d.f.(*os.File), failSync: true}
	_, _ = d.AppendEvent(evCrit("x"))
	if n := len(d.status().BrokenReason); n == 0 || n > maxTerminalText {
		t.Fatalf("terminal text length %d", n)
	}
	_ = p
}

func BenchmarkEnqueueAdmission(b *testing.B) {
	dir := b.TempDir()
	_ = os.Chmod(dir, 0o700)
	d, err := testOpen(dir + "/audit.jsonl")
	if err != nil {
		b.Skip(err)
	}
	defer func() { _ = d.Close() }()
	r, err := NewRecorder(d, RecorderOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	big := strings.Repeat("z", 1<<20)
	ev := Event{Kind: "test_notification_sent", Status: "success", User: big[:64]}
	for i := 0; i < b.N; i++ {
		_ = r.Enqueue(ev) // not running: exercises the bounded rejection path without a worker
	}
}

// ---- H2A-F03: lifecycle ---------------------------------------------------------------------------

func TestF03_LifecycleCreatedRunningClosingClosed(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, false)
	if s := e.rec.Status().Lifecycle; s != "created" {
		t.Fatalf("%q", s)
	}
	if r := e.rec.RecordCritical(context.Background(), evCrit("x")); r.Reason != ReasonNotRunning {
		t.Fatalf("nothing is admitted before Start: %+v", r)
	}
	e.rec.Start()
	e.rec.Start() // idempotent
	e.rec.Start()
	if s := e.rec.Status().Lifecycle; s != "running" {
		t.Fatalf("%q", s)
	}
	if r := e.rec.RecordCritical(context.Background(), evCrit("ok")); !r.Authorizes() {
		t.Fatalf("%+v", r)
	}
	if n := e.rec.workers.Load(); n != 1 {
		t.Fatalf("Start must be idempotent: %d workers", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	must(t, e.rec.Close(ctx)) // idempotent, no duplicate done-channel close
	if s := e.rec.Status().Lifecycle; s != "closed" {
		t.Fatalf("%q", s)
	}
}

func TestF03_StartAfterCloseCannotResurrectAWorker(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	e.rec.Start()
	if e.rec.workers.Load() != 0 || e.rec.Status().Lifecycle != "closed" {
		t.Fatalf("workers=%d life=%s", e.rec.workers.Load(), e.rec.Status().Lifecycle)
	}
	if r := e.rec.RecordCritical(context.Background(), evCrit("x")); r.Outcome != OutcomeNotStarted || r.Reason != ReasonClosing {
		t.Fatalf("%+v", r)
	}
}

func TestF03_ConcurrentStartAndCloseIsSafe(t *testing.T) {
	for i := 0; i < 300; i++ {
		d, _, _ := h1aSink(t)
		r, err := NewRecorder(d, RecorderOptions{})
		must(t, err)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); r.Start() }()
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.Close(ctx); err != nil {
				t.Errorf("close: %v", err)
			}
		}()
		wg.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		must(t, r.Close(ctx))
		cancel()
		if r.workers.Load() > 1 || r.Status().Lifecycle != "closed" {
			t.Fatalf("workers=%d life=%s", r.workers.Load(), r.Status().Lifecycle)
		}
		if d.recOwned.Load() {
			t.Fatal("ownership must be released once closed")
		}
	}
}

func TestF03_NoAcceptedRequestIsSilentlyAbandonedOnClose(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	for i := 0; i < 20; i++ {
		if e.rec.Enqueue(evOut("o")) != AdmissionAdmitted {
			t.Fatal("admission")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if got := len(ledgerUsers(t, e.p)); got != 20 {
		t.Fatalf("graceful Close must drain every accepted request: %d", got)
	}
}

// ---- H2A-F04: deadlines ----------------------------------------------------------------------------

type fakeClock struct {
	base time.Time
	off  atomic.Int64
}

func newFakeClock() *fakeClock           { return &fakeClock{base: time.Now()} }
func (c *fakeClock) now() time.Time      { return c.base.Add(time.Duration(c.off.Load())) }
func (c *fakeClock) set(d time.Duration) { c.off.Store(int64(d)) }

func clockEnv(t *testing.T, copts RecorderOptions) (*recEnv, *fakeClock) {
	e := newRecEnv(t, copts, false)
	fc := newFakeClock()
	e.rec.clock = fc.now
	// the fake clock drives deadlines only; a caller waits for its result (the ctx still cancels it)
	e.rec.waitFn = func(time.Time) time.Duration { return time.Hour }
	return e, fc
}

func TestF04_DeadlineExpiredBeforeAdmissionNeverStarts(t *testing.T) {
	e, _ := clockEnv(t, RecorderOptions{})
	e.rec.Start()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r := e.rec.RecordCritical(ctx, evCrit("past"))
	if r.Outcome != OutcomeNotStarted || r.Authorizes() {
		t.Fatalf("%+v", r)
	}
	if has(ledgerUsers(t, e.p), "past") {
		t.Fatal("an expired request must never be written")
	}
}

func TestF04_DeadlineExpiryWhileQueuedPreventsStartAndIsExactAtTheBoundary(t *testing.T) {
	// The worker is held before it pops (hookGate), so the request is queued with a deadline fixed at admission.
	for _, tc := range []struct {
		name    string
		advance time.Duration // relative to the deadline
		starts  bool
	}{
		{"one nanosecond before the deadline: starts", -1, true},
		{"exactly at the deadline: expired, does not start", 0, false},
		{"after the deadline: does not start", time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fc := clockEnv(t, RecorderOptions{CriticalDeadline: 10 * time.Second})
			gate := make(chan struct{})
			e.rec.hookGate = func() { <-gate }
			e.rec.Start()
			res := make(chan Result, 1)
			go func() { res <- e.rec.RecordCritical(context.Background(), evCrit("q")) }()
			waitFor(t, "queued", func() bool { return e.rec.Status().CriticalDepth == 1 })
			fc.set(10*time.Second + tc.advance)
			close(gate)
			r := <-res
			wrote := has(ledgerUsers(t, e.p), "q")
			if tc.starts {
				if !r.Authorizes() || !wrote {
					t.Fatalf("%+v wrote=%v", r, wrote)
				}
				return
			}
			if r.Outcome != OutcomeNotStarted || r.Reason != ReasonDeadlineExpired || r.Authorizes() || wrote {
				t.Fatalf("%+v wrote=%v", r, wrote)
			}
			if st := e.rec.Status(); st.ExpiredQueued != 1 || st.CancelledBeforeStart != 1 {
				t.Fatalf("%+v", st)
			}
		})
	}
}

func TestF04_CompletionBeforeAndAfterTheDeadlineAuthorizesOnlyBefore(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finish    time.Duration // clock when persistence completes, relative to the deadline
		authorize bool
	}{
		{"completion immediately before the deadline", -1, true},
		{"completion at/after the deadline is late", 0, false},
		{"completion long after the deadline is late", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fc := clockEnv(t, RecorderOptions{CriticalDeadline: 10 * time.Second})
			e.g.blocking.Store(true)
			e.rec.Start()
			res := make(chan Result, 1)
			go func() { res <- e.rec.RecordCritical(context.Background(), evCrit("w")) }()
			<-e.g.entered // persistence started (before the deadline)
			fc.set(10*time.Second + tc.finish)
			e.g.free()
			r := <-res
			if r.Outcome != OutcomeDurable {
				t.Fatalf("persistence itself succeeded: %+v", r)
			}
			if r.Authorizes() != tc.authorize || r.Late == tc.authorize {
				t.Fatalf("late=%v authorizes=%v", r.Late, r.Authorizes())
			}
			if !has(ledgerUsers(t, e.p), "w") {
				t.Fatal("the record is durable either way")
			}
			if st := e.sink.status(); st.State != StateHealthy {
				t.Fatalf("a late durable record is not a loss: %+v", st)
			}
			if !tc.authorize && e.rec.Status().DurableLate != 1 {
				t.Fatalf("%+v", e.rec.Status())
			}
		})
	}
}

func TestF04_BlockedPersistenceTimesOutAsUnknownAndLateCompletionNeverAuthorizes(t *testing.T) {
	for _, late := range []string{"success", "failure"} {
		t.Run(late, func(t *testing.T) {
			e := newRecEnv(t, RecorderOptions{}, true)
			if late == "failure" {
				e.sink.f = &gatedFail{gatedSync: e.g}
			}
			e.g.blocking.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			r := e.rec.RecordCritical(ctx, evCrit("blocked"))
			if r.Outcome != OutcomeUnknown || r.Authorizes() {
				t.Fatalf("%+v", r)
			}
			if st := e.sink.status(); st.State != StateDegraded || st.UnknownEvents != 1 {
				t.Fatalf("%+v", st)
			}
			// status stays responsive and a protective submission stays nonblocking while fsync is blocked
			_ = e.sink.status()
			if a := e.rec.Enqueue(evProt("p")); a != AdmissionAdmitted {
				t.Fatal(a)
			}
			e.g.free()
			if late == "success" {
				waitFor(t, "late success", func() bool { return e.rec.Status().LateSuccess == 1 })
			} else {
				waitFor(t, "late failure", func() bool { return e.rec.Status().LateFailure == 1 })
			}
			if st := e.sink.status(); st.State == StateHealthy {
				t.Fatalf("a late completion must not clear the incident: %+v", st)
			}
		})
	}
}

// ---- H2A-F05: single-recorder ownership --------------------------------------------------------------

func TestF05_OneRecorderPerSink(t *testing.T) {
	d, _, _ := h1aSink(t)
	// a failed construction never leaks ownership
	if _, err := NewRecorder(d, RecorderOptions{CriticalCap: -1}); err == nil {
		t.Fatal("bad options")
	}
	if d.recOwned.Load() {
		t.Fatal("failed construction leaked ownership")
	}
	r1, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	if _, err := NewRecorder(d, RecorderOptions{}); !errors.Is(err, ErrRecorderOwned) {
		t.Fatalf("a second recorder on the same sink must be refused, got %v", err)
	}
	r1.Start()
	if _, err := NewRecorder(d, RecorderOptions{}); !errors.Is(err, ErrRecorderOwned) {
		t.Fatal("still owned while running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, r1.Close(ctx))
	r2, err := NewRecorder(d, RecorderOptions{})
	if err != nil {
		t.Fatalf("ownership must be released after a full Close: %v", err)
	}
	must(t, r2.Close(ctx))
}

func TestF05_OwnershipSurvivesAPendingShutdownAndABrokenSinkIsNotReopened(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	e.g.blocking.Store(true)
	_ = e.rec.Enqueue(evOut("o"))
	<-e.g.entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := e.rec.Close(ctx); !errors.Is(err, ErrRecorderShutdownPending) {
		t.Fatalf("%v", err)
	}
	if _, err := NewRecorder(e.sink, RecorderOptions{}); !errors.Is(err, ErrRecorderOwned) {
		t.Fatal("ownership must not be released while the worker is still in flight")
	}
	e.g.free()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	must(t, e.rec.Close(ctx2))
	// a recorder may be created on a Broken sink but admits into a fenced writer: nothing is reopened
	appendRaw(t, e.p, "X\n")
	_, _ = e.sink.AppendEvent(evCrit("trip"))
	r3, err := NewRecorder(e.sink, RecorderOptions{})
	must(t, err)
	r3.Start()
	if r := r3.RecordCritical(context.Background(), evCrit("after")); r.Outcome != OutcomeNotStarted || r.Reason != ReasonWriterBroken {
		t.Fatalf("%+v", r)
	}
	must(t, r3.Close(ctx2))
}

func TestF05_AtMostOneAppendInFlightAssertedExplicitly(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	e.g.blocking.Store(true)
	_ = e.rec.Enqueue(evOut("a"))
	<-e.g.entered
	for i := 0; i < 10; i++ {
		_ = e.rec.Enqueue(evOut("b"))
	}
	// give a (hypothetical) second worker every chance to start another append
	for i := 0; i < 2000; i++ {
		if e.rec.persisting.Load() > 1 || e.rec.Status().InFlight > 1 || e.g.cur.Load() > 1 {
			break
		}
		time.Sleep(10 * time.Microsecond)
	}
	if n := e.rec.persisting.Load(); n != 1 {
		t.Fatalf("persisting=%d, want exactly 1", n)
	}
	if st := e.rec.Status(); st.InFlight != 1 || st.OverlapViolations != 0 {
		t.Fatalf("%+v", st)
	}
	if e.rec.workers.Load() != 1 {
		t.Fatalf("workers=%d", e.rec.workers.Load())
	}
	e.g.free()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if m := e.g.max.Load(); m != 1 {
		t.Fatalf("max concurrent syncs=%d", m)
	}
}

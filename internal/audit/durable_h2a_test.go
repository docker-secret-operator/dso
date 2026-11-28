//go:build unix

package audit

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// H2-A: incident state machine, typed outcomes, central registry, bounded recorder, plus the H1-B
// follow-ups F09-F12. Deterministic: gates, hooks and channels decide outcomes, not sleeps.

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func evCrit(u string) Event { return Event{Kind: "auth_login", User: u, Status: "success"} }
func evProt(u string) Event { return Event{Kind: "auth_logout", User: u, Status: "success"} }
func evImp(u string) Event  { return Event{Kind: "auth_login", User: u, Status: "failure"} }
func evInfo(u string) Event { return Event{Kind: "test_notification_sent", User: u, Status: "success"} }
func evOut(u string) Event  { return Event{Kind: "rotate", User: u, Status: "success"} }
func ledgerUsers(t *testing.T, p string) []string {
	t.Helper()
	recs, err := ReadVerified(p)
	must(t, err)
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.User)
	}
	return out
}
func has(users []string, u string) bool {
	for _, x := range users {
		if x == u {
			return true
		}
	}
	return false
}

// gatedSync can block every Sync until freed and records the maximum concurrent syncs.
type gatedSync struct {
	*os.File
	blocking atomic.Bool
	entered  chan struct{}
	release  chan struct{}
	freeOnce sync.Once
	cur, max atomic.Int32
}

func (g *gatedSync) Sync() error {
	c := g.cur.Add(1)
	for {
		m := g.max.Load()
		if c <= m || g.max.CompareAndSwap(m, c) {
			break
		}
	}
	defer g.cur.Add(-1)
	if g.blocking.Load() {
		g.entered <- struct{}{}
		<-g.release
	}
	return g.File.Sync()
}

func (g *gatedSync) free() {
	g.freeOnce.Do(func() { g.blocking.Store(false); close(g.release) })
}

type recEnv struct {
	sink *DurableSink
	rec  *Recorder
	g    *gatedSync
	p    string
}

func newRecEnv(t *testing.T, opts RecorderOptions, start bool) *recEnv {
	t.Helper()
	p := filepath.Join(ownedDir(t), "audit.jsonl")
	sink, err := testOpenWith(p, openOptions{Options: Options{VerifyInterval: MaxVerifyInterval}})
	must(t, err)
	g := &gatedSync{File: sink.f.(*os.File), entered: make(chan struct{}, 4096), release: make(chan struct{})}
	sink.f = g
	rec, err := NewRecorder(sink, opts)
	must(t, err)
	e := &recEnv{sink: sink, rec: rec, g: g, p: p}
	t.Cleanup(func() {
		g.free()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rec.Close(ctx)
		_ = sink.Close()
	})
	if start {
		rec.Start()
	}
	return e
}

// ---- registry ----------------------------------------------------------------------------------

func TestH2A_RegistryPinsEveryExistingEvent(t *testing.T) {
	want := map[[2]string]EventClass{
		{"secret_fetch", "success"}: ClassCritical, {"secret_fetch", "failed"}: ClassImportant,
		{"ipc_call", "denied"}:    ClassImportant,
		{"auth_login", "success"}: ClassCritical, {"auth_login", "failure"}: ClassImportant, {"auth_login", "rate_limited"}: ClassImportant,
		{"auth_logout", "success"}: ClassProtective, {"session_revoke", "success"}: ClassProtective,
		{"sessions_revoke_others", "success"}:    ClassProtective,
		{"manual_rotation_triggered", "success"}: ClassCritical, {"manual_rotation_triggered", "failure"}: ClassImportant,
		{"test_notification_sent", "success"}: ClassInformational, {"test_notification_sent", "failure"}: ClassInformational,
		{"rotate", "failed"}: ClassOutcome, {"rotate", "success"}: ClassOutcome, {"rotate", "reload_requested"}: ClassOutcome,
	}
	for k, c := range want {
		if got, ok := Classify(k[0], k[1]); !ok || got != c {
			t.Errorf("%v: got %v ok=%v want %v", k, got, ok, c)
		}
	}
	for _, k := range [][2]string{{"secret_fetch", "weird"}, {"nope", "success"}, {"", ""}, {"auth_login", "denied"}} {
		if c, ok := Classify(k[0], k[1]); ok {
			t.Errorf("%v must be unregistered, got %v", k, c)
		}
	}
	if !ClassInformational.Mandatory() == false || !ClassCritical.Mandatory() || !ClassImportant.Mandatory() {
		t.Fatal("only Informational is non-mandatory")
	}
}

func TestH2A_UnregisteredEventsAreMandatoryAndCounted(t *testing.T) {
	d, _, p := h1aSink(t)
	res, err := d.AppendEvent(Event{Kind: "never_registered", User: "u", Status: "x"})
	if err != nil || res.Outcome != OutcomeDurable {
		t.Fatalf("%+v %v", res, err)
	}
	if st := d.status(); st.UnclassifiedEvents != 1 || st.State != StateHealthy {
		t.Fatalf("%+v", st)
	}
	// an unregistered event that is lost is a mandatory loss (never silently Informational)
	d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
	res, _ = d.AppendEvent(Event{Kind: "never_registered", User: "v", Status: "x"})
	if res.Outcome != OutcomeFailed {
		t.Fatalf("%+v", res)
	}
	if st := d.status(); st.State != StateDegraded || st.LostEvents != 1 || st.UnclassifiedEvents != 2 {
		t.Fatalf("%+v", st)
	}
	verifyContinuous(t, p, 2)
}

func TestH2A_InformationalLossDoesNotDegrade(t *testing.T) {
	d, _, _ := h1aSink(t)
	d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
	res, _ := d.AppendEvent(evInfo("x"))
	if res.Outcome != OutcomeFailed {
		t.Fatalf("%+v", res)
	}
	if st := d.status(); st.State != StateHealthy || st.DroppedEvents != 1 || st.LostEvents != 0 || !st.Healthy {
		t.Fatalf("a best-effort loss is counted but is not an incident: %+v", st)
	}
	d.f = &partialFile{File: d.f.(*partialFile).File, arm: true, k: func(n int) int { return n / 2 }}
	if res, _ := d.AppendEvent(evImp("y")); res.Outcome != OutcomeFailed || d.status().State != StateDegraded {
		t.Fatal("an Important loss is mandatory")
	}
}

// ---- typed outcomes ------------------------------------------------------------------------------

func TestH2A_OutcomeMatrix(t *testing.T) {
	type tc struct {
		name    string
		setup   func(t *testing.T, d *DurableSink, dir, p string)
		outcome Outcome
		reason  ReasonCode
		state   AuditState
		retry   bool // a further append can succeed
	}
	armed := func(k func(int) int) func(t *testing.T, d *DurableSink, dir, p string) {
		return func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), arm: true, k: k}
		}
	}
	cases := []tc{
		{"zero-byte failure", armed(func(int) int { return 0 }), OutcomeFailed, ReasonWriteFailed, StateDegraded, true},
		{"partial write, verified rollback", armed(func(n int) int { return n / 2 }), OutcomeFailed, ReasonWriteFailed, StateDegraded, true},
		{"len-1 partial write", armed(func(n int) int { return n - 1 }), OutcomeFailed, ReasonWriteFailed, StateDegraded, true},
		{"short write with nil error", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n - 3 }, nilErr: true}
		}, OutcomeFailed, ReasonShortWrite, StateDegraded, true},
		{"sync failure with verified rollback (OD-N10: fenced)", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), failSync: true}
		}, OutcomeFailed, ReasonSyncFailed, StateBroken, false},
		{"impossible write count", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(int) int { return 0 }, badN: func(l int) int { return l + 1 }}
		}, OutcomeUnknown, ReasonInvalidWriteCount, StateBroken, false},
		{"rollback truncate failure", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &truncFailFile{File: d.f.(*os.File), failWrite: syscall.EIO, failTrunc: true}
		}, OutcomeUnknown, ReasonRollbackFailed, StateBroken, false},
		{"rollback sync failure", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }, syncAfter: true}
		}, OutcomeUnknown, ReasonRollbackFailed, StateBroken, false},
		{"post-sync interference", func(t *testing.T, d *DurableSink, dir, p string) {
			d.f = &partialFile{File: d.f.(*os.File), syncDone: func() { appendRaw(t, p, "X\n") }}
		}, OutcomeUnknown, ReasonPostSyncInterference, StateBroken, false},
		{"pre-append interference", func(t *testing.T, d *DurableSink, dir, p string) {
			must(t, os.Truncate(p, 3))
		}, OutcomeNotStarted, ReasonInterference, StateBroken, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, dir, p := h1aSink(t)
			c.setup(t, d, dir, p)
			res, err := d.AppendEvent(evCrit("two"))
			if err == nil {
				t.Fatal("expected an error")
			}
			if res.Outcome != c.outcome || res.Reason != c.reason {
				t.Fatalf("got %+v want outcome=%v reason=%v", res, c.outcome, c.reason)
			}
			st := d.status()
			if st.State != c.state || st.Healthy {
				t.Fatalf("state %v want %v: %+v", st.State, c.state, st)
			}
			if c.state == StateBroken && st.TerminalReasonCode == ReasonNone {
				t.Fatalf("terminal reason code missing: %+v", st)
			}
			res2, err2 := d.AppendEvent(evCrit("three"))
			if c.retry != (err2 == nil) {
				t.Fatalf("follow-up append: err=%v res=%+v", err2, res2)
			}
			if c.retry && (res2.Outcome != OutcomeDurable || d.status().State != StateDegraded) {
				t.Fatalf("Degraded must stay sticky after a durable append: %+v", d.status())
			}
			if !c.retry && res2.Outcome != OutcomeNotStarted {
				t.Fatalf("a Broken writer starts nothing: %+v", res2)
			}
		})
	}
}

func TestH2A_DurableOutcomeAndClosedSink(t *testing.T) {
	d, _, p := h1aSink(t)
	res, err := d.AppendEvent(evCrit("two"))
	if err != nil || res.Outcome != OutcomeDurable || res.Seq != 2 || res.Reason != ReasonNone {
		t.Fatalf("%+v %v", res, err)
	}
	verifyContinuous(t, p, 2)
	must(t, d.Close())
	res, err = d.AppendEvent(evCrit("x"))
	if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonClosed {
		t.Fatalf("%+v %v", res, err)
	}
	if st := d.status(); st.State != StateHealthy || !st.Closed || st.Healthy || st.Owned {
		t.Fatalf("Closed is a lifecycle condition, not an incident: %+v", st)
	}
}

// ---- state machine -----------------------------------------------------------------------------

func TestH2A_StateMachineTransitionsAndStickiness(t *testing.T) {
	d, _, _ := h1aSink(t)
	if st := d.status(); st.State != StateHealthy || !st.Healthy || st.IncidentID != "" {
		t.Fatalf("%+v", st)
	}
	d.f = &partialFile{File: d.f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
	_, _ = d.AppendEvent(evCrit("x"))
	deg := d.status()
	if deg.State != StateDegraded || deg.IncidentID == "" || deg.ReasonCode != ReasonWriteFailed || deg.IncidentAt.IsZero() {
		t.Fatalf("%+v", deg)
	}
	for i := 0; i < 3; i++ { // successful writes never clear it
		if res, err := d.AppendEvent(evCrit("ok")); err != nil || res.Outcome != OutcomeDurable {
			t.Fatal(err)
		}
	}
	must(t, d.verifyIdle()) // successful verification never clears it either
	if st := d.status(); st.State != StateDegraded || st.Healthy || st.IncidentID != deg.IncidentID {
		t.Fatalf("%+v", st)
	}
	// Degraded -> Broken keeps the FIRST incident cause and identity
	must(t, os.Chmod(d.guard.dir.path+"/audit.jsonl", 0o644))
	_, _ = d.AppendEvent(evCrit("y"))
	br := d.status()
	if br.State != StateBroken || br.IncidentID != deg.IncidentID || br.ReasonCode != ReasonWriteFailed || br.TerminalReasonCode != ReasonInterference {
		t.Fatalf("first incident cause/id must survive the move to Broken: %+v", br)
	}
	// Broken is terminal: nothing moves it back
	d.publish(func(s *healthSnap) { s.degrade(ReasonQueueOverflow) })
	d.markVerified()
	if st := d.status(); st.State != StateBroken || st.TerminalReasonCode != ReasonInterference || st.ReasonCode != ReasonWriteFailed {
		t.Fatalf("%+v", st)
	}
}

func TestH2A_NoUnrestrictedRecoveryAPI(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(&DurableSink{}), reflect.TypeOf(&Recorder{})} {
		for i := 0; i < typ.NumMethod(); i++ {
			n := strings.ToLower(typ.Method(i).Name)
			for _, bad := range []string{"reset", "clear", "heal", "acknowledge", "recover", "forcehealthy"} {
				if strings.Contains(n, bad) {
					t.Fatalf("%s exports %s: no recovery or reset API may exist before H2-C", typ, typ.Method(i).Name)
				}
			}
		}
	}
}

func TestH2A_PublicationCannotOverwriteANewerState(t *testing.T) {
	d, _, _ := h1aSink(t)
	d.markBroken(errors.New("first"))
	before := d.status()
	d.publish(func(s *healthSnap) { s.degrade(ReasonWriteFailed) }) // a stale degrade
	d.publish(func(s *healthSnap) { s.breakTerminal(ReasonWriteFailed, "second") })
	after := d.status()
	if after.State != StateBroken || after.BrokenReason != before.BrokenReason || after.TerminalReasonCode != before.TerminalReasonCode {
		t.Fatalf("%+v vs %+v", before, after)
	}
	// lastVerified only ever increases
	hi := d.snap.Load().lastVerified
	d.now = func() time.Duration { return time.Duration(hi) - time.Second }
	d.markVerified()
	if d.snap.Load().lastVerified != hi {
		t.Fatal("verification freshness went backwards")
	}
}

func TestH2A_ConcurrentTransitionsAreMonotoneAndKeepTheFirstCause(t *testing.T) {
	d, _, _ := h1aSink(t)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				d.noteUnknown(ClassCritical, ReasonDeadline)
			case 1:
				d.noteDropped(ClassProtective, ReasonQueueOverflow)
			default:
				d.mu.Lock()
				d.markBroken(coded(ReasonInterference, errors.New("x")))
				d.mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	st := d.status()
	if st.State != StateBroken || st.IncidentID == "" || st.UnknownEvents == 0 || st.DroppedEvents == 0 {
		t.Fatalf("%+v", st)
	}
	again := d.status()
	if again.IncidentID != st.IncidentID || again.ReasonCode != st.ReasonCode {
		t.Fatal("incident identity/cause changed after the transitions settled")
	}
}

func TestH2A_StatusSnapshotIsCoherentUnderConcurrency(t *testing.T) { // H1-F09
	d, _, _ := h1aSink(t)
	d.f = &flakyFile{File: d.f.(*os.File)}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Value
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var last AuditState
			closedSeen := false
			for {
				select {
				case <-stop:
					return
				default:
				}
				st := d.status()
				switch {
				case st.VerifiedAge < 0:
					bad.Store("negative verification age")
				case st.State < last:
					bad.Store("state moved backwards")
				case st.State == StateBroken && st.Healthy, st.Closed && st.Healthy, st.State == StateDegraded && st.Healthy:
					bad.Store("unhealthy state reported healthy")
				case closedSeen && !st.Closed:
					bad.Store("Closed reverted")
				}
				last = st.State
				closedSeen = closedSeen || st.Closed
			}
		}()
	}
	var aw sync.WaitGroup
	for g := 0; g < 3; g++ {
		aw.Add(1)
		go func() {
			defer aw.Done()
			for i := 0; i < 60; i++ {
				_, _ = d.AppendEvent(evCrit("u"))
				_ = d.verifyIdle()
			}
		}()
	}
	aw.Wait()
	_ = d.Close()
	close(stop)
	wg.Wait()
	if v := bad.Load(); v != nil {
		t.Fatal(v)
	}
}

func TestH2A_StatusNeverTakesTheWriterMutex(t *testing.T) {
	d, _, _ := h1aSink(t)
	d.mu.Lock()
	done := make(chan struct{})
	go func() { _ = d.status(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("status blocked on the writer mutex")
	}
	d.mu.Unlock()
}

func TestH2A_ReasonCodesCarryNoPathsOrSecrets(t *testing.T) {
	d, dir, p := h1aSink(t)
	must(t, os.Chmod(p, 0o644))
	_, _ = d.AppendEvent(Event{Kind: "secret_fetch", Secret: "TOP-SECRET-NAME", Status: "success"})
	st := d.status()
	for _, c := range []ReasonCode{st.ReasonCode, st.TerminalReasonCode} {
		if strings.Contains(string(c), "/") || strings.Contains(string(c), dir) || strings.Contains(string(c), "SECRET") || c == "" {
			t.Fatalf("reason code %q", c)
		}
	}
}

// ---- H1-B follow-ups F10, F11 ----------------------------------------------------------------------

func TestH1BF10_IntervalValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		v  time.Duration
		ok bool
	}{
		"negative": {-time.Second, false}, "zero is default": {0, true}, "below min": {999 * time.Millisecond, false},
		"min": {MinVerifyInterval, true}, "max": {MaxVerifyInterval, true}, "above max": {MaxVerifyInterval + 1, false},
		"huge": {time.Duration(math.MaxInt64), false}, "overflow candidate": {time.Duration(math.MaxInt64 / 2), false},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(ownedDir(t), "audit.jsonl")
			if tc.ok {
				prepareState(p) // explicit initialization (H2-C-R2)
			}
			d, err := OpenDurableWithOptions(p, Options{VerifyInterval: tc.v})
			if (err == nil) != tc.ok {
				t.Fatalf("interval %v: err=%v", tc.v, err)
			}
			if err == nil {
				if staleFactor*d.interval <= 0 {
					t.Fatal("freshness threshold overflowed")
				}
				must(t, d.Close())
			} else if _, serr := os.Stat(p); serr == nil {
				t.Fatal("a rejected configuration must not create the ledger")
			}
		})
	}
	if staleFactor*MaxVerifyInterval <= 0 {
		t.Fatal("the maximum interval must keep the stale threshold in range")
	}
}

func TestH1BF11_TerminalFailureStopsTheVerifierWithoutAnotherTick(t *testing.T) {
	e := newH1B(t)
	must(t, os.Chmod(e.p, 0o644))
	if err := e.d.Append("auth_login", "x", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
		t.Fatalf("%v", err)
	}
	select {
	case <-e.d.done: // no tick was ever sent
	case <-time.After(5 * time.Second):
		t.Fatal("the verifier must stop as soon as the writer is Broken")
	}
	// repeated and concurrent stop signals, then Close: all safe and idempotent
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.d.mu.Lock()
			e.d.markBroken(errors.New("again"))
			e.d.mu.Unlock()
			_ = e.d.Close()
		}()
	}
	wg.Wait()
	if st := e.d.status(); !st.Closed || st.State != StateBroken {
		t.Fatalf("%+v", st)
	}
}

// ---- recorder: admission, bounds, scheduling -------------------------------------------------------

func TestH2A_RecorderOptionsAreValidated(t *testing.T) {
	d, _, _ := h1aSink(t)
	for name, o := range map[string]RecorderOptions{
		"negative cap": {CriticalCap: -1}, "huge cap": {ProtectiveCap: MaxQueueCap + 1},
		"negative deadline": {CriticalDeadline: -time.Second}, "huge deadline": {CriticalDeadline: MaxCriticalDeadline + 1},
	} {
		if _, err := NewRecorder(d, o); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := NewRecorder(nil, RecorderOptions{}); err == nil {
		t.Error("nil sink accepted")
	}
	r, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	if r.opts.CriticalCap != 64 || r.opts.ProtectiveCap != 256 || r.opts.BackgroundCap != 128 || r.opts.CriticalDeadline != 5*time.Second {
		t.Fatalf("%+v", r.opts)
	}
}

func TestH2A_RecorderDurablePathAndAdmissionPolicy(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	if res := e.rec.RecordCritical(context.Background(), evCrit("c1")); res.Outcome != OutcomeDurable || res.Seq != 1 {
		t.Fatalf("%+v", res)
	}
	// class is looked up, never supplied
	if res := e.rec.RecordCritical(context.Background(), evProt("p")); res.Outcome != OutcomeNotStarted || res.Reason != ReasonWrongClass {
		t.Fatalf("%+v", res)
	}
	if a := e.rec.Enqueue(evCrit("c2")); a != AdmissionRejectedWrongClass {
		t.Fatalf("%v", a)
	}
	// unregistered events are rejected (never silently Informational) and counted
	un := Event{Kind: "mystery", User: "u", Status: "s"}
	if res := e.rec.RecordCritical(context.Background(), un); res.Reason != ReasonUnclassified {
		t.Fatalf("%+v", res)
	}
	if a := e.rec.Enqueue(un); a != AdmissionRejectedUnclassified {
		t.Fatalf("%v", a)
	}
	if st := e.sink.status(); st.UnclassifiedEvents != 2 {
		t.Fatalf("%+v", st)
	}
	// oversize payloads are rejected, not truncated
	big := evCrit(strings.Repeat("x", MaxEventFieldBytes+1))
	if res := e.rec.RecordCritical(context.Background(), big); res.Reason != ReasonPayloadTooLarge {
		t.Fatalf("%+v", res)
	}
	many := Event{Kind: "auth_logout", Status: "success", User: strings.Repeat("u", 512), Provider: strings.Repeat("p", 512), Secret: strings.Repeat("s", 512), Container: strings.Repeat("c", 512)}
	if a := e.rec.Enqueue(many); a != AdmissionRejectedOversize {
		t.Fatalf("total payload bound: %v", a)
	}
	// every admitted non-critical class is persisted
	for _, ev := range []Event{evProt("p1"), evOut("o1"), evImp("i1"), evInfo("n1")} {
		if a := e.rec.Enqueue(ev); a != AdmissionAdmitted {
			t.Fatalf("%v: %v", ev, a)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	users := ledgerUsers(t, e.p)
	for _, u := range []string{"c1", "p1", "o1", "i1", "n1"} {
		if !has(users, u) {
			t.Fatalf("%s missing from %v (graceful Close drains the queues)", u, users)
		}
	}
	// post-action rejections (wrong class, unclassified, oversize) are mandatory losses: counted once each.
	if st := e.sink.status(); st.State != StateDegraded || st.LostEvents != 3 || st.RejectedEvents != 1 || st.ReasonCode != ReasonWrongClass {
		t.Fatalf("%+v", st)
	}
}

func TestH2A_CriticalQueueSaturationIsBoundedAndRejectsWithoutDegrading(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{CriticalCap: 2}, false)
	e.g.blocking.Store(true)
	e.rec.Start()
	results := make(chan Result, 8)
	submit := func(u string) {
		go func() { results <- e.rec.RecordCritical(context.Background(), evCrit(u)) }()
	}
	submit("a")
	<-e.g.entered // a is in flight (inside Sync)
	submit("b")
	submit("c")
	waitFor(t, "two queued", func() bool { return e.rec.Status().CriticalDepth == 2 })
	if res := e.rec.RecordCritical(context.Background(), evCrit("d")); res.Outcome != OutcomeNotStarted || res.Reason != ReasonQueueFull {
		t.Fatalf("%+v", res)
	}
	if s := e.rec.Status(); s.CriticalDepth != 2 || s.CriticalCap != 2 || s.InFlight != 1 || s.CriticalRejected != 1 {
		t.Fatalf("%+v", s)
	}
	if st := e.sink.status(); st.State != StateHealthy || st.RejectedEvents != 1 {
		t.Fatalf("a rejected critical request is not a lost event: %+v", st)
	}
	e.g.free()
	for i := 0; i < 3; i++ {
		if res := <-results; res.Outcome != OutcomeDurable {
			t.Fatalf("%+v", res)
		}
	}
	if e.g.max.Load() != 1 {
		t.Fatalf("overlapping persistence: %d", e.g.max.Load())
	}
	if has(ledgerUsers(t, e.p), "d") {
		t.Fatal("a rejected request must never be written")
	}
}

func TestH2A_ProtectiveOverflowIsNonblockingBoundedAndDegrades(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{ProtectiveCap: 2, BackgroundCap: 1}, false)
	started := make(chan struct{}, 1)
	e.rec.hookStarted = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	e.g.blocking.Store(true)
	e.rec.Start()
	if a := e.rec.Enqueue(evProt("p0")); a != AdmissionAdmitted {
		t.Fatal(a)
	}
	<-started // p0 is in flight
	<-e.g.entered
	done := make(chan Admission, 3)
	go func() {
		done <- e.rec.Enqueue(evProt("p1"))
		done <- e.rec.Enqueue(evOut("p2"))
		done <- e.rec.Enqueue(evProt("p3")) // overflow
	}()
	var got []Admission
	for i := 0; i < 3; i++ {
		select {
		case a := <-done:
			got = append(got, a)
		case <-time.After(2 * time.Second):
			t.Fatal("a protective submission blocked behind fsync")
		}
	}
	if got[0] != AdmissionAdmitted || got[1] != AdmissionAdmitted || got[2] != AdmissionOverflow {
		t.Fatalf("%v", got)
	}
	st := e.sink.status()
	if st.State != StateDegraded || st.LostEvents != 1 || st.DroppedEvents != 1 || st.ReasonCode != ReasonQueueOverflow {
		t.Fatalf("overflow of a mandatory event must establish the incident: %+v", st)
	}
	if s := e.rec.Status(); s.ProtectiveDepth != 2 || s.ProtectiveOverflow != 1 {
		t.Fatalf("%+v", s)
	}
	// the background queue is independent: not blocked by a full protective queue
	if a := e.rec.Enqueue(evImp("i1")); a != AdmissionAdmitted {
		t.Fatal(a)
	}
	// Informational overflow is counted but is not an incident of its own; Important overflow is
	if a := e.rec.Enqueue(evInfo("n1")); a != AdmissionOverflow {
		t.Fatal(a)
	}
	d := e.sink.status().DroppedEvents
	if d != 2 {
		t.Fatalf("dropped %d", d)
	}
	e.g.free()
}

func TestH2A_InformationalOverflowAloneDoesNotDegrade(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{BackgroundCap: 1}, false)
	started := make(chan struct{}, 1)
	e.rec.hookStarted = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	e.g.blocking.Store(true)
	e.rec.Start()
	e.rec.Enqueue(evInfo("n0"))
	<-started
	<-e.g.entered
	e.rec.Enqueue(evInfo("n1"))
	if a := e.rec.Enqueue(evInfo("n2")); a != AdmissionOverflow {
		t.Fatal(a)
	}
	if st := e.sink.status(); st.State != StateHealthy || st.DroppedEvents != 1 {
		t.Fatalf("%+v", st)
	}
	e.g.free()
}

func TestH2A_OneInFlightAndNoGoroutineGrowth(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				_ = e.rec.RecordCritical(context.Background(), evCrit("c"))
				_ = e.rec.Enqueue(evProt("p"))
				_ = e.rec.Enqueue(evImp("i"))
			}
		}(i)
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if e.g.max.Load() != 1 {
		t.Fatalf("overlapping persistence: %d", e.g.max.Load())
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines grew from %d to %d", before, after)
	}
	if s := e.rec.Status(); s.InFlight != 0 || s.Lifecycle != "closed" || s.CriticalDepth+s.ProtectiveDepth+s.BackgroundDepth != 0 {
		t.Fatalf("%+v", s)
	}
}

// ---- cancellation and timeout ------------------------------------------------------------------

func TestH2A_CancellationBeforeStartIsNotStartedAndNeverWritten(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, false)
	e.g.blocking.Store(true)
	e.rec.Start()
	resA := make(chan Result, 1)
	go func() { resA <- e.rec.RecordCritical(context.Background(), evCrit("A")) }()
	<-e.g.entered
	ctxB, cancelB := context.WithCancel(context.Background())
	resB := make(chan Result, 1)
	go func() { resB <- e.rec.RecordCritical(ctxB, evCrit("B")) }()
	waitFor(t, "B queued", func() bool { return e.rec.Status().CriticalDepth == 1 })
	cancelB()
	if r := <-resB; r.Outcome != OutcomeNotStarted || r.Reason != ReasonCancelled {
		t.Fatalf("%+v", r)
	}
	if d := e.rec.Status().CriticalDepth; d != 0 {
		t.Fatalf("queue capacity must be released at cancellation, depth=%d", d)
	}
	e.g.free()
	if r := <-resA; r.Outcome != OutcomeDurable {
		t.Fatalf("%+v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if users := ledgerUsers(t, e.p); has(users, "B") || !has(users, "A") {
		t.Fatalf("no late write may happen for a NotStarted request: %v", users)
	}
	if st := e.sink.status(); st.State != StateHealthy {
		t.Fatalf("a pre-start cancellation is not an incident: %+v", st)
	}
}

func TestH2A_CancellationBoundaryIsLinearizedAtTheStartOfPersistence(t *testing.T) {
	// (a) cancelled while the worker is still before taking the request: NotStarted, never written.
	e := newRecEnv(t, RecorderOptions{}, false)
	gate, release := make(chan struct{}, 1), make(chan struct{})
	e.rec.hookGate = func() { gate <- struct{}{}; <-release }
	e.rec.Start()
	<-gate // the worker is parked before its next pop
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan Result, 1)
	go func() { res <- e.rec.RecordCritical(ctx, evCrit("early")) }()
	waitFor(t, "queued", func() bool { return e.rec.Status().CriticalDepth == 1 })
	cancel()
	if r := <-res; r.Outcome != OutcomeNotStarted {
		t.Fatalf("%+v", r)
	}
	e.rec.hookGate = nil
	close(release)

	// (b) cancelled after the worker has taken it (in flight): Unknown, not NotStarted; completes late.
	e2 := newRecEnv(t, RecorderOptions{}, false)
	started, rel2 := make(chan struct{}, 1), make(chan struct{})
	e2.rec.hookStarted = func() { started <- struct{}{}; <-rel2 }
	e2.rec.Start()
	ctx2, cancel2 := context.WithCancel(context.Background())
	res2 := make(chan Result, 1)
	go func() { res2 <- e2.rec.RecordCritical(ctx2, evCrit("late")) }()
	<-started
	cancel2()
	r := <-res2
	if r.Outcome != OutcomeUnknown || r.Reason != ReasonDeadline {
		t.Fatalf("a request cancelled after it started must be Unknown: %+v", r)
	}
	close(rel2)
	waitFor(t, "late completion", func() bool { return e2.rec.Status().LateSuccess == 1 })
	st := e2.sink.status()
	if st.State != StateDegraded || st.UnknownEvents != 1 {
		t.Fatalf("a late success must not clear the incident: %+v", st)
	}
	if !has(ledgerUsers(t, e2.p), "late") {
		t.Fatal("the in-flight append completes (outcome was Unknown, not Failed)")
	}
}

func TestH2A_InFlightTimeoutIsUnknownNeverRetriedAndStatusStaysResponsive(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{CriticalDeadline: 30 * time.Millisecond}, false)
	e.g.blocking.Store(true)
	e.rec.Start()
	before := runtime.NumGoroutine()
	res := e.rec.RecordCritical(context.Background(), evCrit("slow"))
	if res.Outcome != OutcomeUnknown || res.Reason != ReasonDeadline {
		t.Fatalf("%+v", res)
	}
	// while the append is still blocked in fsync: status reads and protective submissions stay responsive
	got := make(chan struct{})
	go func() {
		_ = CurrentDurableStatus()
		_ = e.sink.status()
		_ = e.rec.Status()
		_ = e.rec.Enqueue(evProt("logout"))
		close(got)
	}()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("status or a protective submission blocked behind the fsync")
	}
	if st := e.sink.status(); st.State != StateDegraded || st.UnknownEvents != 1 || st.ReasonCode != ReasonDeadline {
		t.Fatalf("%+v", st)
	}
	if s := e.rec.Status(); s.InFlight != 1 || s.UnknownTimeouts != 1 {
		t.Fatalf("%+v", s)
	}
	if runtime.NumGoroutine() > before+3 {
		t.Fatal("goroutines must not grow while blocked")
	}
	e.g.free()
	waitFor(t, "late completion", func() bool { return e.rec.Status().LateSuccess == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	n := 0
	for _, u := range ledgerUsers(t, e.p) {
		if u == "slow" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("an Unknown outcome must not be retried: %d records", n)
	}
	if e.g.max.Load() != 1 {
		t.Fatal("a second persistence operation ran while the first was in flight")
	}
	if st := e.sink.status(); st.State != StateDegraded {
		t.Fatalf("late success cleared the incident: %+v", st)
	}
	var sawLate bool
	for _, d := range e.rec.Diagnostics() {
		if d.Note == "late_success" {
			sawLate = true
		}
	}
	if !sawLate {
		t.Fatal("late completion must be recorded in the bounded diagnostics")
	}
}

func TestH2A_RandomCancellationNeverWritesANotStartedRequest(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	type rr struct {
		u string
		r Result
	}
	out := make(chan rr, 400)
	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			u := "r" + strings.Repeat("x", i%7) + string(rune('A'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('0'+i%10))
			u = u + "-" + time.Now().Format("150405.000000000") + "-" + string(rune('0'+i/100)) + string(rune('0'+(i/10)%10))
			if i%2 == 0 {
				go func() { runtime.Gosched(); cancel() }()
			}
			out <- rr{u, e.rec.RecordCritical(ctx, evCrit(u))}
			cancel()
		}(i)
	}
	wg.Wait()
	close(out)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	users := ledgerUsers(t, e.p)
	seen := map[string]bool{}
	for _, u := range users {
		seen[u] = true
	}
	for x := range out {
		switch x.r.Outcome {
		case OutcomeDurable:
			if !seen[x.u] {
				t.Fatalf("Durable but absent: %s", x.u)
			}
		case OutcomeNotStarted:
			if seen[x.u] {
				t.Fatalf("NotStarted but written: %s", x.u)
			}
		}
	}
}

// ---- scheduling and shutdown ---------------------------------------------------------------------

func TestH2A_SchedulingIsRoundRobinAcrossClasses(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, false)
	gate, release := make(chan struct{}, 1), make(chan struct{})
	e.rec.hookGate = func() { gate <- struct{}{}; <-release }
	e.rec.Start()
	<-gate
	var wg sync.WaitGroup
	for _, u := range []string{"c1", "c2", "c3"} {
		wg.Add(1)
		go func(u string) { defer wg.Done(); _ = e.rec.RecordCritical(context.Background(), evCrit(u)) }(u)
	}
	waitFor(t, "criticals queued", func() bool { return e.rec.Status().CriticalDepth == 3 })
	for _, u := range []string{"p1", "p2", "p3"} {
		if e.rec.Enqueue(evProt(u)) != AdmissionAdmitted {
			t.Fatal("prot")
		}
	}
	for _, u := range []string{"b1", "b2", "b3"} {
		if e.rec.Enqueue(evImp(u)) != AdmissionAdmitted {
			t.Fatal("bg")
		}
	}
	e.rec.hookGate = nil
	close(release)
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	var seq string
	for _, u := range ledgerUsers(t, e.p) {
		seq += u[:1]
	}
	if seq != "cpbcpbcpb" {
		t.Fatalf("service order %q: expected strict round-robin across the three queues", seq)
	}
}

func TestH2A_ShutdownDuringSaturationIsBoundedAndSafe(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{CriticalCap: 4, ProtectiveCap: 4, BackgroundCap: 4}, false)
	started := make(chan struct{}, 1)
	e.rec.hookStarted = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	e.g.blocking.Store(true)
	e.rec.Start()
	inflight := make(chan Result, 1)
	go func() { inflight <- e.rec.RecordCritical(context.Background(), evCrit("inflight")) }()
	<-started
	<-e.g.entered
	waiters := make(chan Result, 4)
	for i := 0; i < 2; i++ {
		go func() { waiters <- e.rec.RecordCritical(context.Background(), evCrit("queued")) }()
	}
	waitFor(t, "waiters queued", func() bool { return e.rec.Status().CriticalDepth == 2 })
	if e.rec.Enqueue(evProt("p1")) != AdmissionAdmitted || e.rec.Enqueue(evImp("i1")) != AdmissionAdmitted {
		t.Fatal("admission")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := e.rec.Close(ctx); !errors.Is(err, ErrRecorderShutdownPending) {
		t.Fatalf("a blocked in-flight append must yield a bounded pending result, got %v", err)
	}
	for i := 0; i < 2; i++ {
		if r := <-waiters; r.Outcome != OutcomeNotStarted || r.Reason != ReasonClosing {
			t.Fatalf("%+v", r)
		}
	}
	if a := e.rec.Enqueue(evProt("late")); a != AdmissionRejectedClosing {
		t.Fatalf("%v", a)
	}
	if r := e.rec.RecordCritical(context.Background(), evCrit("late")); r.Reason != ReasonClosing {
		t.Fatalf("%+v", r)
	}
	st := e.sink.status()
	if st.State != StateDegraded || st.LostEvents != 3 { // 2 cancelled + the post-action late Enqueue
		t.Fatalf("accepted-but-never-recorded mandatory events are an incident: %+v", st)
	}
	if e.rec.Status().Lifecycle != "closing" || e.rec.Status().InFlight != 1 {
		t.Fatalf("%+v", e.rec.Status())
	}
	e.g.free()
	if r := <-inflight; r.Outcome != OutcomeUnknown && r.Outcome != OutcomeDurable {
		t.Fatalf("%+v", r)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := e.rec.Close(ctx2); err != nil {
		t.Fatalf("a later Close completes once the in-flight append returned: %v", err)
	}
	if e.rec.Status().Lifecycle != "closed" {
		t.Fatal("not closed")
	}
	users := ledgerUsers(t, e.p)
	if has(users, "queued") || has(users, "p1") || has(users, "i1") {
		t.Fatalf("cancelled requests were written after shutdown: %v", users)
	}
	must(t, e.sink.Close())
}

func TestH2A_DiagnosticsAreBounded(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{CriticalCap: 1}, false)
	for i := 0; i < 5*diagSize; i++ {
		e.rec.record(ReasonQueueFull, ClassCritical, "critical_full")
	}
	if n := len(e.rec.Diagnostics()); n != diagSize {
		t.Fatalf("diagnostics %d, want %d", n, diagSize)
	}
}

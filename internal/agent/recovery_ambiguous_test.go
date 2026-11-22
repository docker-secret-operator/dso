package agent

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/rotation"
)

// A-06b (S4a): ordinary mutation errors are ambiguous and resolved by re-observation;
// cancellation of the parent context leaves the journal-backed record unchanged (D-H)
// outside executeRollback, while executeRollback (N21) still escalates on every error.

// applyThenFail serves the request (the mutation takes effect) and then reports an
// error; failOnly reports the error without applying anything.
func applyThenFail(d *fakeDaemon, req *http.Request) *http.Response {
	_ = serveFake(d, req)
	return dockerError(http.StatusInternalServerError, "connection reset after the request was sent")
}

func failOnly() *http.Response {
	return dockerError(http.StatusInternalServerError, "request failed")
}

func stoppedOriginal() *fakeCtr {
	return &fakeCtr{id: "o1", name: "app", owner: me, startHealth: "healthy"}
}

func journalFile(t *testing.T, st *StateTracker) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(st.stateDir, "rotations.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---------------------------------------------------------------- scenarios A-E

// A. The start of the original was applied but returned an error: the re-observation
// finds it running and owned, so recovery proceeds as if the start had succeeded.
// (Before A-06b any start error was "restart failed" and the record escalated.)
func TestAmbiguous_A_StartAppliedThenError_ProceedsAsStarted(t *testing.T) {
	d := newFakeDaemon(stoppedOriginal())
	of := newObsRec(t, d, "o1")
	of.setHook(func(req *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/o1/start" {
			return applyThenFail(d, req), true
		}
		return nil, false
	})
	of.run()
	if n := of.count("POST", "/o1/start"); n != 1 {
		t.Fatalf("start attempts %d, want exactly 1 (no blind retry)", n)
	}
	ev := of.eventLog()
	if s, re := indexOf(ev, "call POST /containers/o1/start"), lastIndexOf(ev, "call GET /containers/o1/json"); re < s {
		t.Fatalf("the original was not re-observed after the start error: %v", ev)
	}
	if got := of.only().Status; got != "recovered" {
		t.Fatalf("status %s, want recovered", got)
	}
}

// B. The start was NOT applied and returned an error: the re-observation finds the
// original present but not running, an observed "restart failed": escalate.
func TestAmbiguous_B_StartNotAppliedThenError_ObservedRestartFailedEscalates(t *testing.T) {
	d := newFakeDaemon(stoppedOriginal())
	of := newObsRec(t, d, "o1")
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/o1/start" {
			return failOnly(), true
		}
		return nil, false
	})
	of.run()
	rec := of.only()
	if rec.Status != "critical_error" || !strings.Contains(rec.ErrorMessage, "restart failed") {
		t.Fatalf("status %s msg %q", rec.Status, rec.ErrorMessage)
	}
	if n := of.count("POST", "/o1/start"); n != 1 {
		t.Fatalf("start attempts %d", n)
	}
	if d.find("o1").running {
		t.Fatal("the fake must show the start as not applied")
	}
}

// After a start error the original cannot be re-observed: escalate naming the
// operation and that it may have been applied, with no preservation claim, and issue
// no further mutation for the record.
func TestAmbiguous_StartError_ReobservationUnobservable_EscalatesWithoutFurtherMutation(t *testing.T) {
	d := newFakeDaemon(stoppedOriginal(), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	started := false
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		switch {
		case call == "POST /containers/o1/start":
			started = true
			return failOnly(), true
		case started && call == "GET /containers/o1/json":
			return dockerError(http.StatusInternalServerError, "daemon error"), true
		}
		return nil, false
	})
	of.run()
	rec := of.only()
	if rec.Status != "critical_error" || !strings.Contains(rec.ErrorMessage, "start of original container o1") ||
		!strings.Contains(rec.ErrorMessage, "may have been applied") || strings.Contains(rec.ErrorMessage, "preserved:") {
		t.Fatalf("status %s msg %q", rec.Status, rec.ErrorMessage)
	}
	if m := of.mutationCalls(); len(m) != 1 || m[0] != "call POST /containers/o1/start" {
		t.Fatalf("further mutation issued: %v", m)
	}
}

// C. The stop of an artifact was applied but returned an error: the artifact is
// re-observed STOPPED, every pre-remove check is re-run, then it is removed.
func TestAmbiguous_C_StopAppliedThenError_ReobservedStoppedThenRemoved(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	of.setHook(func(req *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/n1/stop" {
			return applyThenFail(d, req), true
		}
		return nil, false
	})
	of.run()
	ev := of.eventLog()
	stop, del := indexOf(ev, "call POST /containers/n1/stop"), indexOf(ev, "call DELETE /containers/n1")
	if stop < 0 || del < 0 {
		t.Fatalf("events %v", ev)
	}
	reobserved, holderRechecked := false, false
	for _, e := range ev[stop+1 : del] {
		reobserved = reobserved || e == "call GET /containers/n1/json"
		holderRechecked = holderRechecked || e == "call GET /containers/app/json"
	}
	if !reobserved || !holderRechecked {
		t.Fatalf("pre-remove checks not re-run between the failed stop and the removal: %v", ev[stop:del+1])
	}
	eq(t, "removed", d.removedSorted(), []string{"app_dso_new_1700000000"})
	if got := of.only().Status; got != "recovered" {
		t.Fatalf("status %s", got)
	}
}

// Hard safety invariant: after a failed stop the artifact is still RUNNING, so
// ContainerRemove (which uses Force and would kill it) is never issued. It is preserved
// through the existing kept-artifact mechanism; a later pass re-evaluates it from
// scratch and retires it once it can be stopped.
func TestAmbiguous_StopNotAppliedStillRunning_RemoveNeverIssued_TwoPasses(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/n1/stop" {
			return failOnly(), true
		}
		return nil, false
	})
	of.run()
	if n := of.count("DELETE", "/containers/n1"); n != 0 {
		t.Fatalf("ContainerRemove issued %d times for a still-running artifact", n)
	}
	if n := of.count("POST", "/n1/stop"); n != 1 {
		t.Fatalf("stop attempts %d", n)
	}
	if c := d.find("n1"); c == nil || !c.running {
		t.Fatal("the artifact must still exist and run")
	}
	rec := of.only()
	if rec.Status != "critical_error" || !strings.Contains(rec.ErrorMessage, "still running after a failed stop") {
		t.Fatalf("status %s msg %q", rec.Status, rec.ErrorMessage)
	}

	// Orphan sweep with the same failure: still never removed.
	if err := of.ar.CleanupOrphanedContainers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := of.count("DELETE", "/containers/n1"); n != 0 {
		t.Fatalf("sweep removed a still-running artifact (%d)", n)
	}

	// Pass 2: the stop now works; the artifact is re-evaluated from scratch and retired,
	// and recovery's verified path resolves the escalated record.
	of.setHook(nil)
	of.run()
	eq(t, "removed", d.removedSorted(), []string{"app_dso_new_1700000000"})
	if got := of.only().Status; got != "recovered" {
		t.Fatalf("second pass status %s", got)
	}
}

// D. The removal was applied but returned an error: the re-observation finds the
// artifact gone; it is counted as retired, not reported as "removal failed".
func TestAmbiguous_D_RemoveAppliedThenError_CountedAsGone(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	of.setHook(func(req *http.Request, call string) (*http.Response, bool) {
		if call == "DELETE /containers/n1" {
			return applyThenFail(d, req), true
		}
		return nil, false
	})
	of.run()
	if d.find("n1") != nil {
		t.Fatal("fixture: the removal must have been applied")
	}
	if n := of.count("DELETE", "/containers/n1"); n != 1 {
		t.Fatalf("remove attempts %d", n)
	}
	if got := of.only().Status; got != "recovered" {
		t.Fatalf("status %s (msg %q), want recovered", got, of.only().ErrorMessage)
	}
}

// E. The removal was NOT applied and returned an error: the artifact is still present;
// it is preserved and reported as "removal failed" (accurately).
func TestAmbiguous_E_RemoveNotAppliedThenError_PreservedRemovalFailed(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		if call == "DELETE /containers/n1" {
			return failOnly(), true
		}
		return nil, false
	})
	of.run()
	if d.find("n1") == nil {
		t.Fatal("the artifact must still exist")
	}
	rec := of.only()
	if rec.Status != "critical_error" || !strings.Contains(rec.ErrorMessage, "removal failed") {
		t.Fatalf("status %s msg %q", rec.Status, rec.ErrorMessage)
	}
}

// ---------------------------------------------------------------- ambiguous cancellation (D-H)

// D-H 1: the parent is cancelled while the start of the original is in flight (the
// call returns an error). The record is left completely unchanged and nothing further
// is issued.
func TestAmbiguousCancel_DuringStart_LeavesRecordUnchanged(t *testing.T) {
	d := newFakeDaemon(stoppedOriginal(), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	of.setHook(func(req *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/o1/start" {
			resp := applyThenFail(d, req) // possibly applied
			cancel()
			return resp, true
		}
		return nil, false
	})
	before := journalFile(t, of.st)
	if err := of.ar.RecoverFromCrash(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, journalFile(t, of.st)) || of.only().Status != "in_progress" {
		t.Fatalf("record changed on cancellation: %+v", of.only())
	}
	ev := of.eventLog()
	if last := ev[len(ev)-1]; last != "call POST /containers/o1/start" {
		t.Fatalf("requests issued after the cancellation: %v", ev)
	}
}

// D-H 2: the start returns an ordinary error, and the parent is cancelled during the
// re-observation that follows. The record is left unchanged (not escalated).
func TestAmbiguousCancel_DuringReobservation_LeavesRecordUnchanged(t *testing.T) {
	d := newFakeDaemon(stoppedOriginal())
	of := newObsRec(t, d, "o1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := false
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		switch {
		case call == "POST /containers/o1/start":
			started = true
			return failOnly(), true
		case started && call == "GET /containers/o1/json":
			cancel()
			return nil, true // blocks until the (cancelled) context ends
		}
		return nil, false
	})
	before := journalFile(t, of.st)
	if err := of.ar.RecoverFromCrash(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, journalFile(t, of.st)) || of.only().Status != "in_progress" {
		t.Fatalf("record changed on cancellation: %+v", of.only())
	}
}

// D-H 3: the parent is cancelled later, during artifact retirement (the stop of an
// artifact fails because of it). The artifact is not removed and the record is left
// unchanged.
func TestAmbiguousCancel_DuringArtifactRetirement_LeavesRecordUnchanged(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"), artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/n1/stop" {
			cancel()
			return failOnly(), true
		}
		return nil, false
	})
	before := journalFile(t, of.st)
	if err := of.ar.RecoverFromCrash(ctx); err != nil {
		t.Fatal(err)
	}
	if n := of.count("DELETE", "/containers/n1"); n != 0 {
		t.Fatalf("removal issued after cancellation (%d)", n)
	}
	if !bytes.Equal(before, journalFile(t, of.st)) || of.only().Status != "in_progress" {
		t.Fatalf("record changed on cancellation: %+v", of.only())
	}
}

// D-H, explicit: a parent context that is already done when recovery reaches this
// record leaves it unchanged (before A-06b the failed inspect was read as "original
// missing" and the record was escalated).
func TestDH_CancelledParent_LeavesJournalBackedRecordUnchanged(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"))
	of := newObsRec(t, d, "o1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := journalFile(t, of.st)
	if err := of.ar.RecoverFromCrash(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, journalFile(t, of.st)) || of.only().Status != "in_progress" {
		t.Fatalf("record changed: %+v", of.only())
	}
	if m := of.mutationCalls(); len(m) != 0 {
		t.Fatalf("mutations %v", m)
	}
}

// N21 is UNCHANGED: inside executeRollback a cancellation-caused error is handled like
// every other error (best-effort undo, then escalate). It does NOT leave the record
// unchanged. intent_rollback is durably recorded before the first mutation.
func TestN21_CancellationInsideExecuteRollback_StillEscalates(t *testing.T) {
	d := newFakeDaemon(n21Original(false), n21Candidate(true, "healthy"), healthy("b1", "unrelated"))
	of := newObsRec(t, d, "-")
	of.ar.AutomaticRollback = true
	of.ar.PreviousVersion = prevStub(true)
	n21Journal(t, of.recFixture, rotation.TrReplacementStarted)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var transitionAtStop string
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		if call == "POST /containers/c1/stop" {
			transitionAtStop = of.record(n21RID).Transition
			cancel()
			return failOnly(), true
		}
		return nil, false
	})
	if err := of.ar.RecoverFromCrash(ctx); err != nil {
		t.Fatal(err)
	}
	if transitionAtStop != rotation.TrIntentRollback {
		t.Fatalf("intent_rollback not durable before the first mutation: %q", transitionAtStop)
	}
	rec := of.record(n21RID)
	if rec.Status != "critical_error" || !strings.Contains(rec.ErrorMessage, "automatic rollback failed at 'stop the unverified replacement'") {
		t.Fatalf("N21 must escalate a cancellation-caused error: status %s msg %q", rec.Status, rec.ErrorMessage)
	}
	if n := of.count("DELETE", ""); n != 0 {
		t.Fatalf("rollback deleted something (%d)", n)
	}
}

func lastIndexOf(events []string, want string) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i] == want {
			return i
		}
	}
	return -1
}

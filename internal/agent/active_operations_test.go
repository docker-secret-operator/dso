package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/pkg/api"
	"go.uber.org/zap"
)

// activeRig is a live operation of the running process over the fake daemon.
func activeRig(t *testing.T) (*AgentServer, *fakeDaemon, *StateTracker) {
	t.Helper()
	old := interruptSettleTimeout
	interruptSettleTimeout = 3 * time.Second
	t.Cleanup(func() { interruptSettleTimeout = old })
	s, d, e := interruptRig(t, false)
	e.StateTracker.active.begin(n21RID)
	return s, d, e.StateTracker
}

func journal(st *StateTracker, tr string) error {
	return st.Record(context.Background(), rotation.JournalEvent{RotationID: n21RID, Transition: tr, OriginalIDs: []string{"o1"}})
}

// worker plays the executing strategy: it asks to take the next step and settles when refused or told to.
func worker(st *StateTracker, tr string, result chan<- error) {
	go func() {
		for i := 0; i < 600; i++ {
			st.active.mu.Lock()
			op := st.active.ops[n21RID]
			cancelled := op != nil && op.cancel
			st.active.mu.Unlock()
			if cancelled {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		result <- journal(st, tr)
		st.active.settle(n21RID)
	}()
}

func TestInterruptActive_CancelledBeforeAnyChange(t *testing.T) {
	s, d, st := activeRig(t)
	before := d.snapshot()
	result := make(chan error, 1)
	worker(st, rotation.TrIntentCreateCandidate, result)
	resp := interrupt(t, s, n21RID)
	if err := <-result; !errors.Is(err, ErrOperationInterrupted) {
		t.Fatal(err)
	}
	if !resp.Cancelled || !resp.Resolved || !strings.Contains(resp.Reason, "before any change") {
		t.Fatalf("%+v", resp)
	}
	untouched(t, d, before) // recovery did not run beside or instead of the worker
}

func TestInterruptActive_AfterEarlierStepsIsNotReportedAsRollback(t *testing.T) {
	s, d, st := activeRig(t)
	if err := journal(st, rotation.TrIntentRenameOriginal); err != nil {
		t.Fatal(err)
	}
	before := d.snapshot()
	result := make(chan error, 1)
	worker(st, rotation.TrIntentStopOriginal, result)
	resp := interrupt(t, s, n21RID)
	<-result
	if !resp.Cancelled || resp.Resolved || !strings.Contains(resp.Reason, "not a confirmed rollback") {
		t.Fatalf("%+v", resp)
	}
	untouched(t, d, before)
}

func TestInterruptActive_CleanupAndRollbackAreNeverRefused(t *testing.T) {
	_, _, st := activeRig(t)
	st.active.requestCancel(n21RID)
	for _, tr := range []string{rotation.TrIntentRollback, rotation.TrIntentCleanup} {
		if err := st.active.admit(n21RID, tr); err != nil {
			t.Fatal(tr, err)
		}
	}
	for tr := range forwardIntents {
		if err := st.active.admit(n21RID, tr); !errors.Is(err, ErrOperationInterrupted) {
			t.Fatal(tr, err)
		}
	}
	if err := st.active.admit("rot-00000000000000aa", rotation.TrIntentStopOriginal); err != nil {
		t.Fatal("another operation was cancelled:", err)
	}
}

func TestInterruptActive_StepInProgressTimesOutAsUnknown(t *testing.T) {
	s, d, st := activeRig(t)
	interruptSettleTimeout = 100 * time.Millisecond
	before := d.snapshot()
	resp := interrupt(t, s, n21RID)
	if !resp.Cancelled || resp.Resolved || !strings.Contains(resp.Reason, "unknown") {
		t.Fatalf("%+v", resp)
	}
	untouched(t, d, before)
	// the accepted cancellation stays in force
	if err := journal(st, rotation.TrIntentStartReplacement); !errors.Is(err, ErrOperationInterrupted) {
		t.Fatal(err)
	}
}

func TestInterruptActive_ConcurrentRequestsAndStaleHandle(t *testing.T) {
	s, d, st := activeRig(t)
	interruptSettleTimeout = 300 * time.Millisecond
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted, busy := 0, 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var resp api.InterruptResponse
			err := s.InterruptOperation(&api.InterruptRequest{RotationID: n21RID}, &resp)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				busy++
			} else if resp.Cancelled {
				accepted++
			}
		}()
	}
	wg.Wait()
	if accepted == 0 || accepted+busy != 6 || len(d.started)+len(d.stopped) != 0 {
		t.Fatal(accepted, busy, d.started, d.stopped)
	}
	st.active.settle(n21RID)
	st.active.settle(n21RID) // settling twice is harmless
	st.active.begin(n21RID)  // a settled, cancelled identity is never active again
	if _, active := st.active.requestCancel(n21RID); active {
		t.Fatal("stale identity reused")
	}
}

// After a cancelled operation has settled, a second interruption hands it to the recovery engine.
func TestInterruptActive_SettledCancellationBecomesRecoverable(t *testing.T) {
	s, d, st := activeRig(t)
	result := make(chan error, 1)
	for _, tr := range []string{rotation.TrIntentStartReplacement} {
		if err := journal(st, tr); err != nil {
			t.Fatal(err)
		}
	}
	worker(st, rotation.TrIntentHandoff, result)
	if resp := interrupt(t, s, n21RID); resp.Resolved {
		t.Fatalf("%+v", resp)
	}
	<-result
	if len(d.started)+len(d.stopped) != 0 {
		t.Fatal("recovery ran during cancellation")
	}
	resp := interrupt(t, s, n21RID)
	if resp.Cancelled || !resp.Found {
		t.Fatalf("%+v", resp)
	}
	rbAssertRolledBack(t, d, true)
}

func TestInterruptActive_RegistryIsBounded(t *testing.T) {
	var r operationRegistry
	for i := 0; i < maxActiveOperations+10; i++ {
		r.begin(strings.Repeat("x", 1) + string(rune(0x4e00+i)))
	}
	if len(r.ops) != maxActiveOperations {
		t.Fatal(len(r.ops))
	}
}

// Cancellation accepted while the value is still being acquired: the strategy is never started and the
// operation settles.
func TestInterruptActive_BeforeDispatchStartsNothing(t *testing.T) {
	_, _, st := activeRig(t)
	started := false
	e := &TriggerEngine{StateTracker: st, Logger: zap.NewNop(),
		reloadFn: func(context.Context, string, func(error)) error { started = true; return nil }}
	op, ok := st.active.requestCancel(n21RID)
	if !ok {
		t.Fatal("not active")
	}
	err := e.dispatchManagedOperation(context.Background(), rotationOutcome{rotationID: n21RID, secretName: "db"}, nil)
	if !errors.Is(err, ErrOperationInterrupted) || started {
		t.Fatal(err, started)
	}
	select {
	case <-op.done:
	default:
		t.Fatal("not settled")
	}
	if blockedAt, changed := st.active.snapshot(op); blockedAt != beforeDispatch || changed {
		t.Fatal(blockedAt, changed)
	}
}

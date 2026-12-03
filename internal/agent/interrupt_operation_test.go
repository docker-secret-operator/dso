package agent

import (
	"strings"
	"sync"
	"testing"

	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// interruptRig journals one interrupted restart over the fake daemon. With restarted, the journal is
// re-read from disk, as after an agent restart; otherwise it is still owned by the "running" process.
func interruptRig(t *testing.T, restarted bool) (*AgentServer, *fakeDaemon, *TriggerEngine) {
	t.Helper()
	d := newFakeDaemon(n21Original(false), n21Candidate(true, "healthy"), healthy("b1", "unrelated"))
	f := rbFixture(t, d, true)
	n21Journal(t, f, rotation.TrReplacementStarted)
	st := f.st
	if restarted {
		var err error
		if st, err = NewStateTracker(f.st.stateDir, f.ar.logger); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
	}
	e := &TriggerEngine{Logger: f.ar.logger, StateTracker: st, DockerClient: f.ar.cli}
	e.tuneRecovery = func(ar *AutomaticRecovery) {
		ar.OwnerID, ar.Timings, ar.PreviousVersion = f.ar.OwnerID, f.ar.Timings, f.ar.PreviousVersion
	}
	return &AgentServer{Logger: f.ar.logger, Trigger: e}, d, e
}

func interrupt(t *testing.T, s *AgentServer, id string) api.InterruptResponse {
	t.Helper()
	var resp api.InterruptResponse
	if err := s.InterruptOperation(&api.InterruptRequest{RotationID: id}, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func untouched(t *testing.T, d *fakeDaemon, before map[string]snapshotCtr) {
	t.Helper()
	if !sameSnapshot(before, d.snapshot()) || len(d.started)+len(d.stopped)+len(d.removed) != 0 {
		t.Fatalf("the daemon was changed: started=%v stopped=%v removed=%v", d.started, d.stopped, d.removed)
	}
}

func TestInterruptOperation_RollsBackAnInheritedOperationOnce(t *testing.T) {
	s, d, _ := interruptRig(t, true)
	resp := interrupt(t, s, n21RID)
	if !resp.Found || !resp.Resolved || resp.Status != "recovered" {
		t.Fatalf("%+v", resp)
	}
	rbAssertRolledBack(t, d, true)
	again := interrupt(t, s, n21RID) // already settled: no second action
	if !again.Resolved || len(d.started) != 1 || len(d.stopped) != 1 {
		t.Fatalf("%+v started=%v stopped=%v", again, d.started, d.stopped)
	}
}

func TestInterruptOperation_NeverTouchesALiveOperation(t *testing.T) {
	s, d, _ := interruptRig(t, false)
	before := d.snapshot()
	resp := interrupt(t, s, n21RID)
	if !resp.Found || resp.Resolved || !strings.Contains(resp.Reason, "cannot be shown to have ended") {
		t.Fatalf("%+v", resp)
	}
	untouched(t, d, before)
}

func TestInterruptOperation_WrongOperationAndUnsettledStartupDoNothing(t *testing.T) {
	s, d, e := interruptRig(t, true)
	before := d.snapshot()
	if resp := interrupt(t, s, "rot-0000000000000bad"); resp.Found {
		t.Fatalf("%+v", resp)
	}
	e.guard = newJournalGuard(e.StateTracker)
	e.BeginStartup()
	if err := s.InterruptOperation(&api.InterruptRequest{RotationID: n21RID}, &api.InterruptResponse{}); err == nil {
		t.Fatal("ran beside startup recovery")
	}
	untouched(t, d, before)
}

func TestInterruptOperation_ConcurrentRequestsActOnce(t *testing.T) {
	s, d, _ := interruptRig(t, true)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.InterruptOperation(&api.InterruptRequest{RotationID: n21RID}, &api.InterruptResponse{})
		}()
	}
	wg.Wait()
	rbAssertRolledBack(t, d, true)
	if len(d.started) != 1 || len(d.stopped) != 1 {
		t.Fatalf("started=%v stopped=%v", d.started, d.stopped)
	}
}

// With no known previous version the engine must not roll back: the outcome is unresolved, the healthy
// workloads are preserved and nothing is redelivered.
func TestInterruptOperation_UncertainOutcomeIsReportedUnresolved(t *testing.T) {
	s, d, e := interruptRig(t, true)
	tune := e.tuneRecovery
	e.tuneRecovery = func(ar *AutomaticRecovery) { tune(ar); ar.PreviousVersion = prevStub(false) }
	resp := interrupt(t, s, n21RID)
	if resp.Resolved || resp.Status != "critical_error" || len(d.removed) != 0 {
		t.Fatalf("%+v removed=%v", resp, d.removed)
	}
}

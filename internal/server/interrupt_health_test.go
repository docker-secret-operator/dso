package server

import (
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/pkg/api"
	"go.uber.org/zap"
)

// interruptDuringHealth runs a manual rotation whose replacement health check is held, requests an interruption
// while it is held, proves (by a second request being refused as concurrent) that the first was accepted and
// is waiting, then lets the health check finish. It returns the first request's answer.
func interruptDuringHealth(t *testing.T, strategy string) (api.InterruptResponse, *dockerCalls, *agent.TriggerEngine) {
	t.Helper()
	s, ts, calls := rotationFixtureOpts(t, "health-gated", rotationOpts{strategy: strategy})
	eng := wireEngine(t, s)
	srv := &agent.AgentServer{Logger: zap.NewNop(), Trigger: eng}
	postRotate(t, ts)
	waitFor(t, "the replacement was started and its health is awaited", func() bool {
		return calls.countReq("POST", "/containers/new-1/start") > 0 && calls.countReq("GET", "/containers/new-1/json") > 0
	})
	waitFor(t, "the operation is registered as active", func() bool { return len(eng.StateTracker.ActiveOperations()) == 1 })
	rid := eng.StateTracker.ActiveOperations()[0]

	type answer struct {
		resp api.InterruptResponse
		err  error
	}
	first := make(chan answer, 1)
	go func() {
		for {
			var r api.InterruptResponse
			err := srv.InterruptOperation(&api.InterruptRequest{RotationID: rid}, &r)
			// the probe below may hold the single slot for an instant: that refusal is not an answer
			if err != nil && strings.Contains(err.Error(), "another interruption is in progress") {
				time.Sleep(time.Millisecond)
				continue
			}
			first <- answer{r, err}
			return
		}
	}()
	// While the first request is in its (bounded) wait, any other request is refused as concurrent. Probing with
	// an identity that does not exist is therefore a safe proof that the cancellation was accepted: it never
	// waits itself, and a free slot just answers "not found".
	const stranger = "rot-00000000000000cd"
	waitFor(t, "the first interruption to be waiting", func() bool {
		var r api.InterruptResponse
		err := srv.InterruptOperation(&api.InterruptRequest{RotationID: stranger}, &r)
		if err == nil && (r.Found || r.Cancelled) {
			t.Fatalf("an unrelated identity reached an operation: %+v", r)
		}
		return err != nil && strings.Contains(err.Error(), "another interruption is in progress")
	})
	// the same refusal covers a second request for the active operation: recovery cannot start beside it
	var concurrent api.InterruptResponse
	if err := srv.InterruptOperation(&api.InterruptRequest{RotationID: rid}, &concurrent); err == nil || concurrent.Resolved || concurrent.Cancelled {
		t.Fatalf("a concurrent request was served: %v %+v", err, concurrent)
	}
	calls.openHealth()
	select {
	case a := <-first:
		if a.err != nil {
			t.Fatal(a.err)
		}
		return a.resp, calls, eng
	case <-time.After(30 * time.Second):
		t.Fatal("the interruption never settled")
		return api.InterruptResponse{}, nil, nil
	}
}

// Rolling: the interruption lands during health verification. The candidate may not be swapped in, it is
// discarded, and the original is untouched. The answer is a cancellation after earlier steps, never a rollback.
func TestInterruptActive_RollingHealthVerification(t *testing.T) {
	resp, calls, eng := interruptDuringHealth(t, "rolling")
	if !resp.Cancelled || resp.Resolved || !strings.Contains(resp.Reason, "not a confirmed rollback") || (!strings.Contains(resp.Reason, "intent_handoff") && !strings.Contains(resp.Reason, "intent_swap")) {
		t.Fatalf("%+v", resp)
	}
	waitFor(t, "the candidate discarded", func() bool { return calls.countReq("DELETE", "/containers/new-1") > 0 })
	for _, forbidden := range []struct{ method, path string }{
		{"DELETE", "/containers/orig-1"}, {"POST", "/containers/orig-1/stop"}, {"POST", "/containers/orig-1/rename"},
	} {
		if calls.countReq(forbidden.method, forbidden.path) != 0 {
			t.Fatalf("the original was touched: %s %s", forbidden.method, forbidden.path)
		}
	}
	waitFor(t, "the operation to leave the registry", func() bool { return len(eng.StateTracker.ActiveOperations()) == 0 })
}

// Restart: the health wait cannot be cancelled and then runs into cleanup. The answer must not claim that the
// wait was stopped: the operation ended first (or only the later steps were refused), and the original was
// replaced exactly as in an uninterrupted restart.
func TestInterruptActive_RestartHealthWaitIsNotClaimedStopped(t *testing.T) {
	resp, calls, _ := interruptDuringHealth(t, "restart")
	if strings.Contains(strings.ToLower(resp.Reason), "health") && strings.Contains(strings.ToLower(resp.Reason), "stopped") {
		t.Fatalf("claims the health check was stopped: %+v", resp)
	}
	if resp.Resolved && !strings.Contains(resp.Reason, "ended before the cancellation") && !strings.Contains(resp.Reason, "before any change") {
		t.Fatalf("%+v", resp)
	}
	waitFor(t, "cleanup completes", func() bool { return calls.countReq("DELETE", "/containers/orig-1") > 0 })
	if calls.count("/containers/create") != 1 {
		t.Fatalf("a second replacement was created (%d)", calls.count("/containers/create"))
	}
}

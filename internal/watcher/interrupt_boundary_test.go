package watcher

import (
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/rotation"
)

// An accepted interruption refuses a forward step at its write-ahead intent (OD-D45). Whichever step of a
// restart is refused, the original container is kept: never deleted, given its name back if it was renamed and
// started again if it was stopped, and the refused action is not performed.
func TestInterruptedRestart_EveryForwardBoundaryKeepsTheOriginal(t *testing.T) {
	for _, step := range []string{
		rotation.TrIntentRenameOriginal, rotation.TrIntentCreateCandidate, rotation.TrIntentStopOriginal,
		rotation.TrIntentStartReplacement, rotation.TrIntentDeliverSecrets, rotation.TrIntentReleaseGate,
	} {
		t.Run(step, func(t *testing.T) {
			old := rollbackRetryUnit
			rollbackRetryUnit = time.Millisecond
			t.Cleanup(func() { rollbackRetryUnit = old })
			g := newRestartRig(t)
			g.j.failOn = step
			g.r.Journal = g.j
			if err := waitOutcome(t, g.r, "db"); err == nil {
				t.Fatalf("an interrupted rotation reported success (journal %v)", g.j.transitions())
			}
			d := g.d
			if d.calls("DELETE /v1.24/containers/orig-1") != 0 {
				t.Fatalf("the original was deleted: %v", d.log)
			}
			renames, stops, starts := d.calls("/containers/orig-1/rename"), d.calls("/containers/orig-1/stop"), d.calls("/containers/orig-1/start")
			switch step {
			case rotation.TrIntentRenameOriginal:
				if renames+stops != 0 || d.calls("/containers/create") != 0 {
					t.Fatalf("something changed: %v", d.log)
				}
			default:
				if renames < 2 {
					t.Fatalf("the original did not get its name back: %v", d.log)
				}
			}
			if stops > 0 && starts == 0 {
				t.Fatalf("the stopped original was not started again: %v", d.log)
			}
			switch step {
			case rotation.TrIntentCreateCandidate:
				if d.calls("/containers/create") != 0 {
					t.Fatalf("a candidate was created: %v", d.log)
				}
			case rotation.TrIntentStopOriginal:
				if stops != 0 {
					t.Fatalf("the original was stopped: %v", d.log)
				}
			case rotation.TrIntentStartReplacement:
				if d.calls("/containers/new-1/start") != 0 {
					t.Fatalf("the replacement was started: %v", d.log)
				}
			case rotation.TrIntentDeliverSecrets:
				for _, e := range g.gate.eventList() {
					if len(e) >= 6 && e[:6] == "inject" {
						t.Fatalf("a secret was delivered: %v", g.gate.eventList())
					}
				}
			case rotation.TrIntentReleaseGate:
				if g.gate.has("release:/run/secrets/dso") {
					t.Fatal("the gate was released")
				}
			}
		})
	}
}

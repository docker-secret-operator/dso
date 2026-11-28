package watcher

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// Re-delivery is a new secret release: refused while the audit mode does not admit Critical operations.
func TestAdmissionBarrier_GateRedelivery(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Seal()
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	r, gate := redeliveryRig(t)
	if err := r.handleContainerEvent(t.Context(), gatedStartEvent("app-1", true)); err != nil {
		t.Fatal(err)
	}
	if ev := gate.eventList(); indexOf(ev, "inject:/run/secrets/dso") >= 0 || indexOf(ev, "release:/run/secrets/dso") >= 0 {
		t.Fatalf("secrets delivered during a refusing mode: %v", ev)
	}
}

package agent

import (
	"errors"
	"testing"
)

// resolveCriticalAsOperator stands in for an operator resolving an operation that is
// critical_error (A-06a, S4a). The public writers no longer lift a critical_error
// record, so this helper first proves that MarkRecoveredRecord refuses it
// (ErrCriticalNotRecoverable) and leaves the record unchanged, then lifts it through
// the private verified-recovery path, the only writer permitted to do so. Every
// failure is fatal: a test that used to ignore the writer's error now asserts it.
func resolveCriticalAsOperator(t testing.TB, st *StateTracker, rec *RotationState) {
	t.Helper()
	if rec == nil {
		t.Fatal("resolveCriticalAsOperator: no record")
		return // Fatal does not return; static analysis cannot know that for testing.TB
	}
	if rec.Status != "critical_error" {
		t.Fatalf("resolveCriticalAsOperator: record %q is %s, want critical_error", rec.RotationID, rec.Status)
	}
	if err := st.MarkRecoveredRecord(rec); !errors.Is(err, ErrCriticalNotRecoverable) {
		t.Fatalf("public MarkRecoveredRecord over critical_error %q = %v, want ErrCriticalNotRecoverable", rec.RotationID, err)
	}
	if fresh := st.recordByID(rec.RotationID); fresh != nil && fresh.Status != "critical_error" {
		t.Fatalf("a refused public write changed record %q to %s", rec.RotationID, fresh.Status)
	}
	if err := st.markRecoveredByRecovery(rec); err != nil {
		t.Fatalf("verified recovery path could not resolve %q: %v", rec.RotationID, err)
	}
}

// guardStatusOf returns the live status of rotationID (test-only read).
func guardStatusOf(t testing.TB, st *StateTracker, rotationID string) string {
	t.Helper()
	r := st.recordByID(rotationID)
	if r == nil {
		t.Fatalf("no record %q", rotationID)
		return "" // unreachable, as above
	}
	return r.Status
}

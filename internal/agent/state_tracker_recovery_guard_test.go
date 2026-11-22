package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

// A-06a (S4a): the public recovery writers never lift a critical_error record; only the
// private verified-recovery path used by AutomaticRecovery does.

func guardTracker(t *testing.T) (*StateTracker, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := NewStateTracker(dir, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	return st, dir
}

// guardCritical creates rotationID (provider p, secret s, container c-<id>) and
// escalates it to critical_error.
func guardCritical(t *testing.T, st *StateTracker, rotationID string) {
	t.Helper()
	if err := st.StartRotationWithID(rotationID, "p", "s", "c-"+rotationID, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCriticalErrorID(rotationID, "operator needed"); err != nil {
		t.Fatal(err)
	}
}

func journalBytes(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "rotations.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecoveryGuard_PublicWritersRefuseCriticalError(t *testing.T) {
	writers := map[string]func(st *StateTracker) error{
		"MarkRecoveredID":     func(st *StateTracker) error { return st.MarkRecoveredID("r1") },
		"MarkRecovered":       func(st *StateTracker) error { return st.MarkRecovered("p", "s", "c-r1") },
		"MarkRecoveredRecord": func(st *StateTracker) error { return st.MarkRecoveredRecord(st.recordByID("r1")) },
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			st, dir := guardTracker(t)
			guardCritical(t, st, "r1")
			before := journalBytes(t, dir)
			if err := write(st); !errors.Is(err, ErrCriticalNotRecoverable) {
				t.Fatalf("%s over critical_error = %v, want ErrCriticalNotRecoverable", name, err)
			}
			if got := guardStatusOf(t, st, "r1"); got != "critical_error" {
				t.Fatalf("status = %s, want critical_error", got)
			}
			if r := st.recordByID("r1"); r.ErrorMessage != "operator needed" {
				t.Fatalf("error message changed: %q", r.ErrorMessage)
			}
			if !bytes.Equal(before, journalBytes(t, dir)) {
				t.Fatal("a refused write changed the persisted journal")
			}
			// The refusal survives a restart: the persisted record is still critical_error.
			st2, err := NewStateTracker(dir, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			if got := guardStatusOf(t, st2, "r1"); got != "critical_error" {
				t.Fatalf("persisted status = %s, want critical_error", got)
			}
		})
	}
}

// A stale or caller-edited snapshot must not bypass the guard: it reads the live record.
func TestRecoveryGuard_StaleSnapshotCannotBypass(t *testing.T) {
	t.Run("snapshot taken before escalation", func(t *testing.T) {
		st, _ := guardTracker(t)
		if err := st.StartRotationWithID("r1", "p", "s", "c-r1", ""); err != nil {
			t.Fatal(err)
		}
		stale := st.recordByID("r1") // in_progress
		if err := st.MarkCriticalErrorID("r1", "operator needed"); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkRecoveredRecord(stale); !errors.Is(err, ErrCriticalNotRecoverable) {
			t.Fatalf("stale snapshot = %v, want ErrCriticalNotRecoverable", err)
		}
		if stale.Status != "in_progress" {
			t.Fatalf("the caller's snapshot was modified: %s", stale.Status)
		}
		if got := guardStatusOf(t, st, "r1"); got != "critical_error" {
			t.Fatalf("status = %s", got)
		}
	})
	t.Run("caller rewrote the snapshot status", func(t *testing.T) {
		st, _ := guardTracker(t)
		guardCritical(t, st, "r1")
		forged := st.recordByID("r1")
		forged.Status = "in_progress"
		if err := st.MarkRecoveredRecord(forged); !errors.Is(err, ErrCriticalNotRecoverable) {
			t.Fatalf("forged snapshot = %v, want ErrCriticalNotRecoverable", err)
		}
		if got := guardStatusOf(t, st, "r1"); got != "critical_error" {
			t.Fatalf("status = %s", got)
		}
	})
}

// The guard is narrow: non-critical records are still resolved by the public writers.
func TestRecoveryGuard_PublicWritersStillResolveNonCritical(t *testing.T) {
	for _, status := range []string{"in_progress", "rollback_required"} {
		writers := map[string]func(st *StateTracker) error{
			"MarkRecoveredID":     func(st *StateTracker) error { return st.MarkRecoveredID("r1") },
			"MarkRecovered":       func(st *StateTracker) error { return st.MarkRecovered("p", "s", "c-r1") },
			"MarkRecoveredRecord": func(st *StateTracker) error { return st.MarkRecoveredRecord(st.recordByID("r1")) },
		}
		for name, write := range writers {
			t.Run(status+"/"+name, func(t *testing.T) {
				st, _ := guardTracker(t)
				if err := st.StartRotationWithID("r1", "p", "s", "c-r1", ""); err != nil {
					t.Fatal(err)
				}
				if status == "rollback_required" {
					if err := st.MarkRollbackID("r1"); err != nil {
						t.Fatal(err)
					}
				}
				if err := write(st); err != nil {
					t.Fatalf("%s over %s: %v", name, status, err)
				}
				if got := guardStatusOf(t, st, "r1"); got != "recovered" {
					t.Fatalf("status = %s, want recovered", got)
				}
			})
		}
	}
}

// The private verified path lifts critical_error, keeps compare-and-set, and updates the
// caller's snapshot only after the commit.
func TestRecoveryGuard_VerifiedRecoveryPath(t *testing.T) {
	t.Run("lifts critical_error", func(t *testing.T) {
		st, dir := guardTracker(t)
		guardCritical(t, st, "r1")
		snap := st.recordByID("r1")
		if err := st.markRecoveredByRecovery(snap); err != nil {
			t.Fatal(err)
		}
		if snap.Status != "recovered" || guardStatusOf(t, st, "r1") != "recovered" {
			t.Fatalf("snapshot %s, live %s", snap.Status, guardStatusOf(t, st, "r1"))
		}
		st2, err := NewStateTracker(dir, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if got := guardStatusOf(t, st2, "r1"); got != "recovered" {
			t.Fatalf("persisted status = %s", got)
		}
	})
	t.Run("stale snapshot still refused", func(t *testing.T) {
		st, _ := guardTracker(t)
		if err := st.StartRotationWithID("r1", "p", "s", "c-r1", ""); err != nil {
			t.Fatal(err)
		}
		stale := st.recordByID("r1")
		if err := st.CompleteRotationID("r1"); err != nil {
			t.Fatal(err)
		}
		if err := st.markRecoveredByRecovery(stale); err == nil {
			t.Fatal("a stale snapshot was accepted by the verified path")
		}
		if got := guardStatusOf(t, st, "r1"); got != "completed" {
			t.Fatalf("status = %s, want completed", got)
		}
	})
	t.Run("unknown record", func(t *testing.T) {
		st, _ := guardTracker(t)
		if err := st.markRecoveredByRecovery(&RotationState{RotationID: "nope"}); err == nil {
			t.Fatal("an unknown record was resolved")
		}
	})
}

// Unknown identities keep their existing errors (the guard does not mask them).
func TestRecoveryGuard_LookupErrorsUnchanged(t *testing.T) {
	st, _ := guardTracker(t)
	if err := st.MarkRecoveredID("nope"); !errors.Is(err, ErrRotationNotFound) {
		t.Fatalf("MarkRecoveredID unknown = %v", err)
	}
	if err := st.MarkRecovered("p", "s", "none"); err != nil {
		t.Fatalf("MarkRecovered unknown triple = %v, want nil (unchanged)", err)
	}
}

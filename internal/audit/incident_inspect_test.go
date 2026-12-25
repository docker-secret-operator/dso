//go:build unix

package audit

import (
	"path/filepath"
	"testing"
)

// TestInspectIncident_OpenIncidentIsReportedWithAckableIDs covers the main path: an open incident is reported
// with exactly the (id, lifecycle) pair AcknowledgeIncident requires, and no last-ack is reported yet.
func TestInspectIncident_OpenIncidentIsReportedWithAckableIDs(t *testing.T) {
	dir, p, id := openIncident(t)
	before := snapshotFiles(t, dir)

	open, lastAck, err := InspectIncident(p)
	if err != nil {
		t.Fatalf("InspectIncident: %v", err)
	}
	if open == nil || open.ID != id {
		t.Fatalf("got open=%+v, want incident id %s", open, id)
	}
	if lastAck != nil {
		t.Fatalf("got lastAck=%+v, want none before any acknowledgment", lastAck)
	}
	requireUnchanged(t, dir, before) // inspection itself must not have written anything

	// Confirms the test's premise: this is the same (id, lifecycle) acknowledgeIncident would require.
	if err := acknowledgeIncident(p, open.ID, open.Lifecycle, asRoot); err != nil {
		t.Fatalf("ack with inspected IDs: %v", err)
	}
}

// TestInspectIncident_NoOpenIncidentOnAFreshLedger covers the common case: a newly initialized ledger has no
// incident and no prior acknowledgment.
func TestInspectIncident_NoOpenIncidentOnAFreshLedger(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	if err := InitializeLedger(p); err != nil {
		t.Fatalf("InitializeLedger: %v", err)
	}
	open, lastAck, err := InspectIncident(p)
	if err != nil {
		t.Fatalf("InspectIncident: %v", err)
	}
	if open != nil {
		t.Fatalf("got open=%+v, want none on a fresh ledger", open)
	}
	if lastAck != nil {
		t.Fatalf("got lastAck=%+v, want none on a fresh ledger", lastAck)
	}
}

// TestInspectIncident_MissingLedgerReportsNothingOpen covers a ledger that was never initialized at this path:
// there is no marker to read, so there is nothing to inspect -- not an error.
func TestInspectIncident_MissingLedgerReportsNothingOpen(t *testing.T) {
	dir := ownedDir(t)
	open, lastAck, err := InspectIncident(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("InspectIncident on a never-initialized ledger: %v", err)
	}
	if open != nil || lastAck != nil {
		t.Fatalf("got open=%+v lastAck=%+v, want both nil", open, lastAck)
	}
}

// TestInspectIncident_NeverTakesTheExclusiveLock covers the property distinguishing it from AcknowledgeIncident:
// it must succeed even while a writer holds the ledger's exclusive lock (a live agent).
func TestInspectIncident_NeverTakesTheExclusiveLock(t *testing.T) {
	dir, p, _ := openIncident(t) // openIncident's own sink is already closed (abandon); open a second, live one
	d2, err := openWith(p, openOptions{})
	if err != nil {
		t.Fatalf("opening a live writer over the same ledger: %v", err)
	}
	defer func() { _ = d2.Close() }()

	before := snapshotFiles(t, dir)
	if _, _, err := InspectIncident(p); err != nil {
		t.Fatalf("InspectIncident while a writer holds the lock: %v", err)
	}
	requireUnchanged(t, dir, before)
}

// After a restart the incident began in an older writer lifecycle than the one 'audit ack' must name. What
// inspection reports has to be accepted by acknowledgment, or the operator cannot clear a crash.
func TestInspectIncident_IDsAreAcknowledgeableAfterARestart(t *testing.T) {
	_, p, _ := openIncident(t)
	d := plainOpen(t, p)
	must(t, d.Close())
	open, _, err := InspectIncident(p)
	must(t, err)
	if open == nil {
		t.Fatal("no open incident")
	}
	must(t, acknowledgeIncident(p, open.ID, open.Lifecycle, asRoot))
}

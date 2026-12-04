//go:build unix

package audit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// H2-C-R1: findings F01 (bounded incident persistence), F03 (ack preflight), F04 (persistent torn-tail
// incident), F05 (reserved events), F06 (periodic marker verification).

// ---- F01 -------------------------------------------------------------------------------------------

// markerGate blocks the state-file step "fsync_tmp" while armed.
type markerGate struct {
	armed   chan struct{} // closed to arm
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newMarkerGate() *markerGate {
	return &markerGate{armed: make(chan struct{}), entered: make(chan struct{}, 64), release: make(chan struct{})}
}

func (g *markerGate) hook(step string) error {
	select {
	case <-g.armed:
	default:
		return nil
	}
	if step == "fsync_tmp" {
		g.entered <- struct{}{}
		<-g.release
	}
	return nil
}

func (g *markerGate) free() { g.once.Do(func() { close(g.release) }) }

func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s blocked", what)
	}
}

func blockedMarkerEnv(t *testing.T, opts RecorderOptions) (*recEnv, *markerGate, string) {
	t.Helper()
	g := newMarkerGate()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	sink, err := openWith(p, openOptions{fsFault: g.hook})
	must(t, err)
	gs := &gatedSync{File: sink.f.(*os.File), entered: make(chan struct{}, 4096), release: make(chan struct{})}
	sink.f = gs
	rec, err := NewRecorder(sink, opts)
	must(t, err)
	e := &recEnv{sink: sink, rec: rec, g: gs, p: p}
	t.Cleanup(func() {
		gs.free()
		g.free()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rec.Close(ctx)
		_ = sink.Close()
	})
	rec.Start()
	return e, g, dir
}

func TestF01R1_BlockedMarkerNeverBlocksCriticalTimeoutProtectiveSubmissionOrRecorderShutdown(t *testing.T) {
	e, g, dir := blockedMarkerEnv(t, RecorderOptions{ProtectiveCap: 1})
	e.g.blocking.Store(true) // ledger fsync blocks
	close(g.armed)           // marker fsync blocks too
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	within(t, "critical timeout", func() {
		if r := e.rec.RecordCritical(ctx, evCrit("c")); r.Outcome != OutcomeUnknown {
			t.Errorf("%+v", r)
		}
	})
	// immediate publication, durability pending, nothing claimed durable
	st := e.sink.status()
	if st.State != StateDegraded || st.Healthy || !st.IncidentPending || st.IncidentDurable {
		t.Fatalf("%+v", st)
	}
	<-g.entered // the single worker is now stuck in the marker fsync
	within(t, "protective submissions", func() {
		if a := e.rec.Enqueue(evProt("p1")); a != AdmissionAdmitted {
			t.Errorf("%v", a)
		}
		for i := 0; i < 50; i++ {
			if a := e.rec.Enqueue(evProt("overflow")); a != AdmissionOverflow {
				t.Errorf("%v", a)
				return
			}
		}
		_ = e.rec.Enqueue(Event{Kind: "mystery", User: "u", Status: "s"})
		_ = e.rec.Enqueue(Event{Kind: "auth_logout", User: strings.Repeat("x", 600), Status: "success"})
		_ = e.sink.status()
	})
	within(t, "recorder shutdown", func() {
		c, cc := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cc()
		if err := e.rec.Close(c); !errors.Is(err, ErrRecorderShutdownPending) {
			t.Errorf("%v", err)
		}
	})
	if m := readMarkerFile(t, dir); m.Incident != nil {
		t.Fatal("the marker cannot be written yet")
	}
	if e.sink.status().IncidentDurable {
		t.Fatal("durability claimed while the write is blocked")
	}
	g.free()
	e.sink.waitPersist()
	st = e.sink.status()
	if !st.IncidentDurable || st.IncidentPending {
		t.Fatalf("%+v", st)
	}
	if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.ID != st.IncidentID {
		t.Fatalf("%+v", m)
	}
}

func TestF01R1_BlockedMarkerMutexNeverBlocksNotifications(t *testing.T) {
	d, dir, _ := h1aSink(t)
	d.mkMu.Lock()
	within(t, "notifications while the marker mutex is held", func() {
		d.noteDropped(ClassProtective, ReasonQueueOverflow)
		d.noteUnknown(ClassCritical, ReasonDeadline)
		d.noteLostUnclassified(ReasonUnclassified)
		d.noteRejected()
		_ = d.status()
	})
	if st := d.status(); st.State != StateDegraded || !st.IncidentPending || st.IncidentDurable {
		d.mkMu.Unlock()
		t.Fatalf("publication must be immediate, durability pending: %+v", st)
	}
	d.mkMu.Unlock()
	d.waitPersist()
	if st := d.status(); !st.IncidentDurable || readMarkerFile(t, dir).Incident == nil {
		t.Fatalf("%+v", st)
	}
}

func TestF01R1_SeverityEscalationWhileBlockedConvergesToTheLatestStateOnce(t *testing.T) {
	g := newMarkerGate()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{fsFault: g.hook})
	must(t, err)
	t.Cleanup(func() { g.free(); _ = d.Close() })
	close(g.armed)
	d.noteDropped(ClassProtective, ReasonQueueOverflow) // degraded
	<-g.entered                                         // degraded write in progress
	within(t, "escalation while blocked", func() {
		for i := 0; i < 100; i++ {
			d.noteUnknown(ClassCritical, ReasonDeadline)
		}
		d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") })
	})
	if st := d.status(); st.State != StateBroken || !st.IncidentPending {
		t.Fatalf("%+v", st)
	}
	g.free()
	d.waitPersist()
	st := d.status()
	m := readMarkerFile(t, dir)
	if !st.IncidentDurable || m.Incident.Severity != sevBroken || m.Incident.ID != st.IncidentID || m.Incident.Reason != ReasonQueueOverflow {
		t.Fatalf("late completion must not overwrite newer state; first cause kept: %+v %+v", st, m.Incident)
	}
}

func TestF01R1_SinkCloseNeverClosesDescriptorsUnderAnActivePersistence(t *testing.T) {
	g := newMarkerGate()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{fsFault: g.hook})
	must(t, err)
	close(g.armed)
	d.noteDropped(ClassProtective, ReasonQueueOverflow)
	<-g.entered
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while the worker was still writing", err)
	case <-time.After(100 * time.Millisecond):
	}
	if st := d.status(); !st.Owned || st.Closed {
		t.Fatalf("descriptors must stay open: %+v", st)
	}
	g.free()
	must(t, <-closed)
	if m := readMarkerFile(t, dir); m.Incident == nil {
		t.Fatal("the pending incident was lost by Close")
	}
}

func TestF01R1_WorkerIsSingleAndBounded(t *testing.T) {
	d, _, _ := h1aSink(t)
	for i := 0; i < 5000; i++ {
		d.noteDropped(ClassProtective, ReasonQueueOverflow)
		d.requestPersist()
	}
	d.waitPersist()
	if len(d.pWake) > 1 || cap(d.pWake) != 1 {
		t.Fatalf("the persistence queue must be a single coalescing slot")
	}
}

// ---- F03: side-effect-free acknowledgment preflight --------------------------------------------------

func TestF03R1_RefusedAcknowledgmentChangesNothingOnDisk(t *testing.T) {
	other := strings.Repeat("e", 32)
	cases := map[string]func(t *testing.T) (dir, p, id string, want error){
		"wrong id": func(t *testing.T) (string, string, string, error) {
			dir, p, _ := openIncident(t)
			return dir, p, other, ErrIncidentMismatch
		},
		"no open incident": func(t *testing.T) (string, string, string, error) {
			d, dir, p := h1aSink(t)
			must(t, d.Close())
			return dir, p, other, ErrNoSuchIncident
		},
		"missing ledger": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			must(t, os.Remove(p))
			return dir, p, id, ErrAuditMissingLedger
		},
		"missing marker": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			must(t, os.Remove(filepath.Join(dir, stateFileName)))
			return dir, p, id, ErrAuditNotInitialized
		},
		"missing both": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			must(t, os.Remove(filepath.Join(dir, stateFileName)))
			must(t, os.Remove(p))
			return dir, p, id, ErrAuditNotInitialized
		},
		"uninitialized directory": func(t *testing.T) (string, string, string, error) {
			dir := ownedDir(t)
			return dir, filepath.Join(dir, "audit.jsonl"), other, ErrAuditNotInitialized
		},
		"legacy ledger without marker": func(t *testing.T) (string, string, string, error) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			must(t, os.WriteFile(p, []byte(goldenLedger(2)), 0o600))
			must(t, os.WriteFile(filepath.Join(dir, lockFileName), nil, 0o600))
			return dir, p, other, ErrAuditNotInitialized
		},
		"torn tail": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			appendRaw(t, p, `{"seq":9,"time"`)
			return dir, p, id, ErrAuditNeedsStartup
		},
		"pending schema activation": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			m := readMarkerFile(t, dir)
			m.Schema = markerSchema{2, "pending"}
			writeMarkerFile(t, dir, m)
			return dir, p, id, ErrAuditNeedsStartup
		},
		"corrupt marker": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			must(t, os.WriteFile(filepath.Join(dir, stateFileName), []byte("{"), 0o600))
			return dir, p, id, ErrAuditMarker
		},
		"stale temporary files survive": func(t *testing.T) (string, string, string, error) {
			dir, p, _ := openIncident(t)
			must(t, os.WriteFile(filepath.Join(dir, stateTmpName), []byte("x"), 0o600))
			must(t, os.WriteFile(filepath.Join(dir, tailTmpName), []byte("y"), 0o600))
			return dir, p, other, ErrIncidentMismatch
		},
		"running writer": func(t *testing.T) (string, string, string, error) {
			dir, p, id := openIncident(t)
			openClean(t, p)
			return dir, p, id, ErrAuditLocked
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			dir, p, id, want := mk(t)
			before := snapshotFiles(t, dir)
			if err := ackAs(p, id, asRoot); !errors.Is(err, want) {
				t.Fatalf("got %v want %v", err, want)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatalf("a refused acknowledgment changed the state directory: %v -> %v", keys(before), keys(snapshotFiles(t, dir)))
			}
			before = snapshotFiles(t, dir)
			if err := ackAs(p, id, ackOptions{euid: func() int { return 1000 }}); !errors.Is(err, ErrNotAuthorized) {
				t.Fatal(err)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatal("non-root changed state")
			}
		})
	}
	// a directory that does not exist is never created
	parent := ownedDir(t)
	missing := filepath.Join(parent, "nope", "audit.jsonl")
	if err := ackAs(missing, other, asRoot); err == nil {
		t.Fatal("accepted")
	}
	if _, err := os.Stat(filepath.Dir(missing)); err == nil {
		t.Fatal("the preflight created a directory")
	}
	// an already acknowledged id succeeds again without changing anything
	dir, p, id := openIncident(t)
	must(t, ackAs(p, id, asRoot))
	before := snapshotFiles(t, dir)
	must(t, ackAs(p, id, asRoot))
	if !sameFiles(before, snapshotFiles(t, dir)) {
		t.Fatal("an idempotent repeat modified the state")
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---- F04: persistent torn-tail recovery incident ------------------------------------------------------

func TestF04R1_RecoveredTornTailIsAnUnresolvedIncidentBoundToItsEvidenceAcrossRestarts(t *testing.T) {
	dir, p, content, tail := tornLedger(t)
	d, err := openWith(p, openOptions{})
	must(t, err)
	st := d.status()
	m := readMarkerFile(t, dir)
	if st.Healthy || st.State != StateDegraded || st.ReasonCode != ReasonTornTail || !st.IncidentDurable {
		t.Fatalf("a recovered torn tail must not start Healthy: %+v", st)
	}
	r := m.Incident.Recovery
	ev, data, err := decodeEvidence(readFileT(t, filepath.Join(dir, evidenceFiles(t, dir)[0])))
	must(t, err)
	if r == nil || string(data) != tail || r.Offset != ev.Offset || r.Length != ev.Length || r.Sha256 != ev.Sha256 || r.PrevSeq != 2 || r.Offset != uint64(len(content)-len(tail)) {
		t.Fatalf("recovery binding %+v evidence %+v", r, ev)
	}
	must(t, d.Close())
	for i := 0; i < 2; i++ { // a restart after the truncation still knows
		d2 := openClean(t, p)
		if s := d2.status(); s.Healthy || s.IncidentID != m.Incident.ID || !s.IncidentRestored {
			t.Fatalf("restart %d: %+v", i, s)
		}
		must(t, d2.Close())
	}
	must(t, ackAs(p, m.Incident.ID, asRoot))
	if s := openClean(t, p).status(); !s.Healthy {
		t.Fatalf("%+v", s)
	}
	if len(evidenceFiles(t, dir)) != 1 {
		t.Fatal("evidence must be preserved after acknowledgment")
	}
}

// requireTruncatedImpliesIncident: the one invariant that must hold after any interruption.
func requireTruncatedImpliesIncident(t *testing.T, dir, p, content string) {
	t.Helper()
	b, _ := os.ReadFile(p)
	if string(b) != content { // truncated
		m := readMarkerFile(t, dir)
		if m.Incident == nil || m.Incident.Recovery == nil {
			t.Fatal("the ledger was truncated without a durable unresolved recovery incident")
		}
		if len(evidenceFiles(t, dir)) == 0 {
			t.Fatal("truncated without evidence")
		}
	}
}

func TestF04R1_CrashAtEveryFilesystemBoundaryKeepsTheRecoveryIncident(t *testing.T) {
	for _, errv := range []error{errCrash, syscall.EIO} {
		for k := 0; ; k++ {
			dir, p, content, _ := tornLedger(t)
			plan := newPlan()
			plan.failIdx, plan.err = k, errv
			d, err := openWith(p, openOptions{fsFault: plan.hook})
			if err == nil {
				calls := plan.calls
				plan.failIdx = -1
				must(t, d.Close())
				if calls <= k {
					break
				}
				t.Fatalf("boundary %d not hit", k)
			}
			requireTruncatedImpliesIncident(t, dir, p, content)
			d2, err := openWith(p, openOptions{})
			must(t, err)
			if d2.status().Healthy {
				t.Fatalf("boundary %d (%v): Healthy after interrupted recovery %v", k, errv, plan.seen)
			}
			must(t, d2.Close())
			requireTruncatedImpliesIncident(t, dir, p, content)
			if n := len(evidenceFiles(t, dir)); n != 1 {
				t.Fatalf("boundary %d: evidence files %d", k, n)
			}
			if k > 60 {
				t.Fatal("runaway")
			}
		}
	}
}

func TestF04R1_InterruptionBetweenIncidentTruncationAndCompletionResumesOnTheSameIncident(t *testing.T) {
	for _, stage := range []string{"evidence_durable", "recovery_incident_durable", "truncated"} {
		t.Run(stage, func(t *testing.T) {
			dir, p, content, _ := tornLedger(t)
			var original string
			_, err := openWith(p, openOptions{hook: func(s string) {
				if s == stage {
					original = string(readFileT(t, p))
					appendRaw(t, p, "Z") // interference: the startup refuses here, like a crash would stop it
				}
			}})
			if err == nil {
				t.Fatal("expected refusal")
			}
			must(t, os.WriteFile(p, []byte(original), 0o600)) // remove the interference (same inode)
			if stage != "truncated" && string(readFileT(t, p)) != content {
				t.Fatal("truncated before the stage")
			}
			var before string
			if stage != "evidence_durable" {
				before = readMarkerFile(t, dir).Incident.ID
			}
			d := openClean(t, p)
			s := d.status()
			if s.Healthy || s.IncidentID == "" || (before != "" && s.IncidentID != before) {
				t.Fatalf("%+v before=%s", s, before)
			}
			if len(evidenceFiles(t, dir)) != 1 || string(readFileT(t, p)) != goldenLedger(2) {
				t.Fatal("not resumed idempotently")
			}
		})
	}
}

func TestF04R1_ExistingIncidentIsKeptAndTheRecoveryIsAttachedOnce(t *testing.T) {
	d, dir, p := h1aSink(t)
	degrade(t, d)
	id := d.status().IncidentID
	abandon(d)
	appendRaw(t, p, `{"seq":2,"time":"2026`)
	d2 := openClean(t, p)
	m := readMarkerFile(t, dir)
	if d2.status().IncidentID != id || m.Incident.Reason != ReasonWriteFailed || m.Incident.Recovery == nil {
		t.Fatalf("%+v", m.Incident)
	}
	first := *m.Incident.Recovery
	abandon(d2)
	appendRaw(t, p, `{"seq":2,"ti`)
	openClean(t, p)
	m2 := readMarkerFile(t, dir)
	if m2.Incident.ID != id || *m2.Incident.Recovery != first || len(evidenceFiles(t, dir)) != 2 {
		t.Fatalf("%+v %v", m2.Incident, evidenceFiles(t, dir))
	}
}

func TestF04R1_NoRecoveryIdentityOrQuotaMeansNoTruncation(t *testing.T) {
	dir, p, content, _ := tornLedger(t)
	before := snapshotFiles(t, dir)
	_ = before
	if d, err := openWith(p, openOptions{rand: func([]byte) (int, error) { return 0, syscall.EIO }}); err == nil {
		_ = d.Close()
		t.Fatal("a recovery incident without identity must refuse startup")
	} else if !errors.Is(err, ErrAuditEvidence) {
		t.Fatal(err)
	}
	if got := readFileT(t, p); !bytes.Equal(got, []byte(content)) {
		t.Fatal("truncated")
	}
	if readMarkerFile(t, dir).Incident != nil {
		t.Fatal("an incident was published without an identity")
	}
}

// ---- F05: reserved recovery events ---------------------------------------------------------------------

func TestF05R1_PublicProducersCannotCreateReservedRecoveryRecords(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true)
	size := fileSize(t, e.p)
	id := strings.Repeat("a", 32)
	events := []Event{
		{Kind: AckEvent, User: ackUser, Status: ackStatus, Container: id},
		{Kind: AckEvent, User: ackUser, Status: ackStatus, IncidentID: id},
		{Kind: ActivationEvent, User: activationUser, Status: activationStatus},
		{Kind: "audit_recovery", User: "root", Status: "ok"},
		{Kind: "audit_initialized", User: "root", Status: "ok"},
	}
	for _, ev := range events {
		res, err := e.sink.AppendEvent(ev)
		if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonReserved {
			t.Fatalf("%s accepted via AppendEvent: %+v", ev.Kind, res)
		}
		if err := e.sink.Append(ev.Kind, ev.User, ev.Provider, ev.Secret, ev.Container, ev.Status); err == nil {
			t.Fatalf("%s accepted via Append", ev.Kind)
		}
		if r := e.rec.RecordCritical(context.Background(), ev); r.Outcome == OutcomeDurable {
			t.Fatalf("%s durable via RecordCritical", ev.Kind)
		}
		_ = e.rec.Enqueue(ev)
	}
	SetDurable(e.sink)
	Log(context.Background(), AckEvent, ackUser, "", "", id, ackStatus) // the package-level compatibility path
	SetDurable(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.rec.Close(ctx))
	if fileSize(t, e.p) != size {
		t.Fatalf("a reserved record reached the ledger: %v", ledgerUsers(t, e.p))
	}
}

func TestF05R1_OnlyACompleteRecordOfTheCurrentLifecycleCountsAsAcknowledgment(t *testing.T) {
	for name, ev := range map[string]func(id string) Event{
		"wrong user":   func(id string) Event { return Event{Kind: AckEvent, User: "mallory", Status: ackStatus, Container: id} },
		"wrong status": func(id string) Event { return Event{Kind: AckEvent, User: ackUser, Status: "ok", Container: id} },
		"extra field": func(id string) Event {
			return Event{Kind: AckEvent, User: ackUser, Status: ackStatus, Container: id, Provider: "p"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, p := h1aSink(t)
			degrade(t, d)
			id := d.status().IncidentID
			d.mu.Lock() // as if some other trusted writer bug had produced it: the recognition must still reject it
			_, err := d.appendLocked(ev(id), ClassProtective, true)
			d.mu.Unlock()
			must(t, err)
			abandon(d)
			must(t, ackAs(p, id, asRoot))
			if n := countRecordsOf(t, p, AckEvent); n != 2 {
				t.Fatalf("a malformed record was treated as the acknowledgment (records=%d)", n)
			}
		})
	}
	// an older, well-formed record with the same id (before the incident was opened) does not acknowledge it
	d, dir, p := h1aSink(t)
	id := strings.Repeat("7", 32)
	d.mu.Lock()
	_, err := d.appendLocked(Event{Kind: AckEvent, User: ackUser, Status: ackStatus, Container: id}, ClassProtective, true)
	d.mu.Unlock()
	must(t, err)
	degrade(t, d)
	abandon(d)
	m := readMarkerFile(t, dir)
	if m.Incident.AfterSeq != 2 {
		t.Fatalf("after_seq %d", m.Incident.AfterSeq)
	}
	m.Incident.ID = id // force the historical identifier onto the current incident
	writeMarkerFile(t, dir, m)
	must(t, ackAs(p, id, asRoot))
	if n := countRecordsOf(t, p, AckEvent); n != 2 {
		t.Fatalf("a historical record silently acknowledged a new incident (records=%d)", n)
	}
}

// ---- F06: periodic marker verification ------------------------------------------------------------------

func TestF06R1_IdleVerificationDetectsMarkerInterference(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, m string){
		"deleted":   func(t *testing.T, m string) { must(t, os.Remove(m)) },
		"truncated": func(t *testing.T, m string) { must(t, os.Truncate(m, 10)) },
		"corrupted": func(t *testing.T, m string) { must(t, os.WriteFile(m, []byte("junk"), 0o600)) },
		"replaced with another valid marker": func(t *testing.T, m string) {
			mm, err := decodeMarker(readFileT(t, m))
			must(t, err)
			mm.Lifecycle.Epoch += 5
			must(t, os.WriteFile(m, encodeMarker(mm), 0o600))
		},
		"permissions": func(t *testing.T, m string) { must(t, os.Chmod(m, 0o644)) },
		"hard link":   func(t *testing.T, m string) { must(t, os.Link(m, m+".alias")) },
		"symlink": func(t *testing.T, m string) {
			b := readFileT(t, m)
			must(t, os.Remove(m))
			must(t, os.WriteFile(m+".t", b, 0o600))
			must(t, os.Symlink(m+".t", m))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, dir, p := h1aSink(t)
			m := filepath.Join(dir, stateFileName)
			mutate(t, m)
			after, _ := os.ReadFile(m)
			size := fileSize(t, p)
			if err := d.verifyIdle(); !errors.Is(err, ErrAuditInterference) {
				t.Fatalf("%v", err)
			}
			st := d.status()
			if st.State != StateBroken || st.Healthy || !st.MarkerFailed || st.TerminalReasonCode != ReasonMarkerInterference {
				t.Fatalf("%+v", st)
			}
			if r, _ := d.AppendEvent(evCrit("x")); r.Outcome == OutcomeDurable || fileSize(t, p) != size {
				t.Fatal("a fenced writer wrote")
			}
			if now, _ := os.ReadFile(m); !bytes.Equal(now, after) {
				t.Fatal("verification repaired or rewrote the marker")
			}
		})
	}
}

func TestF06R1_LegitimatePublicationNeverFencesTheWriter(t *testing.T) {
	d, _, _ := h1aSink(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint64(0); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			h := strings.Repeat("a", 64)
			_ = d.updateMarker(func(m *stateMarker) bool { m.Checkpoint = markerCheckpoint{Seq: i%7 + 1, Hash: h}; return true })
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			if err := d.verifyIdle(); err != nil {
				t.Errorf("false fencing: %v", err)
				break
			}
		}
		close(stop)
	}()
	wg.Wait()
	if st := d.status(); st.State != StateHealthy {
		t.Fatalf("%+v", st)
	}
}

func TestF01R1_CloseDoesNotLoseAnEscalationPublishedWhileTheWorkerWasBusy(t *testing.T) {
	g := newMarkerGate()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{fsFault: g.hook})
	must(t, err)
	close(g.armed)
	d.noteDropped(ClassProtective, ReasonQueueOverflow)
	<-g.entered
	d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") }) // pending
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	g.free()
	must(t, <-closed)
	if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.Severity != sevBroken {
		t.Fatalf("pending escalation lost: %+v", m.Incident)
	}
}

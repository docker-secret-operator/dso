//go:build unix

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var asRoot = ackOptions{euid: func() int { return 0 }}

// openIncident builds a ledger with one persisted, unresolved incident and returns its id (a killed writer).
func openIncident(t *testing.T) (dir, p, id string) {
	t.Helper()
	d, dir, p := h1aSink(t)
	degrade(t, d)
	id = d.status().IncidentID
	abandon(d)
	return
}

func requireUnchanged(t *testing.T, dir string, before map[string]string) {
	t.Helper()
	if !sameFiles(before, snapshotFiles(t, dir)) {
		t.Fatal("a refused or failed operation changed the state directory")
	}
}

// ---- acknowledgment --------------------------------------------------------------------------------------

func TestH2C_AckRestoresHealthyOnlyAfterVerifiedRecovery(t *testing.T) {
	dir, p, id := openIncident(t)
	d := openClean(t, p)
	if d.status().Healthy {
		t.Fatal("Healthy before acknowledgment")
	}
	must(t, d.Close()) // a running or closed writer never acknowledges itself
	if m := readMarkerFile(t, dir); m.Incident == nil {
		t.Fatal("closing must not clear the incident")
	}
	must(t, ackAs(p, id, asRoot))
	m := readMarkerFile(t, dir)
	if m.Incident != nil || m.LastAck == nil || m.LastAck.Incident != id {
		t.Fatalf("%+v", m)
	}
	if n := countRecordsOf(t, p, AckEvent); n != 1 {
		t.Fatalf("acknowledgment records: %d", n)
	}
	recs, _ := ReadVerified(p)
	last := recs[len(recs)-1]
	if last.Event != AckEvent || last.Container != id || last.User != "root" || last.Version != 0 {
		t.Fatalf("v1 ledger: the acknowledgment is a v1 record, no activation: %+v", last)
	}
	d2 := openClean(t, p)
	if s := d2.status(); !s.Healthy || s.State != StateHealthy || s.IncidentRestored || s.IncidentID != "" {
		t.Fatalf("%+v", s)
	}
}

func TestH2C_AckIsRootOnlyAtTheOSBoundary(t *testing.T) {
	dir, p, id := openIncident(t)
	before := snapshotFiles(t, dir)
	for _, uid := range []int{1000, 65534, 1} {
		if err := ackAs(p, id, ackOptions{euid: func() int { return uid }}); !errors.Is(err, ErrNotAuthorized) {
			t.Fatalf("uid %d: %v", uid, err)
		}
	}
	if os.Geteuid() != 0 { // the real check, through the public API
		if err := AcknowledgeIncident(p, id, currentLife(p)); !errors.Is(err, ErrNotAuthorized) {
			t.Fatalf("%v", err)
		}
	}
	requireUnchanged(t, dir, before)
}

func TestH2C_AckRejectsWrongInvalidAndUnknownIDs(t *testing.T) {
	dir, p, id := openIncident(t)
	before := snapshotFiles(t, dir)
	for name, tc := range map[string]struct {
		id   string
		want error
	}{
		"empty":           {"", ErrBadIncidentID},
		"fallback string": {"incident-unavailable", ErrBadIncidentID},
		"uppercase":       {strings.ToUpper(id), ErrBadIncidentID},
		"short":           {id[:31], ErrBadIncidentID},
		"path":            {"../../etc/passwd", ErrBadIncidentID},
		"different valid": {strings.Repeat("e", 32), ErrIncidentMismatch},
		"all zero":        {strings.Repeat("0", 32), ErrIncidentMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ackAs(p, tc.id, asRoot); !errors.Is(err, tc.want) {
				t.Fatalf("%v want %v", err, tc.want)
			}
			// the checkpoint advance at open may legitimately touch the marker; the incident and ledger stay
			if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.ID != id || m.LastAck != nil {
				t.Fatalf("%+v", m)
			}
			if countRecordsOf(t, p, AckEvent) != 0 {
				t.Fatal("record appended")
			}
		})
	}
	_ = before
}

func TestH2C_UnrecoverableAndDamagedStatesAreNotAcknowledgeable(t *testing.T) {
	tests := map[string]func(t *testing.T, dir, p string){
		"corrupted ledger": func(t *testing.T, dir, p string) {
			b, _ := os.ReadFile(p)
			b[40] ^= 0xff
			must(t, os.WriteFile(p, b, 0o600))
		},
		"missing ledger": func(t *testing.T, dir, p string) { must(t, os.Remove(p)) },
		"replaced ledger": func(t *testing.T, dir, p string) {
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, []byte(goldenLedger(2)), 0o600))
		},
		"corrupt marker": func(t *testing.T, dir, p string) {
			must(t, os.WriteFile(filepath.Join(dir, stateFileName), []byte("{}"), 0o600))
		},
		"unrecoverable incident": func(t *testing.T, dir, p string) {
			m := readMarkerFile(t, dir)
			m.Incident.State, m.Incident.ID = incUnrecoverable, ""
			writeMarkerFile(t, dir, m)
		},
		"oversized record": func(t *testing.T, dir, p string) { appendRaw(t, p, strings.Repeat("a", MaxRecordBytes+9)+"\n") },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			dir, p, id := openIncident(t)
			mutate(t, dir, p)
			before := snapshotFiles(t, dir)
			if err := ackAs(p, id, asRoot); err == nil {
				t.Fatal("an unresolved or damaged state was acknowledged")
			}
			requireUnchanged(t, dir, before)
			if _, err := os.Stat(p); name == "missing ledger" && err == nil {
				t.Fatal("acknowledgment recreated the ledger")
			}
		})
	}
}

func TestH2C_AckIsIdempotentAndNeverClearsAnotherIncident(t *testing.T) {
	dir, p, id := openIncident(t)
	must(t, ackAs(p, id, asRoot))
	must(t, ackAs(p, id, asRoot)) // duplicate: success, no second record
	must(t, ackAs(p, id, asRoot))
	if n := countRecordsOf(t, p, AckEvent); n != 1 {
		t.Fatalf("duplicate acknowledgments appended %d records", n)
	}
	if err := ackAs(p, strings.Repeat("d", 32), asRoot); !errors.Is(err, ErrNoSuchIncident) {
		t.Fatalf("%v", err)
	}
	// a NEW incident after the acknowledgment is a different id and is not cleared by repeating the old one
	d := openClean(t, p)
	degrade(t, d)
	newID := d.status().IncidentID
	abandon(d)
	if newID == id {
		t.Fatal("identity reuse")
	}
	if err := ackAs(p, id, asRoot); !errors.Is(err, ErrIncidentMismatch) {
		t.Fatalf("the old id must not clear the new incident: %v", err)
	}
	if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.ID != newID || m.LastAck == nil || m.LastAck.Incident != id {
		t.Fatalf("%+v", m)
	}
}

func TestH2C_ConcurrentAcknowledgmentsAndARunningWriter(t *testing.T) {
	dir, p, id := openIncident(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, locked := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := ackAs(p, id, asRoot)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrAuditLocked):
				locked++
			default:
				t.Errorf("%v", err)
			}
		}()
	}
	wg.Wait()
	if ok < 1 || ok+locked != 8 {
		t.Fatalf("ok=%d locked=%d", ok, locked)
	}
	if n := countRecordsOf(t, p, AckEvent); n != 1 {
		t.Fatalf("records: %d", n)
	}
	readMarkerFile(t, dir)
	// a running writer owns the ledger: acknowledgment cannot race it
	dir2, p2, id2 := openIncident(t)
	w := openClean(t, p2)
	before := snapshotFiles(t, dir2)
	if err := ackAs(p2, id2, asRoot); !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("%v", err)
	}
	requireUnchanged(t, dir2, before)
	_ = w
}

func TestH2C_AckNeverReopensAnOD_N10FencedWriter(t *testing.T) {
	d, dir, p := h1aSink(t)
	fsyncFence(t, d) // Broken (OD-N10); incident persisted; the instance keeps the ledger lock
	id := d.status().IncidentID
	if err := ackAs(p, id, asRoot); !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("a fenced instance still owns the ledger; nothing may acknowledge around it: %v", err)
	}
	if res, _ := d.AppendEvent(evCrit("retry")); res.Outcome != OutcomeNotStarted || res.Reason != ReasonWriterBroken {
		t.Fatalf("%+v", res)
	}
	abandon(d) // the controlled writer restart
	must(t, ackAs(p, id, asRoot))
	if res, _ := d.AppendEvent(evCrit("zombie")); res.Outcome != OutcomeNotStarted {
		t.Fatal("the old fenced instance must stay fenced")
	}
	if m := readMarkerFile(t, dir); m.Incident != nil {
		t.Fatalf("%+v", m)
	}
}

// ---- crash boundaries of the acknowledgment ------------------------------------------------------------

func requireAckConverges(t *testing.T, dir, p, id string) {
	t.Helper()
	must(t, ackAs(p, id, asRoot)) // re-entrant: finishes whatever the crash left
	if n := countRecordsOf(t, p, AckEvent); n != 1 {
		t.Fatalf("acknowledgment records after recovery: %d", n)
	}
	m := readMarkerFile(t, dir)
	if m.Incident != nil || m.LastAck == nil || m.LastAck.Incident != id {
		t.Fatalf("%+v", m)
	}
	verifyContinuous(t, p, 1)
	d := openClean(t, p)
	if !d.status().Healthy {
		t.Fatalf("%+v", d.status())
	}
	must(t, d.Close())
}

func TestH2C_AckCrashAtEveryFilesystemBoundaryConverges(t *testing.T) {
	for k := 0; ; k++ {
		dir, p, id := openIncident(t)
		plan := newPlan()
		plan.failIdx = k
		err := ackAs(p, id, ackOptions{euid: asRoot.euid, open: openOptions{fsFault: plan.hook}})
		if err == nil {
			if plan.calls <= k {
				break
			}
			t.Fatalf("boundary %d did not interrupt", k)
		}
		// state after the crash must never look acknowledged unless the record is durable
		m := readMarkerFile(t, dir)
		if m.Incident == nil && countRecordsOf(t, p, AckEvent) != 1 {
			t.Fatalf("boundary %d (%v): marker cleared before the acknowledgment record was durable", k, plan.seen)
		}
		requireAckConverges(t, dir, p, id)
		if k > 60 {
			t.Fatal("runaway")
		}
	}
}

func TestH2C_AckCrashDuringTheRecordWriteConverges(t *testing.T) {
	for name, wrap := range map[string]func(f auditFile) auditFile{
		"fsync fails after the write (record may or may not be on disk)": func(f auditFile) auditFile { return &partialFile{File: f.(*os.File), failSync: true} },
		"partial write then ENOSPC": func(f auditFile) auditFile {
			return &partialFile{File: f.(*os.File), arm: true, k: func(n int) int { return n / 2 }}
		},
		"partial write and the rollback cannot be made durable": func(f auditFile) auditFile {
			return &partialFile{File: f.(*os.File), arm: true, k: func(n int) int { return n / 2 }, syncAfter: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, p, id := openIncident(t)
			err := ackAs(p, id, ackOptions{euid: asRoot.euid, open: openOptions{wrapFile: wrap}})
			if err == nil {
				t.Fatal("the acknowledgment must fail when its record is not durable")
			}
			if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.ID != id {
				t.Fatalf("the marker must not transition without a durable record: %+v", m)
			}
			requireAckConverges(t, dir, p, id)
		})
	}
}

// ---- schema marker and activation --------------------------------------------------------------------

func recordsOfEvent(t *testing.T, p, ev string) int { return countRecordsOf(t, p, ev) }

func TestH2C_ActivationRequiresTheMarkerAndIsNeverImplicit(t *testing.T) {
	d, dir, p := h1aSink(t)
	d.mkReady.Store(false) // no persisted marker available
	size := fileSize(t, p)
	res, err := d.activateSchemaV2()
	if err == nil || res.Outcome != OutcomeNotStarted || !errors.Is(err, ErrAuditSchema) || fileSize(t, p) != size {
		t.Fatalf("%+v %v", res, err)
	}
	d.mkReady.Store(true)
	if m := readMarkerFile(t, dir); m.Schema.Version != 1 || m.Schema.Activation != "none" {
		t.Fatalf("%+v", m)
	}
	// ordinary operation never activates: appends, restarts and acknowledgments stay v1
	must(t, d.Append("auth_login", "u", "", "", "", "success"))
	must(t, d.Close())
	d2 := openClean(t, p)
	must(t, d2.Append("auth_login", "u", "", "", "", "success"))
	for _, r := range verifyContinuous(t, p, 3) {
		if r.Version != 0 {
			t.Fatalf("default writers stay v1: %+v", r)
		}
	}
}

func TestH2C_ActivationOrderingAndRestartBehavior(t *testing.T) {
	d, dir, p := h1aSink(t)
	res, err := d.activateSchemaV2()
	if err != nil || res.Outcome != OutcomeDurable {
		t.Fatalf("%+v %v", res, err)
	}
	if m := readMarkerFile(t, dir); m.Schema.Version != 2 || m.Schema.Activation != "done" {
		t.Fatalf("%+v", m)
	}
	if _, err := d.activateSchemaV2(); err == nil {
		t.Fatal("duplicate activation")
	}
	must(t, d.Close())
	d2 := openClean(t, p)
	if d2.ver != schemaV2 {
		t.Fatal("restart must stay v2")
	}
	must(t, d2.Close())
	// marker/ledger mismatches refuse startup before any mutation
	m := readMarkerFile(t, dir)
	for name, mm := range map[string]stateMarker{
		"v2 ledger, marker still (1,none)": func() stateMarker { c := m; c.Schema = markerSchema{1, "none"}; return c }(),
	} {
		writeMarkerFile(t, dir, mm)
		before := snapshotFiles(t, dir)
		if d3, err := openWith(p, openOptions{}); err == nil {
			_ = d3.Close()
			t.Fatalf("%s accepted", name)
		} else if !errors.Is(err, ErrAuditSchema) {
			t.Fatalf("%s: %v", name, err)
		}
		requireUnchanged(t, dir, before)
	}
	// marker says activated but the ledger is v1
	d4, dir4, p4 := h1aSink(t)
	must(t, d4.Close())
	m4 := readMarkerFile(t, dir4)
	m4.Schema = markerSchema{2, "done"}
	writeMarkerFile(t, dir4, m4)
	if d5, err := openWith(p4, openOptions{}); err == nil {
		_ = d5.Close()
		t.Fatal("(2,done) with a v1 ledger accepted")
	} else if !errors.Is(err, ErrAuditSchema) {
		t.Fatalf("%v", err)
	}
}

func TestH2C_InterruptedActivationNeverRevertsToV1(t *testing.T) {
	check := func(t *testing.T, dir, p string) {
		t.Helper()
		d := openClean(t, p)
		m := readMarkerFile(t, dir)
		ver := d.ver
		must(t, d.Close())
		switch {
		case m.Schema == (markerSchema{1, "none"}) && ver <= 1:
		case m.Schema == (markerSchema{2, "done"}) && ver == 2 && recordsOfEvent(t, p, ActivationEvent) == 1:
		default:
			t.Fatalf("inconsistent after restart: %+v ledger v%d", m.Schema, ver)
		}
	}
	// crash at every filesystem step of the activation
	for k := 0; ; k++ {
		plan := newPlan()
		dir := ownedDir(t)
		p := filepath.Join(dir, "audit.jsonl")
		d, err := openWith(p, openOptions{fsFault: plan.hook})
		must(t, err)
		must(t, d.Append("auth_login", "u", "", "", "", "success"))
		plan.calls, plan.failIdx = 0, k
		_, aerr := d.activateSchemaV2()
		if aerr == nil {
			calls := plan.calls
			plan.failIdx = -1
			must(t, d.Close())
			if calls <= k {
				break
			}
			t.Fatalf("boundary %d did not interrupt the activation: %v", k, plan.seen)
		}
		abandon(d)
		check(t, dir, p)
		if k > 40 {
			t.Fatal("runaway")
		}
	}
	// the activation RECORD fails (marker already pending): restart must complete it, not revert
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{})
	must(t, err)
	must(t, d.Append("auth_login", "u", "", "", "", "success"))
	d.f = &partialFile{File: rawFile(d), arm: true, k: func(n int) int { return n / 2 }}
	if res, _ := d.activateSchemaV2(); res.Outcome != OutcomeFailed {
		t.Fatalf("%+v", res)
	}
	if m := readMarkerFile(t, dir); m.Schema != (markerSchema{2, "pending"}) {
		t.Fatalf("%+v", m.Schema)
	}
	abandon(d)
	check(t, dir, p) // resumes: appends the activation record and marks done
	if m := readMarkerFile(t, dir); m.Schema != (markerSchema{2, "done"}) {
		t.Fatalf("%+v", m.Schema)
	}
	// pending + a ledger that already holds the activation record: marked done, no second activation
	dirB := ownedDir(t)
	pB := filepath.Join(dirB, "audit.jsonl")
	dB, err := openWith(pB, openOptions{})
	must(t, err)
	_, err = dB.activateSchemaV2()
	must(t, err)
	abandon(dB)
	mB := readMarkerFile(t, dirB)
	mB.Schema = markerSchema{2, "pending"}
	writeMarkerFile(t, dirB, mB)
	check(t, dirB, pB)
}

func TestH2C_ActivationHasExactlyOneProductionCaller(t *testing.T) {
	files, err := filepath.Glob("*.go")
	must(t, err)
	uses := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		n := strings.Count(string(b), "activateSchemaV2(")
		if f == "synthetic.go" {
			// test support only: it must be excluded from every build that does not ask for it by tag
			if !strings.HasPrefix(string(b), "//go:build dsosynthetic && unix\n") || n != 1 {
				t.Fatal("synthetic activation support must carry the dsosynthetic build constraint")
			}
			continue
		}
		uses += n
	}
	if uses != 2 { // the definition and the explicit offline ActivateSchemaV2 (OD-D38)
		t.Fatalf("activateSchemaV2 is referenced %d times outside tests", uses)
	}
}

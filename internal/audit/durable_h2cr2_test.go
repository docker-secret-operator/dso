//go:build unix

package audit

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// H2-C-R2: durable lifecycle, explicit initialization and adoption, lifecycle-bound acknowledgment, the
// read-only scanner. "Crash" = abandon (no clean close) or the errCrash fault; synthetic, not a real crash.

func freshState(t *testing.T) (dir, p string) {
	t.Helper()
	dir = ownedDir(t)
	p = filepath.Join(dir, "audit.jsonl")
	must(t, initializeLedger(p, openOptions{}))
	return
}

func plainOpen(t *testing.T, p string) *DurableSink {
	t.Helper()
	d, err := openDurable(p, openOptions{Options: Options{VerifyInterval: MaxVerifyInterval}})
	must(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func lifeOf(t *testing.T, dir string) markerLifecycle { return readMarkerFile(t, dir).Lifecycle }

var root0 = adoptOptions{euid: func() int { return 0 }}

// ---- lifecycle --------------------------------------------------------------------------------------

func TestR2_ActiveLifecycleIsDurableBeforeEligibility(t *testing.T) {
	dir, p := freshState(t)
	var seen markerLifecycle
	d, err := openDurable(p, openOptions{hook: func(s string) {
		if s == "lifecycle_active" {
			seen = lifeOf(t, dir)
		}
	}})
	must(t, err)
	t.Cleanup(func() { _ = d.Close() })
	st := d.status()
	if seen.State != lifeActive || seen.Epoch != 1 || seen.ID != st.LifecycleID {
		t.Fatalf("the active lifecycle must be on disk before the writer exists: %+v %+v", seen, st)
	}
	if !st.CriticalEligible || !st.LifecycleActive || st.RecoveryRequired || st.UncleanPrevious || st.State != StateHealthy {
		t.Fatalf("%+v", st)
	}
}

func TestR2_ActivePublicationFailureLeavesNoEligibleWriter(t *testing.T) {
	for _, step := range []string{"create_tmp", "write_tmp", "fsync_tmp", "rename", "fsync_dir", "read"} {
		for _, errv := range []error{syscall.EIO, errCrash} {
			dir, p := freshState(t)
			plan := newPlan()
			plan.step, plan.err = step, errv
			d, err := openDurable(p, openOptions{fsFault: plan.hook, hook: func(s string) {
				if s == "marker_checked" {
					plan.armed.Store(true)
				}
			}})
			if err == nil {
				_ = d.Close()
				t.Fatalf("%s/%v: a writer exists although the active lifecycle was not durably verified", step, errv)
			}
			m := readMarkerFile(t, dir)
			renamed := step == "fsync_dir" || (step == "read" && m.Lifecycle.State == lifeActive)
			if !renamed && (m.Lifecycle.State != lifeClean || m.Lifecycle.Epoch != 0) {
				t.Fatalf("%s: previous state lost: %+v", step, m.Lifecycle)
			}
			d2 := plainOpen(t, p)
			s := d2.status()
			if renamed && (s.CriticalEligible || s.ReasonCode != ReasonUnclean) {
				t.Fatalf("%s: a possibly-published active lifecycle must require recovery: %+v", step, s)
			}
			if !renamed && !s.CriticalEligible {
				t.Fatalf("%s: %+v", step, s)
			}
			must(t, d2.Close())
		}
	}
}

func TestR2_CleanShutdownNeedsNoRecoveryAndNothingWritesAfterIt(t *testing.T) {
	dir, p := freshState(t)
	d := plainOpen(t, p)
	must(t, d.Append("auth_login", "a", "", "", "", "success"))
	first := d.status().LifecycleID
	must(t, d.Close())
	m := readMarkerFile(t, dir)
	if m.Lifecycle.State != lifeClean || m.Lifecycle.ID != first || m.Checkpoint.Seq != 1 || m.Incident != nil {
		t.Fatalf("%+v", m)
	}
	before := snapshotFiles(t, dir)
	res, err := d.AppendEvent(evProt("after"))
	d.noteUnknown(ClassCritical, ReasonDeadline)
	d.requestPersist()
	time.Sleep(20 * time.Millisecond)
	if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonClosed || !sameFiles(before, snapshotFiles(t, dir)) {
		t.Fatalf("no append or marker update may follow the clean publication: %+v", res)
	}
	d2 := plainOpen(t, p)
	if s := d2.status(); !s.CriticalEligible || s.UncleanPrevious || s.LifecycleEpoch != 2 || s.LifecycleID == first {
		t.Fatalf("%+v", s)
	}
}

func TestR2_UncleanShutdownRequiresRecoveryOnceAcrossRepeatedRestarts(t *testing.T) {
	dir, p := freshState(t)
	d := plainOpen(t, p)
	must(t, d.Append("auth_login", "a", "", "", "", "success"))
	prev := d.status().LifecycleID
	abandon(d)
	var incident string
	for i := 0; i < 3; i++ {
		d2 := plainOpen(t, p)
		s := d2.status()
		if s.Healthy || s.CriticalEligible || !s.RecoveryRequired || s.ReasonCode != ReasonUnclean || s.State != StateDegraded {
			t.Fatalf("restart %d: %+v", i, s)
		}
		if incident == "" {
			incident = s.IncidentID
			if readMarkerFile(t, dir).Incident.Lifecycle != prev {
				t.Fatal("the incident must name the lifecycle that did not close")
			}
		}
		if s.IncidentID != incident {
			t.Fatal("a new incident was created although one is unresolved")
		}
		must(t, d2.Append("auth_logout", "protective", "", "", "", "success")) // recording still works
		if i == 1 {
			must(t, d2.Close()) // a clean close never erases the incident
		} else {
			abandon(d2)
		}
	}
	must(t, ackAs(p, incident, asRoot))
	if m := readMarkerFile(t, dir); m.Incident != nil || m.Lifecycle.State != lifeClean || m.LastAck.Incident != incident || m.LastAck.Reason != ReasonUnclean {
		t.Fatalf("%+v", m)
	}
	if s := plainOpen(t, p).status(); !s.CriticalEligible {
		t.Fatalf("%+v", s)
	}
}

func TestR2_CleanShutdownWithUnresolvedIncidentRetainsItWithoutANewOne(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	degrade(t, d)
	id := d.status().IncidentID
	must(t, d.Close())
	d2 := plainOpen(t, p)
	if s := d2.status(); s.IncidentID != id || s.UncleanPrevious || s.ReasonCode != ReasonWriteFailed || s.CriticalEligible {
		t.Fatalf("%+v", s)
	}
}

func TestR2_FailureModesNeverPublishClean(t *testing.T) {
	cases := map[string]func(t *testing.T, d *DurableSink){
		"ledger fsync failure (OD-N10, marker available)": func(t *testing.T, d *DurableSink) { fsyncFence(t, d) },
		"recorder still owns the sink": func(t *testing.T, d *DurableSink) {
			r, err := NewRecorder(d, RecorderOptions{})
			must(t, err)
			_ = r
		},
		"an append caller is waiting": func(t *testing.T, d *DurableSink) { d.appenders.Add(1) },
		"marker failed":               func(t *testing.T, d *DurableSink) { d.markerFailed() },
		"ledger changed":              func(t *testing.T, d *DurableSink) { appendRaw(t, d.path, "x") },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			dir, p := freshState(t)
			d := plainOpen(t, p)
			arrange(t, d)
			_ = d.Close()
			if l := lifeOf(t, dir); l.State != lifeActive {
				t.Fatalf("published %s", l.State)
			}
		})
	}
}

func TestR2_PendingOrFailedIncidentPersistenceAlwaysRestartsRequiringRecovery(t *testing.T) {
	for name, fail := range map[string]error{"marker write fails (EIO)": syscall.EIO, "process dies while the worker is blocked": errCrash} {
		t.Run(name, func(t *testing.T) {
			dir, p := freshState(t)
			g := newMarkerGate()
			var armedErr = fail
			d, err := openDurable(p, openOptions{fsFault: func(step string) error {
				if e := g.hook(step); e != nil {
					return e
				}
				select {
				case <-g.armed:
					if step == "rename" {
						return armedErr
					}
				default:
				}
				return nil
			}})
			must(t, err)
			close(g.armed)
			d.noteDropped(ClassProtective, ReasonQueueOverflow) // in memory only so far
			<-g.entered
			if s := d.status(); !s.IncidentPending || s.IncidentDurable || s.CriticalEligible {
				t.Fatalf("%+v", s)
			}
			if m := readMarkerFile(t, dir); m.Incident != nil || m.Lifecycle.State != lifeActive {
				t.Fatalf("%+v", m)
			}
			g.free()
			d.waitPersist()
			abandon(d)
			s := plainOpen(t, p).status()
			if s.Healthy || s.CriticalEligible || !s.RecoveryRequired || s.ReasonCode != ReasonUnclean {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestR2_BlockedShutdownKeepsTheLifecycleActive(t *testing.T) {
	dir, p := freshState(t)
	g := newMarkerGate()
	d, err := openDurable(p, openOptions{fsFault: g.hook})
	must(t, err)
	close(g.armed)
	d.noteDropped(ClassProtective, ReasonQueueOverflow)
	<-g.entered
	done := make(chan error, 1)
	go func() { done <- d.Close() }()
	select {
	case <-done:
		t.Fatal("Close returned while persistence was blocked")
	case <-time.After(100 * time.Millisecond):
	}
	if lifeOf(t, dir).State != lifeActive {
		t.Fatal("clean published before shutdown completed")
	}
	g.free()
	must(t, <-done)
	m := readMarkerFile(t, dir)
	if m.Lifecycle.State != lifeClean || m.Incident == nil {
		t.Fatalf("%+v", m)
	}
}

func TestR2_CleanPublicationFailureAtEveryStepLeavesRecoverableState(t *testing.T) {
	for _, step := range []string{"read", "create_tmp", "write_tmp", "fsync_tmp", "rename", "fsync_dir"} {
		dir, p := freshState(t)
		plan := newPlan()
		d, err := openDurable(p, openOptions{fsFault: plan.hook})
		must(t, err)
		must(t, d.Append("auth_login", "a", "", "", "", "success"))
		plan.step, plan.err = step, errCrash
		plan.armed.Store(true)
		if err := d.Close(); err == nil {
			t.Fatalf("%s: Close must report the failed clean publication", step)
		}
		state := lifeOf(t, dir).State
		if step != "fsync_dir" && state != lifeActive {
			t.Fatalf("%s: %s", step, state)
		}
		s := plainOpen(t, p).status()
		// after a rename with an unverified directory sync the clean marker may be visible; every condition for
		// clean had already been met, so either outcome is truthful
		if state == lifeActive && s.CriticalEligible {
			t.Fatalf("%s: %+v", step, s)
		}
	}
}

func TestR2_LifecycleIdentityFailureRefusesStartWithoutChangingState(t *testing.T) {
	dir, p := freshState(t)
	before := snapshotFiles(t, dir)
	for _, rd := range []func([]byte) (int, error){
		func([]byte) (int, error) { return 0, syscall.EIO },
		func(b []byte) (int, error) { return len(b), nil },
	} {
		if d, err := openDurable(p, openOptions{rand: rd}); err == nil {
			_ = d.Close()
			t.Fatal("started without a lifecycle identity")
		}
	}
	if !sameFiles(before, snapshotFiles(t, dir)) {
		t.Fatal("state changed")
	}
}

// ---- initialization and adoption --------------------------------------------------------------------

func TestR2_NormalStartNeverCreatesOrAdoptsState(t *testing.T) {
	base := ownedDir(t)
	for name, setup := range map[string]func(dir, p string){
		"both missing":                func(dir, p string) {},
		"ledger without marker":       func(dir, p string) { _ = os.WriteFile(p, []byte(goldenLedger(2)), 0o600) },
		"empty ledger without marker": func(dir, p string) { _ = os.WriteFile(p, nil, 0o600) },
		"initialized then marker lost": func(dir, p string) {
			_ = initializeLedger(p, openOptions{})
			_ = os.Remove(filepath.Join(dir, stateFileName))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			setup(dir, p)
			before := snapshotFiles(t, dir)
			if d, err := OpenDurable(p); err == nil {
				_ = d.Close()
				t.Fatal("started")
			} else if !errors.Is(err, ErrAuditNotInitialized) {
				t.Fatal(err)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatal("a refused start created or changed files")
			}
		})
	}
	missing := filepath.Join(base, "nope", "audit.jsonl")
	if _, err := OpenDurable(missing); !errors.Is(err, ErrAuditNotInitialized) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(missing)); err == nil {
		t.Fatal("directory created")
	}
}

func TestR2_InitializationRefusesPreexistingState(t *testing.T) {
	for name, setup := range map[string]func(dir, p string){
		"ledger content": func(dir, p string) { _ = os.WriteFile(p, []byte(goldenLedger(2)), 0o600) },
		"evidence": func(dir, p string) {
			_ = os.WriteFile(filepath.Join(dir, "audit.tail.0.0000000000000000.evidence"), []byte("x"), 0o600)
		},
		"marker": func(dir, p string) { _ = initializeLedger(p, openOptions{}) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			setup(dir, p)
			before := snapshotFiles(t, dir)
			if err := InitializeLedger(p); !errors.Is(err, ErrAuditUnexpectedState) && !errors.Is(err, ErrAuditAlreadyInitialized) {
				t.Fatalf("%v", err)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatal("changed")
			}
		})
	}
}

func legacyFixture(t *testing.T, content string) (dir, p string, req AdoptRequest) {
	t.Helper()
	dir = ownedDir(t)
	p = filepath.Join(dir, "audit.jsonl")
	must(t, os.WriteFile(p, []byte(content), 0o600))
	recs, err := ReadVerified(writeLedger(t, goldenLedger(2)))
	must(t, err)
	return dir, p, AdoptRequest{ConfirmProvenance: true, ExpectedRecords: 2, ExpectedTipHash: recs[1].Hash}
}

func TestR2_LegacyAdoptionIsRootConfirmedFullyVerifiedAndByteExact(t *testing.T) {
	good := goldenLedger(2)
	refuse := map[string]struct {
		content string
		req     func(r AdoptRequest) AdoptRequest
		o       adoptOptions
		extra   func(dir string)
		want    error
	}{
		"non-root":       {good, nil, adoptOptions{euid: func() int { return 1000 }}, nil, ErrNotAuthorized},
		"not confirmed":  {good, func(r AdoptRequest) AdoptRequest { r.ConfirmProvenance = false; return r }, root0, nil, ErrAdoptionRefused},
		"wrong count":    {good, func(r AdoptRequest) AdoptRequest { r.ExpectedRecords = 3; return r }, root0, nil, ErrAdoptionRefused},
		"wrong tip":      {good, func(r AdoptRequest) AdoptRequest { r.ExpectedTipHash = strings.Repeat("0", 64); return r }, root0, nil, ErrAdoptionRefused},
		"torn tail":      {good + `{"seq":3`, nil, root0, nil, ErrAdoptionRefused},
		"corrupt record": {strings.Replace(good, "alice", "mallory", 1), nil, root0, nil, ErrAdoptionRefused},
		"v2 records":     {goldenLedger(5), nil, root0, nil, ErrAdoptionRefused},
		"empty":          {"", nil, root0, nil, ErrAdoptionRefused},
		"evidence present": {good, nil, root0, func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "audit.tail.0.0000000000000000.evidence"), []byte("x"), 0o600)
		}, ErrAuditUnexpectedState},
	}
	for name, c := range refuse {
		t.Run(name, func(t *testing.T) {
			dir, p, req := legacyFixture(t, c.content)
			if c.req != nil {
				req = c.req(req)
			}
			if c.extra != nil {
				c.extra(dir)
			}
			before := snapshotFiles(t, dir)
			if err := adoptLegacyLedger(p, req, c.o); !errors.Is(err, c.want) {
				t.Fatalf("%v want %v", err, c.want)
			}
			after := snapshotFiles(t, dir)
			delete(after, lockFileName) // a refusal after verification may have created the (empty) lock file
			if !sameFiles(before, after) {
				t.Fatal("a refused adoption changed ledger, marker or evidence")
			}
		})
	}
	dir, p, req := legacyFixture(t, good)
	if os.Geteuid() != 0 {
		if err := AdoptLegacyLedger(p, req); !errors.Is(err, ErrNotAuthorized) {
			t.Fatal(err)
		}
	}
	must(t, adoptLegacyLedger(p, req, root0))
	if string(readFileT(t, p)) != good {
		t.Fatal("ledger bytes changed")
	}
	m := readMarkerFile(t, dir)
	if m.Init.Method != initAdopted || m.Init.AdoptedSeq != 2 || m.Lifecycle.State != lifeClean || m.Incident != nil {
		t.Fatalf("%+v", m)
	}
	if s := plainOpen(t, p).status(); !s.CriticalEligible {
		t.Fatalf("%+v", s)
	}
}

func TestR2_AdoptionCannotResetAnIncidentOrReadoptAuditSubsystemHistory(t *testing.T) {
	// with a marker present adoption refuses
	dir, p, id := openIncident(t)
	before := snapshotFiles(t, dir)
	if err := adoptLegacyLedger(p, AdoptRequest{ConfirmProvenance: true, ExpectedRecords: 1, ExpectedTipHash: strings.Repeat("a", 64)}, root0); !errors.Is(err, ErrAuditAlreadyInitialized) {
		t.Fatal(err)
	}
	requireUnchanged(t, dir, before)
	// marker deleted after an acknowledgment: the ledger holds reserved records, so adoption refuses
	must(t, ackAs(p, id, asRoot))
	must(t, os.Remove(filepath.Join(dir, stateFileName)))
	recs, err := ReadVerified(p)
	must(t, err)
	last := recs[len(recs)-1]
	err = adoptLegacyLedger(p, AdoptRequest{ConfirmProvenance: true, ExpectedRecords: last.Seq, ExpectedTipHash: last.Hash}, root0)
	if !errors.Is(err, ErrAdoptionRefused) {
		t.Fatalf("%v", err)
	}
}

func TestR2_InterruptedAdoptionResumesOnlyByExplicitAdoption(t *testing.T) {
	for k := 0; ; k++ {
		dir, p, req := legacyFixture(t, goldenLedger(2))
		plan := newPlan()
		plan.failIdx = k
		err := adoptLegacyLedger(p, req, adoptOptions{euid: root0.euid, open: openOptions{fsFault: plan.hook}})
		if err == nil {
			if plan.calls <= k {
				break
			}
			t.Fatalf("boundary %d", k)
		}
		if _, serr := os.Stat(filepath.Join(dir, stateFileName)); serr != nil {
			if d, oerr := OpenDurable(p); oerr == nil {
				_ = d.Close()
				t.Fatal("a normal start completed the adoption")
			}
			must(t, adoptLegacyLedger(p, req, root0))
		}
		if string(readFileT(t, p)) != goldenLedger(2) {
			t.Fatal("ledger changed")
		}
		must(t, plainOpen(t, p).Close())
		if k > 40 {
			t.Fatal("runaway")
		}
	}
}

func TestR2_PreviousDevelopmentMarkerFormatIsRejectedNotMigrated(t *testing.T) {
	dir, p := freshState(t)
	for _, old := range []string{markerV1New, markerV1Full, markerV1Recovery} {
		if _, err := decodeMarker([]byte(old)); !errors.Is(err, ErrAuditMarker) || !strings.Contains(err.Error(), "unsupported marker format") {
			t.Fatalf("%v", err)
		}
		must(t, os.WriteFile(filepath.Join(dir, stateFileName), []byte(old), 0o600))
		before := snapshotFiles(t, dir)
		if _, err := OpenDurable(p); !errors.Is(err, ErrAuditMarker) {
			t.Fatal(err)
		}
		if err := InitializeLedger(p); !errors.Is(err, ErrAuditAlreadyInitialized) {
			t.Fatal(err)
		}
		requireUnchanged(t, dir, before)
	}
}

func TestR2_MarkerLifecycleInvariants(t *testing.T) {
	good, err := decodeMarker([]byte(goldenMarkerFull))
	must(t, err)
	for name, f := range map[string]func(m *stateMarker){
		"epoch 0 active":             func(m *stateMarker) { m.Lifecycle.Epoch = 0 },
		"bad lifecycle state":        func(m *stateMarker) { m.Lifecycle.State = "stopped" },
		"bad lifecycle id":           func(m *stateMarker) { m.Lifecycle.ID = "x" },
		"lifecycle equals init":      func(m *stateMarker) { m.Lifecycle.ID = m.Init.ID },
		"bad init id":                func(m *stateMarker) { m.Init.ID = strings.Repeat("0", 31) },
		"fresh with adopted seq":     func(m *stateMarker) { m.Init.Method = initFresh },
		"adopted without seq":        func(m *stateMarker) { m.Init.AdoptedSeq = 0 },
		"incident without lifecycle": func(m *stateMarker) { m.Incident.Lifecycle = "" },
		"ack before its boundary":    func(m *stateMarker) { m.LastAck.AckSeq = m.LastAck.AfterSeq },
		"ack unknown reason":         func(m *stateMarker) { m.LastAck.Reason = "nope" },
		"ack equals open incident":   func(m *stateMarker) { m.LastAck.Incident = m.Incident.ID },
		"zero length recovery":       func(m *stateMarker) { m.Incident.Recovery.Length = 0 },
	} {
		m := good
		inc, ack := *good.Incident, *good.LastAck
		rec := *good.Incident.Recovery
		inc.Recovery, m.Incident, m.LastAck = &rec, &inc, &ack
		f(&m)
		if _, err := decodeMarker(encodeMarker(m)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// ---- acknowledgment -----------------------------------------------------------------------------------

func TestR2_AcknowledgmentIsBoundToTheLifecycleNamed(t *testing.T) {
	dir, p, id := openIncident(t)
	stale := currentLife(p)
	before := snapshotFiles(t, dir)
	if err := acknowledgeIncident(p, id, strings.Repeat("5", 32), asRoot); !errors.Is(err, ErrLifecycleMismatch) {
		t.Fatal(err)
	}
	if err := acknowledgeIncident(p, id, "not-hex", asRoot); !errors.Is(err, ErrBadIncidentID) {
		t.Fatal(err)
	}
	requireUnchanged(t, dir, before)
	d := plainOpen(t, p) // a newer writer lifecycle starts and stops
	must(t, d.Close())
	before = snapshotFiles(t, dir)
	if err := acknowledgeIncident(p, id, stale, asRoot); !errors.Is(err, ErrLifecycleMismatch) {
		t.Fatalf("a stale request must not acknowledge a newer lifecycle: %v", err)
	}
	requireUnchanged(t, dir, before)
	life := currentLife(p)
	must(t, acknowledgeIncident(p, id, life, asRoot))
	must(t, acknowledgeIncident(p, id, life, asRoot)) // repeat: success, no second record
	if err := acknowledgeIncident(p, id, stale, asRoot); !errors.Is(err, ErrLifecycleMismatch) {
		t.Fatal(err)
	}
	recs, err := ReadVerified(p)
	must(t, err)
	last := recs[len(recs)-1]
	m := readMarkerFile(t, dir)
	if last.Event != AckEvent || last.Container != id || last.Provider != life || m.LastAck.Lifecycle != life || m.LastAck.AckSeq != last.Seq || countRecordsOf(t, p, AckEvent) != 1 {
		t.Fatalf("%+v %+v", last, m.LastAck)
	}
}

func TestR2_AcknowledgmentRefusesCorruptionAndUnsupportedFormat(t *testing.T) {
	for name, mutate := range map[string]func(dir, p string){
		"corrupted complete record": func(dir, p string) { b, _ := os.ReadFile(p); b[30] ^= 1; _ = os.WriteFile(p, b, 0o600) },
		"old marker format":         func(dir, p string) { _ = os.WriteFile(filepath.Join(dir, stateFileName), []byte(markerV1New), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			dir, p, id := openIncident(t)
			life := currentLife(p)
			mutate(dir, p)
			before := snapshotFiles(t, dir)
			if err := acknowledgeIncident(p, id, life, asRoot); err == nil {
				t.Fatal("accepted")
			}
			requireUnchanged(t, dir, before)
		})
	}
}

// ---- scanner ------------------------------------------------------------------------------------------

func TestR2Scan_Verdicts(t *testing.T) {
	g := goldenLines[1]
	for name, c := range map[string]struct {
		content, verdict, tail string
		check                  func(r ScanReport) bool
	}{
		"v1":    {goldenLedger(2), ScanCompatible, "complete", func(r ScanReport) bool { return r.Records == 2 && r.TipHash != "" && len(r.SchemaVersions) == 1 }},
		"mixed": {goldenLedger(5), ScanCompatible, "complete", func(r ScanReport) bool { return r.Records == 5 && len(r.SchemaVersions) == 2 }},
		"empty": {"", ScanCompatible, "complete", func(r ScanReport) bool { return r.Records == 0 && r.TipHash == "" }},
		"oversized": {goldenLedger(1) + strings.Repeat("a", MaxRecordBytes+9) + "\n" + g + "\n", ScanIncompatible, "complete", func(r ScanReport) bool {
			return r.Oversized == 1 && r.Records == 3 && r.MaxRecordBytes > MaxRecordBytes
		}},
		"corrupted record":                 {goldenLedger(1) + strings.Replace(g, `"user":"alice"`, `"user":"alice","user":"x"`, 1) + "\n", ScanIncompatible, "complete", func(r ScanReport) bool { return r.StrictFailures["duplicate_key"] == 1 }},
		"bad chain":                        {strings.Replace(goldenLedger(2), "alice", "mallory", 1), ScanIncompatible, "complete", func(r ScanReport) bool { return !r.ChainVerified && r.FirstFailureLine == 1 && r.TipHash == "" }},
		"torn tail":                        {goldenLedger(2) + goldenLines[2][:50], ScanRecoveryRequired, "torn", func(r ScanReport) bool { return r.Records == 2 }},
		"junk tail":                        {goldenLedger(2) + "junk", ScanIncompatible, "invalid-unterminated", func(r ScanReport) bool { return true }},
		"unterminated unverifiable record": {goldenLedger(1) + goldenLines[0], ScanIncompatible, "invalid-unterminated", func(r ScanReport) bool { return !r.ChainVerified }},
		"unsupported version":              {goldenLedger(2) + strings.Replace(goldenLines[2], `"version":2`, `"version":9`, 1) + "\n", ScanIncompatible, "complete", func(r ScanReport) bool { return r.UnsupportedVersions == 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			p := writeLedger(t, c.content)
			dir := filepath.Dir(p)
			before := snapshotFiles(t, dir)
			fi0, _ := os.Stat(p)
			r, err := ScanCompatibility(p)
			must(t, err)
			if r.Verdict != c.verdict || r.Tail != c.tail || !c.check(r) {
				t.Fatalf("%+v", r)
			}
			fi1, _ := os.Stat(p)
			if !sameFiles(before, snapshotFiles(t, dir)) || !fi0.ModTime().Equal(fi1.ModTime()) || !os.SameFile(fi0, fi1) {
				t.Fatal("the scanner changed the filesystem")
			}
			out := strings.ToLower(fmtReport(r))
			for _, secret := range []string{"alice", "bob", "db-pass", "aws", "c1", "mallory"} {
				if strings.Contains(strings.ReplaceAll(out, r.TipHash, ""), `"`+secret) {
					t.Fatalf("record content in the report: %s", out)
				}
			}
		})
	}
}

func TestR2Scan_LargeAndHostileInputsUseBoundedMemory(t *testing.T) {
	var sb strings.Builder
	d, _, p := h1aSink(t)
	for i := 0; i < 3000; i++ {
		must(t, d.Append("auth_login", "u", "", "", "", "success"))
	}
	sb.WriteString(string(readFileT(t, p)))
	sb.WriteString(strings.Repeat("z", 20<<20) + "\n")
	big := writeLedger(t, sb.String())
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	r, err := ScanCompatibility(big)
	runtime.ReadMemStats(&m1)
	must(t, err)
	if r.Records != 3002 || r.Oversized != 1 || r.Verdict != ScanIncompatible {
		t.Fatalf("%+v", r)
	}
	if grew := m1.TotalAlloc - m0.TotalAlloc; grew > 32<<20 {
		t.Fatalf("allocated %d bytes in total for a 20 MiB line plus 3000 records", grew)
	}
}

func TestR2Scan_ChangingFileIsUnstableAndUnsafeTargetsAreRefused(t *testing.T) {
	p := writeLedger(t, goldenLedger(2))
	done := false
	r, err := scanCompatibility(p, func() {
		if !done {
			done = true
			appendRaw(t, p, goldenLines[2]+"\n")
		}
	})
	must(t, err)
	if r.Verdict != ScanUnstable || r.ChainVerified {
		t.Fatalf("a live ledger must never be reported verified: %+v", r)
	}
	link := p + ".link"
	must(t, os.Symlink(p, link))
	for _, bad := range []string{link, filepath.Dir(p), p + ".missing"} {
		if _, err := ScanCompatibility(bad); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p), lockFileName)); err == nil {
		t.Fatal("the scanner created a lock file")
	}
	_ = bytes.MinRead
}

func FuzzScanner(f *testing.F) {
	f.Add([]byte(goldenLedger(5)))
	f.Add([]byte(goldenLedger(1) + "junk"))
	f.Add([]byte(goldenLedger(1) + goldenLines[0])) // unterminated but unverifiable (found by fuzzing)
	f.Add([]byte(`{"seq":0,"time":"0","event":"0","user":"0","status":"0","prev_hash":"` + strings.Repeat("0", 64) + `","hash":"` + strings.Repeat("0", 64) + `"}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 4*MaxRecordBytes {
			in = in[:4*MaxRecordBytes]
		}
		p := filepath.Join(t.TempDir(), "l")
		if err := os.WriteFile(p, in, 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := ScanCompatibility(p)
		if err != nil {
			t.Fatal(err)
		}
		_, st, verr := scanChain(bytes.NewReader(in), chainState{}, MaxRecordBytes, nil)
		_ = st
		_ = verr
		assertScannerMatchesReader(t, in, r)
		if b, _ := os.ReadFile(p); !bytes.Equal(b, in) {
			t.Fatal("modified")
		}
	})
}

func TestR2_AStaleSnapshotNeverOverwritesANewerIncidentState(t *testing.T) {
	_, p := freshState(t)
	dir := filepath.Dir(p)
	d := plainOpen(t, p)
	d.noteDropped(ClassProtective, ReasonQueueOverflow)
	d.waitPersist()
	stale := *d.snap.Load() // degraded
	d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") })
	d.waitPersist()
	d.persistIncident(&stale) // a late, older publication
	if m := readMarkerFile(t, dir); m.Incident.Severity != sevBroken {
		t.Fatalf("a stale snapshot lowered the recorded severity: %+v", m.Incident)
	}
	if s := d.status(); !s.IncidentDurable || s.State != StateBroken {
		t.Fatalf("%+v", s)
	}
}

func TestR2_EveryPublicationWakesTheWorker(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	t.Cleanup(func() { d.pmu.Lock(); d.pStopped = true; d.pcond.Broadcast(); d.pmu.Unlock() }) // never hang the suite
	for i, publish := range []func(){
		func() { d.noteDropped(ClassProtective, ReasonQueueOverflow) },
		func() { d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") }) },
	} {
		publish()
		within(t, "the persistence worker handling publication", d.waitPersist)
		if !d.status().IncidentDurable {
			t.Fatalf("publication %d was never persisted: %+v", i, d.status())
		}
	}
}

func TestR2_ClosePersistsAStateWhoseWakeupHasNotBeenHandled(t *testing.T) {
	_, p := freshState(t)
	dir := filepath.Dir(p)
	d := plainOpen(t, p)
	d.noteDropped(ClassProtective, ReasonQueueOverflow)
	d.waitPersist()
	d.publishRaw(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") }) // published, no wake-up yet
	_ = d.Close()
	if m := readMarkerFile(t, dir); m.Incident == nil || m.Incident.Severity != sevBroken || m.Lifecycle.State != lifeActive {
		t.Fatalf("pending state lost or clean published for a Broken writer: %+v %+v", m.Incident, m.Lifecycle)
	}
}

//go:build unix

package audit

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// H2-C: durable incident state, initialization, directory durability, torn-tail evidence, root-only
// acknowledgment, schema marker. Synthetic disposable fixtures only; failures are injected through
// instance-local seams (fsFault, rand, wrapFile, hook); a "crash" is the errCrash sentinel which leaves the
// disk exactly as it was at that step.

// ---- helpers ----------------------------------------------------------------------------------------

type faultPlan struct {
	mu      sync.Mutex
	calls   int
	failIdx int // fail the call with this global index (-1: none)
	step    string
	armed   atomic.Bool
	err     error
	seen    []string
}

func newPlan() *faultPlan { return &faultPlan{failIdx: -1, err: errCrash} }

func (f *faultPlan) hook(step string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, step)
	i := f.calls
	f.calls++
	if f.failIdx >= 0 && i == f.failIdx {
		return f.err
	}
	if f.step != "" && step == f.step && f.armed.Load() {
		f.armed.Store(false)
		return f.err
	}
	return nil
}

func openWith(p string, o openOptions) (*DurableSink, error) {
	if o.VerifyInterval == 0 {
		o.VerifyInterval = MaxVerifyInterval
	}
	return testOpenWith(p, o)
}

func openClean(t *testing.T, p string) *DurableSink {
	t.Helper()
	d, err := openWith(p, openOptions{})
	must(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// abandon releases everything WITHOUT the clean-close marker update: what a killed process leaves behind.
func abandon(d *DurableSink) {
	d.stopOnce.Do(func() { close(d.stop) })
	<-d.done
	d.stopPersister()
	d.mu.Lock()
	d.closed = true
	_ = d.f.Close()
	releaseOwnership(d.lock)
	d.lock = nil
	d.guard.close()
	d.mu.Unlock()
}

func readMarkerFile(t *testing.T, dir string) stateMarker {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, stateFileName))
	must(t, err)
	m, err := decodeMarker(b)
	must(t, err)
	return m
}

func writeMarkerFile(t *testing.T, dir string, m stateMarker) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(dir, stateFileName), encodeMarker(m), 0o600))
}

func rawFile(d *DurableSink) *os.File {
	switch f := d.f.(type) {
	case *os.File:
		return f
	case *partialFile:
		return f.File
	}
	panic("unexpected ledger file type")
}

func degrade(t *testing.T, d *DurableSink) {
	t.Helper()
	d.f = &partialFile{File: rawFile(d), arm: true, k: func(n int) int { return n / 2 }}
	res, _ := d.AppendEvent(evCrit("loss"))
	if res.Outcome != OutcomeFailed {
		t.Fatalf("%+v", res)
	}
}

func fsyncFence(t *testing.T, d *DurableSink) {
	t.Helper()
	d.f = &partialFile{File: rawFile(d), failSync: true}
	if res, _ := d.AppendEvent(evCrit("sync")); res.Outcome == OutcomeDurable {
		t.Fatal("durable")
	}
}

func snapshotFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	es, err := os.ReadDir(dir)
	must(t, err)
	for _, e := range es {
		if e.Type().IsRegular() {
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			out[e.Name()] = string(b)
		}
	}
	return out
}

func sameFiles(a, b map[string]string, skip ...string) bool {
	drop := func(m map[string]string) map[string]string {
		o := map[string]string{}
		for k, v := range m {
			o[k] = v
		}
		for _, s := range skip {
			delete(o, s)
		}
		return o
	}
	return sameSnap(drop(a), drop(b))
}

func countRecordsOf(t *testing.T, p, event string) int {
	t.Helper()
	recs, err := ReadVerified(p)
	must(t, err)
	n := 0
	for _, r := range recs {
		if r.Event == event {
			n++
		}
	}
	return n
}

// ---- durable incident state ---------------------------------------------------------------------------

func TestH2C_IncidentSurvivesRestartAndIsNeverHealthy(t *testing.T) {
	d, dir, p := h1aSink(t)
	degrade(t, d)
	st := d.status()
	m := readMarkerFile(t, dir)
	if m.Incident == nil || m.Incident.ID != st.IncidentID || m.Incident.State != incOpen || m.Incident.Severity != sevDegraded || !st.IncidentDurable {
		t.Fatalf("marker %+v status %+v", m.Incident, st)
	}
	abandon(d) // a killed process: no clean close
	d2 := openClean(t, p)
	s2 := d2.status()
	if s2.Healthy || s2.State != StateDegraded || !s2.IncidentRestored || s2.IncidentID != st.IncidentID || s2.ReasonCode != st.ReasonCode || !s2.IncidentDurable {
		t.Fatalf("a restart must not clear the incident: %+v", s2)
	}
	if err := d2.Append("auth_login", "continues", "", "", "", "success"); err != nil { // appends stay possible
		t.Fatal(err)
	}
	if d2.status().Healthy {
		t.Fatal("later successful appends must not clear a restored incident")
	}
}

func TestH2C_BrokenIncidentSurvivesRestartWithSeverityAndFirstCause(t *testing.T) {
	d, dir, p := h1aSink(t)
	degrade(t, d) // first incident cause: write_failed
	first := d.status()
	fsyncFence(t, d) // then Broken (OD-N10)
	m := readMarkerFile(t, dir)
	if m.Incident == nil || m.Incident.ID != first.IncidentID || m.Incident.Severity != sevBroken || m.Incident.Reason != ReasonWriteFailed {
		t.Fatalf("the same incident must be raised to broken, id and first cause kept: %+v", m.Incident)
	}
	abandon(d)
	d2 := openClean(t, p)
	if s := d2.status(); s.Healthy || s.State != StateDegraded || s.IncidentID != first.IncidentID || s.ReasonCode != ReasonWriteFailed {
		t.Fatalf("%+v", s)
	}
}

func TestH2C_InvalidMarkerFailsClosedWithoutMutation(t *testing.T) {
	d, dir, p := h1aSink(t)
	must(t, d.Close())
	good, _ := os.ReadFile(filepath.Join(dir, stateFileName))
	m := readMarkerFile(t, dir)
	enc := func(f func(*stateMarker)) []byte { c := m; f(&c); return encodeMarker(c) }
	rep := func(old, new string) []byte { return []byte(strings.Replace(string(good), old, new, 1)) }
	withInc := func(inc markerIncident) []byte { return enc(func(c *stateMarker) { c.Incident = &inc }) }
	okInc := markerIncident{ID: strings.Repeat("a", 32), State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}
	cases := map[string][]byte{
		"empty":                  {},
		"truncated":              good[:len(good)/2],
		"garbage":                []byte("not json"),
		"trailing data":          append(append([]byte{}, good...), 'x'),
		"trailing newline":       append(append([]byte{}, good...), '\n'),
		"duplicate key":          rep(`"format":2`, `"format":2,"format":1`),
		"unknown key":            rep(`"format":2`, `"format":2,"extra":1`),
		"case variant key":       rep(`"format"`, `"Format"`),
		"null value":             rep(`"format":2`, `"format":null`),
		"wrong checksum":         rep(`"check":"`, `"check":"0`),
		"checksum not hex":       rep(`"check":"`, `"check":"z`),
		"unsupported format":     enc(func(c *stateMarker) { c.Format = 1 }),
		"unknown origin":         enc(func(c *stateMarker) { c.Init.Method = "restored" }),
		"schema version 3":       enc(func(c *stateMarker) { c.Schema = markerSchema{3, "done"} }),
		"schema 2 none":          enc(func(c *stateMarker) { c.Schema = markerSchema{2, "none"} }),
		"schema 1 pending":       enc(func(c *stateMarker) { c.Schema = markerSchema{1, "pending"} }),
		"checkpoint seq0 hash":   enc(func(c *stateMarker) { c.Checkpoint = markerCheckpoint{0, strings.Repeat("1", 64)} }),
		"checkpoint bad hash":    enc(func(c *stateMarker) { c.Checkpoint = markerCheckpoint{5, "short"} }),
		"unknown reason code":    withInc(markerIncident{ID: okInc.ID, State: incOpen, Severity: sevDegraded, Reason: "something_else", Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"path as reason":         withInc(markerIncident{ID: okInc.ID, State: incOpen, Severity: sevDegraded, Reason: "/var/lib/dso", Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"wrong registry version": withInc(markerIncident{ID: okInc.ID, State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 2, Lifecycle: strings.Repeat("f", 32)}),
		"open incident no id":    withInc(markerIncident{ID: "", State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"fallback incident id":   withInc(markerIncident{ID: "incident-unavailable", State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"uppercase incident id":  withInc(markerIncident{ID: strings.Repeat("A", 32), State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"bad severity":           withInc(markerIncident{ID: okInc.ID, State: incOpen, Severity: "fatal", Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"bad state":              withInc(markerIncident{ID: okInc.ID, State: "acknowledged", Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}),
		"incident equals last_ack": enc(func(c *stateMarker) {
			c.Incident = &okInc
			c.LastAck = &markerAck{Incident: okInc.ID, Lifecycle: okInc.ID, Reason: ReasonSyncFailed, Severity: sevDegraded, AckSeq: 1}
		}),
		"bad last_ack": enc(func(c *stateMarker) { c.LastAck = &markerAck{Incident: "nope"} }),
		"oversized":    append(append([]byte{}, good...), bytes.Repeat([]byte(" "), maxMarkerBytes)...),
		"invalid utf8": rep(`"method":"fresh"`, "\"method\":\"fr\xffsh\""),
	}
	ledger, _ := os.ReadFile(p)
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			must(t, os.WriteFile(filepath.Join(dir, stateFileName), b, 0o600))
			before := snapshotFiles(t, dir)
			d2, err := openWith(p, openOptions{})
			if err == nil {
				_ = d2.Close()
				t.Fatal("a corrupt or contradictory marker must refuse startup")
			}
			if !errors.Is(err, ErrAuditMarker) && !errors.Is(err, ErrAuditSchema) {
				t.Fatalf("unexpected error class: %v", err)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatal("a refused startup mutated the state directory")
			}
			if got, _ := os.ReadFile(p); !bytes.Equal(got, ledger) {
				t.Fatal("ledger changed")
			}
		})
	}
	must(t, os.WriteFile(filepath.Join(dir, stateFileName), good, 0o600))
	d3, err := openWith(p, openOptions{})
	must(t, err) // the pristine marker still works
	_ = d3.Close()
}

func TestH2C_MarkerFilesystemObjectsFailClosed(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, dir string){
		"symlink": func(t *testing.T, dir string) {
			m := filepath.Join(dir, stateFileName)
			b, _ := os.ReadFile(m)
			must(t, os.Remove(m))
			other := filepath.Join(dir, "elsewhere")
			must(t, os.WriteFile(other, b, 0o600))
			must(t, os.Symlink(other, m))
		},
		"hard link": func(t *testing.T, dir string) {
			must(t, os.Link(filepath.Join(dir, stateFileName), filepath.Join(dir, "alias")))
		},
		"group readable": func(t *testing.T, dir string) { must(t, os.Chmod(filepath.Join(dir, stateFileName), 0o640)) },
		"directory": func(t *testing.T, dir string) {
			m := filepath.Join(dir, stateFileName)
			must(t, os.Remove(m))
			must(t, os.Mkdir(m, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, dir, p := h1aSink(t)
			must(t, d.Close())
			mutate(t, dir)
			if d2, err := openWith(p, openOptions{}); err == nil {
				_ = d2.Close()
				t.Fatal("unsafe marker object accepted")
			} else if !errors.Is(err, ErrAuditMarker) {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestH2C_MarkerPersistFailureFailsClosedAndIsNeverRecorded(t *testing.T) {
	for _, step := range []string{"create_tmp", "write_tmp", "fsync_tmp", "rename", "fsync_dir"} {
		t.Run(step, func(t *testing.T) {
			plan := newPlan()
			plan.step, plan.err = step, syscall.EIO
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			d, err := openWith(p, openOptions{fsFault: plan.hook})
			must(t, err)
			t.Cleanup(func() { _ = d.Close() })
			must(t, d.Append("auth_login", "one", "", "", "", "success"))
			before := readMarkerFile(t, dir)
			plan.armed.Store(true)
			degrade(t, d) // the incident must now be persisted, and that fails at `step`
			st := d.status()
			if !st.MarkerFailed || st.IncidentDurable || st.State != StateBroken || st.Healthy {
				t.Fatalf("a marker that could not be published must fail closed and not be reported as recorded: %+v", st)
			}
			res, err := d.AppendEvent(evCrit("after"))
			if res.Outcome != OutcomeNotStarted || res.Reason != ReasonMarkerPersist || !errors.Is(err, ErrAuditBroken) {
				t.Fatalf("a fenced writer must refuse: %+v %v", res, err)
			}
			if _, err := decodeMarker(readFileT(t, filepath.Join(dir, stateFileName))); err != nil {
				t.Fatalf("the marker on disk must stay valid: %v", err)
			}
			if step != "fsync_dir" && readMarkerFile(t, dir).Incident != nil && before.Incident == nil {
				t.Fatal("the incident reached the marker although publication failed before the rename")
			}
			if _, err := os.Stat(filepath.Join(dir, stateTmpName)); err == nil {
				t.Fatal("temporary file left behind after a non-crash failure")
			}
		})
	}
}

func readFileT(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	must(t, err)
	return b
}

// failAfterFirst lets the first draw (the lifecycle identity at open) succeed and then fails with bad.
func failAfterFirst(bad func([]byte) (int, error)) func([]byte) (int, error) {
	n := 0
	return func(b []byte) (int, error) {
		n++
		if n == 1 {
			return rand.Read(b)
		}
		return bad(b)
	}
}

func TestH2C_RandomnessFailureIsFailClosedNeverASharedFallback(t *testing.T) {
	for name, rd := range map[string]func([]byte) (int, error){
		"error":      func([]byte) (int, error) { return 0, syscall.EIO },
		"short read": func(b []byte) (int, error) { return len(b) - 1, nil },
		"all zero":   func(b []byte) (int, error) { return len(b), nil },
	} {
		t.Run(name, func(t *testing.T) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			d, err := openWith(p, openOptions{rand: failAfterFirst(rd)}) // draw 1 = lifecycle id, draw 2 = incident candidate
			must(t, err)
			must(t, d.Append("auth_login", "one", "", "", "", "success"))
			degrade(t, d)
			st := d.status()
			if st.IncidentID != "" || st.State != StateBroken || st.TerminalReasonCode != ReasonIDUnavailable || st.Healthy {
				t.Fatalf("%+v", st)
			}
			m := readMarkerFile(t, dir)
			if m.Incident == nil || m.Incident.State != incUnrecoverable || m.Incident.ID != "" || m.Incident.Reason != ReasonWriteFailed {
				t.Fatalf("an incident without an identity is recorded as unrecoverable: %+v", m.Incident)
			}
			abandon(d)
			if d2, err := openWith(p, openOptions{}); err == nil {
				_ = d2.Close()
				t.Fatal("a restart must not restore Healthy after an identity failure")
			} else if !errors.Is(err, ErrAuditUnrecoverable) {
				t.Fatalf("%v", err)
			}
			// and it can never be acknowledged
			for _, id := range []string{"", "incident-unavailable", strings.Repeat("0", 32)} {
				if err := ackAs(p, id, ackOptions{euid: func() int { return 0 }}); err == nil {
					t.Fatalf("acknowledged %q", id)
				}
			}
		})
	}
	// real randomness produces distinct 32-hex identities
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		d := &DurableSink{}
		id, err := d.newIncidentID(nil)
		must(t, err)
		if !isLowerHex(id, 32) || seen[id] || id == "incident-unavailable" {
			t.Fatalf("bad id %q", id)
		}
		seen[id] = true
	}
}

func TestH2C_IncidentIdentityConflictIsDetected(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{})
	must(t, err)
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	must(t, d.Close())
	dup := bytes.Repeat([]byte{0xab}, 16)
	m := readMarkerFile(t, dir)
	m.LastAck = &markerAck{Incident: hex.EncodeToString(dup), Lifecycle: strings.Repeat("9", 32), Reason: ReasonSyncFailed, Severity: sevDegraded, AckSeq: 1}
	writeMarkerFile(t, dir, m)
	d2, err := openWith(p, openOptions{rand: failAfterFirst(func(b []byte) (int, error) { return copy(b, dup), nil })})
	must(t, err)
	t.Cleanup(func() { abandon(d2) })
	degrade(t, d2)
	if st := d2.status(); st.IncidentID != "" || st.TerminalReasonCode != ReasonIDUnavailable || st.State != StateBroken {
		t.Fatalf("an identity equal to a previously acknowledged one must be refused: %+v", st)
	}
}

func TestH2C_MultipleIncidentsNeverOverwriteUnresolvedEvidence(t *testing.T) {
	d, dir, _ := h1aSink(t)
	degrade(t, d)
	first := d.status()
	// many concurrent further causes, incl. an Unknown and a Broken
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.noteDropped(ClassProtective, ReasonQueueOverflow)
			d.noteUnknown(ClassCritical, ReasonDeadline)
		}()
	}
	wg.Wait()
	d.mu.Lock()
	d.markBroken(coded(ReasonInterference, errors.New("later terminal cause")))
	d.mu.Unlock()
	d.waitPersist() // incident persistence is asynchronous for non-append paths (H2C-F01)
	st := d.status()
	m := readMarkerFile(t, dir)
	if st.IncidentID != first.IncidentID || m.Incident.ID != first.IncidentID || m.Incident.Reason != ReasonWriteFailed || m.Incident.Severity != sevBroken {
		t.Fatalf("the unresolved incident must keep its id and first cause: %+v %+v", st, m.Incident)
	}
	// a DIFFERENT unresolved incident already on disk is never overwritten: the writer fails closed instead
	d2, dir2, _ := h1aSink(t)
	must(t, d2.updateMarker(func(m *stateMarker) bool {
		m.Incident = &markerIncident{ID: strings.Repeat("c", 32), State: incOpen, Severity: sevDegraded, Reason: ReasonSyncFailed, Registry: 1, Lifecycle: strings.Repeat("f", 32)}
		return true
	}))
	degrade(t, d2)
	if st := d2.status(); !st.MarkerFailed || st.State != StateBroken {
		t.Fatalf("%+v", st)
	}
	if m := readMarkerFile(t, dir2); m.Incident.ID != strings.Repeat("c", 32) {
		t.Fatal("the on-disk incident was overwritten")
	}
}

func TestH2C_BothLedgerAndMarkerFailureRequiresRecoveryAfterRestart(t *testing.T) {
	plan := newPlan()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	d, err := openWith(p, openOptions{fsFault: plan.hook})
	must(t, err)
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	plan.step, plan.err = "create_tmp", syscall.EIO
	plan.armed.Store(true)
	fsyncFence(t, d) // the ledger fsync fails AND the marker cannot be written
	st := d.status()
	if st.State != StateBroken || st.IncidentDurable || !st.MarkerFailed {
		t.Fatalf("%+v", st)
	}
	if readMarkerFile(t, dir).Incident != nil {
		t.Fatal("nothing durable can have recorded the incident")
	}
	abandon(d)
	d2 := openClean(t, p)
	// H2-C-R2: the previously durable ACTIVE lifecycle makes the next start require recovery, although nothing
	// about the failure itself could be recorded.
	s := d2.status()
	if s.Healthy || s.CriticalEligible || !s.RecoveryRequired || !s.UncleanPrevious || s.ReasonCode != ReasonUnclean {
		t.Fatalf("a dual persistence failure must not restart Healthy: %+v", s)
	}
}

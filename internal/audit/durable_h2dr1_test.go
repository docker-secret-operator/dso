//go:build unix

package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func life(t *testing.T, p string) markerLifecycle {
	t.Helper()
	return readMarkerFile(t, filepath.Dir(p)).Lifecycle
}

func short(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	t.Cleanup(cancel)
	return c
}

func TestH2DR1_ActiveProducerForbidsCleanEvenOnDirectClose(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	done := d.trackProducer()
	must(t, d.Close())
	done()
	if life(t, p).State != lifeActive {
		t.Fatal("clean while a producer was active")
	}
}

func TestH2DR1_QuiescedProducersAllowClean(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	a, b := d.trackProducer(), d.trackProducer()
	result := make(chan error, 1)
	go func() { result <- d.Quiesce(context.Background()) }()
	must(t, d.Append("auth_logout", "u", "", "", "", "success")) // an already started operation records its outcome
	a()
	a() // ending twice must not release another producer
	select {
	case err := <-result:
		t.Fatalf("quiescent with a producer still active: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	b()
	must(t, <-result)
	must(t, d.Close())
	if life(t, p).State != lifeClean {
		t.Fatal("an orderly shutdown with every record durable is clean")
	}
}

func TestH2DR1_QuiesceTimeoutAndLateRegistrationForbidClean(t *testing.T) {
	for name, run := range map[string]func(t *testing.T, d *DurableSink){
		"producer outlives the deadline": func(t *testing.T, d *DurableSink) {
			done := d.trackProducer()
			if err := d.Quiesce(short(t)); !errors.Is(err, ErrProducersActive) {
				t.Fatal(err)
			}
			done()
		},
		"registration after quiescence": func(t *testing.T, d *DurableSink) {
			must(t, d.Quiesce(context.Background()))
			d.trackProducer()()
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, p := freshState(t)
			d := plainOpen(t, p)
			run(t, d)
			must(t, d.Close())
			if life(t, p).State != lifeActive {
				t.Fatal("recorded clean")
			}
		})
	}
}

// The four shutdown cases have different accounting.
func TestH2DR1_ShutdownLossAccounting(t *testing.T) {
	for name, c := range map[string]struct {
		report                  func(d *DurableSink)
		clean                   bool
		lost, unknown, rejected uint64
	}{
		"critical operation denied before its side effect": {func(d *DurableSink) {
			d.accountResult(ClassCritical, Result{Outcome: OutcomeNotStarted, Reason: ReasonClosing})
		}, true, 0, 0, 1},
		"protective action already occurred":       {func(d *DurableSink) { d.noteDropped(ClassProtective, ReasonClosing) }, false, 1, 0, 0},
		"completed operation, outcome record lost": {func(d *DurableSink) { d.noteDropped(ClassOutcome, ReasonClosing) }, false, 1, 0, 0},
		"operation with uncertain completion":      {func(d *DurableSink) { d.noteUnknown(ClassCritical, ReasonDeadline) }, false, 0, 1, 0},
		"informational drop":                       {func(d *DurableSink) { d.noteDropped(ClassInformational, ReasonClosing) }, true, 0, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			_, p := freshState(t)
			d := plainOpen(t, p)
			d.BeginShutdown()
			c.report(d)
			s := d.status()
			if s.LostEvents != c.lost || s.UnknownEvents != c.unknown || s.RejectedEvents != c.rejected {
				t.Fatalf("%+v", s)
			}
			must(t, d.Close())
			m := readMarkerFile(t, filepath.Dir(p))
			if (m.Lifecycle.State == lifeClean) != c.clean || (m.Incident == nil) != c.clean {
				t.Fatalf("lifecycle %s incident %+v", m.Lifecycle.State, m.Incident)
			}
		})
	}
}

// A legacy (post-action) producer's Critical record that cannot be written is a loss, not a refused authorization.
func TestH2DR1_LegacyAppendCountsUnwrittenCriticalAsLoss(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	must(t, d.Close())
	if err := d.Append("secret_fetch", "u", "p", "s", "", "success"); err == nil {
		t.Fatal("appended after close")
	}
	if s := d.status(); s.LostEvents != 1 || s.RejectedEvents != 0 || s.State != StateDegraded {
		t.Fatalf("%+v", s)
	}
	// the typed (pre-action) form keeps its meaning
	if res, _ := d.AppendEvent(Event{Kind: "secret_fetch", User: "u", Provider: "p", Secret: "s", Status: "success"}); res.Outcome != OutcomeNotStarted {
		t.Fatal(res)
	}
	if s := d.status(); s.LostEvents != 1 || s.RejectedEvents != 1 {
		t.Fatalf("%+v", s)
	}
}

// OD-D4: a publication already in progress completes only when every prerequisite held before it began, ownership
// is retained throughout, nothing can mutate afterwards, and the waiting caller gets no early success.
func TestH2DR1_BlockedCleanPublication(t *testing.T) {
	_, p := freshState(t)
	m := &MarkerControl{}
	d, err := OpenControlledForTest(p, m)
	must(t, err)
	must(t, d.Quiesce(context.Background()))
	free := m.Block()
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	<-m.Entered
	appended := make(chan error, 1)
	go func() { appended <- d.Append("auth_logout", "u", "", "", "", "success") }()
	late := make(chan struct{})
	go func() { d.noteDropped(ClassProtective, ReasonClosing); close(late) }()
	<-late // never blocks on the publication
	select {
	case err := <-closed:
		t.Fatalf("Close reported completion during publication: %v", err)
	case err := <-appended:
		t.Fatalf("an append completed during publication: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	if s := d.status(); s.Closed || !s.Owned || life(t, p).State != lifeActive {
		t.Fatalf("ownership released or state changed early: %+v", s)
	}
	if _, err := openDurable(p, openOptions{}); !errors.Is(err, ErrAuditLocked) {
		t.Fatalf("a second writer got ownership: %v", err)
	}
	free()
	must(t, <-closed)
	if err := <-appended; err == nil {
		t.Fatal("an append succeeded after finalization")
	}
	before := readFileT(t, filepath.Join(filepath.Dir(p), stateFileName))
	d.noteDropped(ClassProtective, ReasonClosing)
	d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "late") })
	d.waitPersist()
	if string(before) != string(readFileT(t, filepath.Join(filepath.Dir(p), stateFileName))) || life(t, p).State != lifeClean {
		t.Fatal("the clean marker was changed or never written")
	}
	if recs, err := ReadVerified(p); err != nil || len(recs) != 0 {
		t.Fatal("a post-clean append reached the ledger", err)
	}
}

// A loss reported before publication begins must be seen by the decision.
func TestH2DR1_LossBeforeFinalizationIsSeen(t *testing.T) {
	for i := 0; i < 50; i++ {
		_, p := freshState(t)
		d := plainOpen(t, p)
		done := d.trackProducer()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer done()
			_ = d.Append("auth_logout", "u", "", "", "", "success")
		}()
		must(t, d.Quiesce(context.Background()))
		must(t, d.Close())
		wg.Wait()
		recs, err := ReadVerified(p)
		must(t, err)
		if life(t, p).State == lifeClean && len(recs) != 1 {
			t.Fatalf("iteration %d: clean but the event is missing", i)
		}
	}
}

// Exactly one worker may ever be started: asserted directly, before anything could crash.
func TestH2DR1_OnlyOneRecorderWorkerIsEverStarted(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	rec, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	var mu sync.Mutex
	started := 0
	gate := make(chan struct{})
	rec.hookGate = func() {
		mu.Lock()
		started++
		mu.Unlock()
		<-gate
	}
	rec.Start()
	rec.Start()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) && rec.workers.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	if n := rec.workers.Load(); n != 1 {
		t.Fatalf("%d recorder workers were started, want exactly 1", n)
	}
	close(gate) // the hook stays installed (the worker reads it); once the gate is open it passes straight through
	must(t, rec.Close(context.Background()))
	must(t, d.Close())
}

// Every file that reports audit events must register its producers: a new call site fails here until reviewed.
func TestH2DR1_AuditCallSitesAreKnown(t *testing.T) {
	re := regexp.MustCompile(`audit\.Log\(`)
	got := map[string]int{}
	root := ".."
	must(t, filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || filepath.Dir(path) == filepath.Join(root, "audit") {
			return err
		}
		b, err := os.ReadFile(path)
		if n := len(re.FindAll(b, -1)); err == nil && n > 0 {
			got[filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))] = n
		}
		return err
	}))
	// watcher/controller.go: +1 rolling refusal for a missing environment secret (OD-D33), reported from the
	// dispatching goroutine, which is already a registered producer.
	// agent/server.go: -1 with the removed secret driver (OD-D42); +1 cancellation outcome (OD-D45); +1 InterruptOperation (H2-D.5). Vault operations record through ReleaseSecretScoped,
	// which registers its own producer, so vault listing no longer has a direct report.
	// server/rest.go: +1 for handleEmergencyAccessRemoval (H2-D.5). Both reviewed in this session.
	want := map[string]int{"agent/server.go": 11, "server/rest.go": 7, "watcher/controller.go": 8, "watcher/signal_rotation.go": 2}
	var lines []string
	for f, n := range got {
		lines = append(lines, f+"="+strconv.Itoa(n))
	}
	sort.Strings(lines)
	if len(got) != len(want) {
		t.Fatalf("audit call sites changed: %v", lines)
	}
	for f, n := range want {
		if got[f] != n {
			t.Fatalf("audit call sites changed: %v", lines)
		}
	}
}

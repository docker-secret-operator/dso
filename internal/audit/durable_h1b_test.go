//go:build unix

package audit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// H1-B: post-sync verification, serialized periodic verification, lock-free health freshness and a
// safe verifier lifecycle. Deterministic: ticks and the clock are injected; no sleeps decide outcomes.

type h1bEnv struct {
	d        *DurableSink
	dir, p   string
	tick     chan time.Time
	verified chan error
	clock    atomic.Int64
}

const h1bInterval = 10 * time.Second

func newH1B(t *testing.T) *h1bEnv {
	t.Helper()
	e := &h1bEnv{tick: make(chan time.Time), verified: make(chan error, 256)}
	e.dir = ownedDir(t)
	e.p = filepath.Join(e.dir, "audit.jsonl")
	d, err := testOpenWith(e.p, openOptions{
		Options:     Options{VerifyInterval: h1bInterval},
		tick:        func(time.Duration) (<-chan time.Time, func()) { return e.tick, func() {} },
		now:         func() time.Duration { return time.Duration(e.clock.Load()) },
		afterVerify: func(err error) { e.verified <- err },
	})
	must(t, err)
	e.d = d
	t.Cleanup(func() { _ = d.Close() })
	must(t, d.Append("auth_login", "one", "", "", "", "success"))
	return e
}

// fire delivers one tick and waits for that verification's result.
func (e *h1bEnv) fire(t *testing.T) error {
	t.Helper()
	select {
	case e.tick <- time.Now():
	case <-time.After(5 * time.Second):
		t.Fatal("the verifier is not receiving ticks")
	}
	select {
	case err := <-e.verified:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("verification did not complete")
	}
	return nil
}

func snapTree(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, r := range roots {
		_ = filepath.WalkDir(r, func(p string, de fs.DirEntry, err error) error {
			// audit.state is the H2-C state marker: it is legitimately rewritten when an incident is recorded.
			// The H1 assertions are about the LEDGER and LOCK evidence, so the marker is excluded here (it has
			// its own tests).
			if err == nil && de.Type().IsRegular() && !strings.HasPrefix(de.Name(), "audit.state") {
				b, rerr := os.ReadFile(p)
				must(t, rerr)
				out[p] = string(b)
			}
			return nil
		})
	}
	return out
}

func sameSnap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

type interference struct {
	name string
	do   func(t *testing.T, dir, p string)
}

func interferences() []interference {
	return []interference{
		{"ledger replaced", func(t *testing.T, dir, p string) {
			must(t, os.Rename(p, p+".moved"))
			must(t, os.WriteFile(p, []byte("REPLACEMENT\n"), 0o600))
		}},
		{"lock replaced", func(t *testing.T, dir, p string) {
			l := filepath.Join(dir, lockFileName)
			must(t, os.Remove(l))
			must(t, os.WriteFile(l, nil, 0o600))
		}},
		{"directory replaced", func(t *testing.T, dir, p string) {
			must(t, os.Rename(dir, dir+".orig"))
			must(t, os.Mkdir(dir, 0o700))
		}},
		{"external append", func(t *testing.T, dir, p string) { appendRaw(t, p, "EXTERNAL\n") }},
		{"external truncate", func(t *testing.T, dir, p string) { must(t, os.Truncate(p, 5)) }},
		{"permission policy violation", func(t *testing.T, dir, p string) { must(t, os.Chmod(p, 0o644)) }},
		{"hard link", func(t *testing.T, dir, p string) { must(t, os.Link(p, filepath.Join(dir, "extra-link"))) }},
	}
}

func requireInterference(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrAuditBroken) && !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("want an interference/broken error, got %v", err)
	}
}

// ---- post-sync verification ----------------------------------------------------------------------

func TestH1B_PostSyncInterferenceIsNeverSuccessAndNeverRolledBack(t *testing.T) {
	for _, phase := range []string{"during Sync", "after Sync"} {
		for _, tc := range interferences() {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				d, dir, p := h1aSink(t)
				pf := &partialFile{File: d.f.(*os.File)}
				var evidence map[string]string
				run := func() {
					tc.do(t, dir, p)
					evidence = snapTree(t, dir, dir+".orig")
				}
				if phase == "during Sync" {
					pf.syncHook = run
				} else {
					pf.syncDone = run
				}
				d.f = pf
				seq, off, prev := d.seq, d.off, d.prev
				err := d.Append("auth_login", "two", "", "", "", "success")
				if err == nil {
					t.Fatal("an append whose post-sync verification fails must never return success")
				}
				if !errors.Is(err, ErrAuditBroken) || !errors.Is(err, ErrAuditInterference) {
					t.Fatalf("got %v", err)
				}
				if !strings.Contains(err.Error(), "unknown or orphaned") {
					t.Fatalf("the error must say the durable outcome is unknown: %v", err)
				}
				for _, op := range pf.ops {
					if op == "truncate" {
						t.Fatal("rollback/truncation after detected interference")
					}
				}
				if d.seq != seq || d.off != off || d.prev != prev {
					t.Fatal("in-memory state was committed for an unverified record")
				}
				if !sameSnap(evidence, snapTree(t, dir, dir+".orig")) {
					t.Fatal("files changed after the interference (evidence not preserved)")
				}
				cause := d.reasonText()
				if st := CurrentDurableStatusFor(d); st.Healthy || !st.Owned || d.lock == nil {
					t.Fatalf("must be Broken with descriptors retained: %+v", st)
				}
				if err := d.Append("auth_login", "three", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
					t.Fatalf("got %v", err)
				}
				if d.reasonText() != cause {
					t.Fatal("the first failure cause must be preserved")
				}
				if !sameSnap(evidence, snapTree(t, dir, dir+".orig")) {
					t.Fatal("a Broken writer wrote")
				}
			})
		}
	}
}

func TestH1B_PostSyncCommitHappensOnlyAfterVerification(t *testing.T) {
	d, _, p := h1aSink(t)
	pf := &partialFile{File: d.f.(*os.File)}
	d.f = pf
	if err := d.Append("auth_login", "two", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	want := []string{"stat", "write", "sync", "stat"}
	if strings.Join(pf.ops, ",") != strings.Join(want, ",") {
		t.Fatalf("order\n got %v\nwant %v", pf.ops, want)
	}
	if d.seq != 2 {
		t.Fatal("not committed after a verified success")
	}
	verifyContinuous(t, p, 2)
}

// ---- periodic verification -----------------------------------------------------------------------

func TestH1B_IdleInterferenceIsDetectedAndTerminal(t *testing.T) {
	for _, tc := range interferences() {
		t.Run(tc.name, func(t *testing.T) {
			e := newH1B(t)
			tc.do(t, e.dir, e.p)
			evidence := snapTree(t, e.dir, e.dir+".orig")
			err := e.fire(t)
			if !errors.Is(err, ErrAuditInterference) {
				t.Fatalf("idle verification must detect %q, got %v", tc.name, err)
			}
			select {
			case <-e.d.done:
			case <-time.After(5 * time.Second):
				t.Fatal("the verifier must stop after a terminal failure")
			}
			if st := CurrentDurableStatusFor(e.d); st.Healthy || st.BrokenReason == "" {
				t.Fatalf("%+v", st)
			}
			if err := e.d.Append("auth_login", "later", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
				t.Fatalf("got %v", err)
			}
			if !sameSnap(evidence, snapTree(t, e.dir, e.dir+".orig")) {
				t.Fatal("verification or a refused append modified files")
			}
		})
	}
}

func TestH1B_IdleVerificationOfAnUntouchedLedgerKeepsItHealthy(t *testing.T) {
	e := newH1B(t)
	for i := 0; i < 3; i++ {
		if err := e.fire(t); err != nil {
			t.Fatal(err)
		}
	}
	if st := CurrentDurableStatusFor(e.d); !st.Healthy {
		t.Fatalf("%+v", st)
	}
	must(t, e.d.Append("auth_login", "two", "", "", "", "success"))
}

func TestH1B_NoFalseFencingUnderConcurrentAppendsAndVerification(t *testing.T) {
	e := newH1B(t)
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { // tick as fast as the verifier will take them
		defer bg.Done()
		for {
			select {
			case e.tick <- time.Now():
			case <-stop:
				return
			}
		}
	}()
	go func() { // drain results
		defer bg.Done()
		for {
			select {
			case <-e.verified:
			case <-stop:
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				if err := e.d.Append("auth_login", "u", "", "", "", "success"); err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	bg.Wait()
	if e.d.broken != nil {
		t.Fatalf("false fencing: %v", e.d.broken)
	}
	verifyContinuous(t, e.p, 241)
}

// flakyFile fails every third write after a partial write, so rollbacks happen continuously.
type flakyFile struct {
	*os.File
	n atomic.Int64
}

func (f *flakyFile) Write(b []byte) (int, error) {
	if f.n.Add(1)%3 == 0 {
		n, _ := f.File.Write(b[:len(b)/2])
		return n, syscall.ENOSPC
	}
	return f.File.Write(b)
}

func TestH1B_NoFalseFencingDuringSuccessfulRollbacks(t *testing.T) {
	e := newH1B(t)
	e.d.f = &flakyFile{File: e.d.f.(*os.File)}
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(2)
	go func() {
		defer bg.Done()
		for {
			select {
			case e.tick <- time.Now():
			case <-stop:
				return
			}
		}
	}()
	go func() {
		defer bg.Done()
		for {
			select {
			case <-e.verified:
			case <-stop:
				return
			}
		}
	}()
	ok := 0
	for i := 0; i < 150; i++ {
		if err := e.d.Append("auth_login", "u", "", "", "", "success"); err == nil {
			ok++
		} else if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	close(stop)
	bg.Wait()
	if e.d.broken != nil {
		t.Fatalf("rollbacks racing the verifier caused false fencing: %v", e.d.broken)
	}
	verifyContinuous(t, e.p, ok+1)
}

// gateFile blocks inside Stat so a test can hold a verification open.
type gateFile struct {
	*os.File
	entered chan struct{}
	release chan struct{}
	cur     atomic.Int32
	max     atomic.Int32
	calls   atomic.Int64
	gated   atomic.Bool
}

// waitEntered fails fast (instead of hanging) when no verification reaches the gate.
func (g *gateFile) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no verification reached the gate")
	}
}

func (g *gateFile) Stat() (os.FileInfo, error) {
	g.calls.Add(1)
	c := g.cur.Add(1)
	for {
		m := g.max.Load()
		if c <= m || g.max.CompareAndSwap(m, c) {
			break
		}
	}
	defer g.cur.Add(-1)
	if g.gated.Load() {
		g.entered <- struct{}{}
		<-g.release
	}
	return g.File.Stat()
}

func TestH1B_VerificationsNeverOverlap(t *testing.T) {
	e := newH1B(t)
	g := &gateFile{File: e.d.f.(*os.File), entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { g.gated.Store(false) }) // H2-C-R2: Close verifies the ledger before publishing clean
	g.gated.Store(true)
	e.d.f = g
	go func() { e.tick <- time.Now() }()
	g.waitEntered(t)
	go func() { e.tick <- time.Now() }() // second tick queued behind the first
	g.release <- struct{}{}
	if err := <-e.verified; err != nil {
		t.Fatal(err)
	}
	g.waitEntered(t)
	g.release <- struct{}{}
	if err := <-e.verified; err != nil {
		t.Fatal(err)
	}
	if g.max.Load() != 1 {
		t.Fatalf("verifications overlapped: max concurrency %d", g.max.Load())
	}
}

// ---- lifecycle -----------------------------------------------------------------------------------

func TestH1B_CloseStopsTheVerifierAndNothingRunsAfterClose(t *testing.T) {
	e := newH1B(t)
	g := &gateFile{File: e.d.f.(*os.File)}
	t.Cleanup(func() { g.gated.Store(false) }) // H2-C-R2: Close verifies the ledger before publishing clean
	e.d.f = g
	must(t, e.fire(t))
	must(t, e.d.Close())
	select {
	case <-e.d.done:
	default:
		t.Fatal("verifier still running after Close")
	}
	calls := g.calls.Load()
	select {
	case e.tick <- time.Now():
		t.Fatal("a tick was received after Close")
	case <-time.After(50 * time.Millisecond):
	}
	if g.calls.Load() != calls {
		t.Fatal("verification activity after Close")
	}
	must(t, e.d.Close()) // idempotent
	if st := CurrentDurableStatusFor(e.d); st.Healthy {
		t.Fatal("a closed sink must not be healthy")
	}
}

func TestH1B_CloseDuringAnInFlightVerificationDoesNotDeadlock(t *testing.T) {
	e := newH1B(t)
	g := &gateFile{File: e.d.f.(*os.File), entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { g.gated.Store(false) }) // H2-C-R2: Close verifies the ledger before publishing clean
	g.gated.Store(true)
	e.d.f = g
	go func() { e.tick <- time.Now() }()
	g.waitEntered(t)
	closed := make(chan error, 1)
	go func() { closed <- e.d.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a verification still held the descriptor")
	case <-time.After(50 * time.Millisecond):
	}
	g.gated.Store(false) // H2-C-R2: Close itself verifies the ledger before publishing a clean lifecycle
	g.release <- struct{}{}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close deadlocked with the verifier")
	}
}

func TestH1B_OptionsAreValidated(t *testing.T) {
	p := filepath.Join(ownedDir(t), "audit.jsonl")
	if _, err := OpenDurableWithOptions(p, Options{VerifyInterval: 500 * time.Millisecond}); err == nil {
		t.Fatal("an interval below the minimum must be rejected")
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("a rejected configuration must not create the ledger")
	}
	prepareState(p) // explicit initialization (H2-C-R2)
	d, err := OpenDurableWithOptions(p, Options{VerifyInterval: MinVerifyInterval})
	must(t, err)
	if d.interval != MinVerifyInterval {
		t.Fatal("interval not applied")
	}
	must(t, d.Close())
	d2, err := testOpen(p)
	must(t, err)
	defer d2.Close()
	if d2.interval != DefaultVerifyInterval || DefaultVerifyInterval != 5*time.Second {
		t.Fatalf("default interval %v", d2.interval)
	}
}

// ---- health freshness ----------------------------------------------------------------------------

// blockSyncFile blocks Sync until released.
type blockSyncFile struct {
	*os.File
	entered chan struct{}
	release chan struct{}
}

func (b *blockSyncFile) Sync() error {
	b.entered <- struct{}{}
	<-b.release
	return b.File.Sync()
}

func TestH1B_StatusReadsDoNotBlockBehindABlockedFsync(t *testing.T) {
	e := newH1B(t)
	SetDurable(e.d)
	t.Cleanup(func() { SetDurable(nil) })
	b := &blockSyncFile{File: e.d.f.(*os.File), entered: make(chan struct{}), release: make(chan struct{})}
	e.d.f = b
	appendDone := make(chan error, 1)
	go func() { appendDone <- e.d.Append("auth_login", "two", "", "", "", "success") }()
	<-b.entered // the append now holds the writer mutex inside fsync
	got := make(chan DurableStatus, 1)
	go func() { got <- CurrentDurableStatus() }()
	select {
	case st := <-got:
		if !st.Enabled || st.Closed {
			t.Fatalf("%+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("status read blocked behind the writer mutex")
	}
	b.release <- struct{}{}
	if err := <-appendDone; err != nil {
		t.Fatal(err)
	}
}

func TestH1B_StaleVerificationIsReportedSeparatelyFromInterference(t *testing.T) {
	e := newH1B(t)
	SetDurable(e.d)
	t.Cleanup(func() { SetDurable(nil) })
	if st := CurrentDurableStatus(); !st.Healthy || st.Stale {
		t.Fatalf("%+v", st)
	}
	e.clock.Store(int64(staleFactor*h1bInterval) + 1) // just past the threshold, no verification ran
	st := CurrentDurableStatus()
	if !st.Stale || st.Healthy || st.BrokenReason != "" || st.Closed {
		t.Fatalf("stale must be unhealthy but NOT broken: %+v", st)
	}
	if e.d.broken != nil || e.d.reasonText() != "" {
		t.Fatal("stale verification must not be recorded as interference")
	}
	e.clock.Store(int64(staleFactor * h1bInterval)) // exactly at the threshold is still fresh
	if st := CurrentDurableStatus(); st.Stale {
		t.Fatalf("%+v", st)
	}
	e.clock.Store(int64(100 * time.Second))
	if !CurrentDurableStatus().Stale {
		t.Fatal("expected stale")
	}
	must(t, e.fire(t)) // a successful verification refreshes freshness
	if st := CurrentDurableStatus(); st.Stale || !st.Healthy {
		t.Fatalf("%+v", st)
	}
	e.clock.Store(int64(200 * time.Second))
	must(t, e.d.Append("auth_login", "two", "", "", "", "success")) // stale does not stop appends; a verified append refreshes
	if st := CurrentDurableStatus(); st.Stale || !st.Healthy {
		t.Fatalf("%+v", st)
	}
}

func TestH1B_BrokenAndClosedNeverReportHealthy(t *testing.T) {
	e := newH1B(t)
	SetDurable(e.d)
	t.Cleanup(func() { SetDurable(nil) })
	must(t, os.Chmod(e.p, 0o644))
	if err := e.fire(t); !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("got %v", err)
	}
	st := CurrentDurableStatus()
	if st.Healthy || st.BrokenReason == "" || st.Stale {
		t.Fatalf("%+v", st)
	}
	e2 := newH1B(t)
	must(t, e2.d.Close())
	SetDurable(e2.d)
	st = CurrentDurableStatus()
	if st.Healthy || !st.Closed || st.Owned {
		t.Fatalf("%+v", st)
	}
}

func TestH1B_ConcurrentStatusAppendVerifyAndCloseAreRaceFree(t *testing.T) {
	e := newH1B(t)
	SetDurable(e.d)
	t.Cleanup(func() { SetDurable(nil) })
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = CurrentDurableStatus()
				}
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case e.tick <- time.Now():
			case <-stop:
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-e.verified:
			case <-stop:
				return
			}
		}
	}()
	var aw sync.WaitGroup
	for g := 0; g < 3; g++ {
		aw.Add(1)
		go func() {
			defer aw.Done()
			for i := 0; i < 40; i++ {
				_ = e.d.Append("auth_login", "u", "", "", "", "success")
			}
		}()
	}
	closed := make(chan struct{})
	go func() { _ = e.d.Close(); close(closed) }()
	aw.Wait()
	<-closed
	close(stop)
	wg.Wait()
	if e.d.broken != nil {
		t.Fatalf("close/append/verify races must not fence: %v", e.d.broken)
	}
	if _, err := ReadVerified(e.p); err != nil {
		t.Fatalf("ledger must still verify: %v", err)
	}
}

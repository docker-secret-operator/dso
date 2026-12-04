//go:build unix

package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newAuthEnv is newRecEnv on a disposable ledger with schema v2 explicitly activated: authorization requires it.
func newAuthEnv(t *testing.T, opts RecorderOptions, start bool) *recEnv {
	t.Helper()
	e := newRecEnv(t, opts, start)
	if _, err := e.sink.activateSchemaV2(); err != nil {
		t.Fatal(err)
	}
	return e
}

func testOp(t *testing.T) Operation {
	t.Helper()
	id, err := NewOperationID()
	must(t, err)
	op, err := NewSecretReleaseOperation(id, "synthetic-actor", "prov", "name", "c1")
	must(t, err)
	return op
}

func grantFor(t *testing.T, e *recEnv) (*Authorization, Operation) {
	t.Helper()
	op := testOp(t)
	a, err := e.rec.Authorize(context.Background(), op)
	must(t, err)
	return a, op
}

func TestH2D_OperationConstructorsAreTrustedAndStrict(t *testing.T) {
	id, err := NewOperationID()
	must(t, err)
	for name, build := range map[string]func() (Operation, error){
		"login":    func() (Operation, error) { return NewLoginOperation(id, "u") },
		"release":  func() (Operation, error) { return NewSecretReleaseOperation(id, "u", "p", "s", "") },
		"rotation": func() (Operation, error) { return NewManualRotationOperation(id, "u", "s") },
	} {
		op, err := build()
		must(t, err)
		ev := op.event()
		if c, ok := Classify(ev.Kind, ev.Status); !ok || c != ClassCritical || isReservedKind(ev.Kind) || ev.OperationID != id {
			t.Errorf("%s: class %v %v event %+v", name, c, ok, ev)
		}
	}
	zero := strings.Repeat("0", 32)
	long := strings.Repeat("a", MaxEventFieldBytes+1)
	for name, build := range map[string]func() (Operation, error){
		"no id":               func() (Operation, error) { return NewLoginOperation("", "u") },
		"zero id":             func() (Operation, error) { return NewLoginOperation(zero, "u") },
		"upper id":            func() (Operation, error) { return NewLoginOperation(strings.ToUpper(id[:31]+"a"), "u") },
		"no actor":            func() (Operation, error) { return NewLoginOperation(id, "") },
		"newline actor":       func() (Operation, error) { return NewLoginOperation(id, "a\nb") },
		"bad utf8":            func() (Operation, error) { return NewLoginOperation(id, "a\xff") },
		"long actor":          func() (Operation, error) { return NewLoginOperation(id, long) },
		"release no secret":   func() (Operation, error) { return NewSecretReleaseOperation(id, "u", "p", "", "") },
		"release no provider": func() (Operation, error) { return NewSecretReleaseOperation(id, "u", "", "s", "") },
		"rotation no secret":  func() (Operation, error) { return NewManualRotationOperation(id, "u", "") },
		"too large": func() (Operation, error) {
			m := long[:MaxEventFieldBytes]
			return NewSecretReleaseOperation(id, m, m, m, m)
		},
	} {
		op, err := build()
		if !errors.Is(err, ErrOperationInvalid) || op != (Operation{}) {
			t.Errorf("%s accepted: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "aaaa") {
			t.Errorf("%s: the error echoes the field", name)
		}
	}
	e := newAuthEnv(t, RecorderOptions{}, true)
	if _, err := e.rec.Authorize(context.Background(), Operation{}); !errors.Is(err, ErrOperationInvalid) {
		t.Fatalf("zero operation: %v", err)
	}
}

func TestH2D_AuthorizationIsSingleUseAndOperationBound(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, true)
	a, op := grantFor(t, e)
	other := testOp(t)
	if err := a.Consume(context.Background(), other); !errors.Is(err, ErrAuthorizationMismatch) {
		t.Fatalf("wrong operation identity: %v", err)
	}
	login, err := NewLoginOperation(op.id, op.actor)
	must(t, err)
	if err := a.Consume(context.Background(), login); !errors.Is(err, ErrAuthorizationMismatch) {
		t.Fatalf("wrong operation type: %v", err)
	}
	wider := op
	wider.scope = "c2"
	if err := a.Consume(context.Background(), wider); !errors.Is(err, ErrAuthorizationMismatch) {
		t.Fatalf("wrong scope: %v", err)
	}
	copied := *a
	must(t, a.Consume(context.Background(), op))
	for _, x := range []*Authorization{a, &copied} {
		if err := x.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationUsed) {
			t.Fatalf("replay: %v", err)
		}
	}
	for _, x := range []*Authorization{nil, {}} {
		if err := x.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationInvalid) {
			t.Fatalf("forged: %v", err)
		}
	}
	recs, err := ReadVerified(e.p)
	must(t, err)
	if len(recs) != 3 || recs[0].Event != ActivationEvent || recs[1].Event != LifecycleEvent || recs[1].OperationID != e.sink.snap.Load().lifeID ||
		recs[2].Event != SecretAuthorizationEvent || recs[2].Status != authorizedStatus || recs[2].OperationID != op.id {
		t.Fatalf("%+v", recs)
	}
}

func TestH2D_ConcurrentConsumptionSucceedsExactlyOnce(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, true)
	a, op := grantFor(t, e)
	var ok, used atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			switch err := a.Consume(context.Background(), op); {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrAuthorizationUsed):
				used.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || used.Load() != 63 {
		t.Fatalf("ok %d used %d", ok.Load(), used.Load())
	}
}

func TestH2D_ConsumptionRefusedAfterEveryTransition(t *testing.T) {
	for name, c := range map[string]struct {
		change func(d *DurableSink)
		want   error
	}{
		"degraded": {func(d *DurableSink) { d.noteDropped(ClassProtective, ReasonQueueOverflow) }, ErrWriterNotEligible},
		"broken": {func(d *DurableSink) {
			d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") })
		}, ErrWriterNotEligible},
		"marker failed":   {func(d *DurableSink) { d.publishRaw(func(s *healthSnap) { s.markerFailed = true }) }, ErrWriterNotEligible},
		"sealed":          {func(d *DurableSink) { d.Seal() }, ErrWriterNotEligible},
		"closing":         {func(d *DurableSink) { d.publish(func(s *healthSnap) { s.closing = true }) }, ErrWriterNotEligible},
		"other lifecycle": {func(d *DurableSink) { d.publish(func(s *healthSnap) { s.lifeID = strings.Repeat("a", 32) }) }, ErrWriterNotEligible},
		"inactive":        {func(d *DurableSink) { d.publish(func(s *healthSnap) { s.lifeActive = false }) }, ErrWriterNotEligible},
		"stale verification": {func(d *DurableSink) {
			base := d.now
			d.now = func() time.Duration { return base() + staleFactor*d.interval + time.Second }
		}, ErrWriterNotEligible},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t, RecorderOptions{}, true)
			a, op := grantFor(t, e)
			c.change(e.sink)
			if err := a.Consume(context.Background(), op); !errors.Is(err, c.want) {
				t.Fatalf("consume: %v", err)
			}
			if err := a.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationUsed) {
				t.Fatalf("a refused authorization must stay burned: %v", err)
			}
			if name == "other lifecycle" {
				return // a NEW authorization binds to the current lifecycle by definition
			}
			if _, err := e.rec.Authorize(context.Background(), testOp(t)); !errors.Is(err, ErrWriterNotEligible) {
				t.Fatalf("new authorization: %v", err)
			}
		})
	}
}

// The race "degraded after the check, before the action" is decided by the compare-and-swap, deterministically:
// the hook runs between the eligibility check and the linearization point.
func TestH2D_IncidentBetweenCheckAndLinearizationWins(t *testing.T) {
	for name, c := range map[string]struct {
		during func(d *DurableSink)
		ok     bool
	}{
		"incident":       {func(d *DurableSink) { d.noteDropped(ClassProtective, ReasonQueueOverflow) }, false},
		"seal":           {func(d *DurableSink) { d.Seal() }, false},
		"benign publish": {func(d *DurableSink) { d.noteRejected() }, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t, RecorderOptions{}, true)
			a, op := grantFor(t, e)
			var once sync.Once
			e.sink.consumeHook = func() { once.Do(func() { c.during(e.sink) }) }
			err := a.Consume(context.Background(), op)
			if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrWriterNotEligible)) {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestH2D_ConcurrentIncidentPublicationNeverAuthorizesAfterwards(t *testing.T) {
	for i := 0; i < 30; i++ {
		e := newAuthEnv(t, RecorderOptions{}, true)
		a, op := grantFor(t, e)
		var published atomic.Bool
		done := make(chan struct{})
		go func() {
			e.sink.noteDropped(ClassProtective, ReasonQueueOverflow)
			published.Store(true)
			close(done)
		}()
		after := published.Load()
		err := a.Consume(context.Background(), op)
		<-done
		if after && err == nil {
			t.Fatal("consumed after the incident was already published")
		}
	}
}

func TestH2D_ExpiryAndCancellation(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, true)
	var skew atomic.Int64
	e.rec.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	a, op := grantFor(t, e)
	skew.Store(int64(time.Hour))
	if err := a.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationExpired) {
		t.Fatalf("expired: %v", err)
	}
	skew.Store(0)
	a, op = grantFor(t, e)
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Consume(dead, op); !errors.Is(err, ErrAuthorizationCancelled) {
		t.Fatalf("cancelled at consume: %v", err)
	}
	req, cancelReq := context.WithCancel(context.Background())
	op = testOp(t)
	a, err := e.rec.Authorize(req, op)
	must(t, err)
	cancelReq()
	if err := a.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationCancelled) {
		t.Fatalf("cancelled request: %v", err)
	}
}

func TestH2D_LateDurableNeverAuthorizes(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, false)
	var skew atomic.Int64
	e.rec.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	e.rec.hookStarted = func() { skew.Store(int64(time.Hour)) } // the deadline passes while persisting
	e.rec.waitFn = func(time.Time) time.Duration { return 30 * time.Second }
	e.rec.Start()
	a, err := e.rec.Authorize(context.Background(), testOp(t))
	if a != nil || !errors.Is(err, ErrAuthorizationRefused) || !strings.Contains(err.Error(), "durable, late true") {
		t.Fatalf("a=%v err=%v", a, err)
	}
	if e.rec.Status().DurableLate != 1 {
		t.Fatalf("%+v", e.rec.Status())
	}
}

func TestH2D_UnknownFailedAndNotStartedNeverAuthorize(t *testing.T) {
	t.Run("unknown (in flight at the deadline)", func(t *testing.T) {
		e := newAuthEnv(t, RecorderOptions{CriticalDeadline: 50 * time.Millisecond}, true)
		e.g.blocking.Store(true)
		a, err := e.rec.Authorize(context.Background(), testOp(t))
		e.g.free()
		if a != nil || !strings.Contains(err.Error(), "outcome unknown") {
			t.Fatalf("%v %v", a, err)
		}
	})
	t.Run("failed (sync error)", func(t *testing.T) {
		e := newAuthEnv(t, RecorderOptions{}, false)
		e.sink.f = &failSync{File: e.g.File}
		e.rec.Start()
		a, err := e.rec.Authorize(context.Background(), testOp(t))
		if a != nil || !errors.Is(err, ErrAuthorizationRefused) {
			t.Fatalf("%v %v", a, err)
		}
	})
	t.Run("not started (recorder not running)", func(t *testing.T) {
		e := newAuthEnv(t, RecorderOptions{}, false)
		a, err := e.rec.Authorize(context.Background(), testOp(t))
		if a != nil || !strings.Contains(err.Error(), "outcome not_started") {
			t.Fatalf("%v %v", a, err)
		}
	})
}

type failSync struct{ *os.File }

func (f *failSync) Sync() error { return errors.New("synthetic sync failure") }

func TestH2D_NoRecorderOnAClosingSinkAndNoCleanAfterRefusals(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	must(t, d.Close())
	if _, err := NewRecorder(d, RecorderOptions{}); !errors.Is(err, ErrSinkClosing) {
		t.Fatalf("recorder on a closed sink: %v", err)
	}
	if d.recOwned.Load() {
		t.Fatal("the refused recorder kept ownership")
	}
	for i := 0; i < 100; i++ {
		_, p := freshState(t)
		d := plainOpen(t, p)
		var rerr error
		done := make(chan struct{})
		go func() { _, rerr = NewRecorder(d, RecorderOptions{}); close(done) }()
		must(t, d.Close())
		<-done
		m := readMarkerFile(t, filepath.Dir(p))
		// either Close saw the ownership claim (not clean) or the recorder saw Close and was refused
		if rerr == nil && m.Lifecycle.State == lifeClean {
			t.Fatalf("iteration %d: a recorder was attached and the lifecycle is clean", i)
		}
		if rerr != nil && !errors.Is(rerr, ErrSinkClosing) {
			t.Fatal(rerr)
		}
	}
}

func TestH2D_ForbidCleanAndCleanDeadline(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(d *DurableSink)
		want    string
	}{
		"normal":          {func(*DurableSink) {}, lifeClean},
		"forbidden":       {func(d *DurableSink) { d.ForbidClean() }, lifeActive},
		"deadline passed": {func(d *DurableSink) { d.SetCleanDeadline(time.Now().Add(-time.Second)) }, lifeActive},
		"deadline ahead":  {func(d *DurableSink) { d.SetCleanDeadline(time.Now().Add(time.Hour)) }, lifeClean},
		"sealed only":     {func(d *DurableSink) { d.Seal() }, lifeClean},
	} {
		t.Run(name, func(t *testing.T) {
			dir, p := freshState(t)
			d := plainOpen(t, p)
			c.prepare(d)
			must(t, d.Close())
			if got := readMarkerFile(t, dir).Lifecycle.State; got != c.want {
				t.Fatalf("lifecycle %s, want %s", got, c.want)
			}
		})
	}
}

// The confirmation is bound to the ledger verified under the retained lock: values from an earlier inspection of
// a ledger that has since changed (or of another ledger) are refused and nothing is published.
func TestH2D_AdoptionRefusesALedgerChangedSinceInspection(t *testing.T) {
	root := adoptOptions{euid: func() int { return 0 }}
	p := filepath.Join(ownedDir(t), "audit.jsonl")
	lines := syntheticLines(t, 3)
	two := lines[:len(syntheticLines(t, 2))]
	must(t, os.WriteFile(p, two, 0o600))
	_, st, err := scanChain(strings.NewReader(string(two)), chainState{}, MaxRecordBytes, nil)
	must(t, err)
	req := AdoptRequest{ConfirmProvenance: true, ExpectedRecords: st.seq, ExpectedTipHash: hexLower(st.prev)}
	for name, content := range map[string][]byte{"grew": lines, "rolled back": two[:len(syntheticLines(t, 1))], "replaced": []byte(goldenLedger(2))} {
		must(t, os.WriteFile(p, content, 0o600))
		if err := adoptLegacyLedger(p, req, root); !errors.Is(err, ErrAdoptionRefused) {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(p), stateFileName)); err == nil {
			t.Fatalf("%s: a marker was published", name)
		}
	}
}

// Whatever the (untrusted) field text, an accepted operation yields a bounded, registered, Critical,
// non-reserved record.
func FuzzOperationConstructors(f *testing.F) {
	f.Add(strings.Repeat("a", 32), "actor", "prov", "name", "scope", uint8(1))
	f.Add("", "a\nb", "audit_incident_acknowledged", "\xff", strings.Repeat("x", 600), uint8(0))
	f.Fuzz(func(t *testing.T, id, actor, provider, secret, scope string, kind uint8) {
		var op Operation
		var err error
		switch kind % 3 {
		case 0:
			op, err = NewLoginOperation(id, actor)
		case 1:
			op, err = NewSecretReleaseOperation(id, actor, provider, secret, scope)
		default:
			op, err = NewManualRotationOperation(id, actor, secret)
		}
		if err != nil {
			if op != (Operation{}) {
				t.Fatal("a refused constructor returned an operation")
			}
			return
		}
		ev := op.event()
		if c, ok := Classify(ev.Kind, ev.Status); !ok || c != ClassCritical || isReservedKind(ev.Kind) || oversize(ev) || !validUTF8Event(ev) || !isLowerHex(ev.OperationID, 32) {
			t.Fatalf("%+v", ev)
		}
	})
}

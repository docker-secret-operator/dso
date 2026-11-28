//go:build unix

package audit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// both runs one admitted attempt per credential kind and returns whether each ended in "unavailable".
func bothCredentials(t *testing.T) (wrongUnavailable, rightUnavailable bool) {
	t.Helper()
	wrong := RecordLoginRejection(context.Background())
	p, right := AuthorizeLogin(context.Background(), "synthetic-user")
	if right == nil {
		right = p.Consume(context.Background())
	}
	for _, err := range []error{wrong, right} {
		if err != nil && !errors.Is(err, ErrLoginUnavailable) && !errors.Is(err, ErrAuthorizationRefused) && !errors.Is(err, ErrWriterNotEligible) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	return wrong != nil, right != nil
}

func oracleEnv(t *testing.T) *recEnv {
	t.Helper()
	e := newAuthEnv(t, RecorderOptions{CriticalCap: 2, CriticalDeadline: 200 * time.Millisecond}, true)
	SetDurable(e.sink)
	t.Cleanup(func() { SetDurable(nil) })
	return e
}

func TestOracle_BothCredentialsGetTheSameAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		prepare     func(t *testing.T, e *recEnv)
		unavailable bool
	}{
		"healthy": {func(*testing.T, *recEnv) {}, false},
		"throttled telemetry saturated": {func(*testing.T, *recEnv) {
			for i := 0; i < 500; i++ {
				RecordLoginThrottled()
			}
		}, false},
		"all attempt places taken": {func(t *testing.T, _ *recEnv) {
			for i := 0; i < telemetryCap; i++ {
				a, err := AdmitLogin()
				must(t, err)
				t.Cleanup(a.Release)
			}
		}, true},
		"storage stalls at the record": {func(_ *testing.T, e *recEnv) { e.g.blocking.Store(true) }, true},
		"degraded":                     {func(_ *testing.T, e *recEnv) { e.sink.noteUnknown(ClassCritical, ReasonDeadline) }, true},
		"sealed":                       {func(*testing.T, *recEnv) { SealAdmission() }, true},
		"recorder closed":              {func(t *testing.T, e *recEnv) { must(t, e.rec.Close(context.Background())) }, true},
		"write failure": {func(_ *testing.T, e *recEnv) {
			e.sink.mu.Lock()
			e.sink.f = &failSync{File: e.g.File}
			e.sink.mu.Unlock()
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := oracleEnv(t)
			t.Cleanup(e.g.free)
			c.prepare(t, e)
			w, r := bothCredentials(t)
			if w != c.unavailable || r != c.unavailable {
				t.Fatalf("wrong unavailable=%v right unavailable=%v, want %v", w, r, c.unavailable)
			}
		})
	}
}

// A stall leaves the SAME durable state behind for both credentials: an unknown outcome and a degraded writer.
func TestOracle_StalledAttemptsLeaveNoCredentialDependentState(t *testing.T) {
	for _, right := range []bool{false, true} {
		e := oracleEnv(t)
		a, err := AdmitLogin()
		must(t, err)
		e.g.blocking.Store(true)
		if right {
			_, err = a.Authorize(context.Background(), "synthetic-user")
		} else {
			err = a.Rejected(context.Background())
		}
		a.Release()
		if !errors.Is(err, ErrLoginUnavailable) {
			t.Fatal(right, err)
		}
		if st := e.sink.status(); st.State != StateDegraded || st.UnknownEvents != 1 {
			t.Fatalf("right=%v: %+v", right, st)
		}
		// the stall is now older than the bound: admission refuses both without touching storage
		if _, err := AdmitLogin(); !errors.Is(err, ErrLoginUnavailable) {
			t.Fatal(err)
		}
		e.g.free()
		must(t, e.rec.Close(context.Background()))
		if st := e.sink.status(); st.State != StateDegraded || st.UnknownEvents != 1 {
			t.Fatalf("right=%v after the stall: %+v", right, st) // a late success never clears it
		}
		SetDurable(nil)
	}
}

// A writer that changes after the record was written refuses both.
func TestOracle_EligibilityLostAfterPersistence(t *testing.T) {
	for _, right := range []bool{false, true} {
		e := oracleEnv(t)
		a, err := AdmitLogin()
		must(t, err)
		SealAdmission()
		if right {
			_, err = a.Authorize(context.Background(), "synthetic-user")
		} else {
			err = a.Rejected(context.Background())
		}
		a.Release()
		if !errors.Is(err, ErrLoginUnavailable) {
			t.Fatal(right, err)
		}
		_ = e
		SetDurable(nil)
	}
}

func TestOracle_AttemptCapacityAndSingleUse(t *testing.T) {
	oracleEnv(t)
	var held []*LoginAttempt
	for i := 0; i < telemetryCap; i++ {
		a, err := AdmitLogin()
		must(t, err)
		held = append(held, a)
	}
	if _, err := AdmitLogin(); err == nil {
		t.Fatal("more attempts than the bound")
	}
	held[0].Release()
	held[0].Release()
	a, err := AdmitLogin()
	must(t, err)
	if _, err := AdmitLogin(); err == nil {
		t.Fatal("a double release freed two places")
	}
	must(t, a.Rejected(context.Background()))
	if a.Rejected(context.Background()) == nil {
		t.Fatal("an attempt was used twice")
	}
	if _, err := a.Authorize(context.Background(), "synthetic-user"); err == nil {
		t.Fatal("a used attempt authorized")
	}
	var forged LoginAttempt
	if forged.Rejected(context.Background()) == nil {
		t.Fatal("zero attempt")
	}
}

// Neither refused nor rejected traffic can use up logins for later: there is no window to exhaust (OD-D24).
func TestOracle_SustainedRejectionsNeverLockLoginOut(t *testing.T) {
	e := oracleEnv(t)
	for i := 0; i < 300; i++ {
		RecordLoginThrottled()
		if err := RecordLoginRejection(context.Background()); err != nil {
			t.Fatal(i, err)
		}
	}
	p, err := AuthorizeLogin(context.Background(), "synthetic-user")
	must(t, err)
	must(t, p.Consume(context.Background()))
	healthyAndAdmitting(t, e.sink)
}

// A client that disconnects while its record is being written creates no incident; the write is still accounted.
func TestOracle_DisconnectionIsNotAnIncident(t *testing.T) {
	for _, right := range []bool{false, true} {
		e := oracleEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		a, err := AdmitLogin()
		must(t, err)
		e.g.blocking.Store(true)
		done := make(chan error, 1)
		go func() {
			if right {
				_, aerr := a.Authorize(ctx, "synthetic-user")
				done <- aerr
				return
			}
			done <- a.Rejected(ctx)
		}()
		<-e.g.entered
		cancel()
		if err := <-done; !errors.Is(err, ErrLoginUnavailable) {
			t.Fatal(right, err)
		}
		a.Release()
		e.g.free()
		must(t, e.rec.Close(context.Background()))
		if st := e.sink.status(); st.State != StateHealthy {
			t.Fatalf("right=%v: %+v", right, st)
		}
		SetDurable(nil)
	}
}

// A rejection whose record becomes durable only after the deadline is "unavailable", like a late authorization.
func TestOracle_LateDurableIsUnavailableForBoth(t *testing.T) {
	for _, right := range []bool{false, true} {
		e := oracleEnv(t)
		var skew atomic.Int64
		e.rec.mu.Lock()
		e.rec.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
		e.rec.waitFn = func(time.Time) time.Duration { return 10 * time.Second }
		e.rec.hookStarted = func() { skew.Store(int64(time.Hour)) } // after the deadline was fixed
		e.rec.mu.Unlock()
		a, err := AdmitLogin()
		must(t, err)
		if right {
			_, err = a.Authorize(context.Background(), "synthetic-user")
		} else {
			err = a.Rejected(context.Background())
		}
		a.Release()
		if !errors.Is(err, ErrLoginUnavailable) {
			t.Fatal(right, err)
		}
		must(t, e.rec.Close(context.Background()))
		SetDurable(nil)
	}
}

func TestOracle_ThrottledQueueStaysBoundedAcrossWindows(t *testing.T) {
	e := oracleEnv(t)
	t.Cleanup(e.g.free)
	var skew atomic.Int64
	e.rec.mu.Lock()
	e.rec.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	e.rec.mu.Unlock()
	e.g.blocking.Store(true)
	for w := 0; w < 3; w++ {
		skew.Add(int64(telemetryWindow))
		for i := 0; i < throttledPerMin; i++ {
			RecordLoginThrottled()
		}
	}
	e.rec.mu.Lock()
	n := len(e.rec.tel)
	e.rec.mu.Unlock()
	if n > telemetryCap {
		t.Fatalf("%d records queued", n)
	}
}

// A write that has been running for half the deadline is a stall: nothing more is admitted, even while the writer is
// still healthy.
func TestOracle_AdmissionRefusedWhileStorageIsStalled(t *testing.T) {
	e := oracleEnv(t)
	t.Cleanup(e.g.free)
	ctx, cancel := context.WithCancel(context.Background())
	a, err := AdmitLogin()
	must(t, err)
	e.g.blocking.Store(true)
	done := make(chan error, 1)
	go func() { done <- a.Rejected(ctx) }()
	<-e.g.entered
	cancel() // the client leaves: no incident, but the write is still running
	<-done
	a.Release()
	time.Sleep(120 * time.Millisecond) // more than half of the 200 ms deadline
	if st := e.sink.status(); st.State != StateHealthy {
		t.Fatalf("%+v", st)
	}
	if _, err := AdmitLogin(); !errors.Is(err, ErrLoginUnavailable) {
		t.Fatal("admitted during a stall:", err)
	}
}

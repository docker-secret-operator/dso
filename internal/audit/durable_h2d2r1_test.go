//go:build unix

package audit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func authSink(t *testing.T, opts RecorderOptions) *recEnv {
	t.Helper()
	e := newAuthEnv(t, opts, true)
	SetDurable(e.sink)
	t.Cleanup(func() { SetDurable(nil) })
	return e
}

func healthyAndAdmitting(t *testing.T, d *DurableSink) {
	t.Helper()
	if st := d.status(); st.State != StateHealthy || st.LostEvents+st.UnknownEvents != 0 || !st.CriticalEligible || Admit(AdmitRotation) != nil {
		t.Fatalf("abuse traffic changed the writer: %+v", st)
	}
}

// High-volume rejected and throttled logins while storage is stalled: bounded, counted, no incident, and a
// legitimate authorization and outcome are still served.
func TestH2D2R1_TelemetrySaturationNeverForcesRecovery(t *testing.T) {
	e := authSink(t, RecorderOptions{CriticalCap: 4, ProtectiveCap: 4, BackgroundCap: 4, CriticalDeadline: 150 * time.Millisecond})
	e.g.blocking.Store(true)
	// The record in flight during the stall is telemetry: a login record in flight past its deadline is a storage
	// stall and degrades the writer by design (OD-D25), which is not what this test is about.
	RecordLoginThrottled()
	<-e.g.entered
	var wg sync.WaitGroup
	var refused sync.Map
	for i := 1; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				RecordLoginThrottled()
				return
			}
			refused.Store(i, RecordLoginRejection(context.Background()))
		}(i)
	}
	wg.Wait()
	s := e.rec.Status()
	if s.CriticalDepth != 0 || s.ProtectiveDepth != 0 || s.BackgroundDepth != 0 {
		t.Fatalf("telemetry used a mandatory or shared queue: %+v", s)
	}
	e.rec.mu.Lock()
	queued := len(e.rec.tel)
	e.rec.mu.Unlock()
	if queued > telemetryCap {
		t.Fatalf("%d telemetry records queued", queued)
	}
	healthyAndAdmitting(t, e.sink)
	e.g.free()
	var p *LoginPermit
	var err error
	for limit := time.Now().Add(5 * time.Second); time.Now().Before(limit); time.Sleep(time.Millisecond) {
		if p, err = AuthorizeLogin(context.Background(), "operator"); err == nil {
			break // admission resumes once the stalled write has returned
		}
	}
	must(t, err)
	must(t, p.Consume(context.Background()))
	p.Outcome(OutcomeSessionCommitted)
	must(t, e.rec.Close(context.Background()))
	st := e.sink.status()
	if st.State != StateHealthy || st.TelemetryOffered < 100 || st.TelemetryDropped == 0 || st.TelemetryRecorded == 0 ||
		st.TelemetryRecorded+st.TelemetryDropped != st.TelemetryOffered || st.TelemetryRecorded > throttledPerMin+telemetryCap+1 {
		t.Fatalf("%+v", st)
	}
	recs, err := ReadVerified(e.p)
	must(t, err)
	n, committed := 0, false
	for _, r := range recs {
		if r.Event == "auth_login" {
			n++
		}
		committed = committed || (r.Event == OutcomeEvent && r.OperationID == p.OperationID())
	}
	if uint64(n) != st.TelemetryRecorded || !committed {
		t.Fatalf("%d telemetry records, outcome recorded %v, %+v", n, committed, st)
	}
}

// Throttled refusals are rate bounded per window. Admitted logins have no window bound (OD-D24).
func TestH2D2R1_TelemetryRateBoundAndWindow(t *testing.T) {
	e := authSink(t, RecorderOptions{})
	var skew atomic.Int64
	e.rec.mu.Lock()
	e.rec.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	e.rec.mu.Unlock()
	throttle := func(n int) {
		for i := 0; i < n; i++ {
			RecordLoginThrottled()
			for limit := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Microsecond) {
				st := e.sink.status()
				if st.TelemetryRecorded+st.TelemetryDropped == st.TelemetryOffered || time.Now().After(limit) {
					break
				}
			}
		}
	}
	throttle(throttledPerMin + 20)
	if st := e.sink.status(); st.TelemetryRecorded != throttledPerMin || st.TelemetryDropped != 20 {
		t.Fatalf("%+v", st)
	}
	for i := 0; i < 3*throttledPerMin; i++ {
		must(t, RecordLoginRejection(context.Background()))
	}
	skew.Store(int64(telemetryWindow))
	throttle(1)
	if st := e.sink.status(); st.TelemetryRecorded != 4*throttledPerMin+1 {
		t.Fatalf("%+v", st)
	}
	healthyAndAdmitting(t, e.sink)
}

// A telemetry write that is attempted and fails is a genuine writer failure.
func TestH2D2R1_GenuineFailureOnATelemetryWriteStillFences(t *testing.T) {
	for name, report := range map[string]func() error{
		"rejected":  func() error { return RecordLoginRejection(context.Background()) },
		"throttled": func() error { RecordLoginThrottled(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t, RecorderOptions{}, false)
			e.sink.f = &failSync{File: e.g.File}
			e.rec.Start()
			SetDurable(e.sink)
			t.Cleanup(func() { SetDurable(nil) })
			err := report()
			if name == "rejected" && !errors.Is(err, ErrLoginUnavailable) {
				t.Fatal(err)
			}
			must(t, e.rec.Close(context.Background()))
			st := e.sink.status()
			if st.State != StateBroken || Admit(AdmitSecretRelease) == nil || st.TelemetryRecorded != 0 || st.TelemetryDropped != 1 || st.LostEvents+st.UnknownEvents == 0 {
				t.Fatalf("%+v", st)
			}
		})
	}
}

// A record queued behind a stall never starts and causes nothing; one in flight past the writer's deadline is a
// storage stall and degrades the writer (OD-D25).
func TestH2D2R1_StallPastTheDeadlineIsAnIncidentAndQueuedWorkIsNot(t *testing.T) {
	e := authSink(t, RecorderOptions{CriticalDeadline: 60 * time.Millisecond})
	e.g.blocking.Store(true)
	first := make(chan error, 1)
	go func() { first <- RecordLoginRejection(context.Background()) }() // in flight
	<-e.g.entered
	if err := RecordLoginRejection(context.Background()); !errors.Is(err, ErrLoginUnavailable) { // queued behind it
		t.Fatal(err)
	}
	if err := <-first; !errors.Is(err, ErrLoginUnavailable) {
		t.Fatal(err)
	}
	e.g.free()
	must(t, e.rec.Close(context.Background()))
	if st := e.sink.status(); st.State != StateDegraded || st.UnknownEvents != 1 || st.TelemetryRecorded != 1 || st.TelemetryDropped != 1 {
		t.Fatalf("%+v", st)
	}
}

// Telemetry dropped at shutdown is counted; a mandatory outcome lost at the same moment still creates an incident.
func TestH2D2R1_ShutdownDistinguishesTelemetryFromMandatoryLoss(t *testing.T) {
	for _, mandatory := range []bool{false, true} {
		e := authSink(t, RecorderOptions{})
		var p *LoginPermit
		if mandatory {
			var err error
			p, err = AuthorizeLogin(context.Background(), "u")
			must(t, err)
		}
		e.g.blocking.Store(true)
		RecordLoginThrottled()
		<-e.g.entered
		RecordLoginThrottled()
		if mandatory {
			p.Outcome(OutcomeSessionCommitted)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := e.rec.Close(ctx); !errors.Is(err, ErrRecorderShutdownPending) {
			t.Fatal(err)
		}
		cancel()
		e.g.free()
		must(t, e.rec.Close(context.Background()))
		st := e.sink.status()
		if st.TelemetryDropped != 1 || (st.State == StateHealthy) == mandatory || (st.LostEvents > 0) != mandatory {
			t.Fatalf("mandatory=%v %+v", mandatory, st)
		}
		SetDurable(nil)
	}
}

func TestH2D2R1_MandatoryOutcomeLossStillCreatesAnIncident(t *testing.T) {
	e := authSink(t, RecorderOptions{ProtectiveCap: 1})
	p, err := AuthorizeLogin(context.Background(), "u")
	must(t, err)
	e.g.blocking.Store(true)
	p.Outcome(OutcomeSessionCommitted)
	<-e.g.entered
	p.Outcome(OutcomeResponseFailed)
	p.Outcome(OutcomeResponseFailed) // overflow of the mandatory queue
	if st := e.sink.status(); st.State == StateHealthy || st.LostEvents != 1 {
		t.Fatalf("%+v", st)
	}
	e.g.free()
}

// ---- lifecycle record provenance (OD-D10, F02) ----

func chainOf(t *testing.T, recs []Record) string {
	t.Helper()
	var st chainState
	var out strings.Builder
	for _, r := range recs {
		r.Seq, r.Prev = st.seq+1, hexLower(st.prev)
		h := recordHash(st.prev, r)
		r.Hash = hexLower(h)
		line, err := encodeLine(r)
		must(t, err)
		out.Write(line)
		st.seq, st.prev = r.Seq, h
	}
	return out.String()
}

func TestH2D2R1_LifecycleRecordProvenance(t *testing.T) {
	const now = "2026-11-27T00:00:00Z"
	v2 := func(event, status, class, user, op string) Record {
		return Record{Version: schemaV2, Time: now, Event: event, Status: status, Class: class, User: user, OperationID: op}
	}
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	op := strings.Repeat("c", 32)
	v1 := Record{Time: now, Event: "auth_logout", User: "u", Status: "success"}
	act := v2(ActivationEvent, activationStatus, "critical", activationUser, "")
	lifeA, lifeB := v2(LifecycleEvent, lifecycleStatus, "critical", activationUser, a), v2(LifecycleEvent, lifecycleStatus, "critical", activationUser, b)
	authz := v2(AuthorizationEvent, authorizedStatus, "critical", "u", op)
	out := v2(OutcomeEvent, OutcomeSessionCommitted, "outcome", "u", op)
	for name, c := range map[string]struct {
		recs []Record
		ok   bool
	}{
		"mixed history, two lifecycles":     {[]Record{v1, act, lifeA, authz, out, lifeB, authz}, true},
		"unresolved authorization, restart": {[]Record{act, lifeA, authz, lifeB}, true},
		"missing lifecycle record":          {[]Record{act, authz}, false},
		"authorization before it":           {[]Record{act, authz, lifeA}, false},
		"lifecycle before activation":       {[]Record{lifeA, act}, false},
		"lifecycle as v1":                   {[]Record{{Time: now, Event: LifecycleEvent, Status: lifecycleStatus, User: activationUser}}, false},
		"duplicate identity adjacent":       {[]Record{act, lifeA, lifeA}, false},
		"duplicate identity later":          {[]Record{act, lifeA, authz, lifeB, lifeA}, false},
		"zero identity":                     {[]Record{act, v2(LifecycleEvent, lifecycleStatus, "critical", activationUser, zeroOperationID)}, false},
		"zero operation identity":           {[]Record{act, lifeA, v2(AuthorizationEvent, authorizedStatus, "critical", "u", zeroOperationID)}, false},
		"wrong user":                        {[]Record{act, v2(LifecycleEvent, lifecycleStatus, "critical", "operator", a)}, false},
		"wrong class":                       {[]Record{act, v2(LifecycleEvent, lifecycleStatus, "outcome", activationUser, a)}, false},
	} {
		in := chainOf(t, c.recs)
		_, _, _, err := parseChain(strings.NewReader(in))
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrChain)) {
			t.Errorf("%s: %v", name, err)
		}
		assertScannerMatchesReader(t, []byte(in), scanBytes(t, []byte(in)))
	}
}

// Identities are random, distinct per writer lifecycle, never zero, and positionally precede their records.
func TestH2D2R1_LifecycleAssociationAcrossRestarts(t *testing.T) {
	e := authSink(t, RecorderOptions{})
	var lives []string
	login := func(r *Recorder) string {
		p, err := AuthorizeLogin(context.Background(), "u")
		must(t, err)
		must(t, p.Consume(context.Background()))
		return p.OperationID()
	}
	op1 := login(e.rec)
	lives = append(lives, e.sink.snap.Load().lifeID)
	old, err := e.rec.Authorize(context.Background(), testOp(t))
	must(t, err)
	oldOp := old.g.op
	must(t, e.rec.Close(context.Background()))
	must(t, e.sink.Close())
	d := plainOpen(t, e.p)
	rec, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	rec.Start()
	SetDurable(d)
	if err := old.Consume(context.Background(), oldOp); !errors.Is(err, ErrWriterNotEligible) {
		t.Fatalf("an authorization survived its lifecycle: %v", err)
	}
	op2 := login(rec)
	lives = append(lives, d.snap.Load().lifeID)
	must(t, rec.Close(context.Background()))
	must(t, d.Close())
	recs, err := ReadVerified(e.p)
	must(t, err)
	cur := ""
	of := map[string]string{}
	var anchors []string
	for _, r := range recs {
		if r.Event == LifecycleEvent {
			cur = r.OperationID
			anchors = append(anchors, cur)
		}
		if r.Event == AuthorizationEvent {
			of[r.OperationID] = cur
		}
	}
	if len(anchors) != 2 || lives[0] == lives[1] || anchors[0] != lives[0] || anchors[1] != lives[1] || of[op1] != lives[0] || of[op2] != lives[1] {
		t.Fatalf("anchors %v lives %v of %v", anchors, lives, of)
	}
}

// ---- forged authorization (F03) ----

func TestH2D2R1_ForgedAuthorizationIsAlwaysRefused(t *testing.T) {
	e := authSink(t, RecorderOptions{})
	op := testOp(t)
	var decoded Authorization
	must(t, json.Unmarshal([]byte(`{"g":{"sink":{},"used":false},"G":{}}`), &decoded)) //nolint:staticcheck // SA9005 is the point: nothing may be decodable into this type
	var permit LoginPermit
	must(t, json.Unmarshal([]byte(`{"grant":{},"op":{"id":"x"}}`), &permit)) //nolint:staticcheck // SA9005 is the point: nothing may be decodable into this type
	for name, a := range map[string]*Authorization{"nil": nil, "zero": {}, "literal copy": new(Authorization), "deserialized": &decoded} {
		if err := a.Consume(context.Background(), op); !errors.Is(err, ErrAuthorizationInvalid) {
			t.Errorf("%s authorization: %v", name, err)
		}
	}
	for name, p := range map[string]*LoginPermit{"nil": nil, "zero": {}, "deserialized": &permit, "grantless": {r: e.rec, op: op}} {
		if err := p.Consume(context.Background()); !errors.Is(err, ErrAuthorizationInvalid) {
			t.Errorf("%s permit: %v", name, err)
		}
	}
	// a real grant used for a manipulated descriptor
	a, real := grantFor(t, e)
	for _, forged := range []Operation{{}, {kind: opLogin, id: real.id, actor: real.actor}, func() Operation { o := real; o.id = strings.Repeat("d", 32); return o }(),
		func() Operation { o := real; o.secret = "other"; return o }()} {
		if err := a.Consume(context.Background(), forged); !errors.Is(err, ErrAuthorizationMismatch) {
			t.Errorf("manipulated descriptor %+v: %v", forged, err)
		}
	}
	// records that look like permission give none
	_, _ = e.sink.AppendEvent(Event{Kind: "secret_fetch", User: "u", Status: "success"})
	must(t, a.Consume(context.Background(), real))
}

// ---- release isolation (F09) ----

func TestH2D2R1_SyntheticActivationIsNeverPartOfARelease(t *testing.T) {
	for _, f := range []string{"../../.goreleaser.yml", "../../Dockerfile", "../../Makefile", "../../.github/workflows/release.yml", "../../scripts"} {
		fi, err := os.Stat(f)
		if errors.Is(err, os.ErrNotExist) || (err == nil && fi.IsDir()) {
			continue
		}
		must(t, err)
		if strings.Contains(string(readFileT(t, f)), "dsosynthetic") {
			t.Errorf("%s enables the synthetic build tag", f)
		}
	}
	src := string(readFileT(t, "synthetic.go"))
	if !strings.HasPrefix(src, "//go:build dsosynthetic && unix\n") || strings.Contains(src, "Getenv") || strings.Contains(src, "func init(") {
		t.Fatal("synthetic.go must be reachable only through the build tag")
	}
}

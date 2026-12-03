//go:build unix

package audit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestH2D2_V1LedgerNeverAuthorizesALogin(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true) // v1
	SetDurable(e.sink)
	t.Cleanup(func() { SetDurable(nil) })
	if err := LoginAvailable(); !errors.Is(err, ErrLoginUnavailable) {
		t.Fatal(err)
	}
	if p, err := AuthorizeLogin(context.Background(), "u"); p != nil || !errors.Is(err, ErrLoginUnavailable) {
		t.Fatal(p, err)
	}
	if err := RecordLoginRejection(context.Background()); !errors.Is(err, ErrLoginUnavailable) {
		t.Fatal(err)
	}
	if recs, err := ReadVerified(e.p); err != nil || len(recs) != 0 || e.sink.status().SchemaV2 {
		t.Fatalf("something was written or activated: %+v %v", recs, err)
	}
}

func TestH2D2_AuthenticationChainContract(t *testing.T) {
	SetDurable(nil)
	e := newAuthEnv(t, RecorderOptions{}, true)
	SetDurable(e.sink)
	t.Cleanup(func() { SetDurable(nil) })
	var ids []string
	for i := 0; i < 2; i++ {
		p, err := AuthorizeLogin(context.Background(), "operator")
		must(t, err)
		must(t, p.Consume(context.Background()))
		p.Outcome(OutcomeSessionCommitted)
		ids = append(ids, p.OperationID())
	}
	life1 := e.sink.snap.Load().lifeID
	must(t, e.rec.Close(context.Background()))
	must(t, e.sink.Close())
	raw := string(readFileT(t, e.p))
	recs, err := ReadVerified(e.p)
	must(t, err)
	if ids[0] == ids[1] || len(recs) != 6 {
		t.Fatalf("%v %+v", ids, recs)
	}
	if recs[1].Event != LifecycleEvent || recs[1].OperationID != life1 {
		t.Fatalf("lifecycle reference: %+v", recs[1])
	}
	count := map[string]int{}
	for _, r := range recs[2:] {
		if r.Version != schemaV2 || r.User != "operator" || r.Event == "auth_login" || r.Secret+r.Container+r.Provider != "" {
			t.Fatalf("%+v", r)
		}
		count[r.Event+"/"+r.Status+"/"+r.Class+"/"+r.OperationID]++
	}
	for _, id := range ids {
		if count[AuthorizationEvent+"/authorized/critical/"+id] != 1 || count[OutcomeEvent+"/session_committed/outcome/"+id] != 1 {
			t.Fatalf("correlation of %s: %v", id, count)
		}
	}
	// every identity is covered by the hash
	for _, change := range [][2]string{{ids[0], strings.Repeat("b", 32)}, {life1, strings.Repeat("c", 32)}, {"session_committed", "cancelled"}} {
		tampered := strings.Replace(raw, change[0], change[1], 1)
		if _, _, _, err := parseChain(strings.NewReader(tampered)); !errors.Is(err, ErrChain) {
			t.Fatalf("tampering %q undetected: %v", change[0], err)
		}
	}
	// a correctly hashed authentication record without a lifecycle record, or as v1, is refused
	forge := func(prefix []Record, rec Record) error {
		var st chainState
		var out strings.Builder
		for _, r := range append(append([]Record{}, prefix...), rec) {
			r.Seq, r.Prev = st.seq+1, hexLower(st.prev)
			h := recordHash(st.prev, r)
			r.Hash = hexLower(h)
			line, err := encodeLine(r)
			must(t, err)
			out.Write(line)
			st.seq, st.prev = r.Seq, h
		}
		_, _, err := scanChain(strings.NewReader(out.String()), chainState{}, MaxRecordBytes, func(Record, []byte, int64) error { return nil })
		return err
	}
	if err := forge(recs[:1], recs[2]); !errors.Is(err, ErrChain) {
		t.Fatalf("no lifecycle record: %v", err)
	}
	v1 := Record{Time: recs[2].Time, Event: AuthorizationEvent, User: "u", Status: authorizedStatus}
	if err := forge(nil, v1); !errors.Is(err, ErrChain) {
		t.Fatalf("v1 authorization record: %v", err)
	}
	for name, bad := range map[string]func(r Record) Record{
		"no operation id": func(r Record) Record { r.OperationID = ""; return r },
		"wrong class":     func(r Record) Record { r.Class = "outcome"; return r },
		"success status":  func(r Record) Record { r.Status = "success"; return r },
		"no actor":        func(r Record) Record { r.User = ""; return r },
	} {
		if err := validateV2(bad(recs[2])); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	r := scanBytes(t, []byte(raw))
	assertScannerMatchesReader(t, []byte(raw), r)
}

func TestH2D2_AdmissionBarrier(t *testing.T) {
	SetDurable(nil)
	t.Cleanup(func() { SetDurable(nil); durableRequired.Store(false) })
	all := []CriticalKind{AdmitSecretRelease, AdmitRotation, AdmitSecretFetch, AdmitProviderAdmin}
	check := func(state string, admitted bool) {
		t.Helper()
		for _, k := range all {
			if err := Admit(k); (err == nil) != admitted {
				t.Errorf("%s: %s admitted=%v err=%v", state, k, err == nil, err)
			}
		}
		for _, bad := range []CriticalKind{"", "anything", "login"} {
			if err := Admit(bad); !errors.Is(err, ErrNotAdmitted) {
				t.Errorf("%s: unknown capability %q admitted", state, bad)
			}
		}
	}
	check("local tooling without durable audit", true)
	RequireDurable()
	check("required but absent", false)
	for name, change := range map[string]func(d *DurableSink){
		"degraded": func(d *DurableSink) { d.noteDropped(ClassProtective, ReasonQueueOverflow) },
		"broken": func(d *DurableSink) {
			d.publishIncident(func(s *healthSnap) { s.breakTerminal(ReasonInterference, "x") })
		},
		"stale": func(d *DurableSink) {
			base := d.now
			d.now = func() time.Duration { return base() + staleFactor*d.interval + time.Second }
		},
		"sealed":         func(*DurableSink) { SealAdmission() },
		"shutting down":  func(d *DurableSink) { d.publish(func(s *healthSnap) { s.closing = true }) },
		"marker failed":  func(d *DurableSink) { d.publishRaw(func(s *healthSnap) { s.markerFailed = true }) },
		"closed":         func(d *DurableSink) { _ = d.Close() },
		"not yet active": func(d *DurableSink) { d.publish(func(s *healthSnap) { s.lifeActive = false }) },
	} {
		_, p := freshState(t)
		d := plainOpen(t, p)
		SetDurable(d)
		check(name+" before", true)
		change(d)
		check(name, false)
		_ = d.Close()
		SetDurable(nil)
	}
	// recovery required after an unclean lifecycle
	_, p := freshState(t)
	d := plainOpen(t, p)
	d.ForbidClean()
	must(t, d.Close())
	d = plainOpen(t, p)
	defer func() { _ = d.Close() }()
	SetDurable(d)
	check("recovery required", false)
}

func TestH2D2_LoginDuringShutdown(t *testing.T) {
	t.Run("queued and in flight", func(t *testing.T) {
		e := newAuthEnv(t, RecorderOptions{}, true)
		SetDurable(e.sink)
		t.Cleanup(func() { SetDurable(nil) })
		e.g.blocking.Store(true)
		results := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				p, err := AuthorizeLogin(context.Background(), "u")
				if err == nil {
					err = p.Consume(context.Background())
				}
				results <- err
			}()
		}
		<-e.g.entered
		SealAdmission() // shutdown begins while one authorization is in flight and one is queued
		e.g.free()
		for i := 0; i < 2; i++ {
			if err := <-results; err == nil {
				t.Fatal("a login committed after shutdown began")
			}
		}
	})
	t.Run("outcome pending", func(t *testing.T) {
		e := newAuthEnv(t, RecorderOptions{}, true)
		SetDurable(e.sink)
		t.Cleanup(func() { SetDurable(nil) })
		p, err := AuthorizeLogin(context.Background(), "u")
		must(t, err)
		must(t, p.Consume(context.Background()))
		e.g.blocking.Store(true)
		p.Outcome(OutcomeSessionCommitted)
		<-e.g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := e.rec.Close(ctx); !errors.Is(err, ErrRecorderShutdownPending) {
			t.Fatal(err)
		}
		if !e.sink.recOwned.Load() || e.sink.activeProducers() != 0 {
			t.Fatal("ownership released with a mandatory outcome in flight")
		}
		e.g.free()
	})
}

// Whatever the fields, an accepted authentication record carries a valid identity and a fixed meaning.
func FuzzAuthenticationRecords(f *testing.F) {
	f.Add(AuthorizationEvent, "authorized", "critical", strings.Repeat("a", 32), "u")
	f.Add(OutcomeEvent, "session_committed", "outcome", "", "")
	f.Add(LifecycleEvent, "active", "critical", strings.Repeat("0", 31), "system")
	f.Fuzz(func(t *testing.T, kind, status, class, op, user string) {
		r := Record{Version: schemaV2, Seq: 1, Time: "2026-11-26T00:00:00Z", Event: kind, Status: status, Class: class, OperationID: op, User: user,
			Prev: strings.Repeat("0", 64), Hash: strings.Repeat("0", 64)}
		if validateV2(r) != nil || (!authRecord(kind) && kind != LifecycleEvent) {
			return
		}
		if !isLowerHex(op, 32) || user == "" || (kind == AuthorizationEvent && (status != "authorized" || class != "critical")) ||
			(kind == OutcomeEvent && (!outcomeStatuses[status] || class != "outcome")) {
			t.Fatalf("accepted %+v", r)
		}
		if _, err := nextState(chainState{ver: schemaV1}, r); err == nil {
			t.Fatal("accepted before schema activation")
		}
		if _, err := nextState(chainState{ver: schemaV2}, r); authRecord(kind) && err == nil {
			t.Fatal("accepted without a lifecycle record")
		}
	})
}

// An authorization refused AFTER its record became durable still gets an outcome record.
func TestH2D2_RefusalAfterPersistenceRecordsNotConsumed(t *testing.T) {
	for name, change := range map[string]func(d *DurableSink){
		"shutdown": func(d *DurableSink) { d.Seal() },
		"incident": func(d *DurableSink) { d.noteDropped(ClassProtective, ReasonQueueOverflow) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t, RecorderOptions{}, true)
			SetDurable(e.sink)
			t.Cleanup(func() { SetDurable(nil) })
			e.sink.afterDurable = func() { change(e.sink) }
			p, err := AuthorizeLogin(context.Background(), "u")
			if p != nil || !errors.Is(err, ErrLoginUnavailable) || !errors.Is(err, ErrWriterNotEligible) {
				t.Fatal(p, err)
			}
			must(t, e.rec.Close(context.Background()))
			recs, err := ReadVerified(e.p)
			must(t, err)
			last := recs[len(recs)-1]
			prev := recs[len(recs)-2]
			if prev.Event != AuthorizationEvent || last.Event != OutcomeEvent || last.Status != OutcomeNotConsumed || last.OperationID != prev.OperationID {
				t.Fatalf("%+v", recs)
			}
		})
	}
}

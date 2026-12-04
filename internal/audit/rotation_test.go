//go:build unix

package audit

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func rotSpec() RotationSpec {
	return RotationSpec{ID: "rot-00000000000000ab", Actor: "operator", Provider: "p", Secret: "s", Destinations: []string{"c2", "c1"}}
}

func TestSecret_RotationIntentIsScopedAndRecorded(t *testing.T) {
	e := secretEnv(t)
	ctx, a, err := BeginRotation(context.Background(), rotSpec())
	must(t, err)
	recs, err := ReadVerified(e.p)
	must(t, err)
	last := recs[len(recs)-1]
	if last.Event != RotationAuthorizationEvent || last.Container != "c1,c2" || last.OperationID != strings.Repeat("0", 16)+"00000000000000ab" {
		t.Fatalf("%+v", last)
	}
	probe, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if err := e.sink.Quiesce(probe); !errors.Is(err, ErrProducersActive) {
		t.Fatal("an open rotation is not a producer:", err)
	}
	must(t, RequireRotation(ctx, "s"))
	must(t, RequireDelivery(ctx, "c1"))
	must(t, RequireDelivery(ctx, "c2"))
	for name, got := range map[string]error{
		"other secret": RequireRotation(ctx, "t"), "other container": RequireDelivery(ctx, "c3"), "empty container": RequireDelivery(ctx, ""),
		"no grant": RequireDelivery(context.Background(), "c1"), "release check": RequireSecret(ctx, "p", "s"),
	} {
		if !errors.Is(got, ErrSecretNotAuthorized) {
			t.Error(name, got)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if RequireDelivery(cancelled, "c1") == nil {
		t.Error("a cancelled rotation delivers")
	}
	a.Finish(RotationCommitted)
	a.Finish(RotationFailed) // ignored
	if RequireDelivery(ctx, "c1") == nil || RequireRotation(ctx, "s") == nil {
		t.Fatal("the grant outlives the rotation")
	}
	wait, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	must(t, e.sink.Quiesce(wait))
	must(t, e.rec.Close(context.Background()))
	recs, err = ReadVerified(e.p)
	must(t, err)
	var outcomes []string
	for _, r := range recs {
		if r.Event == RotationOutcomeEvent {
			outcomes = append(outcomes, r.Status)
		}
	}
	if strings.Join(outcomes, ",") != RotationCommitted {
		t.Fatal(outcomes)
	}
}

func TestSecret_RotationDoesNotStartWithoutADurableIntent(t *testing.T) {
	for name, prepare := range map[string]func(e *recEnv){
		"sealed":    func(*recEnv) { SealAdmission() },
		"degraded":  func(e *recEnv) { e.sink.noteUnknown(ClassCritical, ReasonDeadline) },
		"stalled":   func(e *recEnv) { e.g.blocking.Store(true) },
		"no writer": func(*recEnv) { SetDurable(nil) },
		"write failure": func(e *recEnv) {
			e.sink.mu.Lock()
			e.sink.f = &failSync{File: e.g.File}
			e.sink.mu.Unlock()
		},
		"lost at consume": func(e *recEnv) { e.sink.consumeHook = func() { e.sink.consumeHook = nil; e.sink.Seal() } },
	} {
		t.Run(name, func(t *testing.T) {
			e := secretEnv(t)
			prepare(e)
			ctx, a, err := BeginRotation(context.Background(), rotSpec())
			if !errors.Is(err, ErrSecretNotAuthorized) || a != nil || RequireDelivery(ctx, "c1") == nil {
				t.Fatal(err, a)
			}
		})
	}
	secretEnv(t)
	for name, change := range map[string]func(*RotationSpec){
		"no destinations": func(s *RotationSpec) { s.Destinations = nil },
		"comma in secret": func(s *RotationSpec) { s.Secret = "s,t" },
		"comma in second": func(s *RotationSpec) { s.CoDelivered = []string{"t,u"} },
		"empty second":    func(s *RotationSpec) { s.CoDelivered = []string{""} },
		"too many secrets": func(s *RotationSpec) {
			for i := 0; i < maxRotationSecrets; i++ {
				s.CoDelivered = append(s.CoDelivered, strconv.Itoa(i))
			}
		},
		"empty destination": func(s *RotationSpec) { s.Destinations = []string{""} },
		"timestamp id":      func(s *RotationSpec) { s.ID = "rot-1732700000" },
		"zero id":           func(s *RotationSpec) { s.ID = "rot-0000000000000000" },
		"no secret":         func(s *RotationSpec) { s.Secret = "" },
		"no actor":          func(s *RotationSpec) { s.Actor = "" },
	} {
		s := rotSpec()
		change(&s)
		if _, a, err := BeginRotation(context.Background(), s); err == nil || a != nil {
			t.Error(name)
		}
	}
}

func TestSecret_LostRotationOutcomeIsAnIncident(t *testing.T) {
	e := secretEnv(t)
	_, a, err := BeginRotation(context.Background(), rotSpec())
	must(t, err)
	must(t, e.rec.Close(context.Background()))
	a.Finish(RotationCommitted)
	if st := e.sink.status(); st.State == StateHealthy {
		t.Fatalf("%+v", st)
	}
}

func TestSecret_RotationRecordRules(t *testing.T) {
	good := Record{Version: 2, Seq: 1, Time: "2026-01-02T03:04:05Z", Event: RotationOutcomeEvent, Class: "outcome", User: "u",
		Secret: "s", Container: "c", Status: RotationFailed, OperationID: strings.Repeat("a", 32),
		Prev: strings.Repeat("0", 64), Hash: strings.Repeat("0", 64)}
	must(t, validateV2(good))
	for name, mutate := range map[string]func(*Record){
		"status": func(r *Record) { r.Status = "success" }, "class": func(r *Record) { r.Class = "important" },
		"zero id": func(r *Record) { r.OperationID = zeroOperationID }, "no destination": func(r *Record) { r.Container = "" },
		"no secret": func(r *Record) { r.Secret = "" },
	} {
		bad := good
		mutate(&bad)
		if validateV2(bad) == nil {
			t.Error("accepted:", name)
		}
	}
	if _, err := nextState(chainState{ver: schemaV2}, good); err == nil {
		t.Error("accepted without a lifecycle record")
	}
	e := secretEnv(t)
	if res, _ := e.sink.AppendEvent(Event{Kind: RotationAuthorizationEvent, User: "u", Secret: "s", Container: "c", Status: authorizedStatus, OperationID: strings.Repeat("a", 32)}); res.Outcome == OutcomeDurable {
		t.Error("forged rotation authorization appended")
	}
}

func TestSecret_ReplacementDestinationsExtendOnlyFromAuthorizedOnes(t *testing.T) {
	secretEnv(t)
	ctx, a, err := BeginRotation(context.Background(), rotSpec())
	must(t, err)
	for name, got := range map[string]error{
		"from an unrelated container": AddDestination(ctx, "c9", "new"), "empty replacement": AddDestination(ctx, "c1", ""),
		"without a rotation": AddDestination(context.Background(), "c1", "new"),
	} {
		if !errors.Is(got, ErrSecretNotAuthorized) {
			t.Error(name, got)
		}
	}
	if RequireDelivery(ctx, "new") == nil {
		t.Fatal("a refused extension took effect")
	}
	must(t, AddDestination(ctx, "c1", "new"))
	must(t, RequireDelivery(ctx, "new"))
	must(t, RequireDelivery(ctx, "c1"))
	for i := 0; i < 3*maxRotationDestinations; i++ {
		_ = AddDestination(ctx, "c1", "r"+strings.Repeat("x", i+1))
	}
	if n := len(a.destinations); n > 2*maxRotationDestinations {
		t.Fatal(n)
	}
	a.Finish(RotationCommitted)
	if AddDestination(ctx, "c1", "late") == nil || RequireDelivery(ctx, "new") == nil {
		t.Fatal("a finished rotation was extended")
	}
}

func TestSecret_DeliveryGrantIsScopedAndNeverExtended(t *testing.T) {
	e := secretEnv(t)
	ctx, a, err := BeginDelivery(context.Background(), DeliverySpec{Actor: "agent-redelivery", Provider: "p", Secrets: []string{"b", "a", "b"}, Destination: "c1"})
	must(t, err)
	must(t, RequireRotation(ctx, "a"))
	must(t, RequireRotation(ctx, "b"))
	must(t, RequireDelivery(ctx, "c1"))
	for name, got := range map[string]error{"other secret": RequireRotation(ctx, "c"), "joined name": RequireRotation(ctx, "a,b"),
		"other container": RequireDelivery(ctx, "c2"), "extension": AddDestination(ctx, "c1", "c2")} {
		if !errors.Is(got, ErrSecretNotAuthorized) {
			t.Error(name, got)
		}
	}
	a.Finish(RotationCommitted)
	if RequireDelivery(ctx, "c1") == nil {
		t.Fatal("the grant outlives the delivery")
	}
	for name, s := range map[string]DeliverySpec{
		"no secret": {Actor: "u", Destination: "c"}, "no destination": {Actor: "u", Secrets: []string{"a"}},
		"empty name": {Actor: "u", Secrets: []string{""}, Destination: "c"}, "comma": {Actor: "u", Secrets: []string{"a,b"}, Destination: "c"},
		"no actor": {Secrets: []string{"a"}, Destination: "c"},
	} {
		if _, g, err := BeginDelivery(context.Background(), s); err == nil || g != nil {
			t.Error(name)
		}
	}
	healthyAndAdmitting(t, e.sink) // a bad scope is refused before the writer is touched
	if res, _ := e.sink.AppendEvent(Event{Kind: DeliveryAuthorizationEvent, User: "u", Secret: "a", Container: "c", Status: authorizedStatus, OperationID: strings.Repeat("a", 32)}); res.Outcome == OutcomeDurable {
		t.Error("forged delivery authorization appended")
	}
	for _, kind := range []string{DeliveryAuthorizationEvent, DeliveryOutcomeEvent} {
		r := Record{Version: 2, Seq: 1, Time: "2026-01-02T03:04:05Z", Event: kind, Class: "critical", User: "u", Secret: "a", Container: "c",
			Status: authorizedStatus, OperationID: strings.Repeat("a", 32), Prev: strings.Repeat("0", 64), Hash: strings.Repeat("0", 64)}
		if kind == DeliveryOutcomeEvent {
			r.Class, r.Status = "outcome", RotationCommitted
		}
		must(t, validateV2(r))
		if _, err := nextState(chainState{ver: schemaV2}, r); err == nil {
			t.Error("accepted without a lifecycle record:", kind)
		}
		if _, err := nextState(chainState{ver: schemaV1}, r); err == nil {
			t.Error("accepted before schema activation:", kind)
		}
		r.Container = ""
		if validateV2(r) == nil {
			t.Error("accepted without a destination:", kind)
		}
	}
	must(t, e.rec.Close(context.Background()))
	recs, err := ReadVerified(e.p)
	must(t, err)
	var got []string
	for _, r := range recs {
		if r.Event == DeliveryAuthorizationEvent || r.Event == DeliveryOutcomeEvent {
			got = append(got, r.Event+"/"+r.Status+"/"+r.Secret+"/"+r.Container)
		}
	}
	if want := "delivery_authorization/authorized/a,b/c1,delivery_outcome/committed/a,b/c1"; strings.Join(got, ",") != want {
		t.Fatal(got)
	}
	SealAdmission()
	if _, g, err := BeginDelivery(context.Background(), DeliverySpec{Actor: "u", Secrets: []string{"a"}, Destination: "c"}); !errors.Is(err, ErrSecretNotAuthorized) || g != nil {
		t.Fatal(err)
	}
}

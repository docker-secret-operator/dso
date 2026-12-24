package centralsvc

import (
	"testing"

	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

func TestAudit_RevealAndCreateEventsNameTheActor(t *testing.T) {
	e := setup(t)
	e.svc.Actor = "operator"
	e.project(t, "p1", "env1")
	if err := e.svc.CreateSecret(ctx, "p1", "env1", "s1", []byte(plain), "alice", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetValueFor(ctx, "bob", "p1", "env1", "s1", 0); err != nil {
		t.Fatal(err)
	}
	_, _ = e.svc.GetValueFor(ctx, "bob", "p1", "env1", "missing", 0)
	_, _ = e.svc.CreateProject(ctx, "p1", "duplicate")
	_, _ = e.svc.CreateEnvironment(ctx, "p1", "env1", "duplicate")
	evs, err := e.st.ListAuditEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[store.AuditEventType]int{}
	for _, ev := range evs {
		want := ""
		switch ev.EventType {
		case store.AuditSecretGetReveal:
			want = "bob"
		case store.AuditProjectCreate, store.AuditEnvironmentCreate:
			want = "operator"
		default:
			continue
		}
		seen[ev.EventType]++
		if ev.ActorLabel != want {
			t.Errorf("%s/%s actor %q, want %q", ev.EventType, ev.Outcome, ev.ActorLabel, want)
		}
	}
	for _, typ := range []store.AuditEventType{store.AuditSecretGetReveal, store.AuditProjectCreate, store.AuditEnvironmentCreate} {
		if seen[typ] != 2 {
			t.Errorf("%s: %d events, want success and failure", typ, seen[typ])
		}
	}
}

// Only `central migrate` may migrate (OD-D50): the safety snapshot of an older database keeps its schema.
func TestRestoreIntegration_SafetySnapshotDoesNotMigrateTheActiveDatabase(t *testing.T) {
	t.Parallel()
	cand, kp, _ := riCandidate(t)
	r := riDo(t, riOlderSchema(t), cand, kp, nil)
	if r.err != nil {
		t.Fatal(r.err)
	}
	st, err := sqlite.Open(ctx, r.res.SafetySnapshot, sqlite.Options{KeepSchema: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if v, err := st.SchemaVersion(ctx); err != nil || v != 2 {
		t.Fatalf("safety snapshot schema %d (%v), want 2", v, err)
	}
}

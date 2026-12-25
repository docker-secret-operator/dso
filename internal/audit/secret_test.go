//go:build unix

package audit

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const canary = "CANARY-secret-value-7f3a"

func secretEnv(t *testing.T) *recEnv {
	t.Helper()
	e := newAuthEnv(t, RecorderOptions{CriticalDeadline: 200 * time.Millisecond}, true)
	SetDurable(e.sink)
	t.Cleanup(func() { e.g.free(); SetDurable(nil) })
	return e
}

func secretRecords(t *testing.T, e *recEnv) (out []Record) {
	t.Helper()
	must(t, e.rec.Close(context.Background()))
	recs, err := ReadVerified(e.p)
	must(t, err)
	for _, r := range recs {
		if r.Event == SecretAuthorizationEvent || r.Event == SecretOutcomeEvent {
			out = append(out, r)
		}
	}
	return out
}

func release(ctx context.Context, ran *bool, state string, err error) error {
	return ReleaseSecret(ctx, "uid:1000", "prov", "name", func(context.Context) (string, error) { *ran = true; return state, err })
}

func TestSecret_ReleaseIsAuthorizedScopedAndCorrelated(t *testing.T) {
	e := secretEnv(t)
	var kept context.Context
	err := ReleaseSecret(context.Background(), "uid:1000", "prov", "name", func(ctx context.Context) (string, error) {
		kept = ctx
		recs, rerr := ReadVerified(e.p) // the authorization is durable before the action
		must(t, rerr)
		if recs[len(recs)-1].Event != SecretAuthorizationEvent {
			t.Fatalf("no durable authorization before the action: %+v", recs[len(recs)-1])
		}
		must(t, RequireSecret(ctx, "prov", "name"))
		for _, other := range [][2]string{{"prov", "other"}, {"other", "name"}, {"", ""}} {
			if !errors.Is(RequireSecret(ctx, other[0], other[1]), ErrSecretNotAuthorized) {
				t.Fatalf("the grant covers %q", other)
			}
		}
		if !errors.Is(RequireSecret(context.Background(), "prov", "name"), ErrSecretNotAuthorized) {
			t.Fatal("a context without the grant passes")
		}
		return SecretAcquired, nil
	})
	must(t, err)
	if !errors.Is(RequireSecret(kept, "prov", "name"), ErrSecretNotAuthorized) {
		t.Fatal("the grant outlives its operation")
	}
	recs := secretRecords(t, e)
	if len(recs) != 2 || recs[0].Status != authorizedStatus || recs[1].Status != SecretAcquired ||
		recs[0].OperationID != recs[1].OperationID || recs[1].User != "uid:1000" || recs[1].Secret != "name" {
		t.Fatalf("%+v", recs)
	}
}

func TestSecret_NothingRunsWithoutADurableAuthorization(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, c := range map[string]struct {
		ctx     context.Context
		prepare func(t *testing.T, e *recEnv)
	}{
		"cancelled":       {cancelled, func(*testing.T, *recEnv) {}},
		"degraded":        {context.Background(), func(_ *testing.T, e *recEnv) { e.sink.noteUnknown(ClassCritical, ReasonDeadline) }},
		"sealed":          {context.Background(), func(*testing.T, *recEnv) { SealAdmission() }},
		"recorder closed": {context.Background(), func(t *testing.T, e *recEnv) { must(t, e.rec.Close(context.Background())) }},
		"stalled":         {context.Background(), func(_ *testing.T, e *recEnv) { e.g.blocking.Store(true) }},
		"no writer":       {context.Background(), func(*testing.T, *recEnv) { SetDurable(nil) }},
		"write failure": {context.Background(), func(_ *testing.T, e *recEnv) {
			e.sink.mu.Lock()
			e.sink.f = &failSync{File: e.g.File}
			e.sink.mu.Unlock()
		}},
		"lost after durable": {context.Background(), func(_ *testing.T, e *recEnv) { e.sink.afterDurable = func() { SealAdmission() } }},
		"lost at consume": {context.Background(), func(_ *testing.T, e *recEnv) {
			e.sink.consumeHook = func() { e.sink.consumeHook = nil; e.sink.Seal() }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := secretEnv(t)
			c.prepare(t, e)
			ran := false
			if err := release(c.ctx, &ran, SecretAcquired, nil); !errors.Is(err, ErrSecretNotAuthorized) || ran {
				t.Fatalf("ran=%v err=%v", ran, err)
			}
		})
	}
	t.Run("v1 ledger", func(t *testing.T) {
		e := newRecEnv(t, RecorderOptions{}, true)
		SetDurable(e.sink)
		defer SetDurable(nil)
		ran := false
		if err := release(context.Background(), &ran, SecretAcquired, nil); !errors.Is(err, ErrSecretNotAuthorized) || ran {
			t.Fatal(ran, err)
		}
	})
}

func TestSecret_OutcomesAreWhatHappenedAndNeverRepeated(t *testing.T) {
	boom := errors.New("synthetic provider error containing " + canary)
	for name, c := range map[string]struct {
		state, want string
		err         error
		panics      bool
	}{
		"failed":        {SecretAcquisitionFailed, SecretAcquisitionFailed, boom, false},
		"partial":       {SecretPartial, SecretPartial, boom, false},
		"unknown state": {"made-up", SecretUnknown, nil, false},
		"panic":         {"", SecretUnknown, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := secretEnv(t)
			runs := 0
			func() {
				defer func() { _ = recover() }()
				err := ReleaseSecret(context.Background(), "uid:1", "prov", "name", func(context.Context) (string, error) {
					runs++
					if c.panics {
						panic("synthetic")
					}
					return c.state, c.err
				})
				if !errors.Is(err, c.err) {
					t.Fatal(err)
				}
			}()
			recs := secretRecords(t, e)
			if runs != 1 || len(recs) != 2 || recs[1].Status != c.want {
				t.Fatalf("runs %d %+v", runs, recs)
			}
			raw, err := os.ReadFile(e.p)
			must(t, err)
			if strings.Contains(string(raw), canary) {
				t.Fatal("secret material or provider text in the ledger")
			}
		})
	}
}

func TestSecret_LostOutcomeIsAnIncidentAndDoesNotChangeTheResult(t *testing.T) {
	e := secretEnv(t)
	ran := false
	err := ReleaseSecret(context.Background(), "uid:1", "prov", "name", func(context.Context) (string, error) {
		ran = true
		must(t, e.rec.Close(context.Background()))
		return SecretAcquired, nil
	})
	if err != nil || !ran {
		t.Fatal(ran, err)
	}
	if st := e.sink.status(); st.State == StateHealthy {
		t.Fatalf("%+v", st)
	}
}

func TestSecret_RecordsCannotBeForged(t *testing.T) {
	e := secretEnv(t)
	for _, ev := range []Event{
		{Kind: SecretAuthorizationEvent, User: "u", Provider: "p", Secret: "s", Status: authorizedStatus, OperationID: strings.Repeat("a", 32)},
		{Kind: SecretOutcomeEvent, User: "u", Provider: "p", Secret: "s", Status: SecretDelivered, OperationID: strings.Repeat("a", 32)},
	} {
		if res, _ := e.sink.AppendEvent(ev); res.Outcome == OutcomeDurable {
			t.Fatalf("appended %s", ev.Kind)
		}
		e.rec.Enqueue(ev)
	}
	if recs := secretRecords(t, e); len(recs) != 0 {
		t.Fatalf("%+v", recs)
	}
	good := Record{Version: 2, Seq: 1, Time: "2026-01-02T03:04:05Z", Event: SecretOutcomeEvent, Class: "outcome", User: "u",
		Provider: "p", Secret: "s", Status: SecretAcquired, OperationID: strings.Repeat("a", 32),
		Prev: strings.Repeat("0", 64), Hash: strings.Repeat("0", 64)}
	must(t, validateV2(good))
	for name, mutate := range map[string]func(*Record){
		"status":    func(r *Record) { r.Status = "success" },
		"class":     func(r *Record) { r.Class = "important" },
		"no id":     func(r *Record) { r.OperationID = "" },
		"zero id":   func(r *Record) { r.OperationID = zeroOperationID },
		"no secret": func(r *Record) { r.Secret = "" },
		"no actor":  func(r *Record) { r.User = "" },
	} {
		bad := good
		mutate(&bad)
		if validateV2(bad) == nil {
			t.Errorf("accepted: %s", name)
		}
	}
}

// The bypass exists only in dsotest builds: no production source refers to it, and no other file defines it.
func TestSecret_TestSeamIsNotInReleaseBuilds(t *testing.T) {
	for _, root := range []string{"..", "../../cmd", "../../pkg"} {
		must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			raw, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			if strings.Contains(string(raw), "AllowSecretsForTest") && !strings.Contains(string(raw), "//go:build unix && dsotest\n") {
				t.Errorf("%s refers to the test seam without the dsotest constraint", p)
			}
			return nil
		}))
	}
}

// Whatever the verifier accepts as a secret record is well formed, needs schema v2 and a lifecycle record.
func FuzzSecretRecords(f *testing.F) {
	f.Add(SecretAuthorizationEvent, "authorized", "critical", strings.Repeat("a", 32), "u", "p", "s")
	f.Add(SecretOutcomeEvent, "acquired", "outcome", strings.Repeat("b", 32), "u", "p", "s")
	f.Fuzz(func(t *testing.T, kind, status, class, op, user, provider, secret string) {
		if kind != SecretAuthorizationEvent && kind != SecretOutcomeEvent {
			return
		}
		r := Record{Version: schemaV2, Seq: 1, Time: "2026-11-27T00:00:00Z", Event: kind, Status: status, Class: class, OperationID: op,
			User: user, Provider: provider, Secret: secret, Prev: strings.Repeat("0", 64), Hash: strings.Repeat("0", 64)}
		if validateV2(r) != nil {
			return
		}
		if !isLowerHex(op, 32) || op == zeroOperationID || user == "" || provider == "" || secret == "" ||
			(kind == SecretAuthorizationEvent && (status != authorizedStatus || class != "critical")) ||
			(kind == SecretOutcomeEvent && (!secretOutcomeStatuses[status] || class != "outcome")) {
			t.Fatalf("accepted %+v", r)
		}
		if _, err := nextState(chainState{ver: schemaV1}, r); err == nil {
			t.Fatal("accepted before schema activation")
		}
		if _, err := nextState(chainState{ver: schemaV2}, r); err == nil {
			t.Fatal("accepted without a lifecycle record")
		}
	})
}

// A release is a producer until its outcome is submitted: no quiescent (and so no clean) writer while it runs.
func TestSecret_ReleaseIsATrackedProducer(t *testing.T) {
	e := secretEnv(t)
	err := ReleaseSecret(context.Background(), "uid:1", "prov", "name", func(context.Context) (string, error) {
		probe, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if qerr := e.sink.Quiesce(probe); !errors.Is(qerr, ErrProducersActive) {
			t.Errorf("quiescent during a release: %v", qerr)
		}
		return SecretAcquired, nil
	})
	must(t, err)
	wait, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, e.sink.Quiesce(wait))
}

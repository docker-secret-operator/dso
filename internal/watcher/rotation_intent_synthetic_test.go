//go:build dsosynthetic

package watcher

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/rotation"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

func rotationWriterW(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenSynthetic(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.ActivateSyntheticV2(d); err != nil {
		t.Fatal(err)
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = rec.Close(context.Background()); _ = d.Close() })
}

// The real signal rotation runs only under the rotation of its secret and into the authorized container.
func TestRotationIntent_SignalRotationIsScoped(t *testing.T) {
	rotationWriterW(t)
	secretEnforced(t)

	one := fileSecret("db", "/run/secrets/db")
	two := fileSecret("api", "/run/secrets/api")
	n := 0
	run := func(secret, destination string, targetSecrets []string) (*opLog, error) {
		r := newSignalController(t, one, two)
		l := &opLog{}
		ops := okOps(l)
		inner := ops.deliver
		ops.deliver = func(ctx context.Context, id string, spec rotation.FileSecretSpec) error {
			if err := audit.RequireDelivery(ctx, id); err != nil { // what the injector enforces
				return err
			}
			return inner(ctx, id, spec)
		}
		ctx := context.Background()
		if secret != "" {
			n++
			var a *audit.RotationAuthorization
			var err error
			ctx, a, err = audit.BeginRotation(ctx, audit.RotationSpec{ID: "rot-000000000000000" + string(rune('0'+n)), Actor: "operator", Secret: secret, Destinations: []string{destination}})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Finish(audit.RotationCommitted)
		}
		target := &TargetContainer{ID: "c1", Secrets: targetSecrets}
		_, err := r.signalRotation(ctx, ops, target, "svc", "db")
		return l, err
	}
	if l, err := run("db", "c1", []string{"db"}); err != nil || !l.has("signal") {
		t.Fatal("authorized rotation:", err, l.get())
	}
	for name, c := range map[string]struct {
		secret, dest string
		secrets      []string
	}{
		"no authorization":                {"", "", []string{"db"}},
		"other secret":                    {"api", "c1", []string{"db"}},
		"other container":                 {"db", "c2", []string{"db"}},
		"container using a second secret": {"db", "c1", []string{"db", "api"}},
	} {
		l, err := run(c.secret, c.dest, c.secrets)
		if err == nil || l.has("signal") || l.has("deliver") {
			t.Error(name, err, l.get())
		}
		if c.secret != "db" || c.dest != "c2" {
			if !errors.Is(err, audit.ErrSecretNotAuthorized) {
				t.Error(name, err)
			}
		}
	}
}

// Even under a valid rotation, a strategy without a destination-bound path changes nothing.
func TestRotationIntent_OtherStrategiesChangeNothing(t *testing.T) {
	for _, strategy := range []string{"unheard-of"} {
		var changes atomic.Int32
		r := newMockController(t, http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.Method != http.MethodGet && q.Method != http.MethodHead {
				changes.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"c1","Name":"/app","State":{"Running":true},"Config":{"Labels":{"dso.owner":"me"}},"HostConfig":{}}`))
		}))
		r.Config = &dsoConfig.Config{Agent: dsoConfig.AgentConfig{OwnerID: "me"}, Secrets: []dsoConfig.SecretMapping{fileSecret("db", "/run/secrets/db")}}
		r.Targets.Store("c1", &TargetContainer{ID: "c1", Secrets: []string{"db"}, Strategy: strategy})
		rotationWriterW(t)
		secretEnforced(t)
		ctx, a, err := audit.BeginRotation(context.Background(), audit.RotationSpec{ID: "rot-00000000000000cd", Actor: "operator", Secret: "db", Destinations: []string{"c1"}})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		err = r.TriggerReload(ctx, "db", func(e error) { done <- e })
		if err == nil {
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("no completion")
			}
		}
		a.Finish(audit.RotationFailed)
		if !errors.Is(err, audit.ErrSecretNotAuthorized) || changes.Load() != 0 {
			t.Fatal(strategy, err, changes.Load())
		}
	}
}

// authorizedRestart runs the restart rig under a real rotation. destinations and secrets shape the scope; before lets a
// case change the target.
func authorizedRestart(t *testing.T, secret string, destinations []string, before func(g *restartRig), co ...string) (*restartRig, error, context.Context, []string) {
	t.Helper()
	g := newRestartRig(t)
	if before != nil {
		before(g)
	}
	rotationWriterW(t)
	secretEnforced(t)
	var injected []string
	inner := g.r.deliveryOps.Inject
	g.r.deliveryOps.Inject = func(ctx context.Context, id string, spec rotation.FileSecretSpec) error {
		if err := audit.RequireDelivery(ctx, id); err != nil { // what the injector enforces
			return err
		}
		injected = append(injected, id)
		return inner(ctx, id, spec)
	}
	ctx, a, err := audit.BeginRotation(context.Background(), audit.RotationSpec{ID: "rot-00000000000000ef", Actor: "operator", Secret: secret, CoDelivered: co, Destinations: destinations})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Finish(audit.RotationCommitted)
	done := make(chan error, 1)
	if err = g.r.TriggerReload(ctx, "db", func(e error) { done <- e }); err == nil {
		select {
		case err = <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("no completion")
		}
	}
	return g, err, ctx, injected
}

func TestRotationIntent_RestartDeliversOnlyIntoTheReplacement(t *testing.T) {
	g, err, ctx, injected := authorizedRestart(t, "db", []string{"orig-1"}, nil)
	if err != nil {
		t.Fatalf("restart rotation: %v", err)
	}
	if len(injected) == 0 || g.j.transitions() == nil {
		t.Fatal("nothing was delivered")
	}
	for _, id := range injected {
		if id == "orig-1" {
			t.Fatal("delivered into the replaced container")
		}
	}
	if audit.RequireDelivery(ctx, injected[0]) == nil {
		t.Fatal("the replacement stays authorized after the rotation")
	}
}

func TestRotationIntent_RestartRefusedBeforeAnyChange(t *testing.T) {
	for name, c := range map[string]struct {
		secret string
		dests  []string
		before func(g *restartRig)
	}{
		"rotation of another secret": {"api", []string{"orig-1"}, nil},
		"another container":          {"db", []string{"other"}, nil},
		"second secret on the container": {"db", []string{"orig-1"}, func(g *restartRig) {
			g.r.Targets.Store("orig-1", &TargetContainer{ID: "orig-1", Strategy: "restart", Secrets: []string{"db", "api"}})
		}},
		"rolling with a second secret": {"db", []string{"orig-1"}, func(g *restartRig) {
			g.r.Targets.Store("orig-1", &TargetContainer{ID: "orig-1", Strategy: "rolling", Secrets: []string{"db", "api"}})
		}},
		"compose service outside the destinations": {"db", []string{"other"}, func(g *restartRig) {
			g.r.Targets.Store("orig-1", composeTarget("db"))
		}},
		"compose service of another secret": {"api", []string{"orig-1"}, func(g *restartRig) {
			g.r.Targets.Store("orig-1", composeTarget("db"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g, err, _, injected := authorizedRestart(t, c.secret, c.dests, c.before)
			if !errors.Is(err, audit.ErrSecretNotAuthorized) || len(injected) != 0 || len(g.j.transitions()) != 0 {
				t.Fatal(err, injected, g.j.transitions())
			}
			if g.d.calls("/containers/create") != 0 || g.d.calls("/rename") != 0 || g.d.calls("/stop") != 0 {
				t.Fatal("the daemon was changed")
			}
		})
	}
}

// A gated original may be rotated. A rollback restarts it and serves it only through a re-delivery of its own.
func TestRotationIntent_GatedOriginalRotatesAndRollsBack(t *testing.T) {
	for name, c := range map[string]struct {
		fail   bool
		writer string // audit outage between the rotation and the rollback
	}{"success": {}, "rollback": {fail: true}, "rollback with the audit writer gone": {fail: true, writer: "gone"}} {
		t.Run(name, func(t *testing.T) {
			var after []string
			g, err, _, injected := authorizedRestart(t, "db", []string{"orig-1"}, func(g *restartRig) {
				g.d.gated, g.d.startErr = true, c.fail
				g.gate.onEvent = func(ev string) { after = append(after, ev) }
				if c.writer == "gone" {
					g.j.onTry = func(tr string) {
						if tr == rotation.TrIntentStartReplacement {
							audit.SetDurable(nil)
						}
					}
				}
			})
			if c.fail == (err == nil) {
				t.Fatal(err, after)
			}
			restored := slices.Contains(injected, "orig-1")
			if restored != (c.fail && c.writer == "") {
				t.Fatal("delivery into the original:", injected)
			}
			if c.fail && g.d.calls("/containers/orig-1/start") != 1 {
				t.Fatal("the original was not restarted exactly once")
			}
		})
	}
}

// A container with two file secrets is restarted only when the authorization names both. Both reach the replacement in
// one delivery before the gate opens; if either is missing, nothing changes.
func TestRotationIntent_MultiSecretRestart(t *testing.T) {
	both := func(cached bool) func(g *restartRig) {
		return func(g *restartRig) {
			second := n22FileSecret()
			second.Name, second.Mappings = "api", map[string]string{"token": "API"}
			g.r.Config.Secrets = append(g.r.Config.Secrets, second)
			if cached {
				g.r.Cache.(*fakeSecretCache).data["vault:api"] = map[string]string{"token": "synthetic-api"}
			}
			g.r.Targets.Store("orig-1", &TargetContainer{ID: "orig-1", Strategy: "restart", Secrets: []string{"db", "api"}})
		}
	}
	g, err, _, injected := authorizedRestart(t, "db", []string{"orig-1"}, both(true), "api")
	if err != nil || len(injected) == 0 || slices.Contains(injected, "orig-1") {
		t.Fatal(err, injected)
	}
	events := g.gate.eventList()
	last, release := -1, -1
	for i, ev := range events {
		if strings.HasPrefix(ev, "inject:") {
			last = i
		}
		if strings.HasPrefix(ev, "release:") && release < 0 {
			release = i
		}
	}
	if release < 0 || last > release {
		t.Fatal("gate opened before every secret was delivered:", events)
	}
	g, err, _, injected = authorizedRestart(t, "db", []string{"orig-1"}, both(false), "api")
	if err == nil || len(injected) != 0 || g.d.calls("/containers/create") != 0 || g.d.calls("/rename") != 0 || g.d.calls("/stop") != 0 {
		t.Fatal("a missing second value must stop the rotation before any change:", err, injected)
	}
}

// A failed authorized rolling rotation makes no second attempt: the original is never renamed, stopped or removed.
func TestRotationIntent_RollingFailureHasNoFallbackRestart(t *testing.T) {
	g, err, _, injected := authorizedRestart(t, "db", []string{"orig-1"}, func(g *restartRig) {
		g.d.startErr = true
		g.r.Targets.Store("orig-1", &TargetContainer{ID: "orig-1", Strategy: "rolling", Secrets: []string{"db"}})
	})
	if err == nil || len(injected) != 0 || g.d.calls("/containers/new-1/start") != 1 || g.d.calls("/containers/create") != 1 {
		t.Fatal(err, injected, g.d.log)
	}
	for _, change := range []string{"/containers/orig-1/rename", "/containers/orig-1/stop", "DELETE /v1.44/containers/orig-1"} {
		if g.d.calls(change) != 0 {
			t.Fatal("the original was changed:", g.d.log)
		}
	}
}

func composeTarget(secrets ...string) *TargetContainer {
	return &TargetContainer{ID: "orig-1", Strategy: "restart", Secrets: secrets, ComposePath: "/nonexistent/compose.yaml"}
}

// An authorized Compose service is replaced like any container: only that container is created, the compose
// file is never read (it does not exist) and nothing else is stopped or removed.
func TestRotationIntent_ComposeServiceReplacesOnlyTheAuthorizedContainer(t *testing.T) {
	g, err, _, injected := authorizedRestart(t, "db", []string{"orig-1"}, func(g *restartRig) {
		g.r.Targets.Store("orig-1", composeTarget("db"))
	})
	if err != nil || len(injected) == 0 || g.d.calls("/containers/create") != 1 {
		t.Fatal(err, injected, g.d.calls("/containers/create"))
	}
	for _, id := range injected {
		if id == "orig-1" {
			t.Fatal("delivered into the replaced container")
		}
	}
}

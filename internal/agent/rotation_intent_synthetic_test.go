//go:build dsosynthetic

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/providers"
	"github.com/docker-secret-operator/dso/internal/watcher"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

func rotationWriter(t *testing.T) (path string, finish func() []audit.Record) {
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
	return p, func() []audit.Record {
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		recs, err := audit.ReadVerified(p)
		if err != nil {
			t.Fatal(err)
		}
		return recs
	}
}

// A manual rotation over a real writer: acquisition authorized, intent durable before the journal and the reload, a
// grant scoped to the secret and destination, and one correlated outcome.
func TestRotationIntent_ManualRotationEndToEnd(t *testing.T) {
	for name, result := range map[string]error{"committed": nil, "failed": errors.New("synthetic delivery failure")} {
		t.Run(name, func(t *testing.T) {
			cache := NewSecretCache(time.Minute)
			cache.Set("files:s", map[string]string{"value": syntheticAllowed})
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{"files": {Type: "file"}}, Secrets: []config.SecretMapping{{Name: "s", Provider: "files"}, {Name: "t", Provider: "files"}}}
			r := &watcher.ReloaderController{}
			r.Targets.Store("c1", &watcher.TargetContainer{ID: "c1", Secrets: []string{"s", "t"}})
			r.Targets.Store("c9", &watcher.TargetContainer{ID: "c9", Secrets: []string{"u"}}) // does not use s
			e, err := NewTriggerEngineWithDirs(cache, providers.NewSecretStoreManager(zap.NewNop()), r, zap.NewNop(), cfg, nil, t.TempDir(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p, finish := rotationWriter(t)
			secretEnforced(t)
			var kept context.Context
			e.reloadFn = func(ctx context.Context, secret string, done func(error)) error {
				kept = ctx
				recs, err := audit.ReadVerified(p)
				if err != nil || recs[len(recs)-1].Event != audit.RotationAuthorizationEvent {
					t.Error("no durable intent before the reload", err)
				}
				if audit.RequireRotation(ctx, "s") != nil || audit.RequireRotation(ctx, "t") != nil || audit.RequireDelivery(ctx, "c1") != nil {
					t.Error("the rotation holds no grant for its own scope")
				}
				if audit.RequireRotation(ctx, "u") == nil || audit.RequireDelivery(ctx, "c9") == nil || audit.RequireSecret(ctx, "files", "s") == nil {
					t.Error("the grant covers more than its scope")
				}
				done(result)
				return nil
			}
			if err := e.RotateSecretManually(context.Background(), "s", "operator", func(error) {}); err != nil {
				t.Fatal(err)
			}
			if audit.RequireDelivery(kept, "c1") == nil {
				t.Fatal("the grant outlives the rotation")
			}
			var got []string
			var op string
			for _, rec := range finish() {
				switch rec.Event {
				case audit.SecretAuthorizationEvent, audit.SecretOutcomeEvent:
					got = append(got, rec.Event+"/"+rec.Status)
				case audit.RotationAuthorizationEvent, audit.RotationOutcomeEvent:
					got = append(got, rec.Event+"/"+rec.Status)
					if op != "" && op != rec.OperationID {
						t.Fatal("rotation records are not correlated")
					}
					op = rec.OperationID
					if rec.User != "operator" || rec.Secret != "s,t" || rec.Container != "c1" {
						t.Fatalf("%+v", rec)
					}
				}
				if strings.Contains(rec.Secret+rec.Container+rec.User, syntheticAllowed) {
					t.Fatal("value in the ledger")
				}
			}
			want := "secret_authorization/authorized,secret_outcome/acquired,rotation_authorization/authorized,rotation_outcome/" + name
			if strings.Join(got, ",") != want {
				t.Fatal(got)
			}
			if len(op) != 32 || !strings.HasPrefix(op, strings.Repeat("0", 16)) {
				t.Fatal("operation identity is not the rotation identity:", op)
			}
		})
	}
}

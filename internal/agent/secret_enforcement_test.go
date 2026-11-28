package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/providers"
	"github.com/docker-secret-operator/dso/internal/watcher"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Without an audit authority nothing is released from the cache, and no provider is touched.
func TestSecretEnforced_ReleaseAndDriverDeniedWithoutAuthorization(t *testing.T) {
	s, _ := newAuthzTestServer(t)
	s.Cache.Set("files:allowed", map[string]string{"value": syntheticAllowed})
	secretEnforced(t)
	for name, call := range map[string]func(*api.AgentRequest, *api.AgentResponse) error{
		"ipc, cache hit": func(q *api.AgentRequest, r *api.AgentResponse) error { return s.getSecret(q, r, "uid:1000") },
		"driver":         s.GetSecret,
	} {
		for _, store := range []bool{true, false} {
			saved := s.Store
			if !store {
				s.Cache = NewSecretCache(time.Minute)
			}
			s.Store = nil // any provider use would panic
			resp := &api.AgentResponse{}
			err := call(&api.AgentRequest{Provider: "files", Secret: "allowed"}, resp)
			s.Store = saved
			if !errors.Is(err, errAuditModeRefused) || resp.Data != nil {
				t.Fatalf("%s: err=%v data=%v", name, err, resp.Data)
			}
		}
		s.Cache.Set("files:allowed", map[string]string{"value": syntheticAllowed})
	}
}

// Without an authority nothing is started: no journal record, no reload, no cached value read for a rotation.
func TestSecretEnforced_RotationDeniedWithoutAuthorization(t *testing.T) {
	cache := NewSecretCache(time.Minute)
	cache.Set("files:s", map[string]string{"value": syntheticAllowed})
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"files": {Type: "file"}}, Secrets: []config.SecretMapping{{Name: "s", Provider: "files"}}}
	r := &watcher.ReloaderController{}
	r.Targets.Store("c1", &watcher.TargetContainer{ID: "c1", Secrets: []string{"s"}})
	dir := t.TempDir()
	e, err := NewTriggerEngineWithDirs(cache, providers.NewSecretStoreManager(zap.NewNop()), r, zap.NewNop(), cfg, nil, dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reloaded := false
	e.reloadFn = func(context.Context, string, func(error)) error { reloaded = true; return nil }
	secretEnforced(t)
	if _, _, err := e.startManagedOperation(context.Background(), managedOp{secretName: "s", origin: originManual}); !errors.Is(err, errManagedNotStarted) || !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal(err)
	}
	if err := e.RotateSecretManually(context.Background(), "s", "operator", func(error) {}); !errors.Is(err, audit.ErrSecretNotAuthorized) || reloaded {
		t.Fatal(err, reloaded)
	}
	if got := e.StateTracker.GetPendingRotations(); len(got) != 0 {
		t.Fatalf("journalled without an authorization: %+v", got)
	}
	msu := NewMultiSecretUpdater(cache, zap.NewNop())
	ran := false
	err = msu.ApplyTransaction(context.Background(), []MultiSecretUpdate{{SecretName: "files:s"}}, func(map[string]map[string]string) error { ran = true; return nil })
	if !errors.Is(err, audit.ErrSecretNotAuthorized) || ran {
		t.Fatal(ran, err)
	}
}

// A poller or webhook never fetches a value without an authorization.
func TestSecretEnforced_PollingAndWebhookDenied(t *testing.T) {
	srv, _ := newAuthzTestServer(t)
	core, logs := observer.New(zap.DebugLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cache := NewSecretCache(time.Minute)
	e := &TriggerEngine{Logger: zap.New(core), ctx: ctx, Store: srv.Store, Cache: cache}
	secretEnforced(t)
	pCfg := srv.Config.Providers["files"]
	sec := config.SecretMapping{Name: "allowed", Provider: "files"}
	if err := e.HandleWebhook("files", pCfg, sec, "1"); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal(err)
	}
	if err := e.StartPolling("files", pCfg, sec, time.Hour); err != nil {
		t.Fatal(err)
	}
	for limit := time.Now().Add(5 * time.Second); logs.FilterMessage("Polling paused: secret acquisition is not authorized").Len() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the poller did not report the denial", logs.All())
		}
	}
	if _, found := cache.Get("files:allowed"); found {
		t.Fatal("a value was acquired")
	}
	cancel()
}

// Reconciliation fetches nothing without an authorization.
func TestSecretEnforced_ReconciliationDenied(t *testing.T) {
	srv, _ := newAuthzTestServer(t)
	engine, err := NewTriggerEngineWithDirs(srv.Cache, srv.Store, &watcher.ReloaderController{}, zap.NewNop(), srv.Config, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv.Trigger = engine
	secretEnforced(t)
	var resp api.ReconcileResponse
	if err := srv.TriggerReconciliation(&api.ReconcileRequest{Secret: "allowed"}, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || !strings.Contains(resp.Results[0].Error, "not authorized") {
		t.Fatalf("%+v", resp.Results)
	}
}

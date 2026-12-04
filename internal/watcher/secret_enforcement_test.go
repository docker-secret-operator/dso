package watcher

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

// A reload is denied before any Docker request is made.
func TestSecretEnforced_ReloadDenied(t *testing.T) {
	var requests atomic.Int32
	r := newMockController(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1) }))
	secretEnforced(t)
	completed := false
	err := r.TriggerReload(context.Background(), "s", func(error) { completed = true })
	if !errors.Is(err, audit.ErrSecretNotAuthorized) || requests.Load() != 0 || completed {
		t.Fatal(err, requests.Load(), completed)
	}
}

// Cached values are not read to build file or signal deliveries (a cache without entries would give another error).
func TestSecretEnforced_FileAndSignalPlansDenied(t *testing.T) {
	r := &ReloaderController{Logger: zap.NewNop(), Cache: panicCache{}, Config: &config.Config{
		Providers: map[string]config.ProviderConfig{"p": {Type: "file"}},
		Secrets:   []config.SecretMapping{{Name: "s", Provider: "p", Inject: config.InjectionConfig{Type: "file", Path: "/run/secrets/s"}}},
	}}
	secretEnforced(t)
	target := &TargetContainer{ID: "c", Secrets: []string{"s"}}
	if specs, err := r.resolveFileSpecs(context.Background(), target); !errors.Is(err, audit.ErrSecretNotAuthorized) || specs != nil {
		t.Fatal(err)
	}
	if specs, _, err := r.resolveSignalPlan(context.Background(), target); !errors.Is(err, audit.ErrSecretNotAuthorized) || specs != nil {
		t.Fatal(err)
	}
}

// panicCache panics on any use.
type panicCache struct{ SecretCache }

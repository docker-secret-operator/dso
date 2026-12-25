package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

// refusingMode installs a writer that is not eligible (recovery required after an unclean lifecycle).
func refusingMode(t *testing.T) *audit.DurableSink {
	t.Helper()
	d := producerSink(t)
	audit.SealAdmission()
	return d
}

func TestAdmissionBarrier_AgentEntryPoints(t *testing.T) {
	refusingMode(t)
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"p": {Type: "env"}}, Secrets: []config.SecretMapping{{Name: "s", Provider: "p"}}}
	cache := NewSecretCache(0 + 1<<40)
	cache.Set("p:s", map[string]string{"k": "synthetic-cached-value"})
	te, err := NewTriggerEngineWithDirs(cache, nil, nil, zap.NewNop(), cfg, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer te.cancel()
	s := &AgentServer{Logger: zap.NewNop(), Config: cfg, Cache: cache, Trigger: te}

	resp := &api.AgentResponse{}
	if err := s.getSecret(&api.AgentRequest{Provider: "p", Secret: "s"}, resp, "peer"); !errors.Is(err, errAuditModeRefused) || len(resp.Data) != 0 {
		t.Fatalf("cached secret released: %v %v", err, resp.Data)
	}
	if err := s.TriggerReconciliation(&api.ReconcileRequest{}, &api.ReconcileResponse{}); !errors.Is(err, errAuditModeRefused) {
		t.Fatal(err) // the nil store would panic if a provider were contacted
	}
	cr := &api.ProviderCheckResponse{}
	if err := s.CheckProviderConnectivity(&api.ProviderCheckRequest{Type: "env"}, cr); !errors.Is(err, errAuditModeRefused) || cr.Reachable {
		t.Fatal(err)
	}
	if err := te.HandleWebhook("p", cfg.Providers["p"], cfg.Secrets[0], "ts"); !errors.Is(err, audit.ErrNotAdmitted) {
		t.Fatal(err)
	}
	if _, loaded := te.events.Load("p:s:ts"); loaded {
		t.Fatal("a refused webhook delivery was marked as processed")
	}
	te.secretHashes.Store("p:s", "h")
	before := idJournal(t, te.StateDir())
	_, _, err = te.startManagedOperation(context.Background(), managedOp{origin: originAutomatic, providerName: "p", secretName: "s", cacheKey: "p:s", newHash: "h"})
	if !errors.Is(err, errManagedNotStarted) || !errors.Is(err, audit.ErrNotAdmitted) || idJournal(t, te.StateDir()) != before {
		t.Fatal("rotation started", err)
	}
}

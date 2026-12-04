package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/providers"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

func producerSink(t *testing.T) *audit.DurableSink {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	return d
}

func quiescent(d *audit.DurableSink) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	return d.Quiesce(ctx)
}

// The polling loop is a producer for its whole life.
func TestPollingLoopIsATrackedAuditProducer(t *testing.T) {
	d := producerSink(t)
	te, err := NewTriggerEngineWithDirs(NewSecretCache(time.Minute), providers.NewSecretStoreManager(zap.NewNop()), nil, zap.NewNop(), &config.Config{}, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// an unknown provider type keeps the loop in its retry wait until the engine is cancelled
	if err := te.StartPolling("p", config.ProviderConfig{Retry: config.RetryConfig{Attempts: 1}}, config.SecretMapping{Name: "other"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := quiescent(d); !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("quiescent with a polling loop running: %v", err)
	}
	te.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Quiesce(ctx); err != nil {
		t.Fatalf("the loop did not deregister: %v", err)
	}
}

// IPC reports are made under their own registration.
func TestIPCReportsAreRegistered(t *testing.T) {
	d := producerSink(t)
	s := &AgentServer{Logger: zap.NewNop(), Config: &config.Config{}}
	c := &agentConn{srv: s, auditUser: "synthetic", tier: tierNone}
	if err := c.authorize("GetSecret"); err == nil {
		t.Fatal("admitted")
	}
	if st := d.Status(); st.UnregisteredEvents != 0 {
		t.Fatalf("unregistered: %+v", st)
	}
	if err := quiescent(d); err != nil {
		t.Fatalf("registration not released: %v", err)
	}
}

// Every IPC method holds a producer registration for its whole duration, also one that reports nothing itself.
func TestIPCMethodIsAProducerWhileItRuns(t *testing.T) {
	d := producerSink(t)
	s := &AgentServer{Logger: zap.NewNop(), Config: &config.Config{}}
	c := &agentConn{srv: s, auditUser: "synthetic", tier: tierPrivileged}
	s.mu.Lock() // GetEvents blocks on it, without reaching anything that reports
	done := make(chan struct{})
	go func() { _ = c.GetEvents(&api.AgentRequest{}, &api.AgentResponse{}); close(done) }()
	waitBlockedIn(t, "(*AgentServer).GetEvents")
	err := quiescentProbe(d)
	s.mu.Unlock()
	<-done
	if !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("a running IPC method is not a tracked producer: %v", err)
	}
}

// waitBlockedIn waits until some goroutine is parked on a mutex inside fn.
func waitBlockedIn(t *testing.T, fn string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, fn) && strings.Contains(g, "sync.(*Mutex).Lock") {
				return
			}
		}
	}
	t.Fatalf("no goroutine blocked in %s", fn)
}

func quiescentProbe(d *audit.DurableSink) error {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	return d.Quiesce(ctx)
}

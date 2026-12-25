package watcher

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker/docker/api/types/events"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func poolEnv(t *testing.T) (*audit.DurableSink, *ReloaderController) {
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
	r := newMockController(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/events") {
			w.(http.Flusher).Flush()
			<-req.Context().Done() // the event stream stays open until the loop ends
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	return d, r
}

// The event loop and the event queue workers are producers until they have returned.
func TestEventLoopAndQueueWorkersAreTrackedProducers(t *testing.T) {
	d, r := poolEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.StartEventLoop(ctx)
	probe, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if err := d.Quiesce(probe); !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("quiescent with the event loop running: %v", err)
	}
	cancel()
	wait, stopWait := context.WithTimeout(context.Background(), 20*time.Second)
	defer stopWait()
	if err := d.Quiesce(wait); err != nil {
		t.Fatalf("the loop or the workers did not deregister: %v", err)
	}
}

// A queue worker is still running after its handler (and the handler's own registration) has returned. The queue's
// registration must keep the writer non-quiescent until that worker is gone.
func TestEventLoopAndQueueWorkerOutsideItsHandlerStaysTracked(t *testing.T) {
	d, r := poolEnv(t)
	blocked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.Logger = zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), zapcore.DebugLevel),
		zap.Hooks(func(e zapcore.Entry) error {
			switch e.Message {
			case "Event has nil attributes":
				panic("synthetic handler panic")
			case "Panic in event handler": // logged by the worker, after the handler has returned
				once.Do(func() { close(blocked) })
				<-release
			}
			return nil
		}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.StartEventLoop(ctx)
	r.eventQueue.Enqueue(events.Message{Action: "start", Actor: events.Actor{ID: "synthetic"}})
	select {
	case <-blocked:
	case <-time.After(20 * time.Second):
		t.Fatal("the worker did not reach the blocking point")
	}
	cancel()
	probe, stop := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stop()
	err := d.Quiesce(probe)
	close(release)
	if !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("quiescent while a queue worker is still running: %v", err)
	}
	wait, stopWait := context.WithTimeout(context.Background(), 20*time.Second)
	defer stopWait()
	r.eventQueue.Stop()
	if err := d.Quiesce(wait); err != nil {
		t.Fatalf("did not deregister: %v", err)
	}
}

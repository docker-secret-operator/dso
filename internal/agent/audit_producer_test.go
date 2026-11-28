package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"go.uber.org/zap"
)

type gatedDriverBody struct {
	entered, release chan struct{}
}

func (g gatedDriverBody) Read([]byte) (int, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.release
	return 0, io.EOF
}

func TestDriverRequestIsATrackedAuditProducer(t *testing.T) {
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
	s := &AgentServer{Logger: zap.NewNop()}
	body := gatedDriverBody{entered: make(chan struct{}, 1), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/SecretDriver.Get", body))
		close(done)
	}()
	<-body.entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.Quiesce(ctx); !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("quiescent with a driver request in flight: %v", err)
	}
	close(body.release)
	<-done
}

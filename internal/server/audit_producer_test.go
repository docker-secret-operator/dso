package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
)

type gatedBody struct {
	entered, release chan struct{}
}

func (g gatedBody) Read([]byte) (int, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.release
	return 0, io.EOF
}

// A request that is still running is an audit producer: the writer cannot be declared quiescent underneath it.
func TestRESTRequestIsATrackedAuditProducer(t *testing.T) {
	s := newWebUIServer(t, "")
	d, _ := installLedger(t)
	body := gatedBody{entered: make(chan struct{}, 1), release: make(chan struct{})}
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", body)
	r.Header.Set("Origin", "http://example.com")
	done := make(chan struct{})
	go func() { s.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
	<-body.entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.Quiesce(ctx); !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("quiescent with a request in flight: %v", err)
	}
	close(body.release)
	<-done
	if err := d.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

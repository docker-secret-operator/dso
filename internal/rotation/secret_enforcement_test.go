package rotation

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker/docker/client"
)

// Materialization is denied before any Docker request is made.
func TestSecretEnforced_MaterializationDenied(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()
	secretEnforced(t)
	data := map[string]string{"name": "synthetic"}
	for name, call := range map[string]func() error{
		"stream": func() error { return StreamSecretToContainer(context.Background(), cli, "c", "/run/s", data, 0, 0) },
	} {
		if err := call(); !errors.Is(err, audit.ErrSecretNotAuthorized) || requests.Load() != 0 {
			t.Fatal(name, err, requests.Load())
		}
	}
}

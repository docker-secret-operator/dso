//go:build dsosynthetic && dsotest

package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/resolver"
	"github.com/docker/docker/client"
)

// fileInjection runs one service injection against a fake Docker endpoint that fails every call.
func fileInjection(t *testing.T, v2 bool, refs map[string]string) (calls, reads int64, got []string, err error) {
	t.Helper()
	_, done := vaultFixture(t, v2)
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		http.Error(w, `{"message":"synthetic"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	cli, cerr := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.43"))
	if cerr != nil {
		t.Fatal(cerr)
	}
	cache := NewCache()
	cache.Seed(&resolver.AgentSeed{ProjectName: "p", SecretPool: map[string]string{"h": vaultSynthetic}})
	a := &Agent{docker: cli, cache: cache}
	err = a.inject(context.Background(), "p", "container-1", resolver.ServiceSecrets{
		FileSecrets: map[string]string{"/run/secrets/dso/f": "h"}, FileRefs: refs})
	for _, r := range done() {
		if r.Event == audit.DeliveryAuthorizationEvent || r.Event == audit.DeliveryOutcomeEvent {
			got = append(got, r.Event+" "+r.Status+" "+r.Provider+" "+r.Secret+" "+r.Container)
		}
	}
	return n.Load(), a.probe.reads.Load(), got, err
}

func TestSecretEnforced_FileInjectionIsBoundToSecretAndContainer(t *testing.T) {
	calls, reads, got, err := fileInjection(t, true, map[string]string{"/run/secrets/dso/f": "p/db"})
	if reads != 1 { // the probe does observe an authorized read
		t.Fatal("the cache probe is not on the read path:", reads)
	}
	want := "delivery_authorization authorized p p/db container-1|delivery_outcome unknown p p/db container-1"
	if err == nil || calls == 0 || strings.Join(got, "|") != want {
		t.Fatal(calls, err, got)
	}
}

func TestSecretEnforced_FileInjectionWithoutAuthorizationTouchesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		v2   bool
		refs map[string]string
	}{
		"ledger cannot authorize": {false, map[string]string{"/run/secrets/dso/f": "p/db"}},
		"unnamed secret":          {true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			calls, reads, got, err := fileInjection(t, c.v2, c.refs)
			// the earliest sensitive boundary: not one cached value is read once authorization is refused
			if reads != 0 {
				t.Fatalf("%d cached value(s) read without authorization (%v)", reads, err)
			}
			if !errors.Is(err, audit.ErrSecretNotAuthorized) || calls != 0 || len(got) != 0 {
				t.Fatal(calls, err, got)
			}
		})
	}
}

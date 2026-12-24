package rotation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/docker/docker/client"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// An old container that could not be removed is not a completed cleanup.
func TestRolling_CleanupFailureIsNotCompleted(t *testing.T) {
	h := newHandoffRig(t)
	h.withRevert(nil)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"daemon error"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	broken, err := client.NewClientWithOpts(client.WithHost(failing.URL), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	h.rs.FaultHook = func(point string) {
		if point == "after_intent_cleanup" {
			h.rs.cli = broken
		}
	}
	core, logs := observer.New(zap.InfoLevel)
	h.rs.logger = zap.New(core)
	if err := h.rs.Execute(context.Background(), "cid", map[string]string{"PLAIN": "v"}, h.spec, nil, 2*time.Second); err != nil {
		t.Fatalf("the swap is committed: %v", err)
	}
	h.j.mu.Lock()
	defer h.j.mu.Unlock()
	for _, e := range h.j.events {
		if e.Transition == TrCompleted {
			t.Fatal("journalled completed although the old container was not removed")
		}
	}
	if logs.FilterMessage("Successfully cleaned up backup container").Len() != 0 {
		t.Fatal("logged a successful cleanup")
	}
}

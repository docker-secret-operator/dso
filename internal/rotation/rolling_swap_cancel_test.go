package rotation

import (
	"context"
	"testing"
	"time"
)

// Cancellation after the swap has started must not turn a completed swap into a failure.
func TestRolling_CancelDuringSwap_StillCommits(t *testing.T) {
	h := newHandoffRig(t)
	h.withRevert(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.rs.FaultHook = func(point string) {
		if point == "between_renames" {
			cancel()
		}
	}
	if err := h.rs.Execute(ctx, "cid", map[string]string{"PLAIN": "v"}, h.spec, nil, 2*time.Second); err != nil {
		t.Fatalf("swap completed, got %v", err)
	}
	if h.d.n("remove:cand-1") != 0 || len(h.reverts) != 0 {
		t.Fatalf("the new container was rolled back (log %v)", h.d.log)
	}
}

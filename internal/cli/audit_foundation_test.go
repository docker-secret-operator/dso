//go:build unix

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
)

// These tests drive the agent's real audit construction and teardown functions on synthetic state. They start no
// agent, server, Docker client or provider.

func foundationState(t *testing.T) (dir, p string) {
	t.Helper()
	audit.SetDurable(nil)
	t.Cleanup(func() { audit.SetDurable(nil) })
	dir = t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p = filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func markerClean(t *testing.T, dir string) bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "audit.state"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(b), `"state":"clean"`)
}

func TestAuditFoundation_AttachesOneReadyRecorderAndShutsDownClean(t *testing.T) {
	dir, p := foundationState(t)
	gate, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: p})
	if err != nil || gate.Mode() != auditgate.ModeReadyFoundation || audit.DurablePath() != p || markerClean(t, dir) {
		t.Fatal(err, gate)
	}
	if _, err := audit.NewRecorder(gate.Sink(), audit.RecorderOptions{}); !errors.Is(err, audit.ErrRecorderOwned) {
		t.Fatalf("the agent must already own the one recorder: %v", err)
	}
	if _, second, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: p}); !errors.Is(err, audit.ErrAuditLocked) || second != nil {
		t.Fatalf("a second owner: %v", err)
	}
	ctx, done := audit.Producing(context.Background())
	audit.Log(ctx, "auth_logout", "synthetic", "", "", "", "success")
	done()
	teardown()
	if !markerClean(t, dir) || gate.Mode() != auditgate.ModeStopped {
		t.Fatal("an orderly shutdown must be clean", gate.Status())
	}
}

func TestAuditFoundation_RefusedStateRegistersNothingAndMutatesNothing(t *testing.T) {
	dir, p := foundationState(t)
	if err := os.Remove(filepath.Join(dir, "audit.state")); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.ErrorLevel)
	gate, teardown, err := startAuditFoundation(zap.New(core), auditgate.Config{LedgerPath: p})
	if !errors.Is(err, audit.ErrAuditNotInitialized) || teardown != nil || gate != nil || audit.CurrentDurableStatus().Enabled {
		t.Fatal(err)
	}
	if logs.FilterMessageSnippet("foundation not established").Len() != 1 {
		t.Fatal("the restricted reason must be logged")
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.state")); !os.IsNotExist(err) {
		t.Fatal("state was created")
	}
}

// TestAuditFoundation_RecorderFailureStartsRestricted is H2-D.5: a recorder construction failure means the
// ledger itself was safely opened and owned, so there is something to report status from. Startup now
// proceeds in ModeRestricted (status and recovery inspection only, enforced by AgentServer.ModeFunc at the IPC
// layer -- see server_authz_test.go) instead of refusing outright, matching ReasonRecorderFailed's distinct
// treatment from ReasonOwnershipConflict/ReasonNotInitialized (still a hard refusal; see the two tests above).
func TestAuditFoundation_RecorderFailureStartsRestricted(t *testing.T) {
	_, p := foundationState(t)
	gate, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: p,
		NewRecorder: func(*audit.DurableSink, audit.RecorderOptions) (*audit.Recorder, error) {
			return nil, errors.New("synthetic recorder failure")
		}})
	if err != nil || teardown == nil || gate == nil || gate.Mode() != auditgate.ModeRestricted || gate.Status().Reason != auditgate.ReasonRecorderFailed {
		t.Fatal("a recorder failure must start restricted, not refuse", err, gate)
	}
	teardown()
}

func TestAuditFoundation_OutstandingProducerPreservesTheActiveLifecycle(t *testing.T) {
	dir, p := foundationState(t)
	old := auditShutdownTimeout
	auditShutdownTimeout = 30 * time.Millisecond
	t.Cleanup(func() { auditShutdownTimeout = old })
	core, logs := observer.New(zap.ErrorLevel)
	gate, teardown, err := startAuditFoundation(zap.New(core), auditgate.Config{LedgerPath: p})
	if err != nil {
		t.Fatal(err)
	}
	done := audit.TrackProducer()
	teardown()
	if st := audit.CurrentDurableStatus(); st.Closed || !st.Owned || markerClean(t, dir) || logs.FilterMessageSnippet("require recovery").Len() != 1 {
		t.Fatalf("the writer must stay open and the lifecycle active: %+v", st)
	}
	audit.Log(context.Background(), "auth_logout", "synthetic", "", "", "", "success") // the producer records late
	done()
	if err := gate.Close(context.Background()); err != nil || markerClean(t, dir) {
		t.Fatal(err, "a shutdown that timed out is never clean")
	}
	if recs, err := audit.ReadVerified(p); err != nil || len(recs) != 1 {
		t.Fatal("the late record must be preserved", len(recs), err)
	}
}

func TestAuditFoundation_UncleanRestartIsRecoveryRequiredNotHealthy(t *testing.T) {
	_, p := foundationState(t)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	d.ForbidClean()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	gate, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: p})
	if err != nil {
		t.Fatal(err)
	}
	defer teardown()
	st := audit.CurrentDurableStatus()
	if gate.Mode() != auditgate.ModeRecoveryRequired || st.Healthy || st.CriticalEligible || gate.Allows(auditgate.CapNewAuthentication) {
		t.Fatal(gate.Status(), st)
	}
}

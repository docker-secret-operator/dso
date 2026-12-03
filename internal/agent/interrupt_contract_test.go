package agent

import (
	"context"
	"errors"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/providers"
	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/internal/watcher"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

// ---- 3.1 acquisition boundary (OD-D47: not interruptible by identity before registration) ---------------

func TestInterruptBoundary_AcquisitionIsNotInterruptibleBeforeRegistration(t *testing.T) {
	secretEnforced(t)
	cache := NewSecretCache(time.Minute)
	cache.Set("files:s", map[string]string{"value": syntheticAllowed})
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"files": {Type: "file"}}, Secrets: []config.SecretMapping{{Name: "s", Provider: "files"}}}
	r := &watcher.ReloaderController{}
	r.Targets.Store("c1", &watcher.TargetContainer{ID: "c1", Secrets: []string{"s"}})
	e, err := NewTriggerEngineWithDirs(cache, providers.NewSecretStoreManager(zap.NewNop()), r, zap.NewNop(), cfg, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Stop)
	srv := &AgentServer{Logger: zap.NewNop(), Trigger: e}
	if len(e.StateTracker.ActiveOperations()) != 0 {
		t.Fatal("registry not empty")
	}
	// nothing exists to address yet: a request for any identity finds nothing and cancels nothing
	var resp api.InterruptResponse
	if err := srv.InterruptOperation(&api.InterruptRequest{RotationID: "rot-00000000000000aa"}, &resp); err != nil || resp.Found || resp.Cancelled {
		t.Fatal(err, resp)
	}
	// acquisition that fails to start the operation (no authorization) leaves no registry entry behind
	if _, _, err := e.startManagedOperation(context.Background(), managedOp{secretName: "s", origin: originManual}); !errors.Is(err, errManagedNotStarted) {
		t.Fatal(err)
	}
	if ids := e.StateTracker.ActiveOperations(); len(ids) != 0 {
		t.Fatal("a stale registry entry:", ids)
	}
}

func TestInterruptBoundary_OneOperationsCancellationNeverReachesAnother(t *testing.T) {
	_, _, st := activeRig(t)
	const other = "rot-00000000000000bb"
	st.active.begin(other)
	st.active.requestCancel(n21RID)
	if err := st.active.admit(other, rotation.TrIntentStopOriginal); err != nil {
		t.Fatal("another operation was cancelled:", err)
	}
	if err := st.active.admit(n21RID, rotation.TrIntentStopOriginal); !errors.Is(err, ErrOperationInterrupted) {
		t.Fatal(err)
	}
	// an accepted cancellation releases nothing: there is no reload, and the identity cannot be revived
	released := false
	e := &TriggerEngine{StateTracker: st, Logger: zap.NewNop(), reloadFn: func(context.Context, string, func(error)) error { released = true; return nil }}
	if err := e.dispatchManagedOperation(context.Background(), rotationOutcome{rotationID: n21RID, secretName: "db"}, nil); !errors.Is(err, ErrOperationInterrupted) || released {
		t.Fatal(err, released)
	}
	st.active.settle(other)
	if ids := st.ActiveOperations(); len(ids) != 0 {
		t.Fatal(ids)
	}
}

// ---- 3.4 restricted mode through the real IPC boundary --------------------------------------------------

func shortSock(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "dsoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return filepath.Join(d, "a.sock")
}

func TestInterruptRestricted_ThroughTheIPCBoundary(t *testing.T) {
	secretEnforced(t)
	audit.SetDurable(nil) // no writer at all: nothing may need a Critical authorization
	srv0, d, engine := interruptRig(t, true)
	sock := shortSock(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server, shutdown, err := StartSocketServer(ctx, sock, NewSecretCache(time.Minute), providers.NewSecretStoreManager(zap.NewNop()), zap.NewNop(), &config.Config{},
		func() auditgate.Mode { return auditgate.ModeRestricted })
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	server.Trigger = srv0.Trigger
	client, err := rpc.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	// the protective action runs, with no Critical authorization and no audit writer
	var resp api.InterruptResponse
	if err := client.Call("Agent.InterruptOperation", &api.InterruptRequest{RotationID: n21RID}, &resp); err != nil || !resp.Found || !resp.Resolved {
		t.Fatalf("%v %+v", err, resp)
	}
	rbAssertRolledBack(t, d, true)
	_ = engine
	// everything else that discloses, acquires, mutates or rotates stays refused in restricted mode
	for method, args := range map[string]any{
		"Agent.GetSecret":             &api.AgentRequest{Provider: "files", Secret: "allowed"},
		"Agent.TriggerReconciliation": &api.ReconcileRequest{},
		"Agent.VaultGet":              &api.VaultGetRequest{Project: "p", Path: "k"},
		"Agent.VaultSet":              &api.VaultSetRequest{Project: "p", Path: "k", Value: "v"},
		"Agent.VaultDelete":           &api.VaultDeleteRequest{Project: "p", Path: "k"},
		"Agent.VaultList":             &api.VaultListRequest{Project: "p"},
		"Agent.InjectSecret":          &api.InjectRequest{Container: "c", Mount: "/run/secrets/dso", Name: "k", Value: "v"},
		"Agent.CentralGet":            &api.CentralGetRequest{Instance: "main", Project: "p", Environment: "e", Name: "n"},
		"Agent.CentralRollback":       &api.CentralRollbackRequest{Instance: "main", Project: "p", Environment: "e", Name: "n", ToVersion: 1},
	} {
		var reply any
		switch method {
		case "Agent.GetSecret":
			reply = &api.AgentResponse{}
		case "Agent.TriggerReconciliation":
			reply = &api.ReconcileResponse{}
		case "Agent.VaultGet":
			reply = &api.VaultGetResponse{}
		case "Agent.VaultSet":
			reply = &api.VaultSetResponse{}
		case "Agent.VaultDelete":
			reply = &api.VaultDeleteResponse{}
		case "Agent.VaultList":
			reply = &api.VaultListResponse{}
		case "Agent.InjectSecret":
			reply = &api.InjectResponse{}
		case "Agent.CentralGet":
			reply = &api.CentralGetResponse{}
		default:
			reply = &api.CentralRollbackResponse{}
		}
		if err := client.Call(method, args, reply); err == nil || !strings.Contains(err.Error(), "restricted") {
			t.Errorf("%s was not refused in restricted mode: %v", method, err)
		}
	}
	// the interruption did not create an authority: a later acquisition still needs its own
	if err := audit.RequireSecret(context.Background(), "files", "allowed"); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal("a secret was authorized by the interruption:", err)
	}
}

// An unprivileged peer is refused over the same RPC dispatch.
func TestInterruptRestricted_UnprivilegedPeerIsRefused(t *testing.T) {
	srv, d, _ := interruptRig(t, true)
	before := d.snapshot()
	server := rpc.NewServer()
	if err := server.RegisterName("Agent", &agentConn{srv: srv, auditUser: "dso-member", tier: tierRestricted}); err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	go server.ServeConn(a)
	client := rpc.NewClient(b)
	defer func() { _ = client.Close() }()
	var resp api.InterruptResponse
	if err := client.Call("Agent.InterruptOperation", &api.InterruptRequest{RotationID: n21RID}, &resp); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatal(err)
	}
	untouched(t, d, before)
}

// ---- 3.6 shutdown and producers --------------------------------------------------------------------------

func startedEngine(t *testing.T) (*AgentServer, *TriggerEngine, *StateTracker) {
	t.Helper()
	old := interruptSettleTimeout
	interruptSettleTimeout = time.Minute // only the shutdown can end the wait in these tests
	t.Cleanup(func() { interruptSettleTimeout = old })
	s, _, e := interruptRig(t, false)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	t.Cleanup(e.cancel)
	e.StateTracker.active.begin(n21RID)
	return s, e, e.StateTracker
}

// interruptWaiting starts the interruption and returns once it is known to be waiting. The probe uses an
// identity that does not exist, so it never waits itself.
func interruptWaiting(t *testing.T, s *AgentServer, call func(*api.InterruptRequest, *api.InterruptResponse) error) <-chan api.InterruptResponse {
	t.Helper()
	out := make(chan api.InterruptResponse, 1)
	go func() {
		for {
			var r api.InterruptResponse
			err := call(&api.InterruptRequest{RotationID: n21RID}, &r)
			if err != nil && strings.Contains(err.Error(), "another interruption is in progress") {
				time.Sleep(time.Millisecond)
				continue
			}
			out <- r
			return
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var r api.InterruptResponse
		err := s.InterruptOperation(&api.InterruptRequest{RotationID: "rot-00000000000000cd"}, &r)
		if err != nil && strings.Contains(err.Error(), "another interruption is in progress") {
			return out
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the interruption never started waiting")
	return nil
}

func TestInterruptShutdown_WaitingRequestEndsAndNothingIsLeaked(t *testing.T) {
	s, e, st := startedEngine(t)
	before := runtime.NumGoroutine()
	out := interruptWaiting(t, s, s.InterruptOperation)
	e.cancel() // the agent begins to stop
	select {
	case resp := <-out:
		if !resp.Cancelled || resp.Resolved || !strings.Contains(resp.Reason, "shutting down") {
			t.Fatalf("%+v", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting interruption did not end with the shutdown")
	}
	// the operation is not abandoned: still registered (and still cancelled) until it settles
	if ids := st.ActiveOperations(); len(ids) != 1 {
		t.Fatal(ids)
	}
	if err := journal(st, rotation.TrIntentStopOriginal); !errors.Is(err, ErrOperationInterrupted) {
		t.Fatal("a forward step was admitted after the accepted cancellation:", err)
	}
	st.active.settle(n21RID)
	if ids := st.ActiveOperations(); len(ids) != 0 {
		t.Fatal(ids)
	}
	if !s.Trigger.interruptMu.TryLock() {
		t.Fatal("the interruption slot was not released")
	}
	s.Trigger.interruptMu.Unlock()
	waitGoroutines(t, before)
}

func waitGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > want+1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > want+1 {
		t.Fatalf("goroutines leaked: %d > %d", n, want)
	}
}

// A waiting interruption is a registered audit producer: shutdown cannot be classified clean while it waits,
// and the producer is released when it ends.
func TestInterruptShutdown_ProducerAccountingAndNoCleanClassification(t *testing.T) {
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
	t.Cleanup(func() { audit.SetDurable(nil) })
	s, e, st := startedEngine(t)
	conn := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}
	out := interruptWaiting(t, s, conn.InterruptOperation)
	if n := audit.CurrentRuntimeStats().ActiveProducers; n == 0 {
		t.Fatal("a waiting interruption is not counted as a producer")
	}
	qctx, qcancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer qcancel()
	if err := d.Quiesce(qctx); !errors.Is(err, audit.ErrProducersActive) {
		t.Fatalf("shutdown proceeded beside an active producer: %v", err)
	}
	e.cancel()
	<-out
	st.active.settle(n21RID)
	deadline := time.Now().Add(5 * time.Second)
	for audit.CurrentRuntimeStats().ActiveProducers != 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if n := audit.CurrentRuntimeStats().ActiveProducers; n != 0 {
		t.Fatalf("%d producers still registered", n)
	}
	// the writer was told a producer outlived the quiesce window: it must not record a clean lifecycle
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := audit.InspectState(p)
	if err != nil || info.LifecycleState == "clean" {
		t.Fatalf("an unfinished producer was classified as a clean shutdown: %+v %v", info, err)
	}
}

// Reporting an interruption does not make the writer forbid a clean lifecycle (the audit report must come from
// a registered producer).
func TestInterruptAudit_ReportComesFromARegisteredProducer(t *testing.T) {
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
	t.Cleanup(func() { audit.SetDurable(nil) })
	s, _, _ := interruptRig(t, true)
	conn := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}
	var resp api.InterruptResponse
	if err := conn.InterruptOperation(&api.InterruptRequest{RotationID: n21RID}, &resp); err != nil || !resp.Resolved {
		t.Fatalf("%v %+v", err, resp)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := audit.InspectState(p); err != nil || info.LifecycleState != "clean" {
		t.Fatalf("the interruption report made the lifecycle unclean: %+v %v", info, err)
	}
}

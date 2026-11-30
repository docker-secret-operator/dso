//go:build unix

package audit_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
)

func gateState(t *testing.T) (dir, p string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p = filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	if err := audit.ActivateV2ForTest(p); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func lifecycle(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, audit.StateFileForTest))
	if err != nil {
		t.Fatal(err)
	}
	return audit.LifecycleStateForTest(b)
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	c, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return c
}

func releaseOp(t *testing.T) audit.Operation {
	t.Helper()
	id, err := audit.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	op, err := audit.NewSecretReleaseOperation(id, "actor", "prov", "name", "")
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func newGate(t *testing.T, cfg auditgate.Config) *auditgate.Controller {
	t.Helper()
	c, err := auditgate.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// CapLogout, CapSessionRevocation and CapProtectiveRollback are deliberately absent (H2-D.5: explicitly
// approved protective capabilities, permitted in Restricted and RecoveryRequired -- see capability.go).
var critical = []auditgate.Capability{auditgate.CapNewAuthentication, auditgate.CapSessionPublication, auditgate.CapSecretFetch,
	auditgate.CapCachedSecretRelease, auditgate.CapSecretInjection, auditgate.CapNewRotation, auditgate.CapScheduledRotation,
	auditgate.CapAdministrativeMutation,
	auditgate.CapExistingSessionAuth, auditgate.CapLocalRecovery, auditgate.CapAuditAcknowledgment}

func assertDenied(t *testing.T, c *auditgate.Controller) {
	t.Helper()
	for _, cp := range critical {
		if c.Allows(cp) {
			t.Errorf("mode %s allows capability %d", c.Mode(), cp)
		}
	}
	if c.Allows(auditgate.Capability(9999)) {
		t.Error("unknown capability allowed")
	}
	if a, err := c.Authorize(context.Background(), auditgate.CapSecretFetch, releaseOp(t)); a != nil || !errors.Is(err, auditgate.ErrDenied) {
		t.Errorf("authorize in %s: %v", c.Mode(), err)
	}
}

func dirSnapshot(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		if e.Name() == "audit.lock" {
			continue // the ownership lock file is the one object an open may create
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Name()+"="+string(b))
	}
	sort.Strings(out)
	return strings.Join(out, "\x00")
}

func TestGate_HealthyLifecycle(t *testing.T) {
	dir, p := gateState(t)
	c := newGate(t, auditgate.Config{LedgerPath: p})
	if c.Mode() != auditgate.ModeStarting {
		t.Fatal(c.Mode())
	}
	assertDenied(t, c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if c.Mode() != auditgate.ModeReadyFoundation || lifecycle(t, dir) != "active" {
		t.Fatalf("%+v", c.Status())
	}
	if err := c.Start(); !errors.Is(err, auditgate.ErrAlreadyStarted) {
		t.Fatal(err)
	}
	op := releaseOp(t)
	for _, cp := range []auditgate.Capability{auditgate.CapSessionPublication, auditgate.CapNewRotation, auditgate.CapHealthStatus, 9999} {
		if _, err := c.Authorize(context.Background(), cp, op); !errors.Is(err, auditgate.ErrDenied) {
			t.Fatalf("capability %d authorized a secret release: %v", cp, err)
		}
	}
	a, err := c.Authorize(context.Background(), auditgate.CapSecretInjection, op)
	if err != nil {
		t.Fatal(err)
	}
	late, err := c.Authorize(context.Background(), auditgate.CapSecretFetch, releaseOp(t))
	if err != nil || late == nil {
		t.Fatal(err)
	}
	if err := a.Consume(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(ctxFor(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if c.Mode() != auditgate.ModeStopped || lifecycle(t, dir) != "clean" {
		t.Fatalf("%s %s", c.Mode(), lifecycle(t, dir))
	}
	if err := late.Consume(context.Background(), op); err == nil {
		t.Fatal("consumed after shutdown")
	}
	if err := c.Close(ctxFor(t, time.Second)); err != nil || c.Mode() != auditgate.ModeStopped {
		t.Fatal("second close", err)
	}
	if err := c.Start(); !errors.Is(err, auditgate.ErrAlreadyStarted) {
		t.Fatal("restart after close", err)
	}
}

func TestGate_RefusedStatesEnterRestrictedWithoutMutation(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(t *testing.T, dir, p string)
		reason auditgate.Reason
	}{
		"missing marker": {func(t *testing.T, dir, _ string) { rm(t, filepath.Join(dir, audit.StateFileForTest)) }, auditgate.ReasonNotInitialized},
		"missing ledger": {func(t *testing.T, _, p string) { rm(t, p) }, auditgate.ReasonLedgerMissing},
		"corrupted marker": {func(t *testing.T, dir, _ string) {
			write(t, filepath.Join(dir, audit.StateFileForTest), "{}")
		}, auditgate.ReasonMarkerInvalid},
		"invalid chain": {func(t *testing.T, _, p string) { write(t, p, "{\"seq\":1}\n") }, auditgate.ReasonLedgerInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			dir, p := gateState(t)
			c.damage(t, dir, p)
			before := dirSnapshot(t, dir)
			g := newGate(t, auditgate.Config{LedgerPath: p})
			if err := g.Start(); err != nil {
				t.Fatal(err)
			}
			s := g.Status()
			if g.Mode() != auditgate.ModeRestricted || s.Reason != c.reason || s.WriterAvailable {
				t.Fatalf("%+v", s)
			}
			assertDenied(t, g)
			if !g.Allows(auditgate.CapHealthStatus) || !g.Allows(auditgate.CapRecoveryStatus) {
				t.Fatal("status surfaces must stay available")
			}
			if strings.Contains(s.Mode+string(s.Reason)+s.AuditState, dir) {
				t.Fatal("path in status")
			}
			if err := g.Close(ctxFor(t, time.Second)); err != nil {
				t.Fatal(err)
			}
			if dirSnapshot(t, dir) != before {
				t.Fatal("a refused start changed the state")
			}
		})
	}
}

func rm(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGate_OwnershipConflict(t *testing.T) {
	_, p := gateState(t)
	owner := newGate(t, auditgate.Config{LedgerPath: p})
	second := newGate(t, auditgate.Config{LedgerPath: p})
	if owner.Start() != nil || second.Start() != nil {
		t.Fatal("start")
	}
	if second.Mode() != auditgate.ModeRestricted || second.Status().Reason != auditgate.ReasonOwnershipConflict || owner.Mode() != auditgate.ModeReadyFoundation {
		t.Fatalf("%+v %+v", second.Status(), owner.Status())
	}
	assertDenied(t, second)
	_ = owner.Close(ctxFor(t, time.Second))
	if second.Mode() != auditgate.ModeRestricted {
		t.Fatal("promoted after the owner left")
	}
}

func TestGate_UncleanAndUnresolvedRequireRecovery(t *testing.T) {
	_, p := gateState(t)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	d.ForbidClean()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // unclean first, then the persisted unresolved incident
		g := newGate(t, auditgate.Config{LedgerPath: p})
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		s := g.Status()
		if g.Mode() != auditgate.ModeRecoveryRequired || s.Reason != auditgate.ReasonUnresolvedIncident || !s.WriterAvailable {
			t.Fatalf("run %d: %+v", i, s)
		}
		assertDenied(t, g)
		if err := g.Close(ctxFor(t, 5*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGate_DemotionIsPermanent(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*audit.DurableSink)
		mode   auditgate.Mode
	}{
		"incident":   {audit.DropForTest, auditgate.ModeRecoveryRequired},
		"ineligible": {func(d *audit.DurableSink) { d.Seal() }, auditgate.ModeRestricted},
	} {
		t.Run(name, func(t *testing.T) {
			_, p := gateState(t)
			var sink *audit.DurableSink
			g := newGate(t, auditgate.Config{LedgerPath: p, Open: func(p string) (*audit.DurableSink, error) {
				d, err := audit.OpenDurable(p)
				sink = d
				return d, err
			}})
			if err := g.Start(); err != nil {
				t.Fatal(err)
			}
			c.change(sink)
			if g.Mode() != c.mode || g.Mode() != c.mode {
				t.Fatal(g.Mode())
			}
			assertDenied(t, g)
			_ = g.Close(ctxFor(t, 5*time.Second))
		})
	}
}

func TestGate_PartialStartup(t *testing.T) {
	t.Run("recorder cannot be created", func(t *testing.T) {
		dir, p := gateState(t)
		g := newGate(t, auditgate.Config{LedgerPath: p, NewRecorder: func(d *audit.DurableSink, o audit.RecorderOptions) (*audit.Recorder, error) {
			if _, err := audit.NewRecorder(d, o); err != nil {
				return nil, err
			}
			return audit.NewRecorder(d, o) // a second owner is refused
		}})
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		if g.Status().Reason != auditgate.ReasonRecorderFailed || lifecycle(t, dir) != "active" {
			t.Fatalf("%+v %s", g.Status(), lifecycle(t, dir))
		}
		assertDenied(t, g)
	})
	t.Run("active publication fails", func(t *testing.T) {
		dir, p := gateState(t)
		m := &audit.MarkerControl{}
		m.Fail(syscall.EIO)
		g := newGate(t, auditgate.Config{LedgerPath: p, Open: func(p string) (*audit.DurableSink, error) { return audit.OpenControlledForTest(p, m) }})
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		if g.Mode() != auditgate.ModeRestricted || g.Status().WriterAvailable || lifecycle(t, dir) != "clean" {
			t.Fatalf("%+v %s", g.Status(), lifecycle(t, dir))
		}
		assertDenied(t, g)
	})
}

func TestGate_CloseDuringBlockedStart(t *testing.T) {
	dir, p := gateState(t)
	entered, release := make(chan struct{}), make(chan struct{})
	g := newGate(t, auditgate.Config{LedgerPath: p, Open: func(p string) (*audit.DurableSink, error) {
		close(entered)
		<-release
		return audit.OpenDurable(p)
	}})
	started := make(chan error, 1)
	go func() { started <- g.Start() }()
	<-entered
	if err := g.Close(ctxFor(t, 20*time.Millisecond)); !errors.Is(err, auditgate.ErrShutdownPending) {
		t.Fatal(err)
	}
	close(release)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if g.Mode() == auditgate.ModeReadyFoundation {
		t.Fatal("ready after shutdown began")
	}
	assertDenied(t, g)
	if err := g.Close(ctxFor(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if lifecycle(t, dir) != "active" {
		t.Fatal("clean after a shutdown timeout")
	}
}

func TestGate_ConcurrentStartAndClose(t *testing.T) {
	for i := 0; i < 60; i++ {
		_, p := gateState(t)
		g := newGate(t, auditgate.Config{LedgerPath: p})
		done := make(chan struct{})
		go func() { _ = g.Start(); close(done) }()
		if err := g.Close(ctxFor(t, 5*time.Second)); err != nil {
			t.Fatal(err)
		}
		<-done
		if g.Mode() != auditgate.ModeStopped {
			t.Fatal(g.Mode())
		}
		d, err := audit.OpenDurable(p) // ownership was released
		if err != nil {
			t.Fatal(err)
		}
		_ = d.Close()
	}
}

type gatedEnv struct {
	dir  string
	g    *auditgate.Controller
	sink *audit.DurableSink
	m    *audit.MarkerControl
}

func startControlled(t *testing.T) *gatedEnv {
	t.Helper()
	dir, p := gateState(t)
	e := &gatedEnv{dir: dir, m: &audit.MarkerControl{}}
	e.g = newGate(t, auditgate.Config{LedgerPath: p, Open: func(p string) (*audit.DurableSink, error) {
		d, err := audit.OpenControlledForTest(p, e.m)
		e.sink = d
		return d, err
	}})
	if err := e.g.Start(); err != nil || e.g.Mode() != auditgate.ModeReadyFoundation {
		t.Fatal(err, e.g.Status())
	}
	return e
}

func TestGate_ShutdownWithBlockedLedgerPersistence(t *testing.T) {
	e := startControlled(t)
	entered, free := audit.GateSyncForTest(e.sink)
	result := make(chan error, 1)
	op := releaseOp(t)
	go func() {
		_, err := e.g.Authorize(context.Background(), auditgate.CapSecretFetch, op)
		result <- err
	}()
	<-entered
	for i := 0; i < 2; i++ {
		if err := e.g.Close(ctxFor(t, 20*time.Millisecond)); !errors.Is(err, auditgate.ErrShutdownPending) {
			t.Fatal(err)
		}
		if st := e.sink.Status(); st.Closed || !st.Owned || lifecycle(t, e.dir) != "active" {
			t.Fatalf("closed or released while an append is in flight: %+v", st)
		}
	}
	free()
	if err := <-result; err == nil {
		t.Fatal("authorized during shutdown")
	}
	if err := e.g.Close(ctxFor(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if lifecycle(t, e.dir) != "active" || !e.sink.Status().Closed {
		t.Fatal("clean after a shutdown timeout, or not closed")
	}
}

func TestGate_ShutdownWithBlockedIncidentPersistence(t *testing.T) {
	e := startControlled(t)
	free := e.m.Block()
	audit.DropForTest(e.sink)
	<-e.m.Entered
	if err := e.g.Close(ctxFor(t, 20*time.Millisecond)); !errors.Is(err, auditgate.ErrShutdownPending) {
		t.Fatal(err)
	}
	if st := e.sink.Status(); st.Closed || !st.Owned || !st.IncidentPending {
		t.Fatalf("descriptors released while the worker is persisting: %+v", st)
	}
	if lifecycle(t, e.dir) != "active" {
		t.Fatal("clean with a pending incident")
	}
	free()
	if err := e.g.Close(ctxFor(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if lifecycle(t, e.dir) != "active" {
		t.Fatal("clean after a shutdown timeout")
	}
}

func TestGate_ShutdownWithFailedIncidentPersistence(t *testing.T) {
	e := startControlled(t)
	e.m.Fail(syscall.EIO)
	audit.DropForTest(e.sink)
	_ = e.g.Close(ctxFor(t, 5*time.Second))
	if e.g.Mode() != auditgate.ModeStopped || lifecycle(t, e.dir) != "active" {
		t.Fatal(e.g.Mode(), lifecycle(t, e.dir))
	}
}

func TestGate_ShutdownDrainsQueuedWorkBeforeClean(t *testing.T) {
	e := startControlled(t)
	entered, free := audit.GateSyncForTest(e.sink)
	results := make(chan error, 3)
	for i := 0; i < 3; i++ {
		op := releaseOp(t)
		go func() {
			_, err := e.g.Authorize(context.Background(), auditgate.CapSecretFetch, op)
			results <- err
		}()
	}
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- e.g.Close(ctxFor(t, 30*time.Second)) }()
	for e.g.Mode() != auditgate.ModeShuttingDown {
		time.Sleep(time.Millisecond)
	}
	free()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		<-results
	}
	if lifecycle(t, e.dir) != "clean" {
		t.Fatal("an orderly drain with durable records may be clean")
	}
}

// A demoted controller stays demoted, and an authorization issued before the demotion dies with it even when the
// writer later looks fresh again.
func TestGate_DemotionKillsOutstandingAuthorizations(t *testing.T) {
	e := startControlled(t)
	op := releaseOp(t)
	a, err := e.g.Authorize(context.Background(), auditgate.CapSecretFetch, op)
	if err != nil {
		t.Fatal(err)
	}
	audit.StaleForTest(e.sink)
	if e.g.Mode() != auditgate.ModeRestricted {
		t.Fatal(e.g.Mode())
	}
	audit.RefreshForTest(e.sink)
	if err := a.Consume(context.Background(), op); !errors.Is(err, audit.ErrWriterNotEligible) {
		t.Fatalf("consumed after the demotion: %v", err)
	}
	_ = e.g.Close(ctxFor(t, 5*time.Second))
}

func TestGate_ShutdownWaitsForProducers(t *testing.T) {
	e := startControlled(t)
	audit.SetDurable(e.sink)
	t.Cleanup(func() { audit.SetDurable(nil) })
	done := audit.TrackProducer()
	if err := e.g.Close(ctxFor(t, 20*time.Millisecond)); !errors.Is(err, auditgate.ErrShutdownPending) {
		t.Fatal(err)
	}
	if st := e.sink.Status(); st.Closed || !st.Owned {
		t.Fatalf("writer closed under an active producer: %+v", st)
	}
	done()
	if err := e.g.Close(ctxFor(t, 5*time.Second)); err != nil || lifecycle(t, e.dir) != "active" {
		t.Fatal(err, lifecycle(t, e.dir))
	}
}

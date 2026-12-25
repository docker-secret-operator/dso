//go:build unix

package auditgate

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// Reason is a stable, non-sensitive diagnostic code for the current mode.
type Reason string

const (
	ReasonNone               Reason = ""
	ReasonNotInitialized     Reason = "not_initialized"
	ReasonOwnershipConflict  Reason = "ownership_conflict"
	ReasonLedgerInvalid      Reason = "ledger_invalid"
	ReasonLedgerMissing      Reason = "ledger_missing"
	ReasonLedgerReplaced     Reason = "ledger_replaced"
	ReasonLedgerTruncated    Reason = "ledger_truncated"
	ReasonUnsafePath         Reason = "unsafe_path"
	ReasonMarkerInvalid      Reason = "marker_invalid"
	ReasonUnrecoverable      Reason = "unrecoverable_incident"
	ReasonOpenFailed         Reason = "writer_open_failed"
	ReasonRecorderFailed     Reason = "recorder_start_failed"
	ReasonUnresolvedIncident Reason = "unresolved_incident"
	ReasonWriterNotEligible  Reason = "writer_not_eligible"
	ReasonActivationPending  Reason = "schema_activation_pending"
)

func reasonFor(err error) Reason {
	for _, m := range []struct {
		err error
		r   Reason
	}{
		{audit.ErrAuditNotInitialized, ReasonNotInitialized}, {audit.ErrAuditLocked, ReasonOwnershipConflict},
		{audit.ErrAuditMissingLedger, ReasonLedgerMissing}, {audit.ErrAuditLedgerReplaced, ReasonLedgerReplaced},
		{audit.ErrAuditLedgerTruncated, ReasonLedgerTruncated}, {audit.ErrAuditUnrecoverable, ReasonUnrecoverable},
		{audit.ErrAuditMarker, ReasonMarkerInvalid}, {audit.ErrChain, ReasonLedgerInvalid},
		{audit.ErrAuditUnsafePath, ReasonUnsafePath},
		{audit.ErrActivationPending, ReasonActivationPending},
	} {
		if errors.Is(err, m.err) {
			return m.r
		}
	}
	return ReasonOpenFailed
}

var (
	ErrAlreadyStarted  = errors.New("auditgate: already started or closed")
	ErrDenied          = errors.New("auditgate: capability denied in the current mode")
	ErrShutdownPending = errors.New("auditgate: shutdown incomplete: resources are still in use")
)

// Config configures a Controller. Open and NewRecorder are dependency-injection seams.
type Config struct {
	LedgerPath  string
	Recorder    audit.RecorderOptions
	Open        func(path string) (*audit.DurableSink, error)
	NewRecorder func(*audit.DurableSink, audit.RecorderOptions) (*audit.Recorder, error)
}

// Status is the safe status surface (no paths, identities or error texts).
type Status struct {
	Mode            string
	Reason          Reason
	WriterAvailable bool
	AuditState      string
}

// Controller owns one writer and its one recorder.
//
// Lock order: Controller.mu is only held to read or change the controller's own fields; it is never held while
// calling into the writer or recorder in a way that can block.
type Controller struct {
	cfg  Config
	mode atomic.Int32
	// timedOut: some Close call gave up. From then on this lifecycle can never be recorded clean.
	timedOut atomic.Bool

	mu          sync.Mutex
	reason      Reason
	sink        *audit.DurableSink
	startErr    error // why the writer or recorder could not be established
	rec         *audit.Recorder
	started     bool
	closeAsked  bool
	startDone   chan struct{} // closed when Start has finished (or will never run)
	sinkClosing chan struct{} // non-nil once the single sink Close goroutine runs
	sinkErr     error         // valid after sinkClosing is closed
}

// New validates cfg. Nothing is opened.
func New(cfg Config) (*Controller, error) {
	if cfg.LedgerPath == "" {
		return nil, errors.New("auditgate: a ledger path is required")
	}
	if cfg.Open == nil {
		cfg.Open = audit.OpenDurable
	}
	if cfg.NewRecorder == nil {
		cfg.NewRecorder = audit.NewRecorder
	}
	c := &Controller{cfg: cfg, startDone: make(chan struct{})}
	c.mode.Store(int32(ModeStarting))
	return c, nil
}

// Start opens the writer (which verifies state and durably publishes the active lifecycle before it exists),
// starts exactly one recorder and publishes the mode. A refused writer is NOT an error: the controller enters
// the restricted mode. It never initializes, adopts, acknowledges, rebinds or activates anything.
func (c *Controller) Start() error {
	c.mu.Lock()
	if c.started || c.closeAsked {
		c.mu.Unlock()
		return ErrAlreadyStarted
	}
	c.started = true
	c.mu.Unlock()
	defer close(c.startDone)

	sink, err := c.cfg.Open(c.cfg.LedgerPath)
	if err != nil {
		c.setStartErr(err)
		c.publish(ModeRestricted, reasonFor(err))
		return nil
	}
	rec, err := c.cfg.NewRecorder(sink, c.cfg.Recorder)
	if err != nil {
		// partial startup: this lifecycle did not become operational, so it is not recorded clean
		sink.ForbidClean()
		_ = sink.Close()
		c.setStartErr(err)
		c.publish(ModeRestricted, ReasonRecorderFailed)
		return nil
	}
	rec.Start()
	c.mu.Lock()
	c.sink, c.rec = sink, rec
	asked := c.closeAsked
	c.mu.Unlock()
	if asked {
		return nil // Close is waiting for startDone and will tear down; never publish ready
	}
	st := sink.Status()
	switch {
	case st.State != audit.StateHealthy:
		c.publish(ModeRecoveryRequired, ReasonUnresolvedIncident)
	case !st.CriticalEligible || rec.Status().Lifecycle != "running":
		c.publish(ModeRestricted, ReasonWriterNotEligible)
	default:
		c.publish(ModeReadyFoundation, ReasonNone)
	}
	return nil
}

func (c *Controller) setStartErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startErr = err
}

// StartError returns why Start could not establish the writer or recorder (nil otherwise). It may contain paths
// and is for the local log only, never for a status surface.
func (c *Controller) StartError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.startErr
}

// Sink returns the one durable writer (nil when unavailable), for legacy producers that append directly. The
// caller must not close it: only Close does.
func (c *Controller) Sink() *audit.DurableSink {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sink
}

// publish moves from Starting to m. A shutdown that already began wins.
func (c *Controller) publish(m Mode, r Reason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode.CompareAndSwap(int32(ModeStarting), int32(m)) {
		c.reason = r
	}
}

// Mode returns the current mode, first demoting a ready controller whose writer stopped being eligible.
// Demotion is permanent: no mode is ever promoted back to ready.
func (c *Controller) Mode() Mode {
	m := Mode(c.mode.Load())
	if m != ModeReadyFoundation {
		return m
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.sink.Status()
	if st.CriticalEligible {
		return Mode(c.mode.Load())
	}
	to, why := ModeRestricted, ReasonWriterNotEligible
	if st.State != audit.StateHealthy {
		to, why = ModeRecoveryRequired, ReasonUnresolvedIncident
	}
	if c.mode.CompareAndSwap(int32(ModeReadyFoundation), int32(to)) {
		c.reason = why
		c.sink.Seal() // demotion is permanent: outstanding authorizations die with it
	}
	return Mode(c.mode.Load())
}

// Allows reports whether the capability is permitted now (deny by default).
func (c *Controller) Allows(cp Capability) bool { return Permits(c.Mode(), cp) }

// Status returns the safe status.
func (c *Controller) Status() Status {
	m := c.Mode()
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Status{Mode: m.String(), Reason: c.reason}
	if c.sink != nil {
		st := c.sink.Status()
		s.WriterAvailable = !st.Closed && st.State != audit.StateBroken
		s.AuditState = st.State.String()
	}
	return s
}

// Authorize requires the capability and then the writer's own durable authorization. The returned permit still
// has to be consumed; the writer re-checks eligibility at that instant (including a sealed shutdown).
func (c *Controller) Authorize(ctx context.Context, cp Capability, op audit.Operation) (*audit.Authorization, error) {
	if !criticalCapability(cp, op) || !c.Allows(cp) {
		return nil, ErrDenied
	}
	c.mu.Lock()
	rec := c.rec
	c.mu.Unlock()
	return rec.Authorize(ctx, op)
}

// criticalCapability binds each capability to the one operation type it may authorize.
func criticalCapability(cp Capability, op audit.Operation) bool {
	switch cp {
	case CapSessionPublication:
		return op.Type() == audit.OperationLogin
	case CapSecretFetch, CapCachedSecretRelease, CapSecretInjection:
		return op.Type() == audit.OperationSecretRelease
	case CapNewRotation:
		return op.Type() == audit.OperationManualRotation
	}
	return false
}

// Close shuts down in order: stop admission and authorization, wait for tracked audit producers, drain the recorder, let the writer finish its
// incident persistence and final verification, publish a clean lifecycle only if permitted, release ownership.
// It is bounded by ctx. On a timeout it returns ErrShutdownPending, the lifecycle can never be recorded
// clean, nothing still in use is closed, and a later Close continues. No worker is ever replaced.
func (c *Controller) Close(ctx context.Context) error {
	c.mu.Lock()
	first := !c.closeAsked
	c.closeAsked = true
	if first && !c.started {
		close(c.startDone)
	}
	if Mode(c.mode.Load()) != ModeStopped {
		c.mode.Store(int32(ModeShuttingDown)) // under mu: publish can no longer win
	}
	c.mu.Unlock()
	select {
	case <-c.startDone:
	case <-ctx.Done():
		c.timedOut.Store(true)
		return ErrShutdownPending
	}
	c.mu.Lock()
	sink, rec := c.sink, c.rec
	c.mu.Unlock()
	if sink == nil {
		c.mode.Store(int32(ModeStopped))
		return nil
	}
	sink.Seal()
	if c.timedOut.Load() {
		sink.ForbidClean()
	}
	if err := sink.Quiesce(ctx); err != nil {
		c.timedOut.Store(true)
		return ErrShutdownPending // producers may still append: keep the writer and recorder
	}
	if err := rec.Close(ctx); err != nil {
		c.timedOut.Store(true)
		sink.ForbidClean()
		return ErrShutdownPending // the sink must stay open: an append is in flight
	}
	c.mu.Lock()
	if c.sinkClosing == nil {
		c.sinkClosing = make(chan struct{})
		if by, ok := ctx.Deadline(); ok {
			sink.SetCleanDeadline(by)
		}
		if ctx.Err() != nil {
			sink.ForbidClean()
		}
		go func(done chan struct{}) { // exactly one, even across repeated Close calls
			err := sink.Close()
			c.mu.Lock()
			c.sinkErr = err
			c.mu.Unlock()
			close(done)
		}(c.sinkClosing)
	}
	done := c.sinkClosing
	c.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		c.timedOut.Store(true)
		sink.ForbidClean()
		return ErrShutdownPending
	}
	c.mode.Store(int32(ModeStopped))
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sinkErr
}

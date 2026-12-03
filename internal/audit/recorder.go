package audit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Recorder is the bounded audit recorder (H2-A). It is NOT wired into any production call site yet:
// audit.Log keeps its synchronous compatibility path, and H2-D will activate enforcement only after
// H2-C recovery exists. It provides: one persistence worker (at most one in-flight append), fixed-capacity
// queues, bounded payloads, deadlines for Critical requests, nonblocking admission for every other class,
// exact cancellation-before-start semantics, Unknown on in-flight timeout (never retried), bounded
// late-completion diagnostics and a bounded shutdown.
//
// Queue capacities are PENDING-request capacities and exclude the single in-flight request:
//
//	critical  : Critical events only          (default 64)  - callers wait up to the deadline
//	protective: Protective + Outcome events   (default 256) - nonblocking admission
//	background: Important + Informational     (default 128) - nonblocking admission
//
// Scheduling is round-robin across the three queues, skipping empty ones, so a non-empty class waits at
// most two foreign requests between its own services: bounded starvation under responsive storage, and no
// priority bypass.
type Recorder struct {
	sink *DurableSink
	opts RecorderOptions

	mu                sync.Mutex // guards queues, request states, turn
	crit, prot, bg    []*request
	turn              int
	wake              chan struct{} // capacity 1
	done              chan struct{} // closed when the worker has exited
	life              atomic.Int32  // recLifeRunning/Closing/Closed
	inflight          atomic.Int32
	dCrit, dProt, dBg atomic.Int32 // queue depths (lock-free status)
	// telemetry queue and window (guarded by mu)
	tel                []*request
	telStart           time.Time
	telDroppedInWindow bool
	throttledInWindow  int
	// login attempts (guarded by mu): one FIFO for the record of every admitted attempt, whatever the credential
	login                 []*request
	loginReserved         int
	busySince             time.Time // start of the append in progress; zero when the worker is not persisting
	cCritRejected         atomic.Uint64
	cProtOverflow         atomic.Uint64
	cBgOverflow           atomic.Uint64
	cCancelled            atomic.Uint64
	cUnknownTimeout       atomic.Uint64
	cLateSuccess          atomic.Uint64
	cLateFailure          atomic.Uint64
	cRejectedOther        atomic.Uint64
	diagMu                sync.Mutex
	diag                  [diagSize]DiagEntry
	diagN                 uint64
	hookGate, hookStarted func()                                 // test seams (instance-local)
	clock                 func() time.Time                       // monotonic-capable clock (instance-local seam)
	persisting            atomic.Int32                           // append calls the worker has in progress (must never exceed 1)
	overlap               atomic.Uint64                          // times persisting exceeded 1 (an invariant violation; always 0)
	cDurableLate          atomic.Uint64                          // durable persistence that completed after the request deadline
	cExpiredQueued        atomic.Uint64                          // queued requests whose deadline expired before they could start
	relOnce               sync.Once                              // releases sink ownership exactly once
	workers               atomic.Int32                           // worker goroutines ever started (must be 0 or 1)
	waitFn                func(deadline time.Time) time.Duration // test seam: how long a caller waits (default: until the deadline)
}

// Lifecycle (explicit contract B): Created -> Running -> Closing -> Closed. NewRecorder returns a Created
// recorder that admits NOTHING; Start moves Created -> Running exactly once (idempotent; a no-op after
// Close, so Start can never resurrect a worker). Close from Created goes straight to Closed. All transitions
// happen under Recorder.mu. Exactly one recorder may own a sink at a time (see NewRecorder).
const (
	recLifeCreated int32 = iota
	recLifeRunning
	recLifeClosing
	recLifeClosed
)

const (
	// Defaults and upper bounds (provisional development values, not performance-qualified).
	DefaultCriticalCap      = 64
	DefaultProtectiveCap    = 256
	DefaultBackgroundCap    = 128
	DefaultCriticalDeadline = 5 * time.Second
	MaxQueueCap             = 4096
	MaxCriticalDeadline     = time.Minute
	// MaxEventFieldBytes and MaxEventBytes bound every queued payload, so queue memory is bounded by
	// (sum of capacities) * MaxEventBytes plus fixed overhead. Oversize events are REJECTED, never truncated.
	MaxEventFieldBytes = 512
	MaxEventBytes      = 2048
	diagSize           = 32
)

// RecorderOptions configures a Recorder; zero values mean the defaults above.
type RecorderOptions struct {
	CriticalCap, ProtectiveCap, BackgroundCap int
	CriticalDeadline                          time.Duration
}

var (
	// ErrRecorderShutdownPending is the bounded caller-facing result of Close when the in-flight append has
	// not returned before the caller's deadline. Resource closure is still pending: the sink must NOT be
	// closed until a later Close returns nil. A blocked filesystem syscall is never cancelled.
	ErrRecorderShutdownPending = errors.New("audit: recorder shutdown pending: an append is still in flight")
	errBadRecorderOptions      = errors.New("audit: invalid recorder options")
	// ErrRecorderOwned reports that another live recorder already owns the sink. Ownership is released only
	// when that recorder has fully closed (its worker has exited).
	ErrRecorderOwned = errors.New("audit: the sink already has an active recorder")
	// ErrSinkClosing: a recorder can never be attached to a sink that is closing or closed.
	ErrSinkClosing = errors.New("audit: the sink is closing or closed")
)

// Admission is the result of a nonblocking Enqueue.
type Admission int

const (
	AdmissionAdmitted Admission = iota + 1
	AdmissionOverflow
	AdmissionRejectedClosing
	AdmissionRejectedUnclassified
	AdmissionRejectedOversize
	AdmissionRejectedWrongClass
	AdmissionRejectedNotRunning
)

type reqState int

const (
	stQueued reqState = iota
	stInFlight
	stCancelled
	stDone
	stAbandoned
)

type request struct {
	ev        Event
	class     EventClass
	st        reqState // guarded by Recorder.mu
	res       chan Result
	sync      bool
	trusted   bool // built by a trusted internal path: may use producer-reserved kinds
	telemetry bool // abuse telemetry: its own queue and loss policy (telemetry.go)
	// deadline is the effective deadline (monotonic when from the clock), fixed BEFORE admission; zero for
	// asynchronous requests.
	deadline time.Time
}

// DiagEntry is one bounded, secret-free diagnostic record kept independently of the audit ledger.
type DiagEntry struct {
	At    time.Time
	Code  ReasonCode
	Class EventClass
	Note  string // one of a small fixed set of strings
}

// RecorderStatus is the lock-free status of a Recorder.
type RecorderStatus struct {
	Lifecycle                                        string
	CriticalDepth, CriticalCap                       int
	ProtectiveDepth, ProtectiveCap                   int
	BackgroundDepth, BackgroundCap                   int
	InFlight                                         int
	CriticalRejected, ProtectiveOverflow, BgOverflow uint64
	CancelledBeforeStart, UnknownTimeouts            uint64
	LateSuccess, LateFailure, RejectedOther          uint64
	DurableLate, ExpiredQueued, OverlapViolations    uint64
}

// NewRecorder validates opts and returns a Created recorder (no worker yet, nothing admitted); call Start to
// begin. At most one recorder may own a sink: a second NewRecorder on the same sink fails with
// ErrRecorderOwned until the first has fully closed. Ownership is taken only after every option is valid,
// so a failed construction never leaks it. The caller must Close the recorder (until Close returns nil)
// before closing the sink.
func NewRecorder(sink *DurableSink, opts RecorderOptions) (*Recorder, error) {
	if sink == nil {
		return nil, errBadRecorderOptions
	}
	def := func(v *int, d int) bool {
		if *v == 0 {
			*v = d
		}
		return *v > 0 && *v <= MaxQueueCap
	}
	if !def(&opts.CriticalCap, DefaultCriticalCap) || !def(&opts.ProtectiveCap, DefaultProtectiveCap) || !def(&opts.BackgroundCap, DefaultBackgroundCap) {
		return nil, errBadRecorderOptions
	}
	if opts.CriticalDeadline == 0 {
		opts.CriticalDeadline = DefaultCriticalDeadline
	}
	if opts.CriticalDeadline < 0 || opts.CriticalDeadline > MaxCriticalDeadline {
		return nil, errBadRecorderOptions
	}
	if !sink.recOwned.CompareAndSwap(false, true) {
		return nil, ErrRecorderOwned
	}
	// Ordered after the ownership claim: either Close sees the claim (no clean lifecycle) or this sees Close.
	if sink.closing.Load() {
		sink.recOwned.Store(false)
		return nil, ErrSinkClosing
	}
	r := &Recorder{sink: sink, opts: opts, wake: make(chan struct{}, 1), done: make(chan struct{}), clock: time.Now,
		crit: make([]*request, 0, opts.CriticalCap), prot: make([]*request, 0, opts.ProtectiveCap), bg: make([]*request, 0, opts.BackgroundCap)}
	return r, nil
}

// Start launches the single worker and begins admission. It is idempotent, safe to race with Close, and
// does nothing once the recorder is Closing or Closed.
func (r *Recorder) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.life.Load() == recLifeCreated {
		r.life.Store(recLifeRunning)
		go r.run()
		r.sink.rec.Store(r)
	}
}

func (r *Recorder) release() {
	r.relOnce.Do(func() {
		r.sink.rec.CompareAndSwap(r, nil)
		r.sink.recOwned.Store(false)
	})
}

func (r *Recorder) record(code ReasonCode, c EventClass, note string) {
	r.diagMu.Lock()
	r.diag[r.diagN%diagSize] = DiagEntry{At: time.Now(), Code: code, Class: c, Note: note}
	r.diagN++
	r.diagMu.Unlock()
}

// Diagnostics returns the most recent bounded diagnostics (oldest first). It never touches the ledger.
func (r *Recorder) Diagnostics() []DiagEntry {
	r.diagMu.Lock()
	defer r.diagMu.Unlock()
	n := r.diagN
	if n > diagSize {
		n = diagSize
	}
	out := make([]DiagEntry, 0, n)
	for i := r.diagN - n; i < r.diagN; i++ {
		out = append(out, r.diag[i%diagSize])
	}
	return out
}

// Status returns the lock-free recorder status.
func (r *Recorder) Status() RecorderStatus {
	life := "created"
	switch r.life.Load() {
	case recLifeRunning:
		life = "running"
	case recLifeClosing:
		life = "closing"
	case recLifeClosed:
		life = "closed"
	}
	return RecorderStatus{Lifecycle: life,
		CriticalDepth: int(r.dCrit.Load()), CriticalCap: r.opts.CriticalCap,
		ProtectiveDepth: int(r.dProt.Load()), ProtectiveCap: r.opts.ProtectiveCap,
		BackgroundDepth: int(r.dBg.Load()), BackgroundCap: r.opts.BackgroundCap,
		InFlight: int(r.inflight.Load()), CriticalRejected: r.cCritRejected.Load(),
		ProtectiveOverflow: r.cProtOverflow.Load(), BgOverflow: r.cBgOverflow.Load(),
		CancelledBeforeStart: r.cCancelled.Load(), UnknownTimeouts: r.cUnknownTimeout.Load(),
		LateSuccess: r.cLateSuccess.Load(), LateFailure: r.cLateFailure.Load(), RejectedOther: r.cRejectedOther.Load(),
		DurableLate: r.cDurableLate.Load(), ExpiredQueued: r.cExpiredQueued.Load(), OverlapViolations: r.overlap.Load()}
}

func oversize(ev Event) bool {
	total := 0
	for _, f := range []string{ev.Kind, ev.User, ev.Provider, ev.Secret, ev.Container, ev.Status, ev.OperationID, ev.IncidentID, string(ev.Reason)} {
		if len(f) > MaxEventFieldBytes {
			return true
		}
		total += len(f)
	}
	return total > MaxEventBytes
}

// cloneEvent copies every string into a fresh, exactly sized allocation. A validated short substring of a
// huge string would otherwise keep the whole backing array alive while it sits in a queue.
func cloneEvent(ev Event) Event {
	return Event{Kind: strings.Clone(ev.Kind), User: strings.Clone(ev.User), Provider: strings.Clone(ev.Provider),
		Secret: strings.Clone(ev.Secret), Container: strings.Clone(ev.Container), Status: strings.Clone(ev.Status),
		OperationID: strings.Clone(ev.OperationID), IncidentID: strings.Clone(ev.IncidentID),
		Reason: ReasonCode(strings.Clone(string(ev.Reason)))}
}

func (r *Recorder) setDepths() {
	r.dCrit.Store(int32(len(r.crit))) // #nosec G115 -- queue appends are capped at their capacity, at most MaxQueueCap (4096)
	r.dProt.Store(int32(len(r.prot))) // #nosec G115 -- queue appends are capped at their capacity, at most MaxQueueCap (4096)
	r.dBg.Store(int32(len(r.bg)))     // #nosec G115 -- queue appends are capped at their capacity, at most MaxQueueCap (4096)
}

func (r *Recorder) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// nextLocked removes the next request by round-robin over the non-empty queues. The vacated backing-array
// slot is cleared so a finished request is never kept reachable by the queue.
func (r *Recorder) nextLocked() *request {
	qs := []*[]*request{&r.crit, &r.prot, &r.bg, &r.tel, &r.login}
	for i := 0; i < len(qs); i++ {
		idx := (r.turn + i) % len(qs)
		q := qs[idx]
		if len(*q) == 0 {
			continue
		}
		req := (*q)[0]
		copy(*q, (*q)[1:])
		(*q)[len(*q)-1] = nil
		*q = (*q)[:len(*q)-1]
		r.turn = (idx + 1) % len(qs)
		return req
	}
	return nil
}

// popLocked picks the next request to START and marks it in flight. A synchronous request whose effective
// deadline has already passed is cancelled instead of started: an expired request never begins persistence.
func (r *Recorder) popLocked() *request {
	for {
		req := r.nextLocked()
		if req == nil {
			return nil
		}
		if req.sync && !r.clock().Before(req.deadline) {
			req.st = stCancelled
			if req.telemetry {
				r.dropTelemetryLocked()
			}
			r.cCancelled.Add(1)
			r.cExpiredQueued.Add(1)
			r.record(ReasonDeadlineExpired, req.class, "expired_queued")
			r.setDepths()
			// published last: whoever receives the result also sees it accounted
			req.res <- notStarted(ReasonDeadlineExpired)
			continue
		}
		req.st = stInFlight
		r.inflight.Add(1)
		r.setDepths()
		return req
	}
}

func (r *Recorder) run() {
	r.workers.Add(1)
	defer close(r.done)
	for {
		if r.hookGate != nil {
			r.hookGate()
		}
		r.mu.Lock()
		req := r.popLocked()
		if req == nil {
			if r.life.Load() != recLifeRunning {
				r.mu.Unlock()
				return // closing and drained
			}
			r.mu.Unlock()
			<-r.wake
			continue
		}
		r.busySince = r.clock()
		r.mu.Unlock()
		if r.hookStarted != nil {
			r.hookStarted()
		}
		// The only persistence call of the recorder: strictly one at a time (persisting/overlap assert it).
		if r.persisting.Add(1) > 1 {
			r.overlap.Add(1)
		}
		res, _ := r.sink.appendNoAccount(req.class, req.ev, req.trusted)
		r.persisting.Add(-1)
		r.mu.Lock()
		r.busySince = time.Time{}
		r.inflight.Add(-1)
		switch req.st {
		case stInFlight:
			req.st = stDone
			// The sink effects are accounted exactly once, here (not by the caller, not by the sink).
			if req.telemetry {
				r.sink.accountTelemetry(res)
			} else {
				r.sink.accountResult(req.class, res)
			}
			if req.sync {
				if res.Outcome == OutcomeDurable && !r.clock().Before(req.deadline) {
					// Durable, but after the authorization deadline: it must never authorize the operation.
					res.Late = true
					r.cDurableLate.Add(1)
					r.record(ReasonDeadline, req.class, "durable_after_deadline")
				}
				req.res <- res // capacity 1, sent exactly once: never blocks, even if the caller left
			}
			if res.Outcome != OutcomeDurable {
				r.record(res.Reason, req.class, "async_failure")
			}
		case stAbandoned:
			// The caller was already told Unknown and the incident was noted then: do not account again.
			req.st = stDone
			if req.telemetry {
				if res.Outcome == OutcomeDurable {
					r.sink.tel.recorded.Add(1)
				} else {
					r.sink.tel.dropped.Add(1)
					r.sink.accountResult(ClassImportant, res) // a real write failure is never hidden
				}
			}
			if res.Outcome == OutcomeDurable {
				r.cLateSuccess.Add(1) // durable after the caller was told Unknown; the incident stays
				r.record(ReasonDeadline, req.class, "late_success")
			} else {
				r.cLateFailure.Add(1)
				r.record(res.Reason, req.class, "late_failure")
			}
		}
		r.mu.Unlock()
	}
}

func notStarted(code ReasonCode) Result { return Result{Outcome: OutcomeNotStarted, Reason: code} }

// effectiveDeadline is fixed once, BEFORE admission: the earlier of now+CriticalDeadline and the context
// deadline. Scheduler delays and mutex contention can still delay the response; no hard real-time bound is
// promised.
func (r *Recorder) effectiveDeadline(ctx context.Context) time.Time {
	d := r.clock().Add(r.opts.CriticalDeadline)
	if cd, ok := ctx.Deadline(); ok && cd.Before(d) {
		d = cd
	}
	return d
}

// RecordCritical records one Critical event and waits for its typed outcome until the effective deadline.
// The class is looked up, never supplied: a non-Critical or unregistered event is refused with NotStarted
// (an authorization that never occurred: counted, no incident). The caller is never blocked beyond the
// deadline. A result that completes after the deadline carries Late and does not authorize (Authorizes).
func (r *Recorder) RecordCritical(ctx context.Context, ev Event) Result {
	return r.submit(ctx, ev, ClassCritical, false)
}

// submit is the one synchronous, deadline-bounded path. want is the class the caller's trusted boundary expects
// (never taken from the event's author); trusted allows producer-reserved kinds.
func (r *Recorder) submit(ctx context.Context, ev Event, want EventClass, trusted bool) Result {
	class, ok := Classify(ev.Kind, ev.Status)
	switch {
	case !ok:
		r.sink.noteUnclassified()
		r.cRejectedOther.Add(1)
		return notStarted(ReasonUnclassified)
	case class != want:
		r.cRejectedOther.Add(1)
		return notStarted(ReasonWrongClass)
	case oversize(ev):
		r.cRejectedOther.Add(1)
		r.sink.noteRejected()
		return notStarted(ReasonPayloadTooLarge)
	}
	deadline := r.effectiveDeadline(ctx)
	if ctx.Err() != nil || !r.clock().Before(deadline) {
		r.cCancelled.Add(1)
		return notStarted(ReasonCancelled)
	}
	ev = cloneEvent(ev)
	r.mu.Lock()
	if life := r.life.Load(); life != recLifeRunning {
		r.mu.Unlock()
		r.cRejectedOther.Add(1)
		r.sink.noteRejected()
		if life == recLifeCreated {
			return notStarted(ReasonNotRunning)
		}
		return notStarted(ReasonClosing)
	}
	if len(r.crit) >= r.opts.CriticalCap {
		r.mu.Unlock()
		r.cCritRejected.Add(1)
		r.sink.noteRejected()
		r.record(ReasonQueueFull, class, "critical_full")
		return notStarted(ReasonQueueFull)
	}
	req := &request{ev: ev, class: class, st: stQueued, res: make(chan Result, 1), sync: true, deadline: deadline, trusted: trusted}
	r.crit = append(r.crit, req)
	r.setDepths()
	r.mu.Unlock()
	r.signal()

	wait := deadline.Sub(r.clock())
	if r.waitFn != nil {
		wait = r.waitFn(deadline)
	}
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case res := <-req.res:
		return res
	case <-timer.C:
	case <-ctx.Done():
	}
	// Linearization: whoever takes r.mu first decides. A request still queued is removed and never starts; one
	// already in flight is Unknown; one already completed returns its real result.
	r.mu.Lock()
	switch req.st {
	case stQueued:
		for i, q := range r.crit {
			if q == req {
				copy(r.crit[i:], r.crit[i+1:])
				r.crit[len(r.crit)-1] = nil
				r.crit = r.crit[:len(r.crit)-1]
				break
			}
		}
		req.st = stCancelled
		r.setDepths()
		r.mu.Unlock()
		r.cCancelled.Add(1)
		return notStarted(ReasonCancelled)
	case stInFlight:
		req.st = stAbandoned
		r.mu.Unlock()
		r.cUnknownTimeout.Add(1)
		r.sink.noteUnknown(class, ReasonDeadline)
		r.record(ReasonDeadline, class, "inflight_timeout")
		return Result{Outcome: OutcomeUnknown, Reason: ReasonDeadline}
	case stCancelled: // cancelled by shutdown or by an expired deadline at pop time
		r.mu.Unlock()
		select {
		case res := <-req.res:
			return res
		default:
			return notStarted(ReasonClosing)
		}
	default: // stDone: the result is already buffered
		r.mu.Unlock()
		return <-req.res
	}
}

// Enqueue admits a non-Critical event without ever blocking. It is the POST-ACTION interface: the action
// the event describes has already happened, so every rejection of a mandatory event (queue overflow, oversize
// payload, unregistered kind, recorder not running or closing, or a Critical event wrongly submitted here)
// is a mandatory audit loss: counted exactly once and the sink becomes Degraded. Informational events are
// counter-only. Protective and Outcome events go to the protective queue; Important and Informational events
// to the background queue; no fallback queue exists.
func (r *Recorder) Enqueue(ev Event) Admission { return r.enqueue(ev, false) }

func (r *Recorder) enqueue(ev Event, trusted bool) Admission {
	class, ok := Classify(ev.Kind, ev.Status)
	switch {
	case !ok:
		r.sink.noteLostUnclassified(ReasonUnclassified)
		r.cRejectedOther.Add(1)
		return AdmissionRejectedUnclassified
	case class == ClassCritical:
		r.sink.noteDropped(ClassCritical, ReasonWrongClass)
		r.cRejectedOther.Add(1)
		return AdmissionRejectedWrongClass
	case oversize(ev):
		r.sink.noteDropped(class, ReasonPayloadTooLarge)
		r.cRejectedOther.Add(1)
		return AdmissionRejectedOversize
	}
	ev = cloneEvent(ev)
	r.mu.Lock()
	if life := r.life.Load(); life != recLifeRunning {
		r.mu.Unlock()
		r.cRejectedOther.Add(1)
		if life == recLifeCreated {
			r.sink.noteDropped(class, ReasonNotRunning)
			return AdmissionRejectedNotRunning
		}
		r.sink.noteDropped(class, ReasonClosing)
		return AdmissionRejectedClosing
	}
	q, capN, ctr := &r.prot, r.opts.ProtectiveCap, &r.cProtOverflow
	if class == ClassImportant || class == ClassInformational {
		q, capN, ctr = &r.bg, r.opts.BackgroundCap, &r.cBgOverflow
	}
	if len(*q) >= capN {
		r.mu.Unlock()
		ctr.Add(1)
		r.sink.noteDropped(class, ReasonQueueOverflow)
		r.record(ReasonQueueOverflow, class, "overflow")
		return AdmissionOverflow
	}
	*q = append(*q, &request{ev: ev, class: class, st: stQueued, trusted: trusted})
	r.setDepths()
	r.mu.Unlock()
	r.signal()
	return AdmissionAdmitted
}

// cancelQueued cancels every request that has not started. Synchronous waiters receive NotStarted;
// dropped asynchronous mandatory events put the sink in Degraded (they were accepted but never recorded).
// The queue slots are cleared so cancelled requests are not retained.
func (r *Recorder) cancelQueued() {
	r.mu.Lock()
	all := append(append(append(append(append([]*request{}, r.crit...), r.prot...), r.bg...), r.tel...), r.login...)
	for _, q := range []*[]*request{&r.crit, &r.prot, &r.bg, &r.tel, &r.login} {
		clear(*q)
		*q = (*q)[:0]
	}
	r.setDepths()
	for _, q := range all {
		q.st = stCancelled
		if q.sync {
			q.res <- notStarted(ReasonClosing)
		}
	}
	r.mu.Unlock()
	for _, q := range all {
		switch {
		case q.telemetry:
			r.sink.tel.dropped.Add(1)
		case !q.sync:
			r.sink.noteDropped(q.class, ReasonClosing)
		}
	}
}

// Close stops accepting requests and lets the worker drain what is queued. If the worker has not finished
// when ctx expires (for example an append is blocked in fsync) the queued requests are cancelled and
// ErrRecorderShutdownPending is returned: a bounded caller-facing result. The in-flight append is never
// interrupted and no replacement worker is started; the sink must not be closed until a later Close
// returns nil. A blocked filesystem syscall cannot be cancelled from Go.
func (r *Recorder) Close(ctx context.Context) error {
	r.mu.Lock()
	switch r.life.Load() {
	case recLifeCreated:
		// The worker never ran and now never will; nothing was admitted, so closing is immediate.
		r.life.Store(recLifeClosed)
		close(r.done)
		r.mu.Unlock()
		r.release()
		return nil
	case recLifeRunning:
		r.life.Store(recLifeClosing)
		r.signal()
	}
	r.mu.Unlock()
	select {
	case <-r.done:
		r.life.Store(recLifeClosed)
		r.release()
		return nil
	case <-ctx.Done():
		r.cancelQueued()
		return ErrRecorderShutdownPending
	}
}

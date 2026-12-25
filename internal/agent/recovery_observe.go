package agent

import (
	"context"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"go.uber.org/zap"
)

// A-06b (S4a): bounded tri-state observation for automatic recovery.
//
// Recovery decides from what Docker shows. A Docker READ can end three ways, and they
// must never be confused:
//
//   - observed: the daemon answered; the value is authoritative. "No such container"
//     is an observation too (the container is absent).
//   - unobservable: the read failed or ran into its OWN per-call deadline while the
//     parent context was still live. Nothing may be concluded from it; in particular
//     no mutation may be issued on its strength.
//   - cancelled: the parent context is done. Whatever the call returned, the pass is
//     being abandoned.
//
// Only READS get a per-call deadline (observeTimeout). Mutating calls (start, stop,
// remove) run on the parent context unchanged; an error from one of them, timeout-like
// or not, is an ordinary error with an AMBIGUOUS outcome (it may or may not have been
// applied) and is resolved by re-observing, never by guessing.
//
// No Docker readiness probe is added: as before, recovery only talks to Docker when
// there is something to recover, and a daemon that cannot be reached simply makes the
// first observation unobservable.

// defaultObserveTimeout bounds one recovery read when recoveryTimings sets none.
const defaultObserveTimeout = 10 * time.Second

// observeOutcome is the tri-state result of a bounded read.
type observeOutcome int

const (
	obsObserved observeOutcome = iota
	obsUnobservable
	obsCancelled
)

func (o observeOutcome) String() string {
	switch o {
	case obsObserved:
		return "observed"
	case obsUnobservable:
		return "unobservable"
	case obsCancelled:
		return "cancelled"
	}
	return "unknown"
}

// containerObservation is the result of observeContainer.
type containerObservation struct {
	outcome observeOutcome
	present bool // valid only when outcome == obsObserved
	insp    container.InspectResponse
	err     error // the read's error (nil when the container was observed present)
}

// value returns the inspected container, whether it exists, and whether the
// observation is complete (observed). present and insp are meaningless when complete
// is false.
func (o containerObservation) value() (insp container.InspectResponse, present, complete bool) {
	return o.insp, o.present, o.outcome == obsObserved
}

// running reports an observed, present, running (not restarting) container.
func (o containerObservation) running() bool {
	return o.outcome == obsObserved && o.present && o.insp.State != nil && o.insp.State.Running
}

// stopped reports an observed, present container whose state positively says it is
// neither running nor restarting.
func (o containerObservation) stopped() bool {
	return o.outcome == obsObserved && o.present && o.insp.State != nil && !o.insp.State.Running && !o.insp.State.Restarting
}

// classifyRead maps the result of a bounded read. The parent context is checked FIRST:
// a parent that is done means cancelled whatever the call returned, so a cancellation
// is never mistaken for an ordinary failure or for an observation.
func classifyRead(parent context.Context, err error) observeOutcome {
	if parent.Err() != nil {
		return obsCancelled
	}
	if err == nil || cerrdefs.IsNotFound(err) {
		return obsObserved
	}
	// Any other failure, including the read's own per-call deadline expiring while the
	// parent is live, leaves the state unknown.
	return obsUnobservable
}

// mutationClass is the classification of a mutating call's result.
type mutationClass int

const (
	mutationOK mutationClass = iota
	// mutationAmbiguous: ordinary error with a live parent. The call may or may not
	// have been applied; the target must be re-observed.
	mutationAmbiguous
	// mutationCancelled: the parent context is done (checked first).
	mutationCancelled
)

// classifyMutation maps the result of a mutating call issued on the parent context.
// Mutations carry no per-call deadline, so a timeout-like error from one with a live
// parent is an ordinary (ambiguous) error, never "unobservable".
func classifyMutation(parent context.Context, err error) mutationClass {
	if parent.Err() != nil {
		return mutationCancelled
	}
	if err == nil {
		return mutationOK
	}
	return mutationAmbiguous
}

func (ar *AutomaticRecovery) observeTimeout() time.Duration {
	if t := ar.timings().observeTimeout; t > 0 {
		return t
	}
	return defaultObserveTimeout
}

// observeContainer inspects ref (an ID or a name) under its own per-call deadline and
// classifies the result.
func (ar *AutomaticRecovery) observeContainer(ctx context.Context, ref string) containerObservation {
	if ctx.Err() != nil {
		return containerObservation{outcome: obsCancelled, err: ctx.Err()}
	}
	cctx, cancel := context.WithTimeout(ctx, ar.observeTimeout())
	defer cancel()
	insp, err := ar.cli.ContainerInspect(cctx, ref)
	switch classifyRead(ctx, err) {
	case obsCancelled:
		return containerObservation{outcome: obsCancelled, err: ctx.Err()}
	case obsUnobservable:
		return containerObservation{outcome: obsUnobservable, err: err}
	}
	if err != nil { // not found
		return containerObservation{outcome: obsObserved, present: false, err: err}
	}
	return containerObservation{outcome: obsObserved, present: true, insp: insp}
}

// observeContainerList lists containers under its own per-call deadline.
func (ar *AutomaticRecovery) observeContainerList(ctx context.Context, opts container.ListOptions) ([]container.Summary, observeOutcome, error) {
	if ctx.Err() != nil {
		return nil, obsCancelled, ctx.Err()
	}
	cctx, cancel := context.WithTimeout(ctx, ar.observeTimeout())
	defer cancel()
	list, err := ar.cli.ContainerList(cctx, opts)
	if out := classifyRead(ctx, err); out != obsObserved || err != nil {
		if out == obsObserved {
			// A "not found" answer to a list request is not an observation of anything.
			out = obsUnobservable
		}
		return nil, out, err
	}
	return list, obsObserved, nil
}

// mutationEntry is one noted mutation attempt.
type mutationEntry struct {
	Op          string
	ContainerID string
	RotationID  string
	At          time.Time
}

// mutationLog records that a mutating Docker request is ABOUT to be issued, before the
// request leaves. A crash between the note and the daemon's answer therefore leaves a
// trace (the log line, and the entry for in-process observers) that the mutation may
// have been applied; the next pass re-observes Docker from scratch rather than trusting
// any earlier view.
type mutationLog struct {
	mu      sync.Mutex
	entries []mutationEntry
	// onNote, when set (tests), is called synchronously with each entry before the
	// request is issued.
	onNote func(mutationEntry)
}

// noteMutation records an imminent mutation. It must be called immediately before the
// Docker request.
func (ar *AutomaticRecovery) noteMutation(logger *zap.Logger, op, containerID, rotationID string) {
	e := mutationEntry{Op: op, ContainerID: containerID, RotationID: rotationID, At: time.Now()}
	if logger != nil {
		logger.Info("Recovery mutation about to be issued",
			zap.String("op", op), zap.String("container_id", shortID(containerID)), zap.String("rotation_id", rotationID))
	}
	l := &ar.mutations
	l.mu.Lock()
	l.entries = append(l.entries, e)
	hook := l.onNote
	l.mu.Unlock()
	if hook != nil {
		hook(e)
	}
}

// notedMutations returns a copy of the noted mutations.
func (ar *AutomaticRecovery) notedMutations() []mutationEntry {
	ar.mutations.mu.Lock()
	defer ar.mutations.mu.Unlock()
	return append([]mutationEntry(nil), ar.mutations.entries...)
}

package agent

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/docker-secret-operator/dso/internal/rotation"
)

// Cooperative cancellation of operations this process is executing (OD-D45). Cancellation never kills a
// goroutine, cancels a Docker call in flight or rolls anything back: it makes the next step that would move the
// operation forward fail at the journal's write-ahead intent, which every strategy already treats as "do not
// perform this step" and handles conservatively. Cleanup and rollback intents are never refused. The registry
// holds identities and flags only, authorizes nothing and is empty after a restart.

// ErrOperationInterrupted refuses a forward step of an operation whose cancellation was accepted.
var ErrOperationInterrupted = errors.New("operation interrupted by the operator: no further step is started")

const (
	maxActiveOperations = 1024
	// beforeDispatch marks a cancellation that took effect before the strategy was started.
	beforeDispatch = "dispatch"
)

// interruptSettleTimeout bounds how long an interruption request waits for the operation to settle.
var interruptSettleTimeout = 20 * time.Second

// forwardIntents are the write-ahead intents of steps that move an operation forward. A step past its intent
// runs to completion.
var forwardIntents = map[string]bool{
	rotation.TrIntentRenameOriginal: true, rotation.TrIntentCreateCandidate: true, rotation.TrIntentStopOriginal: true,
	rotation.TrIntentStartReplacement: true, rotation.TrIntentHandoff: true, rotation.TrIntentSwap: true,
	rotation.TrIntentDeliverSecrets: true, rotation.TrIntentReleaseGate: true, rotation.TrIntentSignalPublish: true,
	rotation.TrIntentSignalReload: true,
}

type activeOp struct {
	cancel    bool
	started   bool   // a forward step was admitted: something may have changed
	blockedAt string // the refused step, once cancellation took effect
	done      chan struct{}
}

type operationRegistry struct {
	mu  sync.Mutex
	ops map[string]*activeOp
	// cancelled remembers settled cancelled operations: no worker owns them any more, so recovery may.
	cancelled map[string]bool
}

// begin registers an executing operation. An identity already registered, or a full registry, is not
// registered again: such an operation is simply not cancellable.
func (r *operationRegistry) begin(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ops == nil {
		r.ops, r.cancelled = map[string]*activeOp{}, map[string]bool{}
	}
	if _, ok := r.ops[id]; ok || len(r.ops) >= maxActiveOperations || r.cancelled[id] {
		return
	}
	r.ops[id] = &activeOp{done: make(chan struct{})}
}

// settle removes an operation whose execution has ended and releases anyone waiting for it.
func (r *operationRegistry) settle(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	op, ok := r.ops[id]
	if !ok {
		return
	}
	delete(r.ops, id)
	if op.cancel && len(r.cancelled) < maxActiveOperations {
		r.cancelled[id] = true
	}
	close(op.done)
}

// requestCancel accepts a cancellation of the executing operation id; ok is false when none is executing.
func (r *operationRegistry) requestCancel(id string) (op *activeOp, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if op, ok = r.ops[id]; ok {
		op.cancel = true
	}
	return op, ok
}

// admit is consulted before a journal event is written.
func (r *operationRegistry) admit(id, transition string) error {
	if !forwardIntents[transition] && transition != beforeDispatch {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	op, ok := r.ops[id]
	if !ok {
		return nil
	}
	if op.cancel {
		if op.blockedAt == "" {
			op.blockedAt = transition
		}
		return fmt.Errorf("%w (refused step %s)", ErrOperationInterrupted, transition)
	}
	if transition != beforeDispatch {
		op.started = true
	}
	return nil
}

func (r *operationRegistry) snapshot(op *activeOp) (blockedAt string, started bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return op.blockedAt, op.started
}

func (r *operationRegistry) wasCancelled(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelled[id]
}

// ActiveOperations lists the identities of the operations this process is executing (diagnostics and tests).
func (st *StateTracker) ActiveOperations() []string {
	st.active.mu.Lock()
	defer st.active.mu.Unlock()
	ids := make([]string, 0, len(st.active.ops))
	for id := range st.active.ops {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// engineDone is closed when the engine is stopping; nil (never) for an engine without a context.
func engineDone(t *TriggerEngine) <-chan struct{} {
	if t == nil || t.ctx == nil {
		return nil
	}
	return t.ctx.Done()
}

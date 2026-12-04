//go:build unix

package audit

import (
	"context"
	"time"
)

// submitLogin persists the one record of an admitted login attempt and waits for it. Rejection and authorization
// use this same queue, deadline and abandonment rule, so that storage treats both credentials alike.
//   - still queued: it never starts; nothing is uncertain and there is no incident;
//   - in flight when the writer's deadline passes: persistence is unknown, a genuine storage stall, and the writer is
//     degraded (whichever credential the attempt carried);
//   - in flight when the client goes away: no incident from the disconnection (it is attacker-controlled); the worker
//     accounts the real result of the write, including any failure.
func (r *Recorder) submitLogin(ctx context.Context, ev Event, class EventClass, telemetry bool) Result {
	deadline := r.effectiveDeadline(ctx)
	if ctx.Err() != nil || !r.clock().Before(deadline) {
		r.cCancelled.Add(1)
		return notStarted(ReasonCancelled)
	}
	if oversize(ev) {
		r.cRejectedOther.Add(1)
		return notStarted(ReasonPayloadTooLarge)
	}
	req := &request{ev: cloneEvent(ev), class: class, st: stQueued, res: make(chan Result, 1), sync: true,
		deadline: deadline, trusted: true, telemetry: telemetry}
	r.mu.Lock()
	if r.life.Load() != recLifeRunning || len(r.login) >= telemetryCap {
		r.mu.Unlock()
		r.cRejectedOther.Add(1)
		return notStarted(ReasonClosing)
	}
	r.login = append(r.login, req)
	r.mu.Unlock()
	r.signal()

	wait := deadline.Sub(r.clock())
	if r.waitFn != nil {
		wait = r.waitFn(deadline)
	}
	timer := time.NewTimer(max(wait, 0))
	defer timer.Stop()
	stalled := false
	select {
	case res := <-req.res:
		return res
	case <-timer.C:
		stalled = true
	case <-ctx.Done():
		stalled = !r.clock().Before(deadline)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.st {
	case stQueued:
		for i, q := range r.login {
			if q == req {
				copy(r.login[i:], r.login[i+1:])
				r.login[len(r.login)-1] = nil
				r.login = r.login[:len(r.login)-1]
				break
			}
		}
		req.st = stCancelled
		r.cCancelled.Add(1)
		if telemetry {
			r.dropTelemetryLocked()
		}
		return notStarted(ReasonCancelled)
	case stInFlight:
		r.cUnknownTimeout.Add(1)
		if stalled {
			req.st = stAbandoned // accounted here; the worker only reports what happened late
			r.sink.noteUnknown(ClassCritical, ReasonDeadline)
			r.record(ReasonDeadline, class, "inflight_timeout")
		}
		return Result{Outcome: OutcomeUnknown, Reason: ReasonDeadline}
	}
	select {
	case res := <-req.res:
		return res
	default:
		return notStarted(ReasonClosing)
	}
}

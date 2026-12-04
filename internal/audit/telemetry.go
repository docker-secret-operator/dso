//go:build unix

package audit

// Authentication abuse telemetry (OD-D11/D12). An unauthenticated party can generate these events at will, and
// each describes a request that was REFUSED before any privileged effect. They are recorded, but they are not
// mandatory evidence:
//
//   - never the critical, protective or background queue; one write at a time by the one recorder worker, served
//     round-robin (throttled refusals in their own small queue, rejected credentials in the login queue, see login.go);
//   - a per-window rate bound, so that ledger growth and writer time are bounded;
//   - a throttled record not admitted (rate bound, full queue, no running recorder, closing writer) is COUNTED and
//     creates no incident; a login whose record could not be admitted is refused before the credential is looked at;
//   - a write that is attempted and fails, or whose outcome is unknown, is a real writer failure and is accounted
//     exactly like any other: it degrades or fences the writer.
//
// The class and kinds are fixed here. Nothing from a request selects them.

import (
	"sync/atomic"
	"time"
)

const (
	telemetryCap    = 16 // queued telemetry records
	throttledPerMin = 60 // throttled-refusal records admitted per window
	telemetryWindow = time.Minute
)

const (
	telemetryLoginRejected    = "failure"
	telemetryLoginRateLimited = "rate_limited"
)

type telemetryCounters struct {
	offered, recorded, dropped atomic.Uint64
}

// dropTelemetry counts a record that will not be written. onFirst reports the first drop of a window, so that the
// loss is observable without letting the traffic flood the process log.
func (r *Recorder) dropTelemetryLocked() (first bool) {
	r.sink.tel.dropped.Add(1)
	first = !r.telDroppedInWindow
	r.telDroppedInWindow = true
	return first
}

func warnTelemetryDrop() {
	if auditLogger != nil {
		auditLogger.Warn("authentication telemetry is being dropped (rate or queue bound); counters keep the number")
	}
}

func (r *Recorder) rollWindowLocked() {
	now := r.clock()
	if r.telStart.IsZero() || now.Sub(r.telStart) >= telemetryWindow {
		r.telStart, r.throttledInWindow, r.telDroppedInWindow = now, 0, false
	}
}

// offerThrottled admits one rate-limit refusal record, without waiting. A record not admitted is counted.
func (r *Recorder) offerThrottled() {
	r.sink.tel.offered.Add(1)
	r.mu.Lock()
	r.rollWindowLocked()
	if r.life.Load() != recLifeRunning || r.throttledInWindow >= throttledPerMin || len(r.tel) >= telemetryCap {
		first := r.dropTelemetryLocked()
		r.mu.Unlock()
		if first {
			warnTelemetryDrop()
		}
		return
	}
	r.throttledInWindow++
	ev := Event{Kind: "auth_login", User: unauthenticatedActor, Status: telemetryLoginRateLimited}
	r.tel = append(r.tel, &request{ev: ev, class: ClassImportant, st: stQueued, telemetry: true})
	r.setDepths()
	r.mu.Unlock()
	r.signal()
}

// RecordLoginThrottled records, without waiting, that a login was refused by rate limiting. The refusal itself is
// the security control and does not depend on this record.
func RecordLoginThrottled() {
	d := durable.Load()
	if d == nil {
		return
	}
	r := d.rec.Load()
	if r == nil {
		d.tel.offered.Add(1)
		d.tel.dropped.Add(1)
		return
	}
	r.offerThrottled()
}

// accountTelemetry applies the result of a telemetry write attempt.
func (d *DurableSink) accountTelemetry(res Result) {
	switch res.Outcome {
	case OutcomeDurable:
		d.tel.recorded.Add(1)
	case OutcomeNotStarted:
		d.tel.dropped.Add(1) // refused before any write (closed or already broken writer)
	default:
		d.tel.dropped.Add(1)
		d.accountResult(ClassImportant, res) // a real write failure is never hidden
	}
}

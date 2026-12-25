package audit

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// ReasonCode is a stable, bounded-cardinality, secret-free machine-readable reason. Machine decisions use
// codes, never error strings (which can contain filesystem paths).
type ReasonCode string

const (
	ReasonNone                 ReasonCode = ""
	ReasonWriteFailed          ReasonCode = "write_failed"
	ReasonShortWrite           ReasonCode = "short_write"
	ReasonSyncFailed           ReasonCode = "sync_failed"
	ReasonInvalidWriteCount    ReasonCode = "invalid_write_count"
	ReasonRollbackFailed       ReasonCode = "rollback_failed"
	ReasonPostSyncInterference ReasonCode = "post_sync_interference"
	ReasonInterference         ReasonCode = "interference"
	ReasonWriterBroken         ReasonCode = "writer_broken"
	ReasonWriterFailure        ReasonCode = "writer_failure"
	ReasonClosed               ReasonCode = "sink_closed"
	ReasonEncode               ReasonCode = "encode_failed"
	ReasonDeadline             ReasonCode = "deadline_unknown"
	ReasonCancelled            ReasonCode = "cancelled"
	ReasonQueueFull            ReasonCode = "queue_full"
	ReasonQueueOverflow        ReasonCode = "queue_overflow"
	ReasonClosing              ReasonCode = "recorder_closing"
	ReasonUnclassified         ReasonCode = "unclassified_event"
	ReasonWrongClass           ReasonCode = "wrong_class"
	ReasonPayloadTooLarge      ReasonCode = "payload_too_large"
	ReasonSeqExhausted         ReasonCode = "sequence_exhausted"
	ReasonMarkerPersist        ReasonCode = "marker_persist_failed"
	ReasonIDUnavailable        ReasonCode = "incident_id_unavailable"
	ReasonMarkerInterference   ReasonCode = "marker_interference"
	ReasonTornTail             ReasonCode = "torn_tail_recovered" // unconfirmed audit outcome, not proven loss
	ReasonUnclean              ReasonCode = "unclean_shutdown"    // the previous writer lifecycle did not close cleanly
	ReasonReserved             ReasonCode = "reserved_event"
	ReasonNotRunning           ReasonCode = "recorder_not_running"
	ReasonDeadlineExpired      ReasonCode = "deadline_expired"
	ReasonRecorderOwned        ReasonCode = "recorder_owned"
)

// codedErr attaches a ReasonCode to an error without changing its text or unwrapping.
type codedErr struct {
	code ReasonCode
	err  error
}

func (e *codedErr) Error() string { return e.err.Error() }
func (e *codedErr) Unwrap() error { return e.err }

func coded(c ReasonCode, err error) error { return &codedErr{code: c, err: err} }

func reasonOf(err error, def ReasonCode) ReasonCode {
	var ce *codedErr
	if errors.As(err, &ce) {
		return ce.code
	}
	if errors.Is(err, ErrAuditInterference) {
		return ReasonInterference
	}
	return def
}

// AuditState is the audit incident state of one writer. It only ever moves Healthy -> Degraded -> Broken.
// Closed and stale verification are separate lifecycle/health conditions, not incident states.
type AuditState int32

const (
	StateHealthy AuditState = iota
	StateDegraded
	StateBroken
)

func (s AuditState) String() string {
	switch s {
	case StateDegraded:
		return "degraded"
	case StateBroken:
		return "broken"
	}
	return "healthy"
}

// healthSnap is an immutable, coherent health snapshot published through an atomic pointer. Writers build a
// modified copy and compare-and-swap it in (merge rules below are monotone, so a late publisher can never
// overwrite a newer incident state); readers load one pointer and never take the writer mutex.
type healthSnap struct {
	state        AuditState
	retained     bool   // descriptors physically retained (open until Close)
	closed       bool   // Close has completed its transition
	closing      bool   // Close has begun: no further authorization
	sealed       bool   // admission sealed ahead of shutdown (H2-D.1)
	shuttingDown bool   // shutdown has begun: a mandatory loss or uncertainty now forbids a clean lifecycle
	unregistered uint64 // reports without a live producer registration
	gaps         uint64 // times ownership verification resumed after exceeding the freshness window
	v2           bool   // the ledger carries schema v2 (durable operation identity)
	noClean      bool   // an incomplete shutdown: this lifecycle can never be recorded clean
	consumed     uint64 // consumed authorizations (the compare-and-swap that linearizes consumption)
	lastVerified int64  // monotonic ns of the last successful ownership verification (only increases)

	// External integrity restriction (integrity_gate.go). Zero means not enforced.
	integrityOn     bool
	integrityBlock  string // non-empty: why new authorizations are refused
	integrityUntil  int64  // monotonic ns after which external evidence counts as stale
	integrityMaxSeq uint64 // last record sequence still covered by the unanchored limit

	incidentID     string
	firstReason    ReasonCode // first incident cause of any severity
	firstAt        time.Time  // detection time of the first incident
	terminalReason ReasonCode // first terminal writer failure
	terminalText   string     // its error text (compat with BrokenReason; may contain paths); bounded to maxTerminalText
	rollbackReason ReasonCode // set once when a rollback failed (diagnostic only)

	// H2-C durable-incident state.
	idFailed     bool   // no valid incident identity could be generated: fail-closed, never acknowledgeable
	markerFailed bool   // the incident/state marker could not be durably published: fail-closed
	restored     bool   // the incident was restored from the durable marker at startup
	candidate    string // pre-generated identity of the next incident ("" = identity generation failed)
	lifeID       string // this writer's lifecycle identity ("" for the offline acknowledgment)
	lifeEpoch    uint64
	lifeActive   bool // the active lifecycle state was durably published and verified
	uncleanPrev  bool // the previous lifecycle did not close cleanly
	durableRank  int  // severity rank verified in the durable marker: 0 none, 1 degraded, 2 broken (only rises)

	// bounded, saturating counters
	lost, unknown, rejected, dropped, unclassified uint64
}

const maxTerminalText = 512

// boundText copies at most maxTerminalText bytes into a fresh allocation, so a retained error text can never
// pin a larger backing array.
func boundText(s string) string {
	if len(s) > maxTerminalText {
		s = s[:maxTerminalText]
	}
	return strings.Clone(s)
}

func (d *DurableSink) noteRollbackFailure() {
	d.publish(func(s *healthSnap) {
		if s.rollbackReason == "" {
			s.rollbackReason = ReasonRollbackFailed
		}
	})
}

func sat(x *uint64) {
	if *x < ^uint64(0) {
		*x++
	}
}

// beginIncident establishes the incident identity once; later causes never replace it. The identity is
// generated ONCE, when the sink opens (never in a caller's path), from crypto/rand; if that failed (or
// conflicted) an incident that later begins has NO identity: the writer is Broken, the incident can never be acknowledged and no fixed or
// shared fallback id exists.
func (s *healthSnap) beginIncident(reason ReasonCode) {
	if s.incidentID != "" || s.idFailed {
		return
	}
	s.firstReason = reason
	s.firstAt = time.Now()
	if s.candidate == "" {
		s.idFailed = true
		if s.state < StateBroken {
			s.state = StateBroken
		}
		if s.terminalReason == "" {
			s.terminalReason, s.terminalText = ReasonIDUnavailable, "incident identity unavailable"
		}
		return
	}
	s.incidentID = s.candidate
}

func (s *healthSnap) degrade(reason ReasonCode) {
	s.beginIncident(reason)
	if s.state < StateDegraded {
		s.state = StateDegraded
	}
}

func (s *healthSnap) breakTerminal(reason ReasonCode, text string) {
	s.beginIncident(reason)
	if s.state < StateBroken {
		s.state = StateBroken
		s.terminalReason, s.terminalText = reason, text
	}
}

// publishRaw applies f to a copy of the current snapshot and installs it with compare-and-swap, retrying on
// contention. f must be monotone (only raise state, only set flags, only raise lastVerified). It never
// triggers marker persistence.
func (d *DurableSink) publishRaw(f func(s *healthSnap)) (old, n *healthSnap) {
	for {
		old := d.snap.Load()
		c := *old
		f(&c)
		if c.shuttingDown && (c.lost > old.lost || c.unknown > old.unknown) {
			c.noClean = true // never harmless merely because shutdown is in progress
		}
		if d.snap.CompareAndSwap(old, &c) {
			return old, &c
		}
	}
}

// publish is publishRaw followed by an asynchronous persistence request when the incident state changed. It
// never blocks on I/O, a mutex held during I/O, or randomness.
func (d *DurableSink) publish(f func(s *healthSnap)) {
	old, n := d.publishRaw(f)
	d.afterPublish(old, n)
}

// publishIncident is publish for callers that may begin an incident (the identity is already in the snapshot).
func (d *DurableSink) publishIncident(f func(s *healthSnap)) { d.publish(f) }

// newIncidentID draws one identity from crypto/rand and refuses the all-zero value and an identity equal to
// the marker's current or last acknowledged incident. Called once per sink, at open.
func (d *DurableSink) newIncidentID(m *stateMarker) (string, error) {
	var b [16]byte
	rd := d.rand
	if rd == nil {
		rd = rand.Read
	}
	if n, err := rd(b[:]); err != nil || n != len(b) || b == [16]byte{} {
		return "", errors.New("audit: secure randomness unavailable")
	}
	id := hex.EncodeToString(b[:])
	if m != nil && (m.Init.ID == id || m.Lifecycle.ID == id || (m.LastAck != nil && (m.LastAck.Incident == id || m.LastAck.Lifecycle == id)) ||
		(m.Incident != nil && (m.Incident.ID == id || m.Incident.Lifecycle == id))) {
		return "", errors.New("audit: incident identity conflict")
	}
	return id, nil
}

func sevOf(s *healthSnap) string {
	if s.state >= StateBroken {
		return sevBroken
	}
	return sevDegraded
}

func rankOf(sev string) int {
	if sev == sevBroken {
		return 2
	}
	return 1
}

func hasIncident(s *healthSnap) bool { return s.incidentID != "" || s.idFailed }

// afterPublish requests persistence when this publication began an incident, raised its severity, or failed to
// give it an identity.
func (d *DurableSink) afterPublish(old, n *healthSnap) {
	if !d.mkReady.Load() || n.markerFailed || n.closed {
		return // after Close the worker is stopped: nothing more can be persisted
	}
	if hasIncident(n) && (!hasIncident(old) || n.idFailed != old.idFailed || sevOf(n) != sevOf(old)) {
		d.requestPersist()
	}
}

// persistIncident writes the incident into the durable marker (serialized by mkMu; called only by the worker
// and by Close after the worker has stopped). An unresolved incident on disk is never overwritten: the same id
// may only have its severity raised. Any failure FAILS CLOSED.
func (d *DurableSink) persistIncident(n *healthSnap) {
	if !hasIncident(n) {
		return
	}
	d.mkMu.Lock()
	defer d.mkMu.Unlock()
	if d.snap.Load().markerFailed {
		return
	}
	n = d.snap.Load() // the latest state
	if n.durableRank >= rankOf(sevOf(n)) {
		return
	}
	reason := n.firstReason
	if !incidentReasons[reason] {
		reason = ReasonWriterFailure
	}
	inc := markerIncident{ID: n.incidentID, State: incOpen, Severity: sevOf(n), Reason: reason, Registry: reasonRegistryVersion, AfterSeq: d.cseq.Load(), Lifecycle: n.lifeID}
	if n.idFailed {
		inc.ID, inc.State, inc.Severity, inc.AfterSeq = "", incUnrecoverable, sevBroken, 0
	}
	var conflict bool
	err := d.updateMarkerLocked(func(m *stateMarker) bool {
		switch {
		case m.Incident == nil:
			m.Incident = &inc
		case m.Incident.ID == inc.ID && inc.ID != "":
			if m.Incident.Severity == sevBroken || inc.Severity != sevBroken {
				return false // nothing to raise
			}
			m.Incident.Severity = sevBroken
		case m.Incident.State == incUnrecoverable && inc.State == incUnrecoverable:
			return false
		default:
			conflict = true // a different unresolved incident is on disk: never overwrite its evidence
			return false
		}
		return true
	})
	if err == nil && conflict {
		err = fmt.Errorf("%w: a different unresolved incident is already recorded", ErrAuditMarker)
	}
	if err != nil {
		d.markerFailedNow(ReasonMarkerPersist, "state marker could not be persisted")
		return
	}
	rank := rankOf(inc.Severity)
	d.publishRaw(func(s *healthSnap) {
		if s.incidentID == inc.ID && rank > s.durableRank {
			s.durableRank = rank
		}
	})
}

// markerFailedNow fences the writer: the state marker is unusable, so nothing may claim the incident was
// recorded. Lock-free.
func (d *DurableSink) markerFailedNow(code ReasonCode, text string) {
	d.publishRaw(func(s *healthSnap) {
		s.markerFailed = true
		if s.state < StateBroken {
			s.state = StateBroken
		}
		if s.terminalReason == "" {
			s.terminalReason, s.terminalText = code, text
		}
		s.beginIncident(code)
		s.durableRank = 0
	})
	d.termOnce.Do(func() { close(d.terminal) })
}

func (d *DurableSink) markerFailed() {
	d.markerFailedNow(ReasonMarkerPersist, "state marker could not be persisted")
}

func (d *DurableSink) markVerified() {
	t := int64(d.now())
	d.publish(func(s *healthSnap) {
		if t > s.lastVerified {
			if time.Duration(t-s.lastVerified) > staleFactor*d.interval {
				sat(&s.gaps) // authorizations issued before a freshness gap never become valid again
			}
			s.lastVerified = t
		}
	})
}

// reasonText is the first terminal failure text ("" when not Broken).
func (d *DurableSink) reasonText() string { return d.snap.Load().terminalText }

// retained reports physical descriptor retention (not authorization).
func (d *DurableSink) retained() bool { return d.snap.Load().retained }

// Noting events that never reached (or could not be confirmed by) the sink, from the recorder. These take
// no writer mutex.
func (d *DurableSink) noteUnknown(c EventClass, reason ReasonCode) {
	d.publishIncident(func(s *healthSnap) {
		if c.Mandatory() {
			sat(&s.unknown)
			s.degrade(reason)
		} else {
			sat(&s.dropped)
		}
	})
}

func (d *DurableSink) noteDropped(c EventClass, reason ReasonCode) {
	d.publishIncident(func(s *healthSnap) {
		sat(&s.dropped)
		if c.Mandatory() {
			sat(&s.lost)
			s.degrade(reason)
		}
	})
}

// noteLostUnclassified records one unregistered post-action event that could not be recorded: counted once as
// unclassified, dropped and lost, and the sink is Degraded.
func (d *DurableSink) noteLostUnclassified(reason ReasonCode) {
	d.publishIncident(func(s *healthSnap) {
		sat(&s.unclassified)
		sat(&s.dropped)
		sat(&s.lost)
		s.degrade(reason)
	})
}

func (d *DurableSink) noteRejected() { d.publish(func(s *healthSnap) { sat(&s.rejected) }) }

func (d *DurableSink) noteUnclassified() { d.publish(func(s *healthSnap) { sat(&s.unclassified) }) }

// status builds the lock-free DurableStatus from ONE snapshot.
func (d *DurableSink) status() DurableStatus {
	s := d.snap.Load()
	age := d.now() - time.Duration(s.lastVerified)
	if age < 0 {
		age = 0
	}
	st := DurableStatus{
		Enabled:            true,
		Owned:              s.retained,
		Closed:             s.closed,
		VerifiedAge:        age,
		State:              s.state,
		IncidentID:         s.incidentID,
		IncidentAt:         s.firstAt,
		ReasonCode:         s.firstReason,
		TerminalReasonCode: s.terminalReason,
		RollbackReasonCode: s.rollbackReason,
		IncidentRestored:   s.restored,
		IncidentDurable:    hasIncident(s) && !s.markerFailed && s.durableRank >= rankOf(sevOf(s)),
		IncidentPending:    hasIncident(s) && !s.markerFailed && s.durableRank < rankOf(sevOf(s)),
		MarkerFailed:       s.markerFailed,
		BrokenReason:       s.terminalText,
		LostEvents:         s.lost,
		UnknownEvents:      s.unknown,
		RejectedEvents:     s.rejected,
		DroppedEvents:      s.dropped,
		UnclassifiedEvents: s.unclassified,
		UnregisteredEvents: s.unregistered,
		SchemaV2:           s.v2,
		TelemetryOffered:   d.tel.offered.Load(),
		TelemetryRecorded:  d.tel.recorded.Load(),
		TelemetryDropped:   d.tel.dropped.Load(),
	}
	st.Stale = !s.closed && s.state != StateBroken && age > staleFactor*d.interval
	st.Healthy = s.retained && !s.closed && s.state == StateHealthy && !st.Stale
	st.LifecycleID, st.LifecycleEpoch, st.LifecycleActive, st.UncleanPrevious = s.lifeID, s.lifeEpoch, s.lifeActive && !s.closed, s.uncleanPrev
	st.RecoveryRequired = s.restored
	st.CriticalEligible = st.Healthy && st.LifecycleActive && !s.markerFailed && !s.closing && !s.sealed
	return st
}

var _ = atomic.Int32{}

func (d *DurableSink) sealWriter() { d.publish(func(s *healthSnap) { s.sealed = true }) }

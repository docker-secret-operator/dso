//go:build unix

package audit

import (
	"errors"
	"fmt"
	"os"
)

var (
	// ErrNotAuthorized: acknowledgment needs the trusted OS boundary (effective uid 0), never a caller-supplied identity.
	ErrNotAuthorized = errors.New("audit: acknowledging an incident requires root")
	// ErrBadIncidentID: not 32 lowercase hexadecimal characters.
	ErrBadIncidentID = errors.New("audit: invalid incident id")
	// ErrNoSuchIncident: the ledger has no open incident with that id and it is not the last acknowledged one.
	ErrNoSuchIncident = errors.New("audit: no such open incident")
	// ErrIncidentMismatch: a different incident is open; it is never cleared by acknowledging another id.
	ErrIncidentMismatch = errors.New("audit: the open incident is a different incident")
	// ErrNotAcknowledgeable: the incident is recorded as unrecoverable.
	ErrNotAcknowledgeable = errors.New("audit: the incident is not acknowledgeable")
)

type ackOptions struct {
	euid func() int // test seam; nil means os.Geteuid
	open openOptions
}

// AcknowledgeIncident acknowledges the open incident incidentID of the ledger at path. It is an OFFLINE,
// root-only administrative operation:
//   - the effective uid must be 0 (checked before anything is opened);
//   - it is bound to the incident AND the writer lifecycle named in the request (both read from the marker);
//   - it takes the ledger's exclusive lock, so a running writer makes it fail (ErrAuditLocked);
//   - a side-effect-free preflight runs first: a corrupt chain, a torn tail, a pending activation, a missing,
//     replaced or truncated ledger, a bad or missing marker, an unrecoverable incident or a wrong id can NOT be
//     acknowledged, and a refusal changes nothing (nothing is created, repaired, truncated or advanced);
//   - the acknowledgment record is appended with the normal append path (an fsync failure fences this
//     instance, OD-N10) and only after it is durable is the marker transitioned and its directory synced;
//   - it is idempotent: repeating it after success, or after a crash between the record and the marker, succeeds
//     without a second record;
//   - it never reopens a fenced writer and never makes a running process Healthy: the next writer start does.
func AcknowledgeIncident(path, incidentID, lifecycleID string) error {
	return acknowledgeIncident(path, incidentID, lifecycleID, ackOptions{})
}

func acknowledgeIncident(path, incidentID, lifecycleID string, o ackOptions) (err error) {
	euid := o.euid
	if euid == nil {
		euid = os.Geteuid
	}
	if euid() != 0 {
		return ErrNotAuthorized
	}
	if !isLowerHex(incidentID, 32) || !isLowerHex(lifecycleID, 32) {
		return ErrBadIncidentID
	}
	oo := o.open
	if oo.tick == nil && oo.VerifyInterval == 0 {
		oo.VerifyInterval = MaxVerifyInterval
	}
	// H2C-F03: the preflight validates the request, the marker, the ledger and the chain WITHOUT initializing,
	// adopting, truncating, advancing a checkpoint, resuming an activation or removing anything. A refusal
	// changes nothing on disk.
	oo.ackID, oo.ackLife = incidentID, lifecycleID
	d, err := openDurable(path, oo)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := d.Close(); err == nil {
			err = cerr
		}
	}()
	return d.acknowledge(incidentID, lifecycleID)
}

func (d *DurableSink) acknowledge(id, life string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mkMu.Lock()
	m := d.mk
	d.mkMu.Unlock()
	if m.Incident == nil {
		if a := m.LastAck; a != nil && a.Incident == id && a.Lifecycle == life {
			return nil // already acknowledged: idempotent
		}
		return ErrNoSuchIncident
	}
	if m.Incident.State != incOpen {
		return ErrNotAcknowledgeable
	}
	if m.Incident.ID != id {
		return ErrIncidentMismatch
	}
	if m.Lifecycle.ID != life {
		return ErrLifecycleMismatch
	}
	if !d.ackInLedger {
		ev := Event{Kind: AckEvent, User: ackUser, Status: ackStatus, Provider: life, Container: id}
		if d.ver == schemaV2 {
			ev = Event{Kind: AckEvent, User: ackUser, Status: ackStatus, Provider: life, IncidentID: id}
		}
		res, err := d.appendLocked(ev, ClassProtective, true)
		d.accountLocked(ClassProtective, res, false)
		if res.Outcome != OutcomeDurable {
			return fmt.Errorf("audit: acknowledgment record not recorded (%s): %w", res.Outcome, err)
		}
		d.ackInLedger, d.ackSeqSeen = true, res.Seq
	}
	tip := hexLower(d.prev)
	if err := d.updateMarker(func(m *stateMarker) bool {
		if m.Incident == nil || m.Incident.ID != id {
			return false
		}
		// one publication: incident resolved (history kept), and the acknowledged lifecycle closed
		inc := m.Incident
		m.LastAck = &markerAck{Incident: id, Lifecycle: life, Reason: inc.Reason, Severity: inc.Severity, AfterSeq: inc.AfterSeq, AckSeq: d.ackSeqSeen}
		m.Incident = nil
		m.Lifecycle.State = lifeClean
		m.Checkpoint = markerCheckpoint{Seq: d.seq, Hash: tip}
		return true
	}); err != nil {
		return fmt.Errorf("audit: acknowledgment record is durable but the marker transition is not verified: %w", err)
	}
	return nil
}

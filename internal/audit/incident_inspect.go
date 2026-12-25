//go:build unix

package audit

import "path/filepath"

// IncidentInfo is the read-only summary of one open incident, for operator inspection (H2-E). It carries exactly
// the fields AcknowledgeIncident needs (ID, Lifecycle), plus severity and reason for triage. Nothing here is
// sensitive: no secret value, container name or path ever flows through it.
type IncidentInfo struct {
	ID, Lifecycle string
	Severity      string
	Reason        ReasonCode
}

// LastAckInfo is the read-only summary of the most recent acknowledgment recorded in the marker, if any.
type LastAckInfo struct {
	Incident, Lifecycle string
	Reason              ReasonCode
	Severity            string
}

// InspectIncident reads the ledger's marker at path and reports its open incident (nil: none) and the last
// acknowledgment recorded (nil: none). It is side-effect-free and takes no lock: unlike AcknowledgeIncident, it
// never conflicts with a running writer, so it is safe to run while the agent is up. A missing ledger or marker
// is reported as "nothing open" (nil, nil, nil), not an error -- there is no incident to inspect either way.
func InspectIncident(path string) (open *IncidentInfo, lastAck *LastAckInfo, err error) {
	h, err := openDirHandle(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	defer h.close()

	m, raw, err := loadMarkerLockFree(h)
	if err != nil {
		return nil, nil, err
	}
	if raw == nil {
		return nil, nil, nil // no marker: nothing initialized, nothing to inspect
	}

	if m.Incident != nil && m.Incident.State == incOpen {
		open = &IncidentInfo{ID: m.Incident.ID, Lifecycle: m.Lifecycle.ID, // the one ack must name, not the one the incident began in
			Severity: m.Incident.Severity, Reason: m.Incident.Reason}
	}
	if m.LastAck != nil {
		lastAck = &LastAckInfo{Incident: m.LastAck.Incident, Lifecycle: m.LastAck.Lifecycle, Reason: m.LastAck.Reason, Severity: m.LastAck.Severity}
	}
	return open, lastAck, nil
}

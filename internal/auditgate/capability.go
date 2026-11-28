//go:build unix

// Package auditgate is the H2-D.1 foundation that ties the durable writer, the recorder and an explicit
// operational mode together. NOTHING in the production agent imports it: it enforces no real operation.
package auditgate

// Mode is the operational mode. It is separate from the audit state (healthy/degraded/broken), from the
// marker lifecycle and from incident persistence.
type Mode int32

const (
	ModeStarting Mode = iota + 1
	// ModeReadyFoundation: durable active lifecycle, one running recorder, healthy writer.
	ModeReadyFoundation
	// ModeRestricted: no usable audit writer (refused open, failed recorder, stale verification).
	ModeRestricted
	// ModeRecoveryRequired: the writer exists but has an unresolved incident.
	ModeRecoveryRequired
	ModeShuttingDown
	ModeStopped
)

func (m Mode) String() string {
	switch m {
	case ModeStarting:
		return "starting"
	case ModeReadyFoundation:
		return "ready_foundation"
	case ModeRestricted:
		return "restricted"
	case ModeRecoveryRequired:
		return "recovery_required"
	case ModeShuttingDown:
		return "shutting_down"
	case ModeStopped:
		return "stopped"
	}
	return "unknown"
}

// Capability names one thing the agent could be asked to do.
type Capability int

const (
	CapHealthStatus Capability = iota + 1
	CapRecoveryStatus
	CapNewAuthentication
	CapExistingSessionAuth
	CapSessionPublication
	CapLogout
	CapSessionRevocation
	CapSecretFetch
	CapCachedSecretRelease
	CapSecretInjection
	CapNewRotation
	CapScheduledRotation
	CapProtectiveRollback
	CapAdministrativeMutation
	CapLocalRecovery
	CapAuditAcknowledgment
	capEnd
)

// allowed is the whole policy: an allowlist per mode. Anything absent (including an unknown mode or
// capability) is denied. Protective operations are absent outside the ready mode on purpose: their
// authentication without a usable writer is not designed or verified yet (H2-D.5). Local recovery and
// acknowledgment are offline root operations and are never granted by a running controller.
var allowed = map[Mode]map[Capability]bool{
	ModeStarting: {CapHealthStatus: true},
	ModeReadyFoundation: {
		CapHealthStatus: true, CapRecoveryStatus: true, CapNewAuthentication: true, CapExistingSessionAuth: true,
		CapSessionPublication: true, CapLogout: true, CapSessionRevocation: true, CapSecretFetch: true,
		CapCachedSecretRelease: true, CapSecretInjection: true, CapNewRotation: true, CapScheduledRotation: true,
		CapProtectiveRollback: true, CapAdministrativeMutation: true,
	},
	ModeRestricted:       {CapHealthStatus: true, CapRecoveryStatus: true},
	ModeRecoveryRequired: {CapHealthStatus: true, CapRecoveryStatus: true},
	ModeShuttingDown:     {CapHealthStatus: true},
	ModeStopped:          {},
}

// Permits is the pure policy lookup.
func Permits(m Mode, c Capability) bool { return allowed[m][c] }

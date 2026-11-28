//go:build unix

package auditgate

import "testing"

// The policy is pinned exhaustively: any widening of a non-ready mode fails here.
func TestPermitsExhaustive(t *testing.T) {
	modes := []Mode{ModeStarting, ModeReadyFoundation, ModeRestricted, ModeRecoveryRequired, ModeShuttingDown, ModeStopped}
	for c := Capability(-1); c <= capEnd+3; c++ {
		status := c == CapHealthStatus || c == CapRecoveryStatus
		want := map[Mode]bool{
			ModeStarting:         c == CapHealthStatus,
			ModeReadyFoundation:  c >= CapHealthStatus && c < capEnd && c != CapLocalRecovery && c != CapAuditAcknowledgment,
			ModeRestricted:       status,
			ModeRecoveryRequired: status,
			ModeShuttingDown:     c == CapHealthStatus,
			ModeStopped:          false,
		}
		for _, m := range modes {
			if got := Permits(m, c); got != want[m] {
				t.Errorf("Permits(%s, %d) = %v", m, c, got)
			}
		}
		for _, unknown := range []Mode{0, ModeStopped + 1, -1} {
			if Permits(unknown, c) {
				t.Errorf("unknown mode %d permits %d", unknown, c)
			}
		}
	}
}

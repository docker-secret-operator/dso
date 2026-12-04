//go:build unix

package auditgate

import "testing"

// The policy is pinned exhaustively: any widening of a non-ready mode fails here UNLESS it is one of the
// three explicitly approved protective capabilities (H2-D.5: logout, session revocation, protective rollback
// -- see capability.go's own comment on the allowed map). Any other widening is still a failure.
func TestPermitsExhaustive(t *testing.T) {
	modes := []Mode{ModeStarting, ModeReadyFoundation, ModeRestricted, ModeRecoveryRequired, ModeShuttingDown, ModeStopped}
	for c := Capability(-1); c <= capEnd+3; c++ {
		status := c == CapHealthStatus || c == CapRecoveryStatus
		protective := c == CapLogout || c == CapSessionRevocation || c == CapProtectiveRollback
		want := map[Mode]bool{
			ModeStarting:         c == CapHealthStatus,
			ModeReadyFoundation:  c >= CapHealthStatus && c < capEnd && c != CapLocalRecovery && c != CapAuditAcknowledgment,
			ModeRestricted:       status || protective,
			ModeRecoveryRequired: status || protective,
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

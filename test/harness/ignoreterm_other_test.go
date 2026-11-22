//go:build !linux

package harness

import (
	"os/signal"
	"syscall"
)

// ignoreTerm makes the helper child ignore SIGTERM so the harness's SIGKILL
// escalation is genuinely exercised. signal.Ignore(SIGTERM) is POSIX-correct on
// darwin and the BSDs, mirroring the Linux implementation.
func ignoreTerm() { signal.Ignore(syscall.SIGTERM) }

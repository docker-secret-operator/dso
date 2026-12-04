package audit

// Operational-mode admission barrier (OD-D8): a coarse, deny-by-default refusal of new Critical operations while
// the durable writer is not eligible (degraded, broken, recovery required, stale, closing, sealed, or never
// established in a process that requires it). It is NOT per-operation authorization: an admitted operation is not
// durably authorized by this check, and an already admitted one is not cancelled by a later incident.

import (
	"errors"
	"fmt"
	"sync/atomic"
)

// CriticalKind is a Critical operation guarded by Admit. The set is fixed here, never taken from a request.
type CriticalKind string

const (
	AdmitSecretRelease CriticalKind = "secret_release"
	AdmitRotation      CriticalKind = "rotation"
	AdmitSecretFetch   CriticalKind = "secret_fetch"
	AdmitProviderAdmin CriticalKind = "provider_administration"
)

var criticalKinds = map[CriticalKind]bool{AdmitSecretRelease: true, AdmitRotation: true, AdmitSecretFetch: true, AdmitProviderAdmin: true}

// ErrNotAdmitted is the barrier's refusal.
var ErrNotAdmitted = errors.New("audit: critical operation refused in the current audit mode")

var durableRequired atomic.Bool

// RequireDurable latches that this process must not admit a Critical operation without an eligible durable
// writer, also when none is installed. The agent sets it before establishing its writer. It cannot be undone.
func RequireDurable() { durableRequired.Store(true) }

// Admit reports whether a new Critical operation may start. A process that never required durable audit and has
// no writer (local tooling) is outside the barrier.
func Admit(k CriticalKind) error {
	if !criticalKinds[k] {
		return fmt.Errorf("%w: unknown capability", ErrNotAdmitted)
	}
	d := durable.Load()
	if d == nil {
		if durableRequired.Load() {
			return fmt.Errorf("%w: no durable audit writer", ErrNotAdmitted)
		}
		return nil
	}
	if !d.status().CriticalEligible {
		return fmt.Errorf("%w: %s", ErrNotAdmitted, k)
	}
	return nil
}

// SealAdmission permanently stops the installed writer from admitting or authorizing anything new (the first step
// of shutdown). Appends keep working.
func SealAdmission() {
	if d := durable.Load(); d != nil {
		d.sealWriter()
	}
}

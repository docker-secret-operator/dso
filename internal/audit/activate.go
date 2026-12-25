//go:build unix

package audit

// Explicit, offline schema v2 activation (OD-D38). It is the only production path to schema v2; nothing
// activates at startup. The activation appends one record and rewrites no historical byte. It cannot be
// undone, and the chain rules reject any later v1 record. Binaries that predate schema v2 are not
// controlled by this code; preventing a downgrade of the installed package is a deployment concern.

import (
	"errors"
	"fmt"
	"os"
)

var (
	// ErrActivationRefused: a precondition does not hold; no ledger byte and no schema state was changed.
	ErrActivationRefused = errors.New("audit: schema activation refused")
	// ErrActivationPending: an activation was started and not completed; it needs explicit reconciliation.
	ErrActivationPending = errors.New("audit: schema activation is pending and needs explicit reconciliation")
	// ErrActivationUncertain: activation failed after it may have changed the state. Never repeat it blindly.
	ErrActivationUncertain = errors.New("audit: schema activation did not complete; its outcome is uncertain")
)

type activateOptions struct {
	euid func() int // test seam; nil means os.Geteuid
	open openOptions
}

// ActivateSchemaV2 activates schema v2 on the initialized ledger at path under exclusive ownership.
// Root only. alreadyActive reports that nothing needed to be done. resumePending is the operator's explicit
// reconciliation of an interrupted activation; it is refused when none is pending.
func ActivateSchemaV2(path string, resumePending bool) (alreadyActive bool, err error) {
	return activateSchema(path, resumePending, activateOptions{})
}

func activateSchema(path string, resumePending bool, o activateOptions) (alreadyActive bool, err error) {
	euid := o.euid
	if euid == nil {
		euid = os.Geteuid
	}
	if euid() != 0 {
		return false, ErrNotAuthorized
	}
	info, err := InspectState(path)
	if err != nil {
		return false, err
	}
	switch {
	case !info.Initialized:
		return false, ErrAuditNotInitialized
	case info.SchemaVersion == 2 && info.SchemaActivation == "done":
		// idempotent: verified, not reopened, so no lifecycle or record is added
		return true, StreamVerified(path, func(Record) error { return nil })
	case info.SchemaActivation == "pending" && !resumePending:
		return false, ErrActivationPending
	case info.SchemaActivation != "pending" && resumePending:
		return false, fmt.Errorf("%w: no activation is pending", ErrActivationRefused)
	}
	oo := o.open
	if oo.tick == nil && oo.VerifyInterval == 0 {
		oo.VerifyInterval = MaxVerifyInterval
	}
	pending := false
	oo.admit = func(m stateMarker, torn bool) error { // under exclusive ownership, before any mutation
		pending = m.Schema.Activation == "pending"
		switch {
		case pending && resumePending:
			return nil // the interrupted writer's tail and incident are handled by the normal recovery rules
		case pending:
			return ErrActivationPending
		case resumePending:
			return fmt.Errorf("%w: no activation is pending", ErrActivationRefused)
		case m.Schema.Version != 1:
			return fmt.Errorf("%w: unexpected schema state", ErrActivationRefused)
		case m.Incident != nil:
			return fmt.Errorf("%w: an incident is open", ErrActivationRefused)
		case m.Lifecycle.State != lifeClean:
			return fmt.Errorf("%w: the previous writer did not stop cleanly", ErrActivationRefused)
		case torn:
			return fmt.Errorf("%w: the ledger has a torn tail", ErrActivationRefused)
		}
		return nil
	}
	d, err := openDurable(path, oo) // completes a pending activation when admitted
	if err != nil {
		if pending && resumePending {
			return false, fmt.Errorf("%w: %w", ErrActivationUncertain, err)
		}
		return false, err
	}
	if !pending {
		if _, aerr := d.activateSchemaV2(); aerr != nil {
			err = fmt.Errorf("%w: %w", ErrActivationUncertain, aerr)
		}
	}
	if cerr := d.Close(); cerr != nil && err == nil {
		err = fmt.Errorf("%w: closing: %w", ErrActivationUncertain, cerr)
	}
	return false, err
}

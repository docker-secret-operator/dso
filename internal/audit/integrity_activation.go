package audit

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// IntegrityStatePath is where the integrity runtime keeps its continuity state
// for the ledger at ledgerPath.
func IntegrityStatePath(ledgerPath string) string {
	return filepath.Join(filepath.Dir(ledgerPath), "integrity", "state.json")
}

// integrityEvidencePresent is true unless the state file is verifiably absent.
func integrityEvidencePresent(ledgerPath string) bool {
	_, err := os.Lstat(IntegrityStatePath(ledgerPath))
	return !errors.Is(err, fs.ErrNotExist)
}

// IntegrityActivated reports whether this ledger is subject to integrity
// enforcement: the marker says so, or activation state exists beside it.
func (d *DurableSink) IntegrityActivated() bool { return d.snap.Load().integrityOn }

// IntegrityIdentity returns the identities bound into the marker.
func (d *DurableSink) IntegrityIdentity() (ledgerID, activationID string, ok bool) {
	d.mkMu.Lock()
	defer d.mkMu.Unlock()
	if d.mk.Integrity == nil {
		return "", "", false
	}
	return d.mk.Integrity.LedgerID, d.mk.Integrity.ActivationID, true
}

// ErrIntegrityIdentity: the marker is bound to another activation.
var ErrIntegrityIdentity = errors.New("audit: the marker is bound to another integrity activation")

// MarkIntegrityActivated durably moves the marker to the activated format. The
// writer is restricted first. It is idempotent for the same identities and there
// is no way back.
func (d *DurableSink) MarkIntegrityActivated(ledgerID, activationID [16]byte) error {
	want := markerIntegrity{LedgerID: hex.EncodeToString(ledgerID[:]), ActivationID: hex.EncodeToString(activationID[:])}
	if l, a, ok := d.IntegrityIdentity(); ok {
		if l != want.LedgerID || a != want.ActivationID {
			return ErrIntegrityIdentity
		}
		return nil
	}
	d.SetIntegrity(IntegrityGate{Block: "integrity activation in progress"})
	return d.updateMarker(func(m *stateMarker) bool {
		m.Format, m.Integrity = markerFormatActivated, &want
		return true
	})
}

//go:build unix

package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Explicit initialization and legacy adoption (H2-C-R2, revised OD-C1). A normal writer start NEVER creates or
// trusts state: without a marker it refuses (ErrAuditNotInitialized). These two operations are the only ways a
// marker comes into existence, and each ends in exactly one atomic marker publication with lifecycle "clean".
// Neither can distinguish a genuinely new or legacy installation from one whose complete state was destroyed or
// restored by an attacker: that needs an external trust anchor (G025).

var (
	// ErrAuditAlreadyInitialized: a state marker exists; initialization and adoption never overwrite it.
	ErrAuditAlreadyInitialized = errors.New("audit: the state is already initialized")
	// ErrAuditUnexpectedState: pre-existing ledger content or evidence contradicts the requested operation.
	ErrAuditUnexpectedState = errors.New("audit: unexpected pre-existing audit state")
	// ErrAdoptionRefused: the legacy ledger or the operator's confirmation does not satisfy adoption.
	ErrAdoptionRefused = errors.New("audit: legacy adoption refused")
)

// AdoptRequest is the operator's explicit confirmation of a legacy ledger's provenance: the record count and
// tip hash they obtained independently (for example with the compatibility scanner).
type AdoptRequest struct {
	ConfirmProvenance bool
	ExpectedRecords   uint64
	ExpectedTipHash   string
}

type adoptOptions struct {
	euid func() int // test seam; nil means os.Geteuid
	open openOptions
}

// InitializeLedger explicitly initializes a NEW audit state at path. It refuses if a marker exists, the ledger
// holds any byte, or torn-tail evidence exists. An empty ledger without a marker (an interrupted
// initialization) is completed. The caller must own the state directory (the ordinary directory policy).
func InitializeLedger(path string) error { return initializeLedger(path, openOptions{}) }

// precheck refuses, before anything is created, a state that initialization or adoption must not touch.
func precheck(h *dirHandle, name string) (ledgerExists bool, size int64, err error) {
	if _, e := h.statAt(stateFileName); e == nil {
		return false, 0, ErrAuditAlreadyInitialized
	} else if !errors.Is(e, unix.ENOENT) {
		return false, 0, fmt.Errorf("%w: %v", ErrAuditMarker, e)
	}
	n, e := countEvidence(h)
	if e != nil {
		return false, 0, e
	}
	if n > 0 {
		return false, 0, fmt.Errorf("%w: torn-tail evidence exists, so this state was initialized before", ErrAuditUnexpectedState)
	}
	st, e := h.statAt(name)
	if errors.Is(e, unix.ENOENT) {
		return false, 0, nil
	}
	if e != nil {
		return false, 0, fmt.Errorf("%w: %v", ErrAuditUnsafePath, e)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG { // #nosec G115 -- mode bits
		return false, 0, fmt.Errorf("%w: the ledger path is not a regular file", ErrAuditUnsafePath)
	}
	return true, st.Size, nil
}

// freshIDs draws the initialization and first lifecycle identities.
func freshIDs(rd func([]byte) (int, error)) (initID, lifeID string, err error) {
	d := &DurableSink{rand: rd}
	if initID, err = d.newIncidentID(nil); err != nil {
		return "", "", err
	}
	lifeID, err = d.newIncidentID(&stateMarker{Init: markerInit{ID: initID}})
	return initID, lifeID, err
}

func publishNewMarker(h *dirHandle, m stateMarker) error {
	if err := validateMarker(m); err != nil {
		return err
	}
	raw := encodeMarker(m)
	if err := publishMarker(h, nil, raw); err != nil {
		return err
	}
	return verifyPublished(h, raw)
}

func initializeLedger(path string, o openOptions) error {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if err := checkStateDir(dir); err != nil {
		return err
	}
	h, err := openDirHandle(dir)
	if err != nil {
		return err
	}
	defer h.close()
	h.fault = o.fsFault
	if _, size, err := precheck(h, name); err != nil {
		return err
	} else if size > 0 {
		return fmt.Errorf("%w: the ledger already has content; use legacy adoption", ErrAuditUnexpectedState)
	}
	lock, lockID, err := acquireOwnershipAt(h)
	if err != nil {
		return err
	}
	defer releaseOwnership(lock)
	exists, size, err := precheck(h, name) // again, under the lock
	if err != nil {
		return err
	}
	if size > 0 {
		return fmt.Errorf("%w: the ledger already has content", ErrAuditUnexpectedState)
	}
	initID, lifeID, err := freshIDs(o.rand)
	if err != nil {
		return err
	}
	f, id, err := openLedgerAt(h, name, !exists)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("audit: initial ledger not durable: %w", err)
	}
	if err := h.syncDir(); err != nil {
		return fmt.Errorf("audit: initial ledger directory entry not durable: %w", err)
	}
	if err := newOwnerGuard(h, name, lockID).verify(f, id, lock, 0); err != nil {
		return err
	}
	return publishNewMarker(h, stateMarker{Format: markerFormat, Init: markerInit{ID: initID, Method: initFresh},
		Ledger: markerLedger{Dev: id.dev, Ino: id.ino}, Schema: markerSchema{Version: 1, Activation: "none"},
		Checkpoint: markerCheckpoint{Seq: 0, Hash: zeroHash}, Lifecycle: markerLifecycle{ID: lifeID, Epoch: 0, State: lifeClean}})
}

// AdoptLegacyLedger is the explicit, root-only, offline adoption of a ledger written before the state marker
// existed. It verifies the whole chain, refuses torn or invalid records, v2 records, any reserved audit_ record
// or evidence (signs of an earlier initialization), requires the operator-confirmed record count and tip hash,
// preserves every ledger byte and publishes the marker durably. It can never replace an existing marker, so it
// cannot reset an incident through this path. (Deleting the marker first is not detectable locally: G025.)
func AdoptLegacyLedger(path string, req AdoptRequest) error {
	return adoptLegacyLedger(path, req, adoptOptions{})
}

func adoptLegacyLedger(path string, req AdoptRequest, o adoptOptions) error {
	euid := o.euid
	if euid == nil {
		euid = os.Geteuid
	}
	if euid() != 0 {
		return ErrNotAuthorized
	}
	if !req.ConfirmProvenance || req.ExpectedRecords == 0 || !isLowerHex(req.ExpectedTipHash, 64) {
		return fmt.Errorf("%w: provenance confirmation with the expected record count and tip hash is required", ErrAdoptionRefused)
	}
	dir, name := filepath.Dir(path), filepath.Base(path)
	h, err := openDirHandle(dir) // never creates the directory
	if err != nil {
		return err
	}
	defer h.close()
	h.fault = o.open.fsFault
	if _, size, err := precheck(h, name); err != nil {
		return err
	} else if size == 0 {
		return fmt.Errorf("%w: there is no ledger content to adopt", ErrAdoptionRefused)
	}
	lock, lockID, err := acquireOwnershipAt(h)
	if err != nil {
		return err
	}
	defer releaseOwnership(lock)
	if _, size, err := precheck(h, name); err != nil || size == 0 {
		return fmt.Errorf("%w: state changed: %v", ErrAdoptionRefused, err)
	}
	f, id, err := openLedgerAt(h, name, false)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	reserved := false
	good, cst, err := scanChain(f, chainState{}, MaxRecordBytes, func(rec Record, _ []byte, _ int64) error {
		reserved = reserved || isReservedKind(rec.Event)
		return nil
	})
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrAdoptionRefused, err)
	case good != fi.Size():
		return fmt.Errorf("%w: the ledger has a torn tail", ErrAdoptionRefused)
	case cst.ver != schemaV1:
		return fmt.Errorf("%w: only a v1 ledger is legacy", ErrAdoptionRefused)
	case reserved:
		return fmt.Errorf("%w: the ledger holds reserved audit_ records", ErrAdoptionRefused)
	case cst.seq != req.ExpectedRecords || hexLower(cst.prev) != req.ExpectedTipHash:
		return fmt.Errorf("%w: the ledger does not match the confirmed record count and tip hash", ErrAdoptionRefused)
	}
	initID, lifeID, err := freshIDs(o.open.rand)
	if err != nil {
		return err
	}
	if err := newOwnerGuard(h, name, lockID).verify(f, id, lock, good); err != nil {
		return err
	}
	return publishNewMarker(h, stateMarker{Format: markerFormat,
		Init:   markerInit{ID: initID, Method: initAdopted, AdoptedSeq: cst.seq},
		Ledger: markerLedger{Dev: id.dev, Ino: id.ino}, Schema: markerSchema{Version: 1, Activation: "none"},
		Checkpoint: markerCheckpoint{Seq: cst.seq, Hash: req.ExpectedTipHash}, Lifecycle: markerLifecycle{ID: lifeID, Epoch: 0, State: lifeClean}})
}

//go:build unix

package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Durable audit state (H2-C): ONE strict-JSON marker file `audit.state` in the state directory binds the
// initialized ledger (identity + chain checkpoint), the schema state and the incident lifecycle. See
// docs/design/audit-writer-concurrency-design.md (H2-C addendum). The marker is UNKEYED: it detects accident
// and corruption, not an attacker who rewrites marker and ledger together (G025).
const (
	stateFileName    = "audit.state"
	stateTmpName     = "audit.state.tmp"
	tailTmpName      = "audit.tail.tmp"
	evidencePrefix   = "audit.tail."
	evidenceSuffix   = ".evidence"
	maxMarkerBytes   = 4 << 10
	maxEvidenceBytes = 32 << 10
	maxEvidenceFiles = 32
	markerFormat     = 2 // format 1 (unreleased development format) is rejected, never reinterpreted

	initFresh             = "fresh"
	initAdopted           = "adopted"
	lifeActive            = "active"
	lifeClean             = "clean"
	reasonRegistryVersion = 1
	zeroHash              = "0000000000000000000000000000000000000000000000000000000000000000"

	incOpen          = "open"
	incUnrecoverable = "unrecoverable"
	sevDegraded      = "degraded"
	sevBroken        = "broken"
)

var (
	ErrAuditMarker          = errors.New("audit: state marker is invalid, unreadable or was changed behind the writer")
	ErrAuditMissingLedger   = errors.New("audit: the ledger was initialized but is missing; it is not recreated")
	ErrAuditLedgerReplaced  = errors.New("audit: the ledger is not the file the state marker is bound to")
	ErrAuditLedgerTruncated = errors.New("audit: the ledger is shorter than, or differs from, its recorded checkpoint")
	ErrAuditSchema          = errors.New("audit: schema marker and ledger are inconsistent or unsupported")
	ErrAuditUnrecoverable   = errors.New("audit: an unrecoverable incident is recorded; the ledger is not opened")
	ErrAuditEvidence        = errors.New("audit: torn-tail evidence could not be preserved; nothing was truncated")

	// ErrAuditNotInitialized / ErrAuditNeedsStartup: the offline acknowledgment preflight refuses and mutates nothing.
	ErrAuditNotInitialized = errors.New("audit: no initialized audit state here")
	ErrLifecycleMismatch   = errors.New("audit: the writer lifecycle is not the one named in the request")
	ErrAuditNeedsStartup   = errors.New("audit: the ledger needs a normal writer start first (torn tail or pending activation)")

	// errCrash is the fault-injection sentinel: a fault hook returning it stops the operation at that step
	// leaving the disk exactly as a crash at that boundary would (no cleanup). Production never produces it.
	errCrash = errors.New("simulated crash")
)

// incidentReasons is the CLOSED, versioned registry of reason codes that may appear in incident metadata and
// in recovery records. Anything else is rejected when a marker is decoded.
var incidentReasons = map[ReasonCode]bool{
	ReasonWriteFailed: true, ReasonShortWrite: true, ReasonSyncFailed: true, ReasonInvalidWriteCount: true,
	ReasonRollbackFailed: true, ReasonPostSyncInterference: true, ReasonInterference: true, ReasonWriterBroken: true,
	ReasonWriterFailure: true, ReasonClosed: true, ReasonEncode: true, ReasonDeadline: true, ReasonCancelled: true,
	ReasonQueueFull: true, ReasonQueueOverflow: true, ReasonClosing: true, ReasonUnclassified: true,
	ReasonWrongClass: true, ReasonPayloadTooLarge: true, ReasonSeqExhausted: true, ReasonNotRunning: true,
	ReasonDeadlineExpired: true, ReasonMarkerPersist: true, ReasonIDUnavailable: true, ReasonTornTail: true, ReasonUnclean: true,
}

type markerInit struct {
	ID         string `json:"id"`
	Method     string `json:"method"` // fresh | adopted
	AdoptedSeq uint64 `json:"adopted_seq,omitempty"`
}
type markerLedger struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// markerLifecycle is the writer lifecycle, separate from incident severity.
type markerLifecycle struct {
	ID    string `json:"id"`
	Epoch uint64 `json:"epoch"`
	State string `json:"state"` // active | clean
}
type markerAck struct {
	Incident  string     `json:"incident"`
	Lifecycle string     `json:"lifecycle"`
	Reason    ReasonCode `json:"reason"`
	Severity  string     `json:"severity"`
	AfterSeq  uint64     `json:"after_seq"`
	AckSeq    uint64     `json:"ack_seq"`
}
type markerSchema struct {
	Version    int    `json:"version"`
	Activation string `json:"activation"` // none | pending | done
}
type markerCheckpoint struct {
	Seq  uint64 `json:"seq"`
	Hash string `json:"hash"`
}
type markerIncident struct {
	ID       string     `json:"id"`
	State    string     `json:"state"`
	Severity string     `json:"severity"`
	Reason   ReasonCode `json:"reason"`
	Registry int        `json:"registry"`
	// Lifecycle is the identity of the writer lifecycle in which the incident was recorded.
	Lifecycle string `json:"lifecycle"`
	// AfterSeq is the committed ledger sequence when the incident was recorded: only a later acknowledgment
	// record can belong to this incident (0/absent: unknown).
	AfterSeq uint64 `json:"after_seq,omitempty"`
	// Recovery binds a torn-tail recovery to its preserved evidence.
	Recovery *markerRecovery `json:"recovery,omitempty"`
}
type markerRecovery struct {
	Offset  uint64 `json:"offset"`
	Length  uint64 `json:"length"`
	Sha256  string `json:"sha256"`
	PrevSeq uint64 `json:"prev_seq"`
}
type stateMarker struct {
	Format     int              `json:"format"`
	Init       markerInit       `json:"init"`
	Ledger     markerLedger     `json:"ledger"`
	Schema     markerSchema     `json:"schema"`
	Checkpoint markerCheckpoint `json:"checkpoint"`
	Lifecycle  markerLifecycle  `json:"lifecycle"`
	Incident   *markerIncident  `json:"incident,omitempty"`
	LastAck    *markerAck       `json:"last_ack,omitempty"`
	// Integrity is present exactly in format 3: external integrity enforcement was activated.
	Integrity *markerIntegrity `json:"integrity,omitempty"`
	Check     string           `json:"check"`
}

// markerFormatActivated marks an activated installation. Binaries that know only
// markerFormat refuse it.
const markerFormatActivated = 3

type markerIntegrity struct {
	LedgerID     string `json:"ledger_id"`
	ActivationID string `json:"activation_id"`
}

func markerCheck(body []byte) string {
	h := sha256.New()
	h.Write([]byte("dso-audit-state-v1\x00"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// encodeMarker returns the canonical encoding; check is computed over the canonical encoding with check="".
func encodeMarker(m stateMarker) []byte {
	m.Check = ""
	body, _ := json.Marshal(m) // plain structs of strings/ints: cannot fail
	m.Check = markerCheck(body)
	out, _ := json.Marshal(m)
	return out
}

func validateMarker(m stateMarker) error {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: "+f, append([]any{ErrAuditMarker}, a...)...) }
	switch {
	case m.Format == markerFormat && m.Integrity == nil:
	case m.Format == markerFormatActivated && m.Integrity != nil:
		if !isLowerHex(m.Integrity.LedgerID, 32) || !isLowerHex(m.Integrity.ActivationID, 32) {
			return bad("invalid integrity identity")
		}
	default:
		return bad("unsupported format %d", m.Format)
	}
	if !isLowerHex(m.Init.ID, 32) || (m.Init.Method != initFresh && m.Init.Method != initAdopted) ||
		(m.Init.Method == initFresh && m.Init.AdoptedSeq != 0) || (m.Init.Method == initAdopted && m.Init.AdoptedSeq == 0) {
		return bad("invalid initialization identity")
	}
	if l := m.Lifecycle; !isLowerHex(l.ID, 32) || (l.State != lifeActive && l.State != lifeClean) ||
		(l.Epoch == 0 && l.State != lifeClean) || l.ID == m.Init.ID {
		return bad("invalid lifecycle")
	}
	switch s := m.Schema; {
	case s.Version == 1 && s.Activation == "none":
	case s.Version == 2 && (s.Activation == "pending" || s.Activation == "done"):
	default:
		return fmt.Errorf("%w: schema %d/%q", ErrAuditSchema, s.Version, s.Activation)
	}
	if !isLowerHex(m.Checkpoint.Hash, 2*sha256.Size) || (m.Checkpoint.Seq == 0) != (m.Checkpoint.Hash == zeroHash) {
		return bad("invalid checkpoint")
	}
	if a := m.LastAck; a != nil {
		if !isLowerHex(a.Incident, 32) || !isLowerHex(a.Lifecycle, 32) || !incidentReasons[a.Reason] ||
			(a.Severity != sevDegraded && a.Severity != sevBroken) || a.AckSeq == 0 || a.AckSeq <= a.AfterSeq {
			return bad("invalid last_ack")
		}
	}
	if i := m.Incident; i != nil {
		if i.Registry != reasonRegistryVersion || !incidentReasons[i.Reason] {
			return bad("reason code outside the closed registry")
		}
		if i.Severity != sevDegraded && i.Severity != sevBroken {
			return bad("invalid incident severity")
		}
		switch i.State {
		case incOpen:
			if !isLowerHex(i.ID, 32) {
				return bad("an open incident needs a valid identity")
			}
		case incUnrecoverable:
			if i.ID != "" && !isLowerHex(i.ID, 32) {
				return bad("invalid incident identity")
			}
		default:
			return bad("invalid incident state")
		}
		if r := i.Recovery; r != nil && (r.Length == 0 || r.Length > MaxRecordBytes || !isLowerHex(r.Sha256, 64)) {
			return bad("invalid recovery binding")
		}
		if !isLowerHex(i.Lifecycle, 32) {
			return bad("invalid incident lifecycle")
		}
		if i.ID != "" && m.LastAck != nil && i.ID == m.LastAck.Incident {
			return bad("incident identity equals the last acknowledged incident")
		}
	}
	return nil
}

func strictKeys(raw map[string]json.RawMessage, required, optional []string) error {
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
		if _, ok := raw[k]; !ok {
			return fmt.Errorf("%w: missing %s", ErrAuditMarker, k)
		}
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range raw {
		if !allowed[k] {
			return fmt.Errorf("%w: unknown field", ErrAuditMarker)
		}
	}
	return nil
}

func rawString(v json.RawMessage) (string, error) {
	if len(v) == 0 || v[0] != '"' {
		return "", fmt.Errorf("%w: not a string", ErrAuditMarker)
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return "", fmt.Errorf("%w: not a string", ErrAuditMarker)
	}
	return s, nil
}

func rawUint(v json.RawMessage) (uint64, error) {
	n, err := strconv.ParseUint(string(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: not an unsigned integer", ErrAuditMarker)
	}
	return n, nil
}

func subObject(raw map[string]json.RawMessage, key string, required, optional []string) (map[string]json.RawMessage, error) {
	o, err := parseObject(raw[key])
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrAuditMarker, key, err)
	}
	return o, strictKeys(o, required, optional)
}

// decodeMarker is the strict marker decoder (shared parseObject), then semantic validation, then a
// canonical-form check: the input must equal the canonical re-encoding byte for byte (which also verifies check).
func decodeMarker(b []byte) (stateMarker, error) {
	var m stateMarker
	if len(b) > maxMarkerBytes {
		return m, fmt.Errorf("%w: larger than %d bytes", ErrAuditMarker, maxMarkerBytes)
	}
	raw, err := parseObject(b)
	if err != nil {
		return m, fmt.Errorf("%w: %v", ErrAuditMarker, err)
	}
	required := []string{"format", "init", "ledger", "schema", "checkpoint", "lifecycle", "check"}
	switch v, ok := raw["format"]; {
	case ok && string(v) == strconv.Itoa(markerFormat):
	case ok && string(v) == strconv.Itoa(markerFormatActivated):
		required = append(required, "integrity")
	default:
		return m, fmt.Errorf("%w: unsupported marker format", ErrAuditMarker)
	}
	if err := strictKeys(raw, required, []string{"incident", "last_ack"}); err != nil {
		return m, err
	}
	var u uint64
	if u, err = rawUint(raw["format"]); err != nil {
		return m, err
	}
	m.Format = int(u) // #nosec G115 -- validated below
	if m.Check, err = rawString(raw["check"]); err != nil {
		return m, err
	}
	in, err := subObject(raw, "init", []string{"id", "method"}, []string{"adopted_seq"})
	if err != nil {
		return m, err
	}
	if m.Init.ID, err = rawString(in["id"]); err != nil {
		return m, err
	}
	if m.Init.Method, err = rawString(in["method"]); err != nil {
		return m, err
	}
	if v, ok := in["adopted_seq"]; ok {
		if m.Init.AdoptedSeq, err = rawUint(v); err != nil {
			return m, err
		}
	}
	li, err := subObject(raw, "lifecycle", []string{"id", "epoch", "state"}, nil)
	if err != nil {
		return m, err
	}
	var le1, le2, le3 error
	m.Lifecycle.ID, le1 = rawString(li["id"])
	m.Lifecycle.Epoch, le2 = rawUint(li["epoch"])
	m.Lifecycle.State, le3 = rawString(li["state"])
	if le1 != nil || le2 != nil || le3 != nil {
		return m, fmt.Errorf("%w: lifecycle field type", ErrAuditMarker)
	}
	if _, ok := raw["last_ack"]; ok {
		ao, err := subObject(raw, "last_ack", []string{"incident", "lifecycle", "reason", "severity", "after_seq", "ack_seq"}, nil)
		if err != nil {
			return m, err
		}
		var a markerAck
		var rs string
		var e1, e2, e3, e4, e5, e6 error
		a.Incident, e1 = rawString(ao["incident"])
		a.Lifecycle, e2 = rawString(ao["lifecycle"])
		rs, e3 = rawString(ao["reason"])
		a.Severity, e4 = rawString(ao["severity"])
		a.AfterSeq, e5 = rawUint(ao["after_seq"])
		a.AckSeq, e6 = rawUint(ao["ack_seq"])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
			return m, fmt.Errorf("%w: last_ack field type", ErrAuditMarker)
		}
		a.Reason = ReasonCode(rs)
		m.LastAck = &a
	}
	if _, ok := raw["integrity"]; ok {
		io, err := subObject(raw, "integrity", []string{"ledger_id", "activation_id"}, nil)
		if err != nil {
			return m, err
		}
		var in markerIntegrity
		var e1, e2 error
		in.LedgerID, e1 = rawString(io["ledger_id"])
		in.ActivationID, e2 = rawString(io["activation_id"])
		if e1 != nil || e2 != nil {
			return m, fmt.Errorf("%w: integrity field type", ErrAuditMarker)
		}
		m.Integrity = &in
	}
	lo, err := subObject(raw, "ledger", []string{"dev", "ino"}, nil)
	if err != nil {
		return m, err
	}
	if m.Ledger.Dev, err = rawUint(lo["dev"]); err != nil {
		return m, err
	}
	if m.Ledger.Ino, err = rawUint(lo["ino"]); err != nil {
		return m, err
	}
	so, err := subObject(raw, "schema", []string{"version", "activation"}, nil)
	if err != nil {
		return m, err
	}
	if u, err = rawUint(so["version"]); err != nil {
		return m, err
	}
	m.Schema.Version = int(u) // #nosec G115 -- validated below
	if m.Schema.Activation, err = rawString(so["activation"]); err != nil {
		return m, err
	}
	co, err := subObject(raw, "checkpoint", []string{"seq", "hash"}, nil)
	if err != nil {
		return m, err
	}
	if m.Checkpoint.Seq, err = rawUint(co["seq"]); err != nil {
		return m, err
	}
	if m.Checkpoint.Hash, err = rawString(co["hash"]); err != nil {
		return m, err
	}
	if v, ok := raw["incident"]; ok {
		io_, err := subObject(raw, "incident", []string{"id", "state", "severity", "reason", "registry", "lifecycle"}, []string{"after_seq", "recovery"})
		_ = v
		if err != nil {
			return m, err
		}
		var inc markerIncident
		if inc.ID, err = rawString(io_["id"]); err != nil {
			return m, err
		}
		if inc.State, err = rawString(io_["state"]); err != nil {
			return m, err
		}
		if inc.Severity, err = rawString(io_["severity"]); err != nil {
			return m, err
		}
		rs, err := rawString(io_["reason"])
		if err != nil {
			return m, err
		}
		inc.Reason = ReasonCode(rs)
		if u, err = rawUint(io_["registry"]); err != nil {
			return m, err
		}
		inc.Registry = int(u) // #nosec G115 -- validated below
		if inc.Lifecycle, err = rawString(io_["lifecycle"]); err != nil {
			return m, err
		}
		if v, ok := io_["after_seq"]; ok {
			if inc.AfterSeq, err = rawUint(v); err != nil {
				return m, err
			}
		}
		if _, ok := io_["recovery"]; ok {
			ro, err := subObject(io_, "recovery", []string{"offset", "length", "sha256", "prev_seq"}, nil)
			if err != nil {
				return m, err
			}
			var r markerRecovery
			var e1, e2, e3, e4 error
			r.Offset, e1 = rawUint(ro["offset"])
			r.Length, e2 = rawUint(ro["length"])
			r.Sha256, e3 = rawString(ro["sha256"])
			r.PrevSeq, e4 = rawUint(ro["prev_seq"])
			if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
				return m, fmt.Errorf("%w: recovery field type", ErrAuditMarker)
			}
			inc.Recovery = &r
		}
		m.Incident = &inc
	}
	if err := validateMarker(m); err != nil {
		return m, err
	}
	if !bytes.Equal(encodeMarker(m), b) {
		return m, fmt.Errorf("%w: not canonical or checksum mismatch", ErrAuditMarker)
	}
	return m, nil
}

// ---- file operations relative to the retained directory descriptor --------------------------------

// phaseErr names the step of an atomic publication that failed. A "fsync_dir" failure means the rename was
// performed but is NOT verified durable: it must never be reported as a completed transition.
type phaseErr struct {
	phase string
	err   error
}

func (e *phaseErr) Error() string { return "audit state " + e.phase + ": " + e.err.Error() }
func (e *phaseErr) Unwrap() error { return e.err }

func (h *dirHandle) hit(step string) error {
	if h.fault != nil {
		return h.fault(step)
	}
	return nil
}

func (h *dirHandle) syncDir() error {
	if err := h.hit("fsync_dir"); err != nil {
		return &phaseErr{"fsync_dir", err}
	}
	if err := unix.Fsync(int(h.f.Fd())); err != nil { // #nosec G115 -- small fd
		return &phaseErr{"fsync_dir", err}
	}
	return nil
}

// readSmall reads a regular, singly linked, owner-only file of at most max bytes (ENOENT => os.ErrNotExist).
func (h *dirHandle) readSmall(name string, max int) ([]byte, error) {
	if err := h.hit("read"); err != nil {
		return nil, err
	}
	f, err := h.openAt(name, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if _, err := requireOwnedRegular(f, filepath.Join(h.path, name)); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrAuditMarker, name, max)
	}
	return b, nil
}

// removeStale removes a leftover temporary file of this package (regular, owner-only) if it exists.
func (h *dirHandle) removeStale(name string) error {
	st, err := h.statAt(name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) { // #nosec G115 -- uid fits
		return fmt.Errorf("%w: unexpected object %s in the state directory", ErrAuditUnsafePath, name)
	}
	if err := unix.Unlinkat(int(h.f.Fd()), name, 0); err != nil { // #nosec G115 -- small fd
		return err
	}
	return h.syncDir()
}

// writeAtomic publishes data as name: temp (O_EXCL, 0600) -> write -> fsync(file) -> rename -> fsync(dir).
// A failure leaves the previous content of name intact up to the rename; errCrash skips cleanup.
func (h *dirHandle) writeAtomic(name, tmp string, data []byte) error {
	fail := func(phase string, err error) error {
		if !errors.Is(err, errCrash) {
			_ = unix.Unlinkat(int(h.f.Fd()), tmp, 0) // #nosec G115 -- small fd; best effort, tmp holds only new content
		}
		return &phaseErr{phase, err}
	}
	if err := h.hit("create_tmp"); err != nil {
		return &phaseErr{"create_tmp", err}
	}
	if err := h.removeStale(tmp); err != nil {
		return &phaseErr{"create_tmp", err}
	}
	f, err := h.openAt(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return &phaseErr{"create_tmp", err}
	}
	if err := h.hit("write_tmp"); err != nil {
		_ = f.Close()
		return fail("write_tmp", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fail("write_tmp", err)
	}
	if err := h.hit("fsync_tmp"); err != nil {
		_ = f.Close()
		return fail("fsync_tmp", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fail("fsync_tmp", err)
	}
	if err := f.Close(); err != nil {
		return fail("close_tmp", err)
	}
	if err := h.hit("rename"); err != nil {
		return fail("rename", err)
	}
	if err := h.verify(); err != nil { // the directory must still be the one we hold
		return fail("rename", err)
	}
	if err := unix.Renameat(int(h.f.Fd()), tmp, int(h.f.Fd()), name); err != nil { // #nosec G115 -- small fd
		return fail("rename", err)
	}
	return h.syncDir()
}

func isDirSyncFailure(err error) bool {
	var pe *phaseErr
	return errors.As(err, &pe) && pe.phase == "fsync_dir"
}

// verifyPublished re-reads the marker after a publication and requires the exact published bytes.
func verifyPublished(h *dirHandle, raw []byte) error {
	cur, err := h.readSmall(stateFileName, maxMarkerBytes)
	if err != nil || !bytes.Equal(cur, raw) {
		return fmt.Errorf("%w: the published marker does not verify", ErrAuditMarker)
	}
	return nil
}

// loadMarker returns the decoded marker and its exact bytes; (nil, nil, nil) when no marker exists.
func loadMarker(h *dirHandle) (*stateMarker, []byte, error) {
	b, err := h.readSmall(stateFileName, maxMarkerBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrAuditMarker, err)
	}
	m, err := decodeMarker(b)
	if err != nil {
		return nil, nil, err
	}
	return &m, b, nil
}

// ---- torn-tail evidence ----------------------------------------------------------------------------

type tailEvidence struct {
	Format   int    `json:"format"`
	Kind     string `json:"kind"`
	Dev      uint64 `json:"dev"`
	Ino      uint64 `json:"ino"`
	Offset   uint64 `json:"offset"`
	Length   uint64 `json:"length"`
	Sha256   string `json:"sha256"`
	PrevSeq  uint64 `json:"prev_seq"`
	PrevHash string `json:"prev_hash"`
	Data     string `json:"data"`
}

func buildEvidence(id fileID, offset int64, tail []byte, prevSeq uint64, prevHash string) (name string, body []byte) {
	sum := sha256.Sum256(tail)
	ev := tailEvidence{Format: 1, Kind: "torn_tail", Dev: id.dev, Ino: id.ino, Offset: uint64(offset), Length: uint64(len(tail)), // #nosec G115 -- non-negative
		Sha256: hex.EncodeToString(sum[:]), PrevSeq: prevSeq, PrevHash: prevHash, Data: base64.StdEncoding.EncodeToString(tail)}
	body, _ = json.Marshal(ev)
	return fmt.Sprintf("%s%d.%s%s", evidencePrefix, prevSeq, ev.Sha256[:16], evidenceSuffix), body
}

// decodeEvidence is the strict evidence decoder (shared parseObject). It returns the preserved bytes.
func decodeEvidence(b []byte) (tailEvidence, []byte, error) {
	var ev tailEvidence
	bad := func(m string) (tailEvidence, []byte, error) {
		return ev, nil, fmt.Errorf("%w: evidence: %s", ErrAuditEvidence, m)
	}
	if len(b) > maxEvidenceBytes {
		return bad("too large")
	}
	raw, err := parseObject(b)
	if err != nil {
		return bad(err.Error())
	}
	if err := strictKeys(raw, []string{"format", "kind", "dev", "ino", "offset", "length", "sha256", "prev_seq", "prev_hash", "data"}, nil); err != nil {
		return bad("keys")
	}
	var e1, e2, e3, e4, e5, e6, e7, e8, e9 error
	var f uint64
	f, e1 = rawUint(raw["format"])
	ev.Format = int(f) // #nosec G115 -- checked below
	ev.Kind, e2 = rawString(raw["kind"])
	ev.Dev, e3 = rawUint(raw["dev"])
	ev.Ino, e4 = rawUint(raw["ino"])
	ev.Offset, e5 = rawUint(raw["offset"])
	ev.Length, e6 = rawUint(raw["length"])
	ev.Sha256, e7 = rawString(raw["sha256"])
	ev.PrevSeq, e8 = rawUint(raw["prev_seq"])
	ev.PrevHash, e9 = rawString(raw["prev_hash"])
	for _, e := range []error{e1, e2, e3, e4, e5, e6, e7, e8, e9} {
		if e != nil {
			return bad("field type")
		}
	}
	data, e := rawString(raw["data"])
	if e != nil || ev.Format != 1 || ev.Kind != "torn_tail" || !isLowerHex(ev.Sha256, 64) || !isLowerHex(ev.PrevHash, 64) {
		return bad("invalid field")
	}
	ev.Data = data
	tail, e := base64.StdEncoding.DecodeString(data)
	sum := sha256.Sum256(tail)
	if e != nil || uint64(len(tail)) != ev.Length || ev.Length == 0 || ev.Length > MaxRecordBytes || hex.EncodeToString(sum[:]) != ev.Sha256 { // #nosec G115 -- len >= 0
		return bad("length or hash mismatch")
	}
	return ev, tail, nil
}

func countEvidence(h *dirHandle) (int, error) {
	if _, err := h.f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	names, err := h.f.Readdirnames(-1)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, nm := range names {
		if strings.HasPrefix(nm, evidencePrefix) && strings.HasSuffix(nm, evidenceSuffix) {
			n++
		}
	}
	return n, nil
}

// preserveTail durably publishes the evidence for the torn tail [good,size) and verifies it by reading it
// back. An identical existing evidence file is accepted (idempotent resume); a same-name different file or a
// full quota refuses (the caller must not truncate).
func preserveTail(h *dirHandle, f io.ReaderAt, id fileID, good, size int64, st chainState) (markerRecovery, error) {
	n := size - good
	if n <= 0 || n > MaxRecordBytes {
		return markerRecovery{}, fmt.Errorf("%w: tail of %d bytes", ErrAuditEvidence, n)
	}
	tail := make([]byte, n)
	if _, err := f.ReadAt(tail, good); err != nil {
		return markerRecovery{}, fmt.Errorf("%w: reading the tail: %v", ErrAuditEvidence, err)
	}
	name, body := buildEvidence(id, good, tail, st.seq, hexLower(st.prev))
	existing, err := h.readSmall(name, maxEvidenceBytes)
	switch {
	case err == nil:
		if !bytes.Equal(existing, body) {
			return markerRecovery{}, fmt.Errorf("%w: %s exists with different content", ErrAuditEvidence, name)
		}
	case errors.Is(err, os.ErrNotExist):
		cnt, cerr := countEvidence(h)
		if cerr != nil {
			return markerRecovery{}, fmt.Errorf("%w: %v", ErrAuditEvidence, cerr)
		}
		if cnt >= maxEvidenceFiles {
			return markerRecovery{}, fmt.Errorf("%w: %d evidence files already exist (retention is an operator decision)", ErrAuditEvidence, cnt)
		}
		if werr := h.writeAtomic(name, tailTmpName, body); werr != nil {
			return markerRecovery{}, fmt.Errorf("%w: %v", ErrAuditEvidence, werr)
		}
	default:
		return markerRecovery{}, fmt.Errorf("%w: %v", ErrAuditEvidence, err)
	}
	back, err := h.readSmall(name, maxEvidenceBytes) // verify publication
	if err != nil || !bytes.Equal(back, body) {
		return markerRecovery{}, fmt.Errorf("%w: published evidence does not verify", ErrAuditEvidence)
	}
	if _, _, err := decodeEvidence(back); err != nil {
		return markerRecovery{}, err
	}
	sum := sha256.Sum256(tail)
	return markerRecovery{Offset: uint64(good), Length: uint64(n), Sha256: hex.EncodeToString(sum[:]), PrevSeq: st.seq}, nil // #nosec G115 -- non-negative
}

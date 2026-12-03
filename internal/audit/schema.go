package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Versioned audit record format (H2-B).
//
//   - v1: the historical record. No "version" key. Hash domain "dso-audit-v1". Unchanged, byte for byte.
//   - v2: adds version, class, operation_id, incident_id and reason_code, all covered by the hash. Hash
//     domain "dso-audit-v2".
//
// One ledger is one chain: v1* then (optionally) one explicit activation record then v2*. The sequence and
// previous-hash chain continues across the activation. Historical records are never rewritten. Both
// versions use the same unkeyed SHA-256 chain: tamper-evident for the records present, NOT authenticated
// (a party able to rewrite the whole file can rebuild a valid chain; keyed integrity is G025).
const (
	// MaxRecordBytes bounds one encoded ledger line INCLUDING its newline. The writer refuses a larger record
	// before touching the file; every reader treats a longer line as corruption (never as a torn tail) and
	// never buffers more than this per line.
	MaxRecordBytes = 16 << 10

	// ActivationEvent is the Event of the explicit v2 activation record.
	ActivationEvent  = "audit_schema_activation"
	activationStatus = "activated"
	activationUser   = "system"

	// AckEvent is the ledger record written when a root operator acknowledges an incident (H2-C).
	AckEvent  = "audit_incident_acknowledged"
	ackStatus = "acknowledged"
	ackUser   = "root"

	// Authentication authorization and outcome (H2-D.2, schema v2 only). The authorization record means ONLY that
	// permission for the identified operation was durably recorded; it never means a login succeeded. A completed
	// login is the outcome record with status OutcomeSessionCommitted and the same operation_id.
	AuthorizationEvent = "auth_authorization"
	authorizedStatus   = "authorized"
	OutcomeEvent       = "auth_outcome"
	// LifecycleEvent opens one writer lifecycle inside the chain: its operation_id IS the lifecycle identity, and
	// every authorization and outcome record that follows, up to the next such record, belongs to that lifecycle.
	LifecycleEvent  = "audit_lifecycle_open"
	lifecycleStatus = "active"

	OutcomeSessionCommitted = "session_committed"
	OutcomeCancelled        = "cancelled"
	OutcomeExpired          = "expired"
	OutcomeCommitFailed     = "commit_failed"
	OutcomeResponseFailed   = "response_failed"
	OutcomeNotConsumed      = "not_consumed"
	OutcomeUnknownState     = "unknown"

	schemaV1 = 1
	schemaV2 = 2
)

// ErrRecordTooLarge reports a record whose encoded form exceeds MaxRecordBytes.
var ErrRecordTooLarge = errors.New("audit: encoded record exceeds the maximum record size")

// ErrBadRecord reports an event or record that violates the schema (invalid UTF-8, field limits, ...).
var ErrBadRecord = errors.New("audit: invalid record")

// chainState is the verifier state between records: the last sequence, the last hash and the schema version
// of the last record (0 = no record yet).
type chainState struct {
	seq  uint64
	prev [sha256.Size]byte
	ver  int
	life bool // a writer lifecycle record has appeared
	// lives is the concatenation of the lifecycle identities already used (32 characters each): immutable and
	// comparable, 32 bytes of memory per writer lifecycle in the ledger
	lives string
}

func versionOf(r Record) int {
	if r.Version == schemaV2 {
		return schemaV2
	}
	return schemaV1
}

func recordHashV1(prev [sha256.Size]byte, r Record) [sha256.Size]byte {
	var b bytes.Buffer
	b.WriteString("dso-audit-v1\x00")
	b.Write(prev[:])
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], r.Seq)
	b.Write(n[:])
	for _, s := range []string{r.Time, r.Event, r.User, r.Provider, r.Secret, r.Container, r.Status} {
		field(&b, s)
	}
	return sha256.Sum256(b.Bytes())
}

// recordHashV2 canonical input: domain "dso-audit-v2\0", previous hash (32 bytes), version (uint32 BE),
// sequence (uint64 BE), then each of time, event, class, user, provider, secret_name, container_id, status,
// operation_id, incident_id, reason_code as an 8-byte big-endian length followed by the bytes. An absent
// optional field is the empty string (the canonical v2 form never spells an empty optional field). The
// record's own hash is never an input.
func recordHashV2(prev [sha256.Size]byte, r Record) [sha256.Size]byte {
	var b bytes.Buffer
	b.WriteString("dso-audit-v2\x00")
	b.Write(prev[:])
	var v [4]byte
	binary.BigEndian.PutUint32(v[:], schemaV2)
	b.Write(v[:])
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], r.Seq)
	b.Write(n[:])
	for _, s := range []string{r.Time, r.Event, r.Class, r.User, r.Provider, r.Secret, r.Container, r.Status,
		r.OperationID, r.IncidentID, r.Reason} {
		field(&b, s)
	}
	return sha256.Sum256(b.Bytes())
}

func recordHash(prev [sha256.Size]byte, r Record) [sha256.Size]byte {
	if versionOf(r) == schemaV2 {
		return recordHashV2(prev, r)
	}
	return recordHashV1(prev, r)
}

var (
	v1Required = []string{"seq", "time", "event", "user", "status", "prev_hash", "hash"}
	v1Optional = []string{"provider", "secret_name", "container_id"}
	v2Required = []string{"version", "seq", "time", "event", "class", "user", "status", "prev_hash", "hash"}
	v2Optional = []string{"provider", "secret_name", "container_id", "operation_id", "incident_id", "reason_code"}
)

func badRec(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrChain}, a...)...)
}

// decodeRecord is the single strict decoder. It rejects invalid UTF-8, anything that is not exactly one JSON
// object, duplicate keys, keys that differ only by case (keys are matched exactly, so "Seq" is an unknown
// field), unknown keys, null and wrongly typed values, missing required keys, an ambiguous or unsupported
// version, malformed numbers and (v2) non-canonical optional fields. v1 keeps the historical key set.
func decodeRecord(line []byte) (Record, error) {
	var rec Record
	raw, err := parseObject(line)
	if err != nil {
		return rec, badRec("%s", strings.TrimPrefix(err.Error(), "strict: "))
	}
	ver := schemaV1
	if v, has := raw["version"]; has {
		if string(v) != "2" {
			return rec, badRec("unsupported or ambiguous version")
		}
		ver = schemaV2
	}
	req, opt := v1Required, v1Optional
	if ver == schemaV2 {
		req, opt = v2Required, v2Optional
	}
	allowed := make(map[string]bool, len(req)+len(opt))
	for _, k := range req {
		allowed[k] = true
	}
	for _, k := range opt {
		allowed[k] = true
	}
	for k := range raw {
		if !allowed[k] {
			return rec, badRec("unknown field")
		}
	}
	for _, k := range req {
		if _, ok := raw[k]; !ok {
			return rec, badRec("missing required field %s", k)
		}
	}
	str := func(k string) (string, error) {
		v, ok := raw[k]
		if !ok {
			return "", nil
		}
		if len(v) == 0 || v[0] != '"' {
			return "", badRec("field %s is not a string", k)
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return "", badRec("field %s is not a string", k)
		}
		if ver == schemaV2 && s == "" && isOptional(opt, k) {
			return "", badRec("optional field %s must be omitted when empty", k)
		}
		return s, nil
	}
	seqRaw := raw["seq"]
	seq, err := strconv.ParseUint(string(seqRaw), 10, 64)
	if err != nil {
		return rec, badRec("seq is not an unsigned integer")
	}
	rec.Seq = seq
	if ver == schemaV2 {
		rec.Version = schemaV2
	}
	targets := []struct {
		k string
		p *string
	}{
		{"time", &rec.Time}, {"event", &rec.Event}, {"user", &rec.User}, {"provider", &rec.Provider},
		{"secret_name", &rec.Secret}, {"container_id", &rec.Container}, {"status", &rec.Status},
		{"prev_hash", &rec.Prev}, {"hash", &rec.Hash},
		{"class", &rec.Class}, {"operation_id", &rec.OperationID}, {"incident_id", &rec.IncidentID}, {"reason_code", &rec.Reason},
	}
	for _, t := range targets {
		s, err := str(t.k)
		if err != nil {
			return rec, err
		}
		*t.p = s
	}
	if ver == schemaV2 {
		if err := validateV2(rec); err != nil {
			return rec, err
		}
	}
	return rec, nil
}

func isOptional(opt []string, k string) bool {
	for _, o := range opt {
		if o == k {
			return true
		}
	}
	return false
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validReasonCode(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

var validClasses = map[string]bool{"critical": true, "protective": true, "outcome": true, "important": true, "informational": true}

// validateV2 checks the v2 field contract (the hash itself is verified by the chain scanner).
const zeroOperationID = "00000000000000000000000000000000"

var outcomeStatuses = map[string]bool{OutcomeSessionCommitted: true, OutcomeCancelled: true, OutcomeExpired: true,
	OutcomeCommitFailed: true, OutcomeResponseFailed: true, OutcomeNotConsumed: true, OutcomeUnknownState: true}

// authRecord reports the kinds whose meaning needs schema v2 and a preceding lifecycle record.
func authRecord(kind string) bool {
	return kind == AuthorizationEvent || kind == OutcomeEvent || kind == SecretAuthorizationEvent || kind == SecretOutcomeEvent ||
		kind == RotationAuthorizationEvent || kind == RotationOutcomeEvent ||
		kind == DeliveryAuthorizationEvent || kind == DeliveryOutcomeEvent
}

func validateV2(r Record) error {
	for _, s := range []string{r.Event, r.User, r.Provider, r.Secret, r.Container, r.Status} {
		if len(s) > MaxEventFieldBytes {
			return badRec("field longer than %d bytes", MaxEventFieldBytes)
		}
	}
	if r.Event == "" {
		return badRec("empty event")
	}
	if !validClasses[r.Class] {
		return badRec("invalid class")
	}
	if len(r.Time) > 40 {
		return badRec("invalid time")
	}
	t, err := time.Parse(time.RFC3339Nano, r.Time)
	if err != nil || t.UTC().Format(time.RFC3339Nano) != r.Time {
		return badRec("time is not canonical UTC RFC 3339")
	}
	if r.OperationID != "" && !isLowerHex(r.OperationID, 32) {
		return badRec("invalid operation_id")
	}
	if r.IncidentID != "" && !isLowerHex(r.IncidentID, 32) {
		return badRec("invalid incident_id")
	}
	if r.Reason != "" && !validReasonCode(r.Reason) {
		return badRec("invalid reason_code")
	}
	if !isLowerHex(r.Prev, 2*sha256.Size) || !isLowerHex(r.Hash, 2*sha256.Size) {
		return badRec("hash fields must be 64 lowercase hex characters")
	}
	switch r.Event {
	case AuthorizationEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || r.Status != authorizedStatus || r.Class != "critical" || r.User == "" {
			return badRec("invalid authorization record")
		}
	case OutcomeEvent:
		if r.OperationID == "" || !outcomeStatuses[r.Status] || r.Class != "outcome" || r.User == "" {
			return badRec("invalid outcome record")
		}
	case SecretAuthorizationEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || r.Status != authorizedStatus || r.Class != "critical" ||
			r.User == "" || r.Provider == "" || r.Secret == "" {
			return badRec("invalid secret authorization record")
		}
	case SecretOutcomeEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || !secretOutcomeStatuses[r.Status] || r.Class != "outcome" ||
			r.User == "" || r.Provider == "" || r.Secret == "" {
			return badRec("invalid secret outcome record")
		}
	case RotationAuthorizationEvent, DeliveryAuthorizationEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || r.Status != authorizedStatus || r.Class != "critical" ||
			r.User == "" || r.Secret == "" || r.Container == "" {
			return badRec("invalid rotation authorization record")
		}
	case RotationOutcomeEvent, DeliveryOutcomeEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || !rotationOutcomeStatuses[r.Status] || r.Class != "outcome" ||
			r.User == "" || r.Secret == "" || r.Container == "" {
			return badRec("invalid rotation outcome record")
		}
	case LifecycleEvent:
		if r.OperationID == "" || r.OperationID == zeroOperationID || r.Status != lifecycleStatus || r.Class != "critical" || r.User != activationUser ||
			r.Provider != "" || r.Secret != "" || r.Container != "" || r.IncidentID != "" || r.Reason != "" {
			return badRec("invalid lifecycle record")
		}
	}
	if r.Event == AckEvent && !isLowerHex(r.IncidentID, 32) {
		return badRec("acknowledgment record needs a valid incident_id")
	}
	if r.Event == ActivationEvent {
		if r.User != activationUser || r.Status != activationStatus || r.Class != "critical" ||
			r.Provider != "" || r.Secret != "" || r.Container != "" || r.OperationID != "" || r.IncidentID != "" || r.Reason != "" {
			return badRec("invalid schema activation record")
		}
	}
	return nil
}

// nextState applies the version-transition rules and returns the state after rec.
// v1* -> activation -> v2*; v2 never returns to v1; exactly one activation; a v2 record before activation,
// a second activation and sequence/offset overflow are refused.
// ErrResourceLimit: complete verification needs more state than is supported. It is not evidence of
// tampering, and the ledger is not reported as verified.
var ErrResourceLimit = errors.New("audit: verification exceeds the supported resource limit")

// maxLifecycles bounds the verifier's only history-dependent state (32 bytes per writer lifecycle, 4 MiB at
// the limit). A variable only so that tests can lower it.
var maxLifecycles = 1 << 17

func nextState(st chainState, rec Record) (chainState, error) {
	v := versionOf(rec)
	switch {
	case v == schemaV1 && st.ver == schemaV2:
		return st, badRec("v1 record after v2 activation at seq %d", rec.Seq)
	case v == schemaV2 && st.ver != schemaV2 && rec.Event != ActivationEvent:
		return st, badRec("v2 record before schema activation at seq %d", rec.Seq)
	case v == schemaV2 && st.ver == schemaV2 && rec.Event == ActivationEvent:
		return st, badRec("repeated schema activation at seq %d", rec.Seq)
	case v == schemaV1 && (authRecord(rec.Event) || rec.Event == LifecycleEvent):
		return st, badRec("a record that needs schema v2 appears as v1 at seq %d", rec.Seq)
	case authRecord(rec.Event) && !st.life:
		return st, badRec("authentication record without a writer lifecycle record at seq %d", rec.Seq)
	}
	if rec.Event == LifecycleEvent {
		if len(st.lives)/32 >= maxLifecycles {
			return st, fmt.Errorf("%w: more than %d writer lifecycles at seq %d", ErrResourceLimit, maxLifecycles, rec.Seq)
		}
		for i := 0; i+32 <= len(st.lives); i += 32 {
			if st.lives[i:i+32] == rec.OperationID {
				return st, badRec("repeated writer lifecycle identity at seq %d", rec.Seq)
			}
		}
		st.lives += rec.OperationID
	}
	st.ver = v
	st.life = st.life || rec.Event == LifecycleEvent
	return st, nil
}

func checkSeq(st chainState, rec Record) error {
	if st.seq == math.MaxUint64 {
		return badRec("sequence space exhausted")
	}
	if rec.Seq != st.seq+1 {
		return badRec("sequence gap at %d", rec.Seq)
	}
	return nil
}

func hexLower(b [sha256.Size]byte) string { return hex.EncodeToString(b[:]) }

// encodeLine is the one record encoder: the JSON line plus its newline, refused when it exceeds
// MaxRecordBytes (the caller has not touched the file yet).
func encodeLine(rec Record) ([]byte, error) {
	line, err := json.Marshal(rec) // #nosec G117 -- Record carries the secret name only
	if err != nil {
		return nil, err
	}
	out := append(line, '\n')
	if len(out) > MaxRecordBytes {
		return nil, fmt.Errorf("%w: %d bytes (limit %d)", ErrRecordTooLarge, len(out), MaxRecordBytes)
	}
	return out, nil
}

// parseObject is the single strict JSON-object parser shared by ledger records and the recovery metadata
// (state marker, evidence). It rejects invalid UTF-8, anything that is not exactly one object, duplicate keys
// and null values, and returns the raw value of each key. Key matching is exact (case variants are different,
// hence unknown, keys); the caller applies the per-format key set.
func parseObject(b []byte) (map[string]json.RawMessage, error) {
	bad := func(m string) (map[string]json.RawMessage, error) { return nil, errors.New("strict: " + m) }
	if !utf8.Valid(b) {
		return bad("invalid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil {
		return bad("not a JSON object")
	} else if d, ok := t.(json.Delim); !ok || d != '{' {
		return bad("not a JSON object")
	}
	raw := make(map[string]json.RawMessage, 16)
	for dec.More() {
		kt, err := dec.Token()
		key, ok := kt.(string)
		if err != nil || !ok {
			return bad("malformed key")
		}
		if _, dup := raw[key]; dup {
			return bad("duplicate key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return bad("malformed value")
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return bad("null value")
		}
		raw[key] = v
	}
	if t, err := dec.Token(); err != nil {
		return bad("unterminated object")
	} else if d, ok := t.(json.Delim); !ok || d != '}' {
		return bad("unterminated object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return bad("trailing data after the record")
	}
	return raw, nil
}

// reservedKindPrefix marks the event kinds only trusted internal paths may write (activation, acknowledgment
// and any future recovery or initialization record). Public producers (Append, AppendEvent, the recorder) can
// never create one.
const reservedKindPrefix = "audit_"

func isReservedKind(kind string) bool { return strings.HasPrefix(kind, reservedKindPrefix) }

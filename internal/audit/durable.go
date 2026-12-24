package audit

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

// DurableSink is a local, append-only, hash-chained JSON-lines audit file.
//
// It is deliberately NOT the central vault database. The chain is the same
// plain (unkeyed) SHA-256 construction ratified for the central store: it is
// tamper-EVIDENT for in-place edits and reordering of the records present, and
// it does NOT detect deletion of the tail or replacement of the whole file by
// an older valid copy, and anyone who can write the file can rebuild a valid
// chain. A keyed chain (G025) is a separate decision and is not claimed here.
//
// Records hold metadata only (action, actor, provider, secret NAME, container
// id, status); never a secret value, credential, password or address.
type DurableSink struct {
	mu     sync.Mutex
	f      auditFile
	path   string
	seq    uint64
	prev   [sha256.Size]byte
	off    int64 // byte length of the verified, acknowledged prefix
	ver    int   // schema version of the last committed record (0 empty, 1, 2); guarded by mu
	broken error // set when a failed append could not be rolled back (guarded by mu)

	// Lock-free health: one immutable snapshot published through an atomic pointer (see health.go), readable by
	// readiness/status probes while an append holds mu.
	snap atomic.Pointer[healthSnap]

	lock  *os.File    // the ownership lock; held for the sink's lifetime (also once Broken)
	id    fileID      // identity of the ledger this sink owns
	guard *ownerGuard // retained directory descriptor + captured identities for runtime re-validation

	closed bool // guarded by mu; set once by Close

	recOwned atomic.Bool // true while a Recorder owns this sink (one recorder per sink)

	// H2-C durable state. mkMu serializes marker publication (lock order: mu, then mkMu; status reads take neither).
	mkMu         sync.Mutex
	mk           stateMarker
	mkRaw        []byte
	mkReady      atomic.Bool
	closing      atomic.Bool  // Close has begun
	cleanBy      atomic.Int64 // unix ns after which a clean lifecycle may not be published (0 = none)
	consumeHook  func()       // test seam: runs just before an authorization's linearizing compare-and-swap
	afterDurable func()       // test seam: runs after an authorization record is durable, before eligibility is re-checked
	prod         producerSet  // tracked audit producers (producers.go)
	tel          telemetryCounters
	// lifeRecorded: this lifecycle's opening record is in the ledger (guarded by mu)
	lifeRecorded bool
	rec          atomic.Pointer[Recorder] // the one running recorder, for the trusted package paths
	appenders    atomic.Int32             // synchronous append callers in progress
	ackSeqSeen   uint64                   // sequence of the acknowledgment record found at open
	ackInLedger  bool                     // the startup scan found the acknowledgment record of the marker's incident
	cseq         atomic.Uint64            // committed sequence, readable without mu
	ackOnly      bool                     // offline acknowledgment: no startup mutation, no checkpoint on Close

	// incident persistence worker (see persist.go)
	pmu       sync.Mutex // guards pReq, pAck, pStopped; never held during I/O
	pcond     *sync.Cond
	pReq      uint64
	pAck      uint64
	pStopped  bool
	pWake     chan struct{}
	pStop     chan struct{}
	pDone     chan struct{}
	pStopOnce sync.Once
	rand      func([]byte) (int, error) // test seam: nil means crypto/rand

	// Verification freshness (H1-B). All lock-free so status reads never wait behind a blocked fsync.
	interval    time.Duration
	now         func() time.Duration // monotonic elapsed time (never wall-clock)
	stop        chan struct{}        // closed by Close to stop the verifier
	done        chan struct{}        // closed when the verifier goroutine has exited
	stopOnce    sync.Once
	terminal    chan struct{} // closed (once) when the sink becomes Broken: wakes and stops the verifier
	termOnce    sync.Once
	afterVerify func(error) // test seam: called after each periodic verification
}

const (
	// DefaultVerifyInterval is how often an idle sink re-verifies ownership.
	DefaultVerifyInterval = 5 * time.Second
	// MinVerifyInterval is the smallest accepted interval.
	MinVerifyInterval = time.Second
	// MaxVerifyInterval is the largest accepted interval (provisional); it also keeps staleFactor*interval
	// far from time.Duration overflow.
	MaxVerifyInterval = 5 * time.Minute
	// staleFactor: verification older than staleFactor*interval is reported stale (not interference).
	staleFactor = 3
)

// Options configure OpenDurableWithOptions.
type Options struct {
	// VerifyInterval is the periodic ownership verification interval; zero means DefaultVerifyInterval and
	// anything below MinVerifyInterval or above MaxVerifyInterval is rejected.
	VerifyInterval time.Duration
}

// openOptions adds per-call test seams (instance-local: no package-global state).
type openOptions struct {
	Options
	hook        func(stage string)                                        // called at "opened", "scanned", "truncated"
	tick        func(time.Duration) (ticks <-chan time.Time, stop func()) // replaces the real ticker
	now         func() time.Duration
	afterVerify func(error)
	rand        func([]byte) (int, error) // incident identity source (test seam)
	wrapFile    func(auditFile) auditFile // wraps the ledger descriptor after startup (fault-injection seam)
	fsFault     func(step string) error   // state-file fault injection (test seam)
	ackLife     string                    // the lifecycle the acknowledgment request names
	ackID       string                    // non-empty: side-effect-free acknowledgment preflight for this incident
	// refusePending: a normal start never completes an interrupted schema activation (OD-D38): that needs the
	// operator's explicit reconciliation.
	refusePending bool
	// admit, when set, may refuse the open after the whole chain was verified and before anything is mutated.
	admit func(m stateMarker, torn bool) error
}

// auditFile is the subset of *os.File the sink needs (a seam for fault tests).
type auditFile interface {
	io.Writer
	Sync() error
	Truncate(int64) error
	Seek(int64, int) (int64, error)
	Close() error
}

// Record is one line of the durable audit file.
type Record struct {
	Version     int    `json:"version,omitempty"` // 0/absent = v1; 2 = v2 (see schema.go)
	Seq         uint64 `json:"seq"`
	Time        string `json:"time"`
	Event       string `json:"event"`
	User        string `json:"user"`
	Class       string `json:"class,omitempty"` // v2 only
	Provider    string `json:"provider,omitempty"`
	Secret      string `json:"secret_name,omitempty"` // #nosec G117 -- holds the secret NAME (metadata), never a value
	Container   string `json:"container_id,omitempty"`
	Status      string `json:"status"`
	OperationID string `json:"operation_id,omitempty"` // v2 only
	IncidentID  string `json:"incident_id,omitempty"`  // v2 only
	Reason      string `json:"reason_code,omitempty"`  // v2 only
	Prev        string `json:"prev_hash"`
	Hash        string `json:"hash"`
}

// ErrChain reports a record that fails chain verification.
var ErrChain = errors.New("audit chain verification failed")

// ErrAuditLocked reports that another process already owns the durable ledger. Exactly one
// process may write it; a second must not start writing with its own offset and chain tip.
var ErrAuditLocked = errors.New("audit: the durable audit ledger is owned by another process")

// ErrAuditUnsafePath reports a state directory, lock file or ledger that failed the safety checks
// (symlink, wrong type, wrong owner, extra links, replaced during open).
var ErrAuditUnsafePath = errors.New("audit: unsafe audit path")

// ErrAuditInterference reports that the ledger, the lock or the state directory was changed behind the
// writer (replaced, renamed, unlinked, symlinked, re-linked, re-permissioned, appended to or truncated).
// It permanently fences the sink: nothing is written, truncated or repaired afterwards.
var ErrAuditInterference = errors.New("audit: ledger or lock changed outside the writer")

// ErrAuditBroken is returned by Append once the sink can no longer guarantee a consistent file.
var ErrAuditBroken = errors.New("audit: sink disabled")

func field(b *bytes.Buffer, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	b.Write(n[:])
	b.WriteString(s)
}

// parseChain reads and verifies the file content. It returns the verified
// records, the byte length of the verified prefix, and the chain tail. A final
// line without a terminating newline that does not parse is a torn write from
// a crash (never acknowledged to a caller) and is excluded from the prefix; any
// other malformed or mismatching line is ErrChain.
func parseChain(r io.Reader) (recs []Record, good int64, st chainState, err error) {
	good, st, err = scanChain(r, chainState{}, MaxRecordBytes, func(rec Record, _ []byte, _ int64) error {
		recs = append(recs, rec)
		return nil
	})
	if err != nil {
		return nil, 0, st, err
	}
	return recs, good, st, nil
}

// scanChain is the one chain verifier. It streams r, verifying each line against the
// chain state it starts from, and calls fn for every acknowledged record
// with its raw line and byte offset (relative to the start of r). It never holds more
// than one line, so the caller decides what to retain. The returned good is the byte
// length of the verified prefix of r, with the same torn-tail rule as parseChain.
//
// maxLine bounds a single line (callers pass MaxRecordBytes): a longer line, complete or not, is ErrChain
// rather than an unbounded allocation or a silently truncated "torn tail". An unterminated final line is a
// torn tail ONLY when it is not yet syntactically complete JSON; a complete but invalid or unverifiable line
// is always ErrChain so evidence is never discarded.
func scanChain(r io.Reader, st chainState, maxLine int, fn func(rec Record, line []byte, start int64) error) (good int64, out chainState, err error) {
	if maxLine <= 0 || maxLine > MaxRecordBytes {
		maxLine = MaxRecordBytes
	}
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		line, rerr := readChainLine(br, maxLine)
		if errors.Is(rerr, errLineTooLong) {
			return 0, st, fmt.Errorf("%w: record after seq %d exceeds %d bytes", ErrChain, st.seq, maxLine)
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			// A failed read says nothing about what follows: never classify the unread (possibly acknowledged)
			// remainder as a torn tail, which startup would truncate.
			return 0, st, fmt.Errorf("%w after seq %d: %w", errLedgerRead, st.seq, rerr)
		}
		if len(line) == 0 && rerr != nil {
			return good, st, nil
		}
		terminated := len(line) > 0 && line[len(line)-1] == '\n'
		trimmed := bytes.TrimSpace(line)
		rec, jerr := decodeRecord(trimmed)
		if jerr != nil {
			if !terminated && isTornTail(line) {
				return good, st, nil // torn tail: a crash-producible incomplete final line
			}
			return 0, st, fmt.Errorf("%w: malformed record after seq %d (%v)", ErrChain, st.seq, errors.Unwrap(jerr))
		}
		next, e := verifyStep(st, rec)
		if e != nil {
			return 0, st, e
		}
		if !terminated {
			return good, st, nil // unterminated: never acknowledged, discard
		}
		if fn != nil {
			if ferr := fn(rec, line, good); ferr != nil {
				return 0, st, ferr
			}
		}
		if good > math.MaxInt64-int64(len(line)) {
			return 0, st, badRec("ledger offset overflow")
		}
		good += int64(len(line))
		st = next
		if rerr != nil {
			return good, st, nil
		}
	}
}

// verifyStep is the ONE chain transition rule, shared by the reader and the compatibility scanner: sequence,
// linkage, record hash and schema transition. It is pure and returns the state after rec.
func verifyStep(st chainState, rec Record) (chainState, error) {
	if e := checkSeq(st, rec); e != nil {
		return st, e
	}
	gotPrev, e1 := hex.DecodeString(rec.Prev)
	gotHash, e2 := hex.DecodeString(rec.Hash)
	if e1 != nil || e2 != nil || len(gotPrev) != sha256.Size || len(gotHash) != sha256.Size ||
		subtle.ConstantTimeCompare(gotPrev, st.prev[:]) != 1 {
		return st, fmt.Errorf("%w: bad linkage at seq %d", ErrChain, rec.Seq)
	}
	want := recordHash(st.prev, rec)
	if subtle.ConstantTimeCompare(gotHash, want[:]) != 1 {
		return st, fmt.Errorf("%w: hash mismatch at seq %d", ErrChain, rec.Seq)
	}
	next, e := nextState(st, rec)
	if e != nil {
		return st, e
	}
	return chainState{seq: rec.Seq, prev: want, ver: next.ver, life: next.life, lives: next.lives}, nil
}

var errLineTooLong = errors.New("audit line too long")

var errLedgerRead = errors.New("audit: ledger read failed")

// readChainLine reads one line including its newline. With max > 0 it stops with
// errLineTooLong instead of buffering a line longer than max.
func readChainLine(br *bufio.Reader, max int) ([]byte, error) {
	if max <= 0 {
		max = MaxRecordBytes
	}
	var out []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(out)+len(part) > max {
			return nil, errLineTooLong
		}
		out = append(out, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return out, err
	}
}

// isTornTail reports whether an UNTERMINATED final line is what a crash can leave behind: either a strict
// PREFIX of a JSON object text (the writer emits `{...}\n` in one write, so a partial write is a prefix) or
// nothing but NUL bytes (some filesystems extend a file with zeros after a power loss). Anything else, such as
// a complete record followed by junk, garbage, whitespace, or a complete-but-invalid value, is NOT a torn
// tail and must stay a hard ErrChain: it is not something a crash produces, and silently truncating it would
// destroy evidence.
func isTornTail(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	allNul := true
	for _, c := range b {
		if c != 0 {
			allNul = false
			break
		}
	}
	if allNul {
		return true
	}
	if b[0] != '{' {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	depth, complete := 0, false
	for {
		tok, err := dec.Token()
		if err != nil {
			return !complete && (errors.Is(err, io.ErrUnexpectedEOF) || (errors.Is(err, io.EOF) && depth > 0))
		}
		if complete {
			return false // anything after a complete object is junk, not an incomplete record
		}
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				depth++
			} else if depth--; depth == 0 {
				complete = true
			}
		}
	}
}

// OpenDurable takes exclusive, process-lifetime ownership of the ledger at path and opens it for append.
//
// Order (design 11.1): check the state directory; open and lock dir/audit.lock (ErrAuditLocked when
// another process holds it); only then open the ledger (never following symlinks, append-only), re-check
// that the path is still the opened file, stream-verify the chain, discard a torn final line, and
// position for append. Nothing is created, truncated or written before the lock is held. It refuses a
// file readable or writable by group/other and a ledger whose chain does not verify.
func OpenDurable(path string) (*DurableSink, error) {
	return openDurable(path, openOptions{refusePending: true})
}

// OpenDurableWithOptions is OpenDurable with an explicit periodic-verification interval.
func OpenDurableWithOptions(path string, o Options) (*DurableSink, error) {
	return openDurable(path, openOptions{Options: o, refusePending: true})
}

func openDurable(path string, opts openOptions) (*DurableSink, error) {
	interval := opts.VerifyInterval
	if interval == 0 {
		interval = DefaultVerifyInterval
	}
	if interval < 0 {
		return nil, fmt.Errorf("audit: verify interval %s is negative", interval)
	}
	if interval < MinVerifyInterval && opts.tick == nil {
		return nil, fmt.Errorf("audit: verify interval %s is below the minimum %s", interval, MinVerifyInterval)
	}
	if interval > MaxVerifyInterval {
		return nil, fmt.Errorf("audit: verify interval %s is above the maximum %s", interval, MaxVerifyInterval)
	}
	stage := func(s string) {
		if opts.hook != nil {
			opts.hook(s)
		}
	}
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	ackMode := opts.ackID != ""
	// A normal start (and the preflight) creates nothing before the state is known to be initialized: not the
	// directory, not the lock file.
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: the state directory does not exist", ErrAuditNotInitialized)
	}
	h, err := openDirHandle(dir)
	if err != nil {
		return nil, err
	}
	h.fault = opts.fsFault
	if _, err := h.statAt(stateFileName); errors.Is(err, unix.ENOENT) {
		h.close()
		return nil, fmt.Errorf("%w: no state marker (explicit initialization or legacy adoption is required)", ErrAuditNotInitialized)
	}
	if ackMode {
		// the lock file is the one object the preflight must open; it must already exist (nothing is created)
		if _, err := h.statAt(lockFileName); err != nil {
			h.close()
			return nil, fmt.Errorf("%w: no ownership lock file", ErrAuditNotInitialized)
		}
	}
	lock, lockID, err := acquireOwnershipAt(h)
	if err != nil {
		h.close()
		return nil, err
	}
	// Everything below runs under the exclusive ownership lock. Until the ledger is open, a failure only
	// releases the lock and the directory handle.
	release := func(e error) (*DurableSink, error) { releaseOwnership(lock); h.close(); return nil, e }

	// ---- durable state (H2-C): marker, initialization decision, binding ----
	if !ackMode {
		for _, tmp := range []string{stateTmpName, tailTmpName} { // leftovers of an interrupted publication are ours
			if err := h.removeStale(tmp); err != nil {
				return release(err)
			}
		}
	}
	mk, mkRaw, err := loadMarker(h)
	if err != nil {
		return release(err)
	}
	if mk != nil && mk.Incident != nil && mk.Incident.State == incUnrecoverable {
		return release(fmt.Errorf("%w (%s)", ErrAuditUnrecoverable, mk.Incident.Reason))
	}
	if mk == nil {
		// never create or trust state on a normal start: initialization and legacy adoption are explicit
		return release(fmt.Errorf("%w: no state marker (explicit initialization or legacy adoption is required)", ErrAuditNotInitialized))
	}
	if ackMode {
		// validate the request against the marker BEFORE the ledger is even opened
		a := mk.LastAck
		switch {
		case mk.Incident == nil && (a == nil || a.Incident != opts.ackID):
			return release(ErrNoSuchIncident)
		case mk.Incident == nil && (a.Lifecycle != opts.ackLife):
			return release(ErrLifecycleMismatch)
		case mk.Incident != nil && mk.Incident.ID != opts.ackID:
			return release(ErrIncidentMismatch)
		case mk.Incident != nil && mk.Lifecycle.ID != opts.ackLife:
			return release(ErrLifecycleMismatch)
		case mk.Schema.Activation == "pending":
			return release(fmt.Errorf("%w: schema activation pending", ErrAuditNeedsStartup))
		}
	}
	st0, statErr := h.statAt(name)
	if errors.Is(statErr, unix.ENOENT) {
		return release(ErrAuditMissingLedger) // never recreated
	}
	if statErr != nil {
		return release(fmt.Errorf("%w: %v", ErrAuditUnsafePath, statErr))
	}
	if (fileID{dev: uint64(st0.Dev), ino: uint64(st0.Ino)}) != (fileID{dev: mk.Ledger.Dev, ino: mk.Ledger.Ino}) { // #nosec G115 -- identity only
		return release(ErrAuditLedgerReplaced) // never adopted
	}
	f, id, err := openLedgerAt(h, name, false)
	if err != nil {
		return release(err)
	}
	fail := func(e error) (*DurableSink, error) { _ = f.Close(); return release(e) }
	// The ownership guard exists before anything is scanned or mutated. The ledger must already be the
	// owned file at its current size; any interference refuses startup with the file untouched.
	guard := newOwnerGuard(h, name, lockID)
	fi, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	size0 := fi.Size()
	stage("opened")
	if err := guard.verify(f, id, lock, size0); err != nil {
		return fail(err)
	}
	var cpOK, ackSeen bool
	cpOK = mk.Checkpoint.Seq == 0
	var ackSeq uint64
	good, cst, err := scanChain(f, chainState{}, MaxRecordBytes, func(rec Record, _ []byte, _ int64) error {
		if mk.Checkpoint.Seq > 0 && rec.Seq == mk.Checkpoint.Seq {
			cpOK = rec.Hash == mk.Checkpoint.Hash
		}
		if mk.Incident != nil && rec.Seq > mk.Incident.AfterSeq && isAckRecordFor(rec, mk.Incident.ID, mk.Lifecycle.ID) {
			ackSeen, ackSeq = true, rec.Seq
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	stage("scanned")
	if mk.Checkpoint.Seq > 0 && (!cpOK || cst.seq < mk.Checkpoint.Seq) {
		return fail(ErrAuditLedgerTruncated)
	}
	// schema marker vs ledger: every other combination refuses before any mutation
	switch s := mk.Schema; {
	case s.Version == 1 && cst.ver <= schemaV1:
	case s.Version == 2 && s.Activation == "pending" && cst.ver <= schemaV2:
	case s.Version == 2 && s.Activation == "done" && cst.ver == schemaV2:
	default:
		return fail(fmt.Errorf("%w: marker %d/%s, ledger v%d", ErrAuditSchema, s.Version, s.Activation, cst.ver))
	}
	if opts.refusePending && mk.Schema.Activation == "pending" {
		return fail(ErrActivationPending)
	}
	if opts.admit != nil {
		if err := opts.admit(*mk, good < size0); err != nil {
			return fail(err)
		}
	}
	stage("marker_checked")
	// Re-validate immediately before the only startup mutation (dropping a torn tail). Interference means
	// nothing is truncated.
	if err := guard.verify(f, id, lock, size0); err != nil {
		return fail(err)
	}
	// cur is the marker as published so far (a torn-tail recovery may publish it before the truncation).
	cur, curRaw := mk, mkRaw
	// The sink object exists early so identity generation can use its seams.
	d := &DurableSink{path: path, rand: opts.rand}
	d.pcond = sync.NewCond(&d.pmu)
	if good < size0 {
		if ackMode {
			return fail(fmt.Errorf("%w: torn tail", ErrAuditNeedsStartup))
		}
		// H2-C: the tail is first preserved byte for byte in a protected, durably published evidence file.
		rec, err := preserveTail(h, f, id, good, size0, cst)
		if err != nil {
			return fail(err)
		}
		stage("evidence_durable")
		// H2-C-R1 (F04): an unresolved recovery incident bound to that evidence is durable BEFORE the
		// destructive truncation, so a restart after the truncation can never forget the audit gap. The
		// outcome of the interrupted record is unknown, not proven lost.
		next, raw, changed, err := recoveryMarker(d, cur, cst, rec)
		if err != nil {
			return fail(err)
		}
		if changed {
			if err := publishMarker(h, curRaw, raw); err != nil {
				return fail(fmt.Errorf("%w: recording the recovery incident: %w", ErrAuditEvidence, err))
			}
			cur, curRaw = &next, raw
		}
		stage("recovery_incident_durable")
		if err := guard.verify(f, id, lock, size0); err != nil {
			return fail(err)
		}
		if err := f.Truncate(good); err != nil {
			return fail(err)
		}
		if err := f.Sync(); err != nil {
			return fail(fmt.Errorf("audit: startup truncation not durable: %w", err))
		}
		stage("truncated")
	}
	if _, err := f.Seek(good, io.SeekStart); err != nil {
		return fail(err)
	}
	// Final startup verification: the directory, lock and ledger are the owned files and the ledger is
	// exactly the verified prefix.
	if err := guard.verify(f, id, lock, good); err != nil {
		return fail(err)
	}
	d.f, d.seq, d.prev, d.ver, d.off, d.lock, d.id, d.guard = f, cst.seq, cst.prev, cst.ver, good, lock, id, guard
	d.interval, d.now, d.afterVerify, d.ackOnly = interval, opts.now, opts.afterVerify, ackMode
	d.stop, d.done, d.terminal = make(chan struct{}), make(chan struct{}), make(chan struct{})
	d.cseq.Store(cst.seq)
	if d.now == nil {
		base := time.Now() // carries a monotonic reading
		d.now = func() time.Duration { return time.Since(base) }
	}
	snap := &healthSnap{retained: true, lastVerified: int64(d.now())}
	d.ackInLedger, d.ackSeqSeen = ackSeen, ackSeq
	if !ackMode {
		// H2-C-R2: ONE atomic publication establishes the new ACTIVE lifecycle (and, after an unclean previous
		// lifecycle without an unresolved incident, a recovery incident). It must be durable and verified before
		// this writer exists; any failure refuses startup and leaves the previous durable state.
		next := *cur
		next.Checkpoint = markerCheckpoint{Seq: cst.seq, Hash: hexLower(cst.prev)}
		lid, err := d.newIncidentID(cur)
		if err != nil {
			return fail(fmt.Errorf("audit: no lifecycle identity: %w", err))
		}
		unclean := cur.Lifecycle.State == lifeActive
		next.Lifecycle = markerLifecycle{ID: lid, Epoch: cur.Lifecycle.Epoch + 1, State: lifeActive}
		if unclean && cur.Incident == nil {
			iid, err := d.newIncidentID(&next)
			if err != nil {
				return fail(fmt.Errorf("audit: no recovery incident identity: %w", err))
			}
			next.Incident = &markerIncident{ID: iid, State: incOpen, Severity: sevDegraded, Reason: ReasonUnclean,
				Registry: reasonRegistryVersion, AfterSeq: cst.seq, Lifecycle: cur.Lifecycle.ID}
		}
		if err := validateMarker(next); err != nil {
			return fail(err)
		}
		raw := encodeMarker(next)
		if err := publishMarker(h, curRaw, raw); err != nil {
			return fail(fmt.Errorf("audit: publishing the active lifecycle: %w", err))
		}
		if err := verifyPublished(h, raw); err != nil {
			return fail(err)
		}
		cur, curRaw = &next, raw
		snap.lifeID, snap.lifeEpoch, snap.lifeActive, snap.uncleanPrev = lid, next.Lifecycle.Epoch, true, unclean
		stage("lifecycle_active")
	}
	if cur.Incident != nil { // a restart never clears an incident: it comes back Degraded
		snap.state, snap.incidentID, snap.firstReason = StateDegraded, cur.Incident.ID, cur.Incident.Reason
		snap.restored, snap.durableRank = true, rankOf(cur.Incident.Severity)
	} else if cand, err := d.newIncidentID(cur); err == nil {
		snap.candidate = cand // drawn now so no caller path ever waits for randomness
	}
	if opts.wrapFile != nil {
		d.f = opts.wrapFile(f)
	}
	snap.v2 = cst.ver == schemaV2
	// An activated installation starts restricted, whoever opened it: only an integrity runtime that has
	// checked the evidence lifts this. Either trace of activation suffices, so removing one does not.
	if !ackMode && (cur.Integrity != nil || integrityEvidencePresent(path)) {
		snap.integrityOn, snap.integrityBlock = true, "integrity enforcement is activated but not established in this process"
	}
	d.snap.Store(snap)
	d.mk, d.mkRaw = *cur, curRaw
	d.mkReady.Store(true)
	d.startPersister()
	if !ackMode {
		if err := d.resumeActivation(cst.ver); err != nil {
			d.stopPersister()
			return fail(err)
		}
	}
	var ticks <-chan time.Time
	var stopTick func()
	if opts.tick != nil {
		ticks, stopTick = opts.tick(interval)
	} else {
		t := time.NewTicker(interval)
		ticks, stopTick = t.C, t.Stop
	}
	go d.verifyLoop(ticks, stopTick)
	return d, nil
}

// publishMarker atomically publishes raw. expect is the content that must currently be on disk (nil: no marker
// may exist); anything else means the marker changed behind us.
func publishMarker(h *dirHandle, expect, raw []byte) error {
	if expect == nil {
		if _, err := h.statAt(stateFileName); err == nil {
			return fmt.Errorf("%w: a marker appeared during initialization", ErrAuditMarker)
		}
	} else if cur, err := h.readSmall(stateFileName, maxMarkerBytes); err != nil || !bytes.Equal(cur, expect) {
		return fmt.Errorf("%w: the marker was replaced or became unreadable", ErrAuditMarker)
	}
	return h.writeAtomic(stateFileName, stateTmpName, raw)
}

// recoveryMarker returns the marker that records a torn-tail recovery. A different unresolved incident is
// never overwritten: the binding is attached to it only if it has none (every evidence file is kept either
// way). changed=false when the disk already records this recovery or an earlier binding.
func recoveryMarker(d *DurableSink, cur *stateMarker, cst chainState, rec markerRecovery) (stateMarker, []byte, bool, error) {
	m := *cur
	m.Checkpoint = markerCheckpoint{Seq: cst.seq, Hash: hexLower(cst.prev)}
	if cur.Incident != nil {
		if cur.Incident.Recovery != nil {
			return m, nil, false, nil
		}
		inc := *cur.Incident
		inc.Recovery = &rec
		m.Incident = &inc
		return m, encodeMarker(m), true, validateMarker(m)
	}
	incID, err := d.newIncidentID(&m)
	if err != nil {
		return m, nil, false, fmt.Errorf("%w: no identity for the recovery incident: %v", ErrAuditEvidence, err)
	}
	m.Incident = &markerIncident{ID: incID, State: incOpen, Severity: sevDegraded, Reason: ReasonTornTail,
		Registry: reasonRegistryVersion, AfterSeq: cst.seq, Recovery: &rec, Lifecycle: cur.Lifecycle.ID}
	return m, encodeMarker(m), true, validateMarker(m)
}

// updateMarker applies f to a copy of the marker and durably publishes the result (f reports whether it
// changed anything). The current file must still be exactly what this process last read or wrote; otherwise
// the marker was replaced behind the writer and the update is refused (fail closed).
func (d *DurableSink) updateMarker(f func(m *stateMarker) bool) error {
	d.mkMu.Lock()
	defer d.mkMu.Unlock()
	return d.updateMarkerLocked(f)
}

func (d *DurableSink) updateMarkerLocked(f func(m *stateMarker) bool) error {
	h := d.guard.dir
	cur, err := h.readSmall(stateFileName, maxMarkerBytes)
	if err != nil || !bytes.Equal(cur, d.mkRaw) {
		return fmt.Errorf("%w: the marker was replaced or became unreadable", ErrAuditMarker)
	}
	n := d.mk
	if n.Incident != nil {
		c := *n.Incident
		n.Incident = &c
	}
	if !f(&n) {
		return nil
	}
	if err := validateMarker(n); err != nil {
		return err
	}
	raw := encodeMarker(n)
	if err := h.writeAtomic(stateFileName, stateTmpName, raw); err != nil {
		if isDirSyncFailure(err) { // renamed but not verified durable: the file is the new one
			d.mk, d.mkRaw = n, raw
		}
		return err
	}
	d.mk, d.mkRaw = n, raw
	return nil
}

// isAckRecordFor recognizes ONLY a complete, correctly formed acknowledgment of id: every field must be what
// the trusted path writes. Ordinary producers cannot create one (reserved kind).
func isAckRecordFor(rec Record, id, lifecycle string) bool {
	if rec.Event != AckEvent || id == "" || lifecycle == "" || rec.Provider != lifecycle || rec.User != ackUser || rec.Status != ackStatus ||
		rec.Secret != "" || rec.OperationID != "" || rec.Reason != "" {
		return false
	}
	if rec.Version == schemaV2 {
		return rec.IncidentID == id && rec.Container == ""
	}
	return rec.Container == id && rec.IncidentID == ""
}

// resumeActivation completes an interrupted schema activation (marker pending): v1 ledger => append the
// activation record then mark done; v2 ledger => mark done. Nothing is activated by this unless the marker
// already records an explicit pending activation.
func (d *DurableSink) resumeActivation(ledgerVer int) error {
	d.mkMu.Lock()
	s := d.mk.Schema
	d.mkMu.Unlock()
	if s.Version != 2 || s.Activation != "pending" {
		return nil
	}
	if ledgerVer < schemaV2 {
		d.mu.Lock()
		res, err := d.appendLocked(Event{Kind: ActivationEvent, User: activationUser, Status: activationStatus}, ClassCritical, true)
		d.accountLocked(ClassCritical, res, false)
		d.mu.Unlock()
		if res.Outcome != OutcomeDurable {
			return fmt.Errorf("audit: resuming schema activation: %w", err)
		}
	}
	return d.updateMarker(func(m *stateMarker) bool { m.Schema.Activation = "done"; return true })
}

// verifyLoop is the single periodic verifier of this sink: one goroutine, never overlapping itself,
// serialized with Append and rollback through d.mu, stopped by Close or by the first terminal failure.
func (d *DurableSink) verifyLoop(ticks <-chan time.Time, stopTick func()) {
	defer close(d.done)
	defer stopTick()
	for {
		select {
		case <-d.stop:
			return
		case <-d.terminal:
			return // Broken is terminal: stop at once, nothing is ever reopened
		case <-ticks:
		}
		select {
		case <-d.stop:
			return
		case <-d.terminal:
			return
		default:
		}
		err := d.verifyIdle()
		if d.afterVerify != nil {
			d.afterVerify(err)
		}
	}
}

// verifyIdle verifies ownership and the acknowledged size under the writer mutex. Interference is
// terminal; a closed or already-Broken sink is left alone.
func (d *DurableSink) verifyIdle() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.broken != nil {
		return nil
	}
	if err := d.verifyLocked(d.off, "periodic verification"); err != nil {
		return err
	}
	return d.verifyMarkerLocked()
}

// verifyMarkerLocked (H2C-F06) checks that audit.state is still exactly what this writer published: present,
// a regular owner-only singly linked file, byte-identical (therefore the same binding, schema, incident and
// checkpoint). A publication in progress holds mkMu: the check is skipped for that tick rather than waiting
// (no false fencing, no lock-order inversion; caller holds mu, order mu -> mkMu). A mismatch fences the
// writer; nothing is repaired or rewritten.
func (d *DurableSink) verifyMarkerLocked() error {
	if !d.mkReady.Load() || !d.mkMu.TryLock() {
		return nil
	}
	defer d.mkMu.Unlock()
	if d.snap.Load().markerFailed {
		return nil
	}
	cur, err := d.guard.dir.readSmall(stateFileName, maxMarkerBytes)
	if err == nil && bytes.Equal(cur, d.mkRaw) {
		return nil
	}
	bad := coded(ReasonMarkerInterference, fmt.Errorf("%w: the state marker was changed, removed or became unreadable", ErrAuditInterference))
	d.markerFailedNow(ReasonMarkerInterference, bad.Error())
	d.broken = bad
	return bad
}

// Append writes one record and fsyncs before returning. It is the compatibility form of AppendEvent.
// Its callers report events that already happened (or proceed regardless of the result), so a record that was
// not written is a LOSS even for a Critical event: it was never an authorization.
func (d *DurableSink) Append(event, user, provider, secret, container, status string) error {
	ev := Event{Kind: event, User: user, Provider: provider, Secret: secret, Container: container, Status: status}
	class, ok := Classify(ev.Kind, ev.Status)
	if !ok {
		class = ClassCritical
	}
	_, err := d.appendTyped(class, ev, !ok, true)
	return err
}

// AppendEvent appends one event and returns the typed persistence outcome together with the same error
// Append returns. The class comes from the central registry; an unregistered event is treated as a
// mandatory (Critical) event and counted, never silently as Informational.
func (d *DurableSink) AppendEvent(ev Event) (Result, error) {
	class, ok := Classify(ev.Kind, ev.Status)
	if !ok {
		class = ClassCritical
	}
	return d.appendTyped(class, ev, !ok, false)
}

func (d *DurableSink) appendTyped(class EventClass, ev Event, unclassified, postAction bool) (Result, error) {
	d.appenders.Add(1)
	res, err := func() (Result, error) {
		defer d.appenders.Add(-1)
		d.mu.Lock()
		defer d.mu.Unlock()
		res, err := d.appendLocked(ev, class, false)
		if postAction && class == ClassCritical && res.Outcome == OutcomeNotStarted && res.Reason != ReasonReserved {
			if unclassified {
				d.noteUnclassified()
			}
			d.noteDropped(class, res.Reason)
		} else {
			d.accountLocked(class, res, unclassified)
		}
		return res, err
	}()
	d.waitPersist() // compatibility path: return only once an incident it raised is durable (or failed closed)
	return res, err
}

// activateSchemaV2 appends the explicit v2 activation record (v1* -> activation -> v2*). It is unexported on
// purpose: its only production caller is ActivateSchemaV2, the explicit offline operator action (OD-D38). Activation is refused unless
// the ledger is v1 or empty. A v2 ledger already activated stays v2; the sink never silently activates.
func (d *DurableSink) activateSchemaV2() (Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ver == schemaV2 {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonEncode}, fmt.Errorf("%w: schema v2 already active", ErrBadRecord)
	}
	// The durable schema marker is REQUIRED: without a persisted marker nothing is activated.
	if !d.mkReady.Load() {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonMarkerPersist}, fmt.Errorf("%w: no schema marker", ErrAuditSchema)
	}
	if err := d.updateMarker(func(m *stateMarker) bool {
		if m.Schema.Version != 1 || m.Schema.Activation != "none" {
			return false
		}
		m.Schema = markerSchema{Version: 2, Activation: "pending"}
		return true
	}); err != nil {
		d.markerFailed()
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonMarkerPersist}, fmt.Errorf("%w: %v", ErrAuditSchema, err)
	}
	ev := Event{Kind: ActivationEvent, User: activationUser, Status: activationStatus}
	res, err := d.appendLocked(ev, ClassCritical, true)
	d.accountLocked(ClassCritical, res, false)
	if res.Outcome != OutcomeDurable {
		return res, err // marker stays "pending": a restart completes or re-evaluates it deterministically
	}
	if merr := d.updateMarker(func(m *stateMarker) bool { m.Schema.Activation = "done"; return true }); merr != nil {
		d.markerFailed()
		return res, fmt.Errorf("%w: activation record is durable but the marker is not final: %v", ErrAuditSchema, merr)
	}
	return res, nil
}

// appendNoAccount appends without applying incident accounting; the recorder worker accounts the result
// itself, exactly once, via accountResult.
func (d *DurableSink) appendNoAccount(class EventClass, ev Event, trusted bool) (Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if trusted && d.ver == schemaV2 && !d.lifeRecorded {
		// the chain must say which writer lifecycle the following records belong to
		life := d.snap.Load().lifeID
		res, err := d.appendLocked(Event{Kind: LifecycleEvent, User: activationUser, Status: lifecycleStatus, OperationID: life}, ClassCritical, true)
		if res.Outcome != OutcomeDurable {
			d.accountLocked(ClassCritical, res, false)
			return res, err
		}
		d.lifeRecorded = true
	}
	return d.appendLocked(ev, class, trusted)
}

// accountResult applies accountLocked effects. They only publish an atomic snapshot, so no writer mutex is
// needed.
func (d *DurableSink) accountResult(class EventClass, res Result) { d.accountLocked(class, res, false) }

// accountLocked applies the incident effects of one request outcome. Durable changes nothing.
// A successful later append or verification never clears an incident (there is no clearing path here:
// recovery and acknowledgment arrive with H2-C).
//
// Pre-action vs post-action: a Critical request that is NotStarted is an authorization that never occurred
// (counted as rejected, no incident). Any other mandatory class describes an action that ALREADY happened,
// so a NotStarted result there is a mandatory loss: counted and Degraded.
func (d *DurableSink) accountLocked(class EventClass, res Result, unclassified bool) {
	mand := class.Mandatory()
	if res.Outcome == OutcomeDurable && !unclassified {
		return
	}
	d.publishIncident(func(s *healthSnap) {
		if unclassified {
			sat(&s.unclassified)
		}
		switch res.Outcome {
		case OutcomeFailed:
			if mand {
				sat(&s.lost)
				s.degrade(res.Reason)
			} else {
				sat(&s.dropped)
			}
		case OutcomeUnknown:
			if mand {
				sat(&s.unknown)
				s.degrade(res.Reason)
			} else {
				sat(&s.dropped)
			}
		case OutcomeNotStarted:
			switch {
			case res.Reason == ReasonReserved:
				sat(&s.rejected) // a refused forgery is not a lost event
			case !mand:
				sat(&s.dropped)
			case class == ClassCritical:
				sat(&s.rejected)
			default:
				sat(&s.lost)
				s.degrade(res.Reason)
			}
		}
	})
}

func validUTF8Event(ev Event) bool {
	for _, f := range []string{ev.Kind, ev.User, ev.Provider, ev.Secret, ev.Container, ev.Status, ev.OperationID, ev.IncidentID, string(ev.Reason)} {
		if !utf8.ValidString(f) {
			return false
		}
	}
	return true
}

func (d *DurableSink) appendLocked(ev Event, class EventClass, trusted bool) (Result, error) {
	event, user, provider, secret, container, status := ev.Kind, ev.User, ev.Provider, ev.Secret, ev.Container, ev.Status
	if d.closed {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonClosed}, fmt.Errorf("%w: sink closed", ErrAuditBroken)
	}
	if d.broken != nil {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonWriterBroken}, fmt.Errorf("%w after unrecoverable write failure: %v", ErrAuditBroken, d.broken)
	}
	if d.snap.Load().markerFailed {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonMarkerPersist}, fmt.Errorf("%w: state marker could not be persisted", ErrAuditBroken)
	}
	// Before anything is written: the ledger and lock must still be the owned files and the ledger must be
	// exactly the acknowledged prefix. Interference fences the sink without touching the file.
	if err := d.verifyLocked(d.off, ""); err != nil {
		return Result{Outcome: OutcomeNotStarted, Reason: reasonOf(err, ReasonInterference)}, fmt.Errorf("%w: %w", ErrAuditBroken, err)
	}
	if d.seq == math.MaxUint64 {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonSeqExhausted}, fmt.Errorf("%w: sequence space exhausted", ErrBadRecord)
	}
	// Invalid UTF-8 would be rewritten by the JSON encoder and then fail verification on read: refuse it
	// before any mutation. The activation kind is reserved for activateSchemaV2.
	if (isReservedKind(event) || authRecord(event)) && !trusted {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonReserved}, fmt.Errorf("%w: the event kind is reserved for internal recovery records", ErrBadRecord)
	}
	if !validUTF8Event(ev) {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonEncode}, fmt.Errorf("%w: event rejected before write", ErrBadRecord)
	}
	rec := Record{
		Seq: d.seq + 1, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Event: event, User: user, Provider: provider, Secret: secret, Container: container, Status: status,
		Prev: hex.EncodeToString(d.prev[:]),
	}
	if (trusted && event == ActivationEvent) || d.ver == schemaV2 {
		rec.Version, rec.Class = schemaV2, class.String()
		rec.OperationID, rec.IncidentID, rec.Reason = ev.OperationID, ev.IncidentID, string(ev.Reason)
	}
	h := recordHash(d.prev, rec)
	rec.Hash = hex.EncodeToString(h[:])
	if rec.Version == schemaV2 {
		if err := validateV2(rec); err != nil {
			return Result{Outcome: OutcomeNotStarted, Reason: ReasonEncode}, fmt.Errorf("%w: %v", ErrBadRecord, errors.Unwrap(err))
		}
	}
	out, err := encodeLine(rec)
	if errors.Is(err, ErrRecordTooLarge) {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonPayloadTooLarge}, err
	}
	if err != nil {
		return Result{Outcome: OutcomeNotStarted, Reason: ReasonEncode}, err
	}
	n, err := d.f.Write(out)
	if n < 0 || n > len(out) {
		// An impossible count means the write outcome cannot be trusted at all: fence without any rollback.
		bad := coded(ReasonInvalidWriteCount, fmt.Errorf("audit: invalid write byte count %d for a %d-byte record", n, len(out)))
		d.markBroken(bad)
		return Result{Outcome: OutcomeUnknown, Reason: ReasonInvalidWriteCount}, fmt.Errorf("%w: %w", ErrAuditBroken, bad)
	}
	cause := ReasonWriteFailed
	if err == nil && n != len(out) {
		err, cause = io.ErrShortWrite, ReasonShortWrite // a short write with a nil error is a failed append
	}
	if err == nil {
		if err = d.f.Sync(); err != nil {
			cause = ReasonSyncFailed
		}
	}
	if err != nil {
		if cause == ReasonSyncFailed {
			// OD-N10 (strict fail-stop): the FIRST ledger fsync failure permanently fences this writer
			// instance, whatever the class of the event and whatever the rollback achieves. The sync failure is
			// the terminal cause; rollback diagnostics are kept separately and never replace it. The writer is
			// never reopened and the write is never retried.
			d.markBroken(coded(ReasonSyncFailed, fmt.Errorf("audit: ledger sync failed: %w", err)))
			err = fmt.Errorf("%w: %w", ErrAuditBroken, err)
		}
		// A short write, ENOSPC or failed fsync may leave a partial or unacknowledged line. Roll the file
		// back to the last acknowledged offset so the ledger stays line-aligned. Only a verified durable
		// rollback establishes that the record was NOT committed (Failed); otherwise the outcome is Unknown
		// (bytes may remain) and the sink is Broken. After a sync failure the writer is Broken either way.
		if d.rollbackLocked(n) {
			return Result{Outcome: OutcomeFailed, Reason: cause}, err
		}
		return Result{Outcome: OutcomeUnknown, Reason: ReasonRollbackFailed}, err
	}
	// Post-sync verification: the bytes are written and synced, but the record only counts if the files are
	// STILL the owned ones and the ledger is exactly committed offset + this record. Interference here is
	// terminal, never rolled back (the record may sit in an orphaned or altered file: outcome unknown),
	// and nothing in memory is committed.
	if err := d.verifyLocked(d.off+int64(len(out)), postSyncPhase); err != nil {
		return Result{Outcome: OutcomeUnknown, Reason: ReasonPostSyncInterference}, fmt.Errorf("%w: %w", ErrAuditBroken, err)
	}
	d.seq, d.prev = rec.Seq, h
	d.cseq.Store(rec.Seq)
	d.off += int64(len(out))
	d.ver = versionOf(rec)
	if event == ActivationEvent {
		d.publishRaw(func(s *healthSnap) { s.v2 = true })
	}
	return Result{Outcome: OutcomeDurable, Seq: rec.Seq}, nil
}

const postSyncPhase = "post-sync verification failed; the durable outcome of this record is unknown or orphaned"

// markBroken records the first permanent failure (caller holds mu), publishes it for lock-free health reads
// and wakes the verifier so it stops at once. It never overwrites an earlier cause.
func (d *DurableSink) markBroken(err error) {
	if d.broken != nil {
		return // terminal: the first cause is preserved and never overwritten
	}
	d.broken = err
	code, msg := reasonOf(err, ReasonWriterFailure), err.Error()
	d.publishIncident(func(s *healthSnap) { s.breakTerminal(code, msg) })
	d.termOnce.Do(func() { close(d.terminal) })
}

// verifyLocked re-validates ownership (caller holds mu). Any failure is terminal (Broken); phase, when
// non-empty, prefixes the recorded cause. A success refreshes the verification freshness.
func (d *DurableSink) verifyLocked(expectSize int64, phase string) error {
	fail := func(err error) error {
		if phase != "" {
			err = fmt.Errorf("%s: %w", phase, err)
		}
		if phase == postSyncPhase {
			err = coded(ReasonPostSyncInterference, err)
		}
		d.markBroken(err)
		return err
	}
	if d.lock == nil {
		return fail(fmt.Errorf("%w: ownership lock not held", ErrAuditInterference))
	}
	st, ok := d.f.(statter)
	if !ok {
		return fail(fmt.Errorf("%w: ledger descriptor cannot be inspected", ErrAuditInterference))
	}
	if err := d.guard.verify(st, d.id, d.lock, expectSize); err != nil {
		return fail(err)
	}
	d.markVerified()
	return nil
}

// rollbackLocked removes the unacknowledged bytes of a failed append. n is the number of bytes the
// failed Write actually reported, so the ledger must be exactly off+n bytes. It only truncates after the
// ownership guard confirms the files and that size; any failure (including interference, a failed
// durable sync, or a descriptor position that does not match) leaves the sink permanently broken, and
// interference never truncates.
func (d *DurableSink) rollbackLocked(n int) bool {
	fail := func(err error) bool {
		d.noteRollbackFailure()
		d.markBroken(coded(ReasonRollbackFailed, err))
		return false
	}
	if d.lock == nil {
		return fail(errors.New("rollback refused: ownership lock not held"))
	}
	if err := d.verifyLocked(d.off+int64(n), ""); err != nil {
		return fail(fmt.Errorf("rollback refused: %w", err)) // already fenced by verifyLocked; nothing truncated
	}
	if terr := d.f.Truncate(d.off); terr != nil {
		return fail(terr)
	}
	if _, serr := d.f.Seek(d.off, io.SeekStart); serr != nil {
		return fail(serr)
	}
	// A rollback only counts once the truncation is durable.
	if serr := d.f.Sync(); serr != nil {
		return fail(fmt.Errorf("rollback not durable: %w", serr))
	}
	if err := d.verifyLocked(d.off, ""); err != nil {
		return fail(fmt.Errorf("rollback verification failed: %w", err))
	}
	if pos, perr := d.f.Seek(0, io.SeekCurrent); perr != nil || pos != d.off {
		return fail(fmt.Errorf("rollback left the descriptor at %d, expected %d (err %v)", pos, d.off, perr))
	}
	return true
}

// Close stops the verifier, then closes the ledger and releases the ownership lock. It is safe to call
// more than once. Close waits for the verifier WITHOUT holding d.mu (the verifier needs d.mu to finish an
// in-flight check). Limitation: an Append blocked inside a never-returning fsync holds d.mu, so Close then
// waits for it; a blocked filesystem syscall cannot be interrupted from Go.
func (d *DurableSink) Close() error {
	d.closing.Store(true)
	d.publish(func(s *healthSnap) { s.closing, s.shuttingDown = true, true })
	d.stopOnce.Do(func() { close(d.stop) })
	<-d.done
	// the persistence worker handles the latest state and exits before any descriptor is closed
	d.stopPersister()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if d.mkReady.Load() {
		d.persistIncident(d.snap.Load()) // anything published after the worker's final pass
	}
	var merr error
	if !d.ackOnly && d.mkReady.Load() && d.broken == nil && !d.snap.Load().markerFailed {
		merr = d.finalizeLifecycle()
	}
	err := d.f.Close()
	if err == nil {
		err = merr
	}
	releaseOwnership(d.lock)
	d.lock = nil
	d.guard.close()
	d.publish(func(s *healthSnap) { s.closed, s.retained = true, false })
	return err
}

// finalizeLifecycle (caller holds mu; the verifier and the incident worker are stopped) advances the
// checkpoint and, only when every condition holds, publishes the lifecycle as CLEAN in the same single atomic
// publication. Conditions: the writer is not Broken; the ledger is still the owned file at the committed size;
// no recorder still owns the sink (its accepted work may be pending); no append caller is waiting; any incident
// is durably recorded (it is retained: clean never erases it). Otherwise the lifecycle stays ACTIVE, so the
// next start requires recovery. No timeout path leads here.
func (d *DurableSink) finalizeLifecycle() error {
	st, ok := d.f.(statter)
	if !ok {
		return fmt.Errorf("%w: ledger descriptor cannot be inspected", ErrAuditInterference)
	}
	if err := d.guard.verify(st, d.id, d.lock, d.off); err != nil {
		return err // nothing is blessed
	}
	s := d.snap.Load()
	clean := s.state != StateBroken && !d.recOwned.Load() && d.appenders.Load() == 0 && !s.noClean && d.activeProducers() == 0 &&
		(!hasIncident(s) || s.durableRank >= rankOf(sevOf(s)))
	tip := hexLower(d.prev)
	return d.updateMarker(func(m *stateMarker) bool {
		m.Checkpoint = markerCheckpoint{Seq: d.seq, Hash: tip}
		if clean && !d.cleanDeadlinePassed() && m.Lifecycle.ID == s.lifeID {
			m.Lifecycle.State = lifeClean
		}
		return true
	})
}

// Path returns the file path.
func (d *DurableSink) Path() string { return d.path }

// ReadVerified returns every record of the file at path after verifying the
// whole chain. It never modifies the file.
func ReadVerified(path string) ([]Record, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|securefs.NoFollow, 0) // #nosec G304 -- operator-configured state path; never follows a link
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	recs, _, _, err := parseChain(f)
	return recs, err
}

// StreamVerified is ReadVerified's bounded-memory counterpart (H2-E): it verifies the SAME chain through the
// SAME scanChain verifier, but calls emit for each record one at a time instead of accumulating every record
// into a slice first. Total memory stays O(one record), not O(ledger size), however large the file is. emit's
// own error (e.g. a write failure) stops verification immediately and is returned as-is; a chain or I/O
// failure is returned exactly as ReadVerified would report it.
func StreamVerified(path string, emit func(Record) error) error {
	f, err := os.OpenFile(path, os.O_RDONLY|securefs.NoFollow, 0) // #nosec G304 -- operator-configured state path; never follows a link
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, _, err = scanChain(f, chainState{}, MaxRecordBytes, func(rec Record, _ []byte, _ int64) error {
		return emit(rec)
	})
	return err
}

var (
	durable        atomic.Pointer[DurableSink]
	durableFailure atomic.Uint64
)

// SetDurable installs (or, with nil, removes) the process-wide durable sink
// that Log appends every audit event to.
func SetDurable(d *DurableSink) { durable.Store(d) }

// DurablePath returns the active sink's file path, or "" when none is set.
func DurablePath() string {
	if d := durable.Load(); d != nil {
		return d.Path()
	}
	return ""
}

// DurableWriteFailures counts events the durable sink failed to persist.
func DurableWriteFailures() uint64 { return durableFailure.Load() }

// DurableStatus is the cheap, non-verifying state of the durable sink, for UIs
// and diagnostics. Enabled means a sink is installed, not that its chain is valid.
// Owned means PHYSICAL retention only: this process still holds the lock and ledger descriptors
// (true from open until Close, including after the sink is Broken or fenced). It is NOT verified
// ownership of the current directory entry and NOT permission to write. Healthy is a point-in-time
// health signal (owned, not closed, not Broken, verified recently); it never replaces the verification
// every Append performs. Broken is terminal (every Broken sink, whether from a failed rollback or
// detected interference, rejects all appends). A temporarily incomplete final line seen
// by a READER is not a writer failure and never affects these fields.
type DurableStatus struct {
	Enabled       bool
	Owned         bool
	Healthy       bool
	BrokenReason  string // non-empty only after a permanent write failure
	WriteFailures uint64
	// Closed: the sink has been closed (never healthy again). Stale: no successful ownership verification
	// within 3x the verify interval (for example a blocked fsync delays the verifier). Stale is NOT
	// confirmed interference and does not set BrokenReason; it clears at the next successful verification.
	Closed      bool
	Stale       bool
	VerifiedAge time.Duration

	// H2-A incident metadata (process-local until H2-C adds durable markers: a restart clears it).
	// State moves only Healthy -> Degraded -> Broken and is never cleared by later successful writes or
	// verification. Healthy is false for Degraded and Broken. ReasonCode is the FIRST incident cause,
	// TerminalReasonCode the first terminal writer failure (stable codes; no paths or secrets).
	State              AuditState
	IncidentID         string
	IncidentAt         time.Time
	ReasonCode         ReasonCode
	TerminalReasonCode ReasonCode
	RollbackReasonCode ReasonCode // bounded rollback diagnostic after a rollback failure (never replaces the terminal cause)
	// H2-C: IncidentRestored: the incident came from the durable marker (a restart never clears it).
	// IncidentDurable: the current incident is recorded in the marker. MarkerFailed: the marker could not be
	// published; the writer is fenced (fail closed).
	IncidentRestored bool
	IncidentDurable  bool
	IncidentPending  bool // published in memory, durable write not yet verified
	// H2-C-R2 lifecycle (separate from severity). RecoveryRequired: an incident restored from durable state is
	// unresolved. CriticalEligible: Healthy AND the active lifecycle is durably published (the precondition a
	// future H2-D authorization needs; nothing consumes it yet).
	LifecycleID        string
	LifecycleEpoch     uint64
	LifecycleActive    bool
	UncleanPrevious    bool
	RecoveryRequired   bool
	CriticalEligible   bool
	MarkerFailed       bool
	LostEvents         uint64 // mandatory events known not to be recorded
	UnknownEvents      uint64 // mandatory events whose outcome is unknown
	RejectedEvents     uint64 // mandatory events refused because the writer was Broken
	DroppedEvents      uint64 // events dropped (queue overflow, best-effort losses)
	UnclassifiedEvents uint64 // unregistered events seen
	UnregisteredEvents uint64 // reports from producers without a live registration
	// authentication abuse telemetry: offered = recorded + dropped + still queued. Drops are not incidents.
	TelemetryOffered, TelemetryRecorded, TelemetryDropped uint64
	SchemaV2                                              bool // the ledger can carry a durable operation identity
}

// CurrentDurableStatus reports whether a sink is installed and how many events
// it failed to persist since process start.
func CurrentDurableStatus() DurableStatus {
	var st DurableStatus
	if d := durable.Load(); d != nil {
		st = d.status()
	}
	st.WriteFailures = durableFailure.Load()
	return st
}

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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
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
	broken error // set when a failed append could not be rolled back (guarded by mu)

	// Lock-free health, readable by readiness/status probes while an append holds mu.
	brokenReason atomic.Pointer[string]
	owned        atomic.Bool

	lock *os.File // the ownership lock; held for the sink's lifetime
	id   fileID   // identity of the ledger this sink owns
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
	Seq       uint64 `json:"seq"`
	Time      string `json:"time"`
	Event     string `json:"event"`
	User      string `json:"user"`
	Provider  string `json:"provider,omitempty"`
	Secret    string `json:"secret_name,omitempty"` // #nosec G117 -- holds the secret NAME (metadata), never a value
	Container string `json:"container_id,omitempty"`
	Status    string `json:"status"`
	Prev      string `json:"prev_hash"`
	Hash      string `json:"hash"`
}

// ErrChain reports a record that fails chain verification.
var ErrChain = errors.New("audit chain verification failed")

// ErrAuditLocked reports that another process already owns the durable ledger. Exactly one
// process may write it; a second must not start writing with its own offset and chain tip.
var ErrAuditLocked = errors.New("audit: the durable audit ledger is owned by another process")

// ErrAuditUnsafePath reports a state directory, lock file or ledger that failed the safety checks
// (symlink, wrong type, wrong owner, extra links, replaced during open).
var ErrAuditUnsafePath = errors.New("audit: unsafe audit path")

// ErrAuditBroken is returned by Append once the sink can no longer guarantee a consistent file.
var ErrAuditBroken = errors.New("audit: sink disabled")

func field(b *bytes.Buffer, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	b.Write(n[:])
	b.WriteString(s)
}

func recordHash(prev [sha256.Size]byte, r Record) [sha256.Size]byte {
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

// parseChain reads and verifies the file content. It returns the verified
// records, the byte length of the verified prefix, and the chain tail. A final
// line without a terminating newline that does not parse is a torn write from
// a crash (never acknowledged to a caller) and is excluded from the prefix; any
// other malformed or mismatching line is ErrChain.
func parseChain(r io.Reader) (recs []Record, good int64, seq uint64, prev [sha256.Size]byte, err error) {
	good, seq, prev, err = scanChain(r, 0, [sha256.Size]byte{}, 0, func(rec Record, _ []byte, _ int64) error {
		recs = append(recs, rec)
		return nil
	})
	if err != nil {
		return nil, 0, 0, prev, err
	}
	return recs, good, seq, prev, nil
}

// scanChain is the one chain verifier. It streams r, verifying each line against the
// chain state (seq, prev) it starts from, and calls fn for every acknowledged record
// with its raw line and byte offset (relative to the start of r). It never holds more
// than one line, so the caller decides what to retain. The returned good is the byte
// length of the verified prefix of r, with the same torn-tail rule as parseChain.
//
// maxLine, when positive, bounds a single line: a longer one is ErrChain rather than
// an unbounded allocation. Zero keeps the historical unbounded behaviour.
func scanChain(r io.Reader, seq uint64, prev [sha256.Size]byte, maxLine int, fn func(rec Record, line []byte, start int64) error) (good int64, outSeq uint64, outPrev [sha256.Size]byte, err error) {
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		line, rerr := readChainLine(br, maxLine)
		if errors.Is(rerr, errLineTooLong) {
			return 0, seq, prev, fmt.Errorf("%w: record after seq %d exceeds %d bytes", ErrChain, seq, maxLine)
		}
		if len(line) == 0 && rerr != nil {
			return good, seq, prev, nil
		}
		terminated := len(line) > 0 && line[len(line)-1] == '\n'
		var rec Record
		if jerr := json.Unmarshal(bytes.TrimSpace(line), &rec); jerr != nil {
			if !terminated {
				return good, seq, prev, nil // torn tail
			}
			return 0, seq, prev, fmt.Errorf("%w: malformed record after seq %d", ErrChain, seq)
		}
		if rec.Seq != seq+1 {
			return 0, seq, prev, fmt.Errorf("%w: sequence gap at %d", ErrChain, rec.Seq)
		}
		gotPrev, e1 := hex.DecodeString(rec.Prev)
		gotHash, e2 := hex.DecodeString(rec.Hash)
		if e1 != nil || e2 != nil || len(gotPrev) != sha256.Size || len(gotHash) != sha256.Size ||
			subtle.ConstantTimeCompare(gotPrev, prev[:]) != 1 {
			return 0, seq, prev, fmt.Errorf("%w: bad linkage at seq %d", ErrChain, rec.Seq)
		}
		want := recordHash(prev, rec)
		if subtle.ConstantTimeCompare(gotHash, want[:]) != 1 {
			return 0, seq, prev, fmt.Errorf("%w: hash mismatch at seq %d", ErrChain, rec.Seq)
		}
		if !terminated {
			return good, seq, prev, nil // unterminated: never acknowledged, discard
		}
		if fn != nil {
			if ferr := fn(rec, line, good); ferr != nil {
				return 0, seq, prev, ferr
			}
		}
		good += int64(len(line))
		seq, prev = rec.Seq, want
		if rerr != nil {
			return good, seq, prev, nil
		}
	}
}

var errLineTooLong = errors.New("audit line too long")

// readChainLine reads one line including its newline. With max > 0 it stops with
// errLineTooLong instead of buffering a line longer than max.
func readChainLine(br *bufio.Reader, max int) ([]byte, error) {
	if max <= 0 {
		return br.ReadBytes('\n')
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

// OpenDurable takes exclusive, process-lifetime ownership of the ledger at path and opens it for append.
//
// Order (design 11.1): check the state directory; open and lock dir/audit.lock (ErrAuditLocked when
// another process holds it); only then open the ledger (never following symlinks, append-only), re-check
// that the path is still the opened file, stream-verify the chain, discard a torn final line, and
// position for append. Nothing is created, truncated or written before the lock is held. It refuses a
// file readable or writable by group/other and a ledger whose chain does not verify.
func OpenDurable(path string) (*DurableSink, error) {
	dir := filepath.Dir(path)
	if err := checkStateDir(dir); err != nil {
		return nil, err
	}
	lock, err := acquireOwnership(dir)
	if err != nil {
		return nil, err
	}
	f, id, err := openLedger(path)
	if err != nil {
		releaseOwnership(lock)
		return nil, err
	}
	fail := func(e error) (*DurableSink, error) { _ = f.Close(); releaseOwnership(lock); return nil, e }
	_, good, seq, prev, err := parseChain(f)
	if err != nil {
		return fail(err)
	}
	// good already excludes a torn tail; truncating (under the lock) keeps appends line-aligned.
	if err := f.Truncate(good); err != nil {
		return fail(err)
	}
	if _, err := f.Seek(good, io.SeekStart); err != nil {
		return fail(err)
	}
	d := &DurableSink{f: f, path: path, seq: seq, prev: prev, off: good, lock: lock, id: id}
	d.owned.Store(true)
	return d, nil
}

// Append writes one record and fsyncs before returning.
func (d *DurableSink) Append(event, user, provider, secret, container, status string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.broken != nil {
		return fmt.Errorf("%w after unrecoverable write failure: %v", ErrAuditBroken, d.broken)
	}
	rec := Record{
		Seq: d.seq + 1, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Event: event, User: user, Provider: provider, Secret: secret, Container: container, Status: status,
		Prev: hex.EncodeToString(d.prev[:]),
	}
	h := recordHash(d.prev, rec)
	rec.Hash = hex.EncodeToString(h[:])
	line, err := json.Marshal(rec) // #nosec G117 -- Record carries the secret name only
	if err != nil {
		return err
	}
	out := append(line, '\n')
	_, err = d.f.Write(out)
	if err == nil {
		err = d.f.Sync()
	}
	if err != nil {
		// A short write, ENOSPC or failed fsync may leave a partial or
		// unacknowledged line. Roll the file back to the last acknowledged
		// offset so later appends cannot sit behind garbage (which would make
		// the whole chain unverifiable). If the rollback itself fails, stop
		// writing rather than corrupt the chain.
		d.rollbackLocked()
		return err
	}
	d.seq, d.prev = rec.Seq, h
	d.off += int64(len(out))
	return nil
}

// markBroken records the permanent failure (caller holds mu) and publishes it for lock-free health reads.
func (d *DurableSink) markBroken(err error) {
	d.broken = err
	msg := err.Error()
	d.brokenReason.Store(&msg)
}

// rollbackLocked removes the unacknowledged bytes of a failed append. It is only safe for the owner: it
// requires the ownership lock to be held and the descriptor to still be the owned ledger, and any
// failure leaves the sink permanently broken.
func (d *DurableSink) rollbackLocked() {
	if d.lock == nil {
		d.markBroken(errors.New("rollback refused: ownership lock not held"))
		return
	}
	if st, ok := d.f.(interface{ Stat() (os.FileInfo, error) }); !ok || !descriptorIs(st, d.id) {
		d.markBroken(errors.New("rollback refused: descriptor is not the owned ledger"))
		return
	}
	if terr := d.f.Truncate(d.off); terr != nil {
		d.markBroken(terr)
	} else if _, serr := d.f.Seek(d.off, io.SeekStart); serr != nil {
		d.markBroken(serr)
	}
}

// Close closes the ledger and then releases the ownership lock.
func (d *DurableSink) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.f.Close()
	releaseOwnership(d.lock)
	d.lock = nil
	d.owned.Store(false)
	return err
}

// Path returns the file path.
func (d *DurableSink) Path() string { return d.path }

// ReadVerified returns every record of the file at path after verifying the
// whole chain. It never modifies the file.
func ReadVerified(path string) ([]Record, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-configured state path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	recs, _, _, _, err := parseChain(f)
	return recs, err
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
// Owned means this process still holds the exclusive ledger lock; Healthy means it is owned
// and has not entered the permanently broken state. A temporarily incomplete final line seen
// by a READER is not a writer failure and never affects these fields.
type DurableStatus struct {
	Enabled       bool
	Owned         bool
	Healthy       bool
	BrokenReason  string // non-empty only after a permanent write failure
	WriteFailures uint64
}

// CurrentDurableStatus reports whether a sink is installed and how many events
// it failed to persist since process start.
func CurrentDurableStatus() DurableStatus {
	st := DurableStatus{WriteFailures: durableFailure.Load()}
	if d := durable.Load(); d != nil {
		st.Enabled = true
		st.Owned = d.owned.Load()
		if r := d.brokenReason.Load(); r != nil {
			st.BrokenReason = *r
		}
		st.Healthy = st.Owned && st.BrokenReason == ""
	}
	return st
}

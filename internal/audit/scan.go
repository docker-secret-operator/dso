//go:build unix

package audit

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// Read-only compatibility scanner (H2-C-R2). It answers one question: would the current strict reader accept
// this ledger? It opens the file read-only without following symlinks, takes NO lock, creates nothing, and
// never writes, truncates, repairs, initializes, adopts, acknowledges or activates anything. Memory is bounded:
// one line of at most MaxRecordBytes is held; longer lines are counted and skipped without buffering. The report
// carries counts and sequence numbers only: no record content, names, identifiers or hashes of values.

// Compatibility verdicts. Only ScanCompatible means a normal start would accept the ledger bytes as they are
// (the state marker, ownership and file policy are NOT examined).
const (
	ScanCompatible   = "compatible"
	ScanIncompatible = "incompatible"
	// ScanRecoveryRequired: the chain verifies, but the final line is unacknowledged (a plausible torn tail, or a
	// valid record without its delimiter). Startup would need torn-tail recovery and an acknowledgment.
	ScanRecoveryRequired = "recovery_required"
	// ScanInconclusive: the file could not be read to the end; nothing is claimed.
	ScanInconclusive = "inconclusive"
	// ScanUnstable: the file changed while it was read; nothing is verified. Scan a quiescent ledger or a
	// consistent snapshot.
	ScanUnstable = "unstable"
)

// Findings: the first reason a scan is not "compatible".
const (
	FindingTornTail           = "torn_tail"
	FindingUnterminatedRecord = "unterminated_record"
	FindingCorruptRecord      = "corrupt_record"
	FindingInvalidChain       = "invalid_chain_transition"
	FindingUnsupportedSchema  = "unsupported_schema"
	FindingOversizedRecord    = "oversized_record"
	FindingReadFailed         = "read_failed"
	FindingChanged            = "changed_during_scan"
)

// ScanReport is the content-free result of a scan.
type ScanReport struct {
	Verdict             string         `json:"verdict"`
	Finding             string         `json:"finding,omitempty"`
	Records             uint64         `json:"records"` // complete lines
	MaxRecordBytes      int64          `json:"max_record_bytes"`
	Oversized           uint64         `json:"oversized_records"`
	UnsupportedVersions uint64         `json:"unsupported_versions"`
	StrictFailures      map[string]int `json:"strict_failures"` // by category only
	SchemaVersions      []int          `json:"schema_versions"`
	ChainVerified       bool           `json:"chain_verified"`
	ChainVerifiedSeq    uint64         `json:"chain_verified_through_seq"`
	FirstFailureLine    uint64         `json:"first_failure_line,omitempty"`
	Tail                string         `json:"tail"` // complete | torn | unterminated-record | invalid-unterminated
	// TipHash is the chain tip, reported only for a verified ledger (the operator confirms it for adoption).
	TipHash string `json:"tip_hash,omitempty"`
}

// errNotRegular reports a scan target that is not a regular file.
var errNotRegular = errors.New("audit: scan target is not a regular file")

func strictCategory(err error) string {
	msg := err.Error()
	for _, c := range []struct{ needle, name string }{
		{"invalid UTF-8", "invalid_utf8"}, {"duplicate key", "duplicate_key"}, {"unknown field", "unknown_field"},
		{"unsupported or ambiguous version", "unsupported_version"}, {"missing required", "missing_field"},
		{"null value", "null_value"}, {"trailing data", "trailing_data"}, {"not a JSON object", "not_json"},
		{"malformed", "malformed_json"}, {"unterminated object", "malformed_json"},
	} {
		if strings.Contains(msg, c.needle) {
			return c.name
		}
	}
	return "invalid_field"
}

type scanSnapshot struct {
	size, mtime int64
	ino, dev    uint64
}

func snapshotOf(f *os.File) (scanSnapshot, error) {
	fi, err := f.Stat()
	if err != nil {
		return scanSnapshot{}, err
	}
	if !fi.Mode().IsRegular() {
		return scanSnapshot{}, errNotRegular
	}
	s := scanSnapshot{size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.ino, s.dev = st.Ino, uint64(st.Dev) // #nosec G115 -- identity only
	}
	return s, nil
}

// ScanCompatibility scans the ledger at path.
func ScanCompatibility(path string) (ScanReport, error) { return scanCompatibility(path, nil) }

func scanCompatibility(path string, midway func()) (ScanReport, error) {
	return scanWith(path, midway, nil)
}

// scanWith has two test seams: midway runs after every line, wrap replaces the reader.
func scanWith(path string, midway func(), wrap func(io.Reader) io.Reader) (ScanReport, error) {
	rep := ScanReport{StrictFailures: map[string]int{}, Tail: "complete"}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- explicit operator path
	if err != nil {
		return rep, fmt.Errorf("audit: scan: %w", err)
	}
	defer func() { _ = f.Close() }()
	before, err := snapshotOf(f)
	if err != nil {
		return rep, err
	}
	var src io.Reader = io.LimitReader(f, before.size)
	if wrap != nil {
		src = wrap(src)
	}
	br := bufio.NewReaderSize(src, 1<<16)
	var read int64
	var readErr error
	var st chainState
	chainOK := true
	versions := map[int]bool{}
	var line uint64
	fail := func(finding string) {
		if chainOK {
			chainOK, rep.FirstFailureLine, rep.Finding = false, line, finding
		}
	}
	for {
		var buf []byte
		var n int64
		over := false
		var rerr error
		for {
			part, e := br.ReadSlice('\n')
			n += int64(len(part))
			if !over {
				if n > MaxRecordBytes {
					over, buf = true, nil
				} else {
					buf = append(buf, part...)
				}
			}
			if errors.Is(e, bufio.ErrBufferFull) {
				continue
			}
			rerr = e
			break
		}
		read += n
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			readErr = rerr
			break
		}
		if n == 0 {
			break
		}
		line++
		if n > rep.MaxRecordBytes {
			rep.MaxRecordBytes = n
		}
		terminated := rerr == nil
		if over {
			rep.Oversized++
			fail(FindingOversizedRecord)
			if terminated {
				rep.Records++
			} else {
				rep.Tail = "invalid-unterminated"
			}
		} else {
			rec, derr := decodeRecord(bytes.TrimSpace(buf))
			switch {
			case derr != nil && !terminated && isTornTail(buf):
				rep.Tail = "torn"
			case derr != nil:
				cat := strictCategory(derr)
				rep.StrictFailures[cat]++
				finding := FindingCorruptRecord
				if cat == "unsupported_version" {
					rep.UnsupportedVersions++
					finding = FindingUnsupportedSchema
				}
				fail(finding)
				if terminated {
					rep.Records++
				} else {
					rep.Tail = "invalid-unterminated"
				}
			default:
				// the reader's own transition rule: an unterminated record that would not verify is NOT a
				// recoverable tail
				var next chainState
				ok := true
				if chainOK {
					var verr error
					if next, verr = verifyStep(st, rec); verr != nil {
						ok = false
						fail(FindingInvalidChain)
					}
				}
				switch {
				case !terminated && ok:
					rep.Tail = "unterminated-record" // complete but never acknowledged
				case !terminated:
					rep.Tail = "invalid-unterminated"
				default:
					rep.Records++
					versions[versionOf(rec)] = true
					if chainOK {
						st = next
					}
				}
			}
		}
		if midway != nil {
			midway()
		}
		if rerr != nil {
			break
		}
	}
	for _, v := range []int{schemaV1, schemaV2} {
		if versions[v] {
			rep.SchemaVersions = append(rep.SchemaVersions, v)
		}
	}
	rep.ChainVerified, rep.ChainVerifiedSeq = chainOK, st.seq
	after, err := snapshotOf(f)
	if err != nil {
		return rep, err
	}
	pi, perr := os.Lstat(path)
	moved := perr != nil
	if !moved {
		if s, ok := pi.Sys().(*syscall.Stat_t); !ok || s.Ino != before.ino || uint64(s.Dev) != before.dev { // #nosec G115 -- identity
			moved = true
		}
	}
	switch {
	case after != before || moved:
		rep.Verdict, rep.Finding, rep.ChainVerified = ScanUnstable, FindingChanged, false
	case readErr != nil || (chainOK && read != before.size):
		rep.Verdict, rep.Finding, rep.ChainVerified = ScanInconclusive, FindingReadFailed, false
	case !chainOK || rep.Oversized > 0 || len(rep.StrictFailures) > 0:
		rep.Verdict = ScanIncompatible
	case rep.Tail == "torn":
		rep.Verdict, rep.Finding = ScanRecoveryRequired, FindingTornTail
	case rep.Tail == "unterminated-record":
		rep.Verdict, rep.Finding = ScanRecoveryRequired, FindingUnterminatedRecord
	default:
		rep.Verdict = ScanCompatible
		if st.seq > 0 {
			rep.TipHash = hexLower(st.prev)
		}
	}
	return rep, nil
}

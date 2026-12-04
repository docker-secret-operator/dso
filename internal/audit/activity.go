package audit

import (
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

// Bounded, read-only access to selected events of the durable audit ledger.
//
// This is a reader over the SAME ledger file the DurableSink writes and the export
// verifies; it is not a second audit store and it never writes. Every byte it
// returns has been verified by the one chain verifier (scanChain). It differs from
// ReadVerified only in cost: instead of re-reading and holding the whole file on
// every call it keeps the verified chain tip and a bounded index of matching events,
// verifies just the bytes appended since the last call, and falls back to a full
// streaming verification when it cannot prove the cached prefix is still the file.
//
// What the cache does and does not guarantee:
//   - Appended records are always verified before they are served, linked to the
//     cached tip.
//   - The most recently verified record is re-read and compared on every call, so an
//     edit at the tip is noticed at once.
//   - The file identity (device+inode) and size are checked on every call, so a
//     replaced or truncated file triggers a full re-verification.
//   - An in-place edit of an OLDER record that keeps the file's size and identity is
//     only noticed by the periodic full re-verification (fullReverifyEvery). Until
//     then previously verified events may be served from the index. The export
//     endpoint, which verifies the whole file on every request, is unchanged and
//     remains the way to obtain a complete proof.

const (
	// DefaultActivityIndex is how many matching events the reader retains (newest).
	DefaultActivityIndex = 10000
	// MaxActivityPage is the largest page a caller may request.
	MaxActivityPage = 100
	// maxActivityLine bounds one ledger line while scanning. Real records are a few
	// hundred bytes; anything larger than the ledger-wide MaxRecordBytes is corruption, not buffered.
	maxActivityLine = MaxRecordBytes
	// fullReverifyEvery bounds how long an untouched prefix is trusted from the cache.
	fullReverifyEvery = 5 * time.Minute
)

// ErrActivityLimit reports a page size outside 1..MaxActivityPage.
var ErrActivityLimit = errors.New("audit: activity limit out of range")

// AuthEvent is the redacted view of one ledger record: no hashes, no provider, secret
// name or container id.
type AuthEvent struct {
	Seq    uint64 `json:"seq"`
	Time   string `json:"time"`
	Event  string `json:"event"`
	Actor  string `json:"actor"`
	Status string `json:"status"`
}

// ActivityPage is one page of events, newest first.
type ActivityPage struct {
	Events []AuthEvent `json:"events"`
	// HasMore is true when older events exist and can be fetched with NextBeforeSeq.
	HasMore       bool   `json:"has_more"`
	NextBeforeSeq uint64 `json:"next_before_seq,omitempty"`
	// WindowTruncated is true when the oldest retained event has been reached but older
	// matching events exist in the ledger beyond the reader's bounded index.
	WindowTruncated bool `json:"window_truncated"`
	// VerifiedThroughSeq is the ledger sequence number the chain has been verified to.
	VerifiedThroughSeq uint64 `json:"verified_through_seq"`
}

type activityFile interface {
	io.Reader
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
}

type activityState struct {
	dev, ino   uint64
	off        int64      // verified, acknowledged prefix length
	chain      chainState // verified chain tip (sequence, hash, schema version)
	lastStart  int64      // offset of the last verified line
	lastDigest [sha256.Size]byte
	haveLast   bool
	index      []AuthEvent // ascending by Seq
	dropped    bool        // matching events older than index[0] were discarded
	verifiedAt time.Time   // when the whole file was last verified from byte 0
}

// ActivityReader serves ActivityPage values for one ledger file.
type ActivityReader struct {
	path     string
	match    map[string]struct{}
	maxIndex int
	open     func(string) (activityFile, error)
	now      func() time.Time

	mu sync.Mutex
	st *activityState
}

// NewActivityReader returns a reader over the ledger at path retaining the newest
// maxIndex events whose Event is one of names (DefaultActivityIndex when <= 0).
func NewActivityReader(path string, names []string, maxIndex int) *ActivityReader {
	if maxIndex <= 0 {
		maxIndex = DefaultActivityIndex
	}
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	return &ActivityReader{
		path:     path,
		match:    m,
		maxIndex: maxIndex,
		open:     func(p string) (activityFile, error) { return os.OpenFile(p, os.O_RDONLY|securefs.NoFollow, 0) }, // #nosec G304 -- operator-configured state path; never follows a link
		now:      time.Now,
	}
}

var (
	sharedMu      sync.Mutex
	sharedReaders = map[string]*ActivityReader{}
)

// SharedActivityReader returns the process-wide reader for path, creating it on first
// use, so every request shares one verified cache.
func SharedActivityReader(path string, names []string) *ActivityReader {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if r, ok := sharedReaders[path]; ok {
		return r
	}
	r := NewActivityReader(path, names, 0)
	sharedReaders[path] = r
	return r
}

// Page returns up to limit events, newest first, older than beforeSeq when beforeSeq
// is non-zero. It verifies (incrementally where it can prove it is safe) before it
// answers and returns an error wrapping ErrChain when the ledger does not verify.
func (r *ActivityReader) Page(limit int, beforeSeq uint64) (ActivityPage, error) {
	if limit < 1 || limit > MaxActivityPage {
		return ActivityPage{}, ErrActivityLimit
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.refreshLocked(); err != nil {
		r.st = nil // never serve a cache that failed verification
		return ActivityPage{}, err
	}
	st := r.st
	// end is the number of index entries older than beforeSeq (all when beforeSeq == 0).
	end := len(st.index)
	if beforeSeq > 0 {
		end = sort.Search(len(st.index), func(i int) bool { return st.index[i].Seq >= beforeSeq })
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	page := ActivityPage{VerifiedThroughSeq: st.chain.seq, Events: make([]AuthEvent, 0, end-start)}
	for i := end - 1; i >= start; i-- {
		page.Events = append(page.Events, st.index[i])
	}
	if start > 0 {
		page.HasMore = true
		page.NextBeforeSeq = st.index[start].Seq
	} else if st.dropped && end > 0 {
		page.WindowTruncated = true
	}
	return page, nil
}

func (r *ActivityReader) refreshLocked() error {
	f, err := r.open(r.path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	var dev, ino uint64
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(sys.Dev), sys.Ino // #nosec G115 -- identity only
	}
	st := r.st
	full := st == nil || st.dev != dev || st.ino != ino || fi.Size() < st.off ||
		r.now().Sub(st.verifiedAt) >= fullReverifyEvery
	if !full && st.haveLast {
		// the last verified record must still be byte-for-byte what we verified
		n := st.off - st.lastStart
		if n <= 0 || n > maxActivityLine {
			full = true
		} else {
			if _, err := f.Seek(st.lastStart, io.SeekStart); err != nil {
				return err
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(f, buf); err != nil || sha256.Sum256(buf) != st.lastDigest {
				full = true
			}
		}
	}
	if full {
		st = &activityState{dev: dev, ino: ino, verifiedAt: r.now()}
	}
	if _, err := f.Seek(st.off, io.SeekStart); err != nil {
		return err
	}
	var lastLine []byte
	var lastStart int64
	good, cst, err := scanChain(f, st.chain, maxActivityLine, func(rec Record, line []byte, start int64) error {
		lastLine, lastStart = line, st.off+start
		if _, ok := r.match[rec.Event]; ok {
			st.index = append(st.index, AuthEvent{Seq: rec.Seq, Time: rec.Time, Event: rec.Event, Actor: rec.User, Status: rec.Status})
			if len(st.index) > r.maxIndex {
				drop := len(st.index) - r.maxIndex
				st.index = append(st.index[:0:0], st.index[drop:]...)
				st.dropped = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if lastLine != nil {
		st.lastStart, st.lastDigest, st.haveLast = lastStart, sha256.Sum256(lastLine), true
	}
	st.off += good
	st.chain = cst
	r.st = st
	return nil
}

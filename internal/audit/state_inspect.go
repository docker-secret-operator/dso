//go:build unix

package audit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Lock-free, read-only operator inspection (H2-E) and verified export staging.

// EvidenceFile is one preserved torn-tail evidence file. Its content is not read.
type EvidenceFile struct {
	Name string
	Size int64
}

// StateInfo describes the durable state next to a ledger. Initialized is false when there is no marker.
type StateInfo struct {
	Initialized      bool
	InitMethod       string // fresh | adopted
	AdoptedSeq       uint64
	SchemaVersion    int
	SchemaActivation string
	CheckpointSeq    uint64
	LifecycleState   string
	LifecycleEpoch   uint64
	IncidentOpen     bool
	Evidence         []EvidenceFile
	EvidenceLimit    int
}

// InspectState reads the marker and lists evidence files. It takes no lock and changes nothing; a running
// writer may change the state immediately afterwards.
func InspectState(path string) (StateInfo, error) {
	info := StateInfo{EvidenceLimit: maxEvidenceFiles}
	h, err := openDirHandle(filepath.Dir(path))
	if err != nil {
		return info, err
	}
	defer h.close()
	names, err := h.f.Readdirnames(-1)
	if err != nil {
		return info, err
	}
	sort.Strings(names)
	for _, n := range names {
		if !strings.HasPrefix(n, evidencePrefix) || !strings.HasSuffix(n, evidenceSuffix) {
			continue
		}
		st, serr := h.statAt(n)
		if serr != nil {
			return info, serr
		}
		info.Evidence = append(info.Evidence, EvidenceFile{Name: n, Size: st.Size})
	}
	m, raw, err := loadMarkerLockFree(h)
	if err != nil || raw == nil {
		return info, err
	}
	info.Initialized = true
	info.InitMethod, info.AdoptedSeq = m.Init.Method, m.Init.AdoptedSeq
	info.SchemaVersion, info.SchemaActivation = m.Schema.Version, m.Schema.Activation
	info.CheckpointSeq = m.Checkpoint.Seq
	info.LifecycleState, info.LifecycleEpoch = m.Lifecycle.State, m.Lifecycle.Epoch
	info.IncidentOpen = m.Incident != nil && m.Incident.State == incOpen
	return info, nil
}

// SpoolVerified verifies the ledger at path while copying its records, one JSON object per line, into a new
// private file in dir, and returns that file positioned at its start. On any failure the file is removed, so
// a verified prefix of a ledger that fails later is never handed out. At least min records are required (a
// ledger that shrank since an earlier verification is refused). The caller removes the file.
func SpoolVerified(path, dir string, min int, encode func(io.Writer, Record) error) (_ *os.File, err error) {
	f, err := os.CreateTemp(dir, ".dso-audit-export-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	n := 0
	out := &boundedWriter{w: f, left: maxExportBytes}
	if err = StreamVerified(path, func(r Record) error { n++; return encode(out, r) }); err != nil {
		return nil, err
	}
	if n < min {
		return nil, errors.New("audit: the ledger has fewer records than when it was verified")
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return f, nil
}

// maxExportBytes bounds the staging file of one export. A larger ledger is refused, never truncated.
var maxExportBytes int64 = 1 << 30

type boundedWriter struct {
	w    io.Writer
	left int64
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > b.left {
		return 0, fmt.Errorf("%w: the export is larger than %d bytes", ErrResourceLimit, maxExportBytes)
	}
	n, err := b.w.Write(p)
	b.left -= int64(n)
	return n, err
}

// inspectAttempts bounds how often a lock-free reader re-reads a marker that a writer replaced while it was
// being read (the replaced file then has no link left).
const inspectAttempts = 20

// loadMarkerLockFree is loadMarker for readers without the ownership lock. A persistent problem is still
// reported after the bounded attempts.
func loadMarkerLockFree(h *dirHandle) (m *stateMarker, raw []byte, err error) {
	for i := 0; i < inspectAttempts; i++ {
		if m, raw, err = loadMarker(h); err == nil || !errors.Is(err, ErrAuditMarker) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return m, raw, err
}

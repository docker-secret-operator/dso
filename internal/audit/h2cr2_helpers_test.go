//go:build unix

package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// H2-C-R2 contract: a writer start never creates or adopts state. Older tests that need a working writer on a
// fresh or legacy fixture go through these helpers, which perform the EXPLICIT initialization or (root seam)
// adoption first and then open normally. Tests of the refusals call openDurable / OpenDurable directly.
func prepareState(p string) {
	if _, err := os.Lstat(filepath.Join(filepath.Dir(p), stateFileName)); err == nil {
		return
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Size() == 0 {
		_ = initializeLedger(p, openOptions{})
		return
	}
	f, err := os.Open(p)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	recs, _, st, err := parseChain(f)
	if err != nil || len(recs) == 0 {
		return
	}
	_ = adoptLegacyLedger(p, AdoptRequest{ConfirmProvenance: true, ExpectedRecords: st.seq, ExpectedTipHash: hexLower(st.prev)},
		adoptOptions{euid: func() int { return 0 }})
}

func testOpen(p string) (*DurableSink, error) { prepareState(p); return openDurable(p, openOptions{}) }

func testOpenWith(p string, o openOptions) (*DurableSink, error) {
	prepareState(p)
	return openDurable(p, o)
}

// currentLife returns the marker's writer lifecycle identity ("000..." when there is no readable marker).
func currentLife(p string) string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(p), stateFileName))
	if err == nil {
		if m, derr := decodeMarker(b); derr == nil {
			return m.Lifecycle.ID
		}
	}
	return strings.Repeat("0", 32)
}

func ackAs(p, id string, o ackOptions) error { return acknowledgeIncident(p, id, currentLife(p), o) }

func fmtReport(r ScanReport) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// replaceWithNewFile puts a different file at p. The new file is created while
// the old one still exists, so it cannot be given the old inode number; removing
// first would allow that on ext4, which reuses freed inodes immediately.
func replaceWithNewFile(t *testing.T, p string, b []byte) {
	t.Helper()
	tmp := p + ".replacement"
	must(t, os.WriteFile(tmp, b, 0o600))
	must(t, os.Rename(tmp, p))
}

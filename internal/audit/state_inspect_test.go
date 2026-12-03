//go:build unix

package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func jsonLine(w io.Writer, r Record) error { return json.NewEncoder(w).Encode(r) }

func writeGolden(t *testing.T, p string, n int) {
	t.Helper()
	must(t, os.WriteFile(p, []byte(goldenLedger(n)), 0o600))
}

func entriesWithPrefix(t *testing.T, dir string) int {
	t.Helper()
	e, err := os.ReadDir(dir)
	must(t, err)
	return len(e)
}

func TestSpoolVerified_MalformedTailAndOutputFailureLeaveNothing(t *testing.T) {
	dir, out := ownedDir(t), ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	writeGolden(t, p, 3)
	f, err := SpoolVerified(p, out, 3, jsonLine)
	must(t, err)
	_ = f.Close()
	must(t, os.Remove(f.Name()))

	boom := errors.New("injected output failure")
	if _, err := SpoolVerified(p, out, 3, func(io.Writer, Record) error { return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := SpoolVerified(p, out, 4, jsonLine); err == nil {
		t.Fatal("a shrunken ledger was accepted")
	}
	// a complete but invalid final record after a valid prefix
	must(t, os.WriteFile(p, append([]byte(goldenLedger(3)), []byte("{\"bad\":1}\n")...), 0o600))
	if _, err := SpoolVerified(p, out, 0, jsonLine); !errors.Is(err, ErrChain) {
		t.Fatal(err)
	}
	if n := entriesWithPrefix(t, out); n != 0 {
		t.Fatal("staging files left:", n)
	}
}

// The verifier's retained heap does not grow with the number of records it has passed.
func TestStreamVerified_RetainedMemoryIsIndependentOfLedgerLength(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	must(t, initializeLedger(p, openOptions{}))
	d, err := openDurable(p, openOptions{})
	must(t, err)
	const n = 4000
	user := string(bytes.Repeat([]byte("u"), 400))
	for i := 0; i < n; i++ {
		must(t, d.Append("auth_login", user, "", fmt.Sprint(i), "", "success"))
	}
	must(t, d.Close())
	var base, peak runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&base)
	count := 0
	must(t, StreamVerified(p, func(Record) error {
		if count++; count == n-1 {
			runtime.GC()
			runtime.ReadMemStats(&peak)
		}
		return nil
	}))
	if count != n || int64(peak.HeapAlloc)-int64(base.HeapAlloc) > 512<<10 {
		t.Fatalf("records=%d retained=%d bytes", count, int64(peak.HeapAlloc)-int64(base.HeapAlloc))
	}
}

func TestInspectState_ReportsMarkerWithoutChangingAnything(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	info, err := InspectState(p)
	must(t, err)
	if info.Initialized || entriesWithPrefix(t, dir) != 0 {
		t.Fatalf("%+v", info)
	}
	must(t, initializeLedger(p, openOptions{}))
	before := snapshotFiles(t, dir)
	info, err = InspectState(p)
	must(t, err)
	if !info.Initialized || info.InitMethod != initFresh || info.SchemaVersion != 1 || info.IncidentOpen {
		t.Fatalf("%+v", info)
	}
	requireUnchanged(t, dir, before)
}

func TestRuntimeStats_CountsRefusedAuthorizations(t *testing.T) {
	d, _, _ := h1aSink(t)
	before := CurrentRuntimeStats().AuthorizationRefusals
	r, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	defer abandon(d)
	if _, err := r.Authorize(t.Context(), Operation{}); err == nil {
		t.Fatal("a zero operation was authorized")
	}
	if CurrentRuntimeStats().AuthorizationRefusals != before+1 {
		t.Fatal("refusal not counted")
	}
}

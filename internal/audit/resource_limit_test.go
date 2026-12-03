//go:build unix

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResourceLimits_FailExplicitly(t *testing.T) {
	dir, out := ownedDir(t), ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	must(t, os.WriteFile(p, []byte(goldenLedger(3)), 0o600))

	old := maxExportBytes
	maxExportBytes = 10
	_, err := SpoolVerified(p, out, 0, jsonLine)
	maxExportBytes = old
	if !errors.Is(err, ErrResourceLimit) || entriesWithPrefix(t, out) != 0 {
		t.Fatal(err)
	}

	oldL := maxLifecycles
	defer func() { maxLifecycles = oldL }()
	maxLifecycles = 0
	_, err = nextState(chainState{ver: schemaV2, life: true}, Record{Seq: 9, Version: schemaV2, Event: LifecycleEvent, OperationID: "0123456789abcdef0123456789abcdef"})
	if !errors.Is(err, ErrResourceLimit) || errors.Is(err, ErrChain) {
		t.Fatal(err)
	}
}

package agent

import (
	"errors"
	"os"
	"testing"

	"go.uber.org/zap"
)

func TestPersist_FileSyncFailureKeepsThePreviousJournal(t *testing.T) {
	st, dir := stagedTracker(t, zap.NewNop())
	if err := st.StartRotationWithID("kept", "p", "s", "c", "n"); err != nil {
		t.Fatal(err)
	}
	orig := syncStateFileFn
	t.Cleanup(func() { syncStateFileFn = orig })
	syncStateFileFn = func(*os.File) error { return errors.New("injected file sync failure") }
	if err := st.StartRotationWithID("lost", "p", "s2", "c2", "n2"); err == nil {
		t.Fatal("a write that was never synced was reported as committed")
	}
	if st.recordByID("lost") != nil {
		t.Fatal("memory holds a record that was not committed")
	}
	syncStateFileFn = orig
	re, err := NewStateTracker(dir, zap.NewNop())
	if err != nil || re.recordByID("kept") == nil || re.recordByID("lost") != nil {
		t.Fatalf("previous journal not preserved: %v", err)
	}
}

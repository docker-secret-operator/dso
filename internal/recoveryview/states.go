package recoveryview

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/docker-secret-operator/dso/internal/agent"
)

// StatesResult is the raw, decoded journal as seen read-only in a state
// directory. Journal is one of the Journal* constants; States is non-nil only
// when Journal == JournalOK.
type StatesResult struct {
	Journal      string
	JournalError string
	AllBlocked   bool // the agent's guard blocks every service (unreadable/corrupt journal)
	States       map[string]*agent.RotationState
}

// LoadStates reads rotations.json in stateDir without modifying anything and
// returns the decoded records for consumers (such as delivery diagnostics) that
// need more of each record than Report exposes. It applies the same read rules
// as Load: regular files only, size-bounded, nothing created or quarantined.
func LoadStates(stateDir string) StatesResult {
	st, err := os.Stat(stateDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return StatesResult{Journal: JournalStateDirMissing, JournalError: "state directory does not exist"}
	case err != nil:
		return StatesResult{Journal: JournalUnreadable, JournalError: err.Error()}
	case !st.IsDir():
		return StatesResult{Journal: JournalUnreadable, JournalError: "state directory path is not a directory"}
	}
	data, err := readRegular(filepath.Join(stateDir, JournalFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return StatesResult{Journal: JournalAbsent}
	case err != nil:
		return StatesResult{Journal: JournalUnreadable, JournalError: err.Error(), AllBlocked: true}
	}
	raw := map[string]*agent.RotationState{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return StatesResult{Journal: JournalCorrupt, JournalError: err.Error(), AllBlocked: true}
	}
	return StatesResult{Journal: JournalOK, States: raw}
}

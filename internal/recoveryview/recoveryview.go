// Package recoveryview is a strictly read-only view of the agent's rotation
// journal (<state dir>/rotations.json) for `dso recovery list|explain`.
//
// It never calls agent.NewStateTracker or any StateTracker method: loading
// through the tracker can migrate the journal (rewrite it, write a
// rotations.json.legacy-* backup) and quarantines an unparsable file by renaming
// it to rotations.json.corrupt-*. This package only opens files O_RDONLY, lists
// the state directory and decodes the bytes into the exported
// agent.RotationState type (the persisted record format). Nothing is created,
// renamed, written or deleted.
//
// The blocking rules restate the agent's operation guard
// (internal/agent/operation_guard.go, journalGuard.RotationBlocked) and status
// vocabulary (state_tracker.go) as they are written today; they are not
// imported because that logic is unexported. A change to the guard must be
// mirrored here.
package recoveryview

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/internal/securefs"
)

// DefaultStateDir is the agent's production state directory
// (internal/agent defaultTriggerStateDir).
const DefaultStateDir = "/var/lib/dso/state"

// JournalFile is the journal's file name inside the state directory.
const JournalFile = "rotations.json"

// SchemaVersion of the JSON documents produced by `dso recovery`.
const SchemaVersion = 1

// Journal states.
const (
	JournalOK              = "ok"                // read and decoded
	JournalAbsent          = "absent"            // state dir exists, no rotations.json: no operation recorded
	JournalStateDirMissing = "state_dir_missing" // the state directory itself does not exist
	JournalUnreadable      = "unreadable"        // exists but could not be read (permission, I/O, not a regular file)
	JournalCorrupt         = "corrupt"           // read but not decodable as a journal
)

// Blocking verdicts for one record.
const (
	BlocksYes      = "yes"      // the guard refuses new rotations of the matching service
	BlocksPossibly = "possibly" // in_progress: blocks if inherited from a previous agent process
	BlocksNo       = "no"
)

// Record is one journal record as shown by `dso recovery`. It never carries a
// secret value (the journal stores none; secret_version is an opaque id).
type Record struct {
	Key            string    `json:"journal_key"`
	KeyShape       string    `json:"key_shape"` // operation, legacy, preserved, duplicate, ambiguous
	RotationID     string    `json:"rotation_id,omitempty"`
	Provider       string    `json:"provider,omitempty"`
	Secret         string    `json:"secret,omitempty"`
	Service        string    `json:"service,omitempty"`
	Strategy       string    `json:"strategy,omitempty"`
	OriginalIDs    []string  `json:"original_container_ids,omitempty"`
	CandidateIDs   []string  `json:"candidate_container_ids,omitempty"`
	Status         string    `json:"status"`
	Transition     string    `json:"last_transition,omitempty"`
	PendingIntent  string    `json:"pending_intent,omitempty"`
	OperationState string    `json:"operation_state,omitempty"`
	ManualReasons  []string  `json:"manual_reasons,omitempty"`
	LastUpdate     time.Time `json:"last_update"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	Detail         string    `json:"detail,omitempty"`
	Blocks         string    `json:"blocks_new_rotations"`
	Unrecognized   []string  `json:"unrecognized,omitempty"` // status/transition values this binary does not know
	Resolved       bool      `json:"-"`
}

// Report is the result of reading the journal.
type Report struct {
	Schema        int      `json:"schema_version"`
	StateDir      string   `json:"state_dir"`
	JournalPath   string   `json:"journal_path"`
	Journal       string   `json:"journal_state"`
	JournalError  string   `json:"journal_error,omitempty"`
	AllBlocked    bool     `json:"all_rotations_blocked"` // the guard blocks every service (unreadable/corrupt journal)
	Records       []Record `json:"records"`               // unresolved, blocked or unrecognized records only
	ResolvedCount int      `json:"resolved_records"`      // completed/recovered records not listed
	Evidence      []string `json:"preserved_files,omitempty"`

	all []Record // every decoded record, resolved ones included (for Find)
}

// Blocked reports whether anything in the report blocks (or may block) rotation.
func (r *Report) Blocked() bool {
	if r.AllBlocked {
		return true
	}
	for _, rec := range r.Records {
		if rec.Blocks != BlocksNo {
			return true
		}
	}
	return false
}

var knownStatus = map[string]bool{
	"in_progress": true, "completed": true, "rollback_required": true, "recovered": true, "critical_error": true,
}

// knownTransitions are the transition names this binary writes (internal/rotation).
var knownTransitions = map[string]bool{}

func init() {
	for _, t := range []string{
		rotation.TrIntentCreateCandidate, rotation.TrCandidateCreated, rotation.TrCandidateReady,
		rotation.TrIntentHandoff, rotation.TrHandoffDone, rotation.TrIntentSwap, rotation.TrSwapCommitted,
		rotation.TrIntentCleanup, rotation.TrCompleted, rotation.TrIntentRollback, rotation.TrRolledBack,
		rotation.TrFailed, rotation.TrIntentRenameOriginal, rotation.TrIntentStopOriginal,
		rotation.TrOriginalStopped, rotation.TrIntentStartReplacement, rotation.TrReplacementStarted,
		rotation.TrGateStarted, rotation.TrIntentDeliverSecrets, rotation.TrDeliveryPartial,
		rotation.TrSecretsDelivered, rotation.TrIntentReleaseGate, rotation.TrGateReleased,
		rotation.TrIntentSignalPublish, rotation.TrSignalPublished, rotation.TrIntentSignalReload,
		rotation.TrSignalReloadSent, rotation.TrSignalDone, rotation.TrSignalFailed, rotation.TrAttemptBegin,
	} {
		knownTransitions[t] = true
	}
}

// Load reads the journal in stateDir without modifying anything.
func Load(stateDir string) Report {
	rep := Report{Schema: SchemaVersion, StateDir: stateDir, JournalPath: filepath.Join(stateDir, JournalFile), Records: []Record{}}

	st, err := os.Stat(stateDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		rep.Journal = JournalStateDirMissing
		rep.JournalError = "state directory does not exist (the agent never ran here, or --state-dir is wrong)"
		return rep
	case err != nil:
		rep.Journal, rep.JournalError = JournalUnreadable, err.Error()
		return rep
	case !st.IsDir():
		rep.Journal, rep.JournalError = JournalUnreadable, "state directory path is not a directory"
		return rep
	}
	rep.Evidence = preservedFiles(stateDir)

	data, err := readRegular(rep.JournalPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		rep.Journal = JournalAbsent
		return rep
	case err != nil:
		// The agent treats this as unreadable: every rotation is blocked.
		rep.Journal, rep.JournalError, rep.AllBlocked = JournalUnreadable, err.Error(), true
		return rep
	}

	raw := map[string]*agent.RotationState{}
	if err := json.Unmarshal(data, &raw); err != nil {
		// The agent would quarantine this file at its next start and block every
		// rotation. This command leaves it exactly as it is.
		rep.Journal, rep.JournalError, rep.AllBlocked = JournalCorrupt, err.Error(), true
		return rep
	}
	rep.Journal = JournalOK

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := raw[k]
		if r == nil {
			rep.Records = append(rep.Records, Record{Key: k, KeyShape: keyShape(k), Status: "", Blocks: BlocksNo,
				Unrecognized: []string{"null record"}})
			continue
		}
		rec := toRecord(k, r)
		rep.all = append(rep.all, rec)
		if rec.Resolved && len(rec.Unrecognized) == 0 {
			rep.ResolvedCount++
			continue
		}
		rep.Records = append(rep.Records, rec)
	}
	return rep
}

// readRegular reads path only if it is a regular file (never follows into a
// FIFO or device, which could block or have side effects).
func readRegular(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|securefs.NoFollow, 0) // #nosec G304 -- fixed file name in an operator-chosen state dir; a link swapped in after the check is refused
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(b) > maxJournalBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxJournalBytes)
	}
	return b, nil
}

const maxJournalBytes = 64 << 20

func preservedFiles(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, JournalFile+".corrupt-") || strings.HasPrefix(n, JournalFile+".legacy-") {
			out = append(out, n)
		}
	}
	return out
}

func keyShape(k string) string {
	switch {
	case strings.HasPrefix(k, "journal:"):
		return "operation"
	case strings.HasPrefix(k, "dup:"):
		return "duplicate"
	case strings.HasPrefix(k, "ambiguous:"):
		return "ambiguous"
	case strings.HasPrefix(k, "preserved:"):
		return "preserved"
	}
	return "legacy"
}

func toRecord(k string, r *agent.RotationState) Record {
	rec := Record{
		Key: k, KeyShape: keyShape(k), RotationID: r.RotationID, Provider: r.ProviderName, Secret: r.SecretName,
		Service: r.ServiceID, Strategy: r.Strategy, OriginalIDs: r.OriginalIDs(), CandidateIDs: r.CandidateContainerIDs,
		Status: r.Status, Transition: r.Transition, PendingIntent: r.PendingIntent, OperationState: r.OperationState,
		LastUpdate: r.LastUpdate, ErrorMessage: r.ErrorMessage, Detail: r.Detail,
	}
	for _, a := range r.Attempts {
		if a.ManualReason != "" {
			rec.ManualReasons = append(rec.ManualReasons, a.ManualReason)
		}
	}
	if !knownStatus[r.Status] {
		rec.Unrecognized = append(rec.Unrecognized, "status "+quote(r.Status))
	}
	if r.Transition != "" && !knownTransitions[r.Transition] {
		rec.Unrecognized = append(rec.Unrecognized, "transition "+quote(r.Transition))
	}
	if r.PendingIntent != "" && !knownTransitions[r.PendingIntent] {
		rec.Unrecognized = append(rec.Unrecognized, "pending intent "+quote(r.PendingIntent))
	}
	switch r.Status {
	case "critical_error":
		rec.Blocks = BlocksYes
	case "in_progress":
		rec.Blocks = BlocksPossibly
	default:
		rec.Blocks = BlocksNo
	}
	rec.Resolved = r.Status == "completed" || r.Status == "recovered"
	return rec
}

func quote(s string) string { return fmt.Sprintf("%q", s) }

// ErrNotFound: no journal record has the requested rotation id or key.
var ErrNotFound = errors.New("no journal record with that rotation id or journal key")

// Find returns the records matching id (as rotation_id or journal key) from a
// FULL read (resolved records included). More than one match is possible for
// duplicate-identity records.
func Find(stateDir, id string) (Report, []Record, error) {
	rep := Load(stateDir)
	if rep.Journal != JournalOK {
		return rep, nil, nil
	}
	var out []Record
	for _, r := range rep.all {
		if r.Key == id || (r.RotationID != "" && r.RotationID == id) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return rep, nil, ErrNotFound
	}
	return rep, out, nil
}

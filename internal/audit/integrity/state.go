//go:build unix

// Package integrity publishes checkpoints of the durable audit ledger to an
// evidence store and tells the writer whether new protected operations remain
// eligible. Nothing in the agent starts it yet: activation is not implemented.
//
// Its local state is not independent evidence. Whoever controls the DSO account
// or root can restore an earlier state; only a verifier run elsewhere (see
// VerifyStore) notices that.
package integrity

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/securefs"
)

const stateFormat = 1

var (
	ErrStateMissing = errors.New("integrity: continuity state is missing; no new allowance is created")
	ErrState        = errors.New("integrity: continuity state is unusable")
	// ErrPersistUnknown: the new state is in place but its durability is unconfirmed.
	ErrPersistUnknown = errors.New("integrity: state replaced but durability unconfirmed")
)

// Upper bounds on the freshness limits: larger values overflow time.Duration or
// wrap the record ceiling, and activation cannot be undone.
const (
	maxAgeLimit     = 1 << 30 // seconds, about 34 years
	maxRecordsLimit = 1 << 32
)

// state is everything that must survive a restart. Keys are public keys.
type state struct {
	Format       int    `json:"format"`
	LedgerID     string `json:"ledger_id"`
	ActivationID string `json:"activation_id"`
	Policy       string `json:"policy"`
	MaxAge       uint64 `json:"max_age_seconds"`
	MaxUnanch    uint64 `json:"max_unanchored_records"`

	TrustedKey string   `json:"trusted_key"`                  // current verification key
	Retired    []string `json:"retired_keys"`                 // kept for historical verification
	NextKey    string   `json:"next_key,omitempty"`           // rotation requested, not yet effective
	LastNumber uint64   `json:"last_number"`                  // newest acknowledged checkpoint
	Last       string   `json:"last_checkpoint"`              // its stored form
	Pending    string   `json:"pending_checkpoint,omitempty"` // signed, outcome not yet confirmed

	// Freshness: the age of the last acknowledgment never decreases across restarts.
	AckWall   int64  `json:"acknowledged_unix"`
	AgeFloor  uint64 `json:"age_floor_seconds"`
	Violation string `json:"violation,omitempty"` // sticky until an explicit recovery

	// Backend is where evidence is published. It is recorded at activation and
	// never taken from ordinary configuration.
	Backend *evidence.S3Config `json:"backend,omitempty"`
}

func loadState(path string) (*state, error) {
	b, err := securefs.ReadPrivateFile(path, 1<<16)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrStateMissing
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrState, err)
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%w: not valid", ErrState)
	}
	again, err := json.Marshal(&s)
	if err != nil || string(again) != string(b) || s.Format != stateFormat {
		return nil, fmt.Errorf("%w: not the canonical form of format %d", ErrState, stateFormat)
	}
	if s.MaxAge > maxAgeLimit || s.MaxUnanch > maxRecordsLimit {
		return nil, fmt.Errorf("%w: freshness limits out of range", ErrState)
	}
	return &s, nil
}

// syncStateDir is a variable so tests can fail the directory sync.
var syncStateDir = func(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- a directory whose chain was just checked
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// writeState replaces path atomically; create refuses an existing file.
func writeState(path string, s *state, create bool) error {
	dir := filepath.Dir(path)
	if err := securefs.EnsureDir(dir); err != nil {
		return fmt.Errorf("%w: %v", ErrState, err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	var r [12]byte
	if _, err := io.ReadFull(rand.Reader, r[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".integrity-"+hex.EncodeToString(r[:]))
	f, err := securefs.CreateExclusive(tmp, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }() // gone already after a rename
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if create {
		err = os.Link(tmp, path)
	} else {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	if err := syncStateDir(dir); err != nil {
		return fmt.Errorf("%w: %v", ErrPersistUnknown, err)
	}
	return nil
}

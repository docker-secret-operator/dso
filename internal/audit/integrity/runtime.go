//go:build unix

package integrity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/securefs"
)

// stepTimeout bounds one publication attempt, and so how long start and stop wait.
var stepTimeout = 10 * time.Second

// Sink is the durable writer as activation and the runtime need it.
type Sink interface {
	Writer
	IntegrityActivated() bool
	IntegrityIdentity() (ledgerID, activationID string, ok bool)
	MarkIntegrityActivated(ledgerID, activationID [16]byte) error
	ForbidClean()
}

// ErrIncomplete: activation was started and has not finished.
var ErrIncomplete = errors.New("integrity: activation is incomplete; run the activate command again to resume it")

func keyDir(ledgerPath string) string {
	return filepath.Join(filepath.Dir(audit.IntegrityStatePath(ledgerPath)), "keys")
}

func keyFile(ledgerPath string, id checkpoint.KeyID) string {
	return filepath.Join(keyDir(ledgerPath), hex.EncodeToString(id[:])+".key")
}

// GenerateKey creates a signing key beside the ledger, named by its identifier.
// The key is trusted by nothing until activation or an acknowledged rotation.
func GenerateKey(ledgerPath string) (ed25519.PublicKey, error) {
	var r [12]byte
	if _, err := io.ReadFull(rand.Reader, r[:]); err != nil {
		return nil, err
	}
	dir := keyDir(ledgerPath)
	tmp := filepath.Join(dir, "new-"+hex.EncodeToString(r[:]))
	pub, err := checkpoint.GenerateKeyFile(tmp)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, keyFile(ledgerPath, checkpoint.KeyIDOf(pub))); err != nil {
		return nil, err
	}
	d, err := os.Open(dir) // #nosec G304 -- the key directory just checked
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return pub, d.Sync()
}

func signerFor(ledgerPath string) func(ed25519.PublicKey) (checkpoint.Signer, error) {
	return func(pub ed25519.PublicKey) (checkpoint.Signer, error) {
		return checkpoint.LoadFileSigner(keyFile(ledgerPath, checkpoint.KeyIDOf(pub)), checkpoint.KeyIDOf(pub))
	}
}

// ActivationRequest is the operator's explicit decision.
type ActivationRequest struct {
	LedgerPath                string
	PublicKey                 ed25519.PublicKey // as established by the operator
	Policy                    string
	MaxAgeSeconds, MaxRecords uint64
	Backend                   evidence.S3Config
}

// ActivationResult reports identities to record away from this host.
type ActivationResult struct {
	LedgerID, ActivationID string
	Probe                  evidence.Probe
	Status                 Status
}

func publisherFor(s Sink, ledgerPath string, backend evidence.S3Config) (*Publisher, *evidence.S3, error) {
	store, err := evidence.NewS3(backend)
	if err != nil {
		return nil, nil, err
	}
	p, err := Open(Config{StatePath: audit.IntegrityStatePath(ledgerPath), Writer: s, Store: store, SignerFor: signerFor(ledgerPath)})
	return p, store, err
}

// Activate turns on enforcement for a ledger whose writer the caller holds
// exclusively. Order: prerequisites; continuity state (from now every open is
// restricted); marker format 3; first checkpoint. Each step can be repeated, so
// running it again resumes an interrupted activation with the recorded
// identities and bytes. There is no deactivation.
func Activate(ctx context.Context, sink Sink, r ActivationRequest) (ActivationResult, error) {
	var res ActivationResult
	statePath := audit.IntegrityStatePath(r.LedgerPath)
	s, err := loadState(statePath)
	switch {
	case errors.Is(err, ErrStateMissing):
		if _, _, ok := sink.IntegrityIdentity(); ok {
			return res, fmt.Errorf("%w: the marker is activated; it is not recreated", ErrStateMissing)
		}
		if res.Probe, err = prerequisites(ctx, sink, r); err != nil {
			return res, err
		}
		var ledger, activation checkpoint.ID
		if _, err := io.ReadFull(rand.Reader, ledger[:]); err != nil {
			return res, err
		}
		if _, err := io.ReadFull(rand.Reader, activation[:]); err != nil {
			return res, err
		}
		backend := r.Backend
		if err := Initialize(statePath, Activation{LedgerID: ledger, ActivationID: activation, Key: r.PublicKey,
			Policy: r.Policy, MaxAgeSeconds: r.MaxAgeSeconds, MaxRecords: r.MaxRecords, Backend: &backend}); err != nil {
			return res, err
		}
		if s, err = loadState(statePath); err != nil {
			return res, err
		}
	case err != nil:
		return res, err
	case s.LastNumber > 0 && sinkMatches(sink, s):
		return res, errors.New("integrity: already activated")
	}
	if s.Backend == nil {
		return res, fmt.Errorf("%w: no backend recorded", ErrState)
	}
	var ledger, activation checkpoint.ID
	if _, err := hex.Decode(ledger[:], []byte(s.LedgerID)); err != nil {
		return res, ErrState
	}
	if _, err := hex.Decode(activation[:], []byte(s.ActivationID)); err != nil {
		return res, ErrState
	}
	res.LedgerID, res.ActivationID = s.LedgerID, s.ActivationID
	if err := sink.MarkIntegrityActivated(ledger, activation); err != nil {
		return res, fmt.Errorf("integrity: marker transition: %w", err)
	}
	p, _, err := publisherFor(sink, r.LedgerPath, *s.Backend)
	if err != nil {
		return res, err
	}
	sctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	res.Status, err = p.Step(sctx)
	if res.Status != Healthy {
		return res, fmt.Errorf("%w: %s: %v", ErrIncomplete, res.Status, err)
	}
	return res, nil
}

func sinkMatches(sink Sink, s *state) bool {
	l, a, ok := sink.IntegrityIdentity()
	return ok && l == s.LedgerID && a == s.ActivationID
}

func prerequisites(ctx context.Context, sink Sink, r ActivationRequest) (evidence.Probe, error) {
	var probe evidence.Probe
	switch {
	case len(r.PublicKey) != ed25519.PublicKeySize:
		return probe, errors.New("integrity: a trusted public key is required")
	case r.Policy != checkpoint.PolicyStrict && r.Policy != checkpoint.PolicyBounded:
		return probe, errors.New("integrity: policy must be strict or bounded")
	case r.MaxAgeSeconds == 0 || r.MaxRecords == 0:
		return probe, errors.New("integrity: both freshness limits must be chosen explicitly")
	case !r.Backend.IndependentAdministration:
		return probe, errors.New("integrity: declare that the evidence store is administered independently of this host")
	}
	tip, err := sink.DurableTip()
	if err != nil {
		return probe, fmt.Errorf("integrity: the ledger is not in a usable state: %w", err)
	}
	if tip.Schema != 2 {
		return probe, errors.New("integrity: activate audit schema v2 first")
	}
	signer, err := signerFor(r.LedgerPath)(r.PublicKey)
	if err != nil {
		return probe, fmt.Errorf("integrity: signing capability: %w", err)
	}
	if _, err := signer.Sign(ctx, []byte("dso-integrity-activation-check")); err != nil {
		return probe, fmt.Errorf("integrity: signing capability: %w", err)
	}
	store, err := evidence.NewS3(r.Backend)
	if err != nil {
		return probe, err
	}
	cctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	probe, err = store.Check(cctx)
	if err != nil {
		return probe, err
	}
	switch {
	case !probe.ConditionalPut:
		return probe, errors.New("integrity: the store overwrites despite If-None-Match; it cannot be used")
	case !probe.Versioning:
		return probe, errors.New("integrity: bucket versioning is not enabled")
	case probe.ComplianceLockDays <= 0:
		return probe, errors.New("integrity: no Object Lock compliance default retention is reported")
	}
	return probe, nil
}

// Runtime keeps an activated writer eligible while evidence stays current.
type Runtime struct {
	p      *Publisher
	sink   Sink
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	report func(Status, error)
}

// Attach establishes enforcement for an activated ledger: it checks the marker
// against the continuity state, performs one verification and publication step
// before returning, then keeps stepping. On any error the writer stays
// restricted. report may be nil.
func Attach(ctx context.Context, sink Sink, ledgerPath string, report func(Status, error)) (*Runtime, error) {
	if !sink.IntegrityActivated() {
		return nil, errors.New("integrity: not activated")
	}
	s, err := loadState(audit.IntegrityStatePath(ledgerPath))
	if err != nil {
		return nil, err
	}
	if _, _, ok := sink.IntegrityIdentity(); !ok {
		return nil, ErrIncomplete
	}
	if !sinkMatches(sink, s) {
		return nil, fmt.Errorf("%w: marker and continuity state name different activations", ErrState)
	}
	if s.Backend == nil {
		return nil, fmt.Errorf("%w: no backend recorded", ErrState)
	}
	p, _, err := publisherFor(sink, ledgerPath, *s.Backend)
	if err != nil {
		return nil, err
	}
	if report == nil {
		report = func(Status, error) {}
	}
	sctx, cancel := context.WithTimeout(ctx, stepTimeout)
	status, err := p.Step(sctx)
	cancel()
	report(status, err)
	interval := min(max(p.maxAge()/4, 200*time.Millisecond), 30*time.Second)
	lctx, lcancel := context.WithCancel(context.Background())
	r := &Runtime{p: p, sink: sink, cancel: lcancel, done: make(chan struct{}), report: report}
	go func() {
		defer close(r.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-lctx.Done():
				return
			case <-t.C:
			}
			sctx, cancel := context.WithTimeout(lctx, stepTimeout)
			status, err := p.Step(sctx)
			cancel()
			if lctx.Err() == nil {
				report(status, err)
			}
		}
	}()
	return r, nil
}

// Publisher exposes the publisher for explicit operator actions.
func (r *Runtime) Publisher() *Publisher { return r.p }

// Close stops the loop and makes one last bounded attempt to anchor the tip.
// A publication whose outcome is open stays recorded, with its exact bytes, for
// the next start. If the loop cannot be stopped in time or the state cannot be
// saved, the writer's lifecycle is not allowed to close cleanly.
func (r *Runtime) Close(ctx context.Context) {
	r.once.Do(func() {
		r.cancel()
		select {
		case <-r.done:
		case <-ctx.Done():
			r.sink.ForbidClean()
			return
		}
		sctx, cancel := context.WithTimeout(ctx, stepTimeout)
		defer cancel()
		status, err := r.p.Step(sctx)
		if status == LocalFailed || ctx.Err() != nil {
			r.sink.ForbidClean()
		}
		r.report(status, err)
	})
}

// Info is the read-only view of an installation's integrity state.
type Info struct {
	LedgerID     string `json:"ledger_id"`
	ActivationID string `json:"activation_id"`
	Policy       string `json:"policy"`
	MaxAge       uint64 `json:"max_age_seconds"`
	MaxRecords   uint64 `json:"max_unanchored_records"`
	TrustedKey   string `json:"trusted_public_key"`
	LastNumber   uint64 `json:"last_acknowledged_number"`
	Pending      bool   `json:"publication_pending"`
	Violation    string `json:"violation,omitempty"`
}

// Inspect reads the continuity state without changing anything.
func Inspect(ledgerPath string) (Info, error) {
	if !securefs.Supported {
		return Info{}, errors.New("integrity: unsupported platform")
	}
	s, err := loadState(audit.IntegrityStatePath(ledgerPath))
	if err != nil {
		return Info{}, err
	}
	return Info{s.LedgerID, s.ActivationID, s.Policy, s.MaxAge, s.MaxUnanch, s.TrustedKey, s.LastNumber, s.Pending != "", s.Violation}, nil
}

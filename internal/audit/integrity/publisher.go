//go:build unix

package integrity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
)

// Status classifies where integrity stands after a step.
type Status string

const (
	Healthy     Status = "healthy"
	Pending     Status = "publication_pending"
	Unavailable Status = "backend_unavailable"
	Unknown     Status = "publication_outcome_unknown"
	SignFailed  Status = "signing_failed"
	LocalFailed Status = "local_persistence_failed"
	NoTip       Status = "no_durable_tip"
	Stale       Status = "external_evidence_stale"
	Violated    Status = "integrity_violation"
)

// Writer is the part of the durable ledger writer the publisher needs.
type Writer interface {
	DurableTip() (audit.DurableTip, error)
	SetIntegrity(audit.IntegrityGate)
	VerifyAnchors(map[uint64][32]byte) error
}

// Config describes one activated ledger. SignerFor returns the signer for a
// public key, so that a key that is not trusted is never asked to sign.
type Config struct {
	StatePath string
	Writer    Writer
	Store     evidence.Store
	SignerFor func(pub ed25519.PublicKey) (checkpoint.Signer, error)
	Now       func() time.Time // wall clock, for tests
	Mono      func() time.Duration
}

// Publisher holds at most one unacknowledged checkpoint, so there is no queue:
// while one is pending, ledger growth is covered by the next one.
type Publisher struct {
	mu       sync.Mutex // serializes steps; never held by the ledger writer
	c        Config
	s        *state
	ackMono  time.Duration // monotonic instant equivalent to age zero
	verified bool          // the remote head was checked since this start
}

// Activation is the explicit first trust decision.
type Activation struct {
	LedgerID, ActivationID    checkpoint.ID
	Key                       ed25519.PublicKey
	Policy                    string
	MaxAgeSeconds, MaxRecords uint64
	Backend                   *evidence.S3Config
}

// Initialize records the trusted key and policy. It refuses to replace existing
// state: there is no trust on first use for an activated installation.
func Initialize(path string, a Activation) error {
	var zero checkpoint.ID
	if a.LedgerID == zero || a.ActivationID == zero || len(a.Key) != ed25519.PublicKeySize ||
		(a.Policy != checkpoint.PolicyStrict && a.Policy != checkpoint.PolicyBounded) || a.MaxAgeSeconds == 0 || a.MaxRecords == 0 {
		return errors.New("integrity: activation needs identities, a key, a policy and explicit limits")
	}
	if a.MaxAgeSeconds > maxAgeLimit || a.MaxRecords > maxRecordsLimit {
		return fmt.Errorf("integrity: max age is at most %d seconds and max unanchored records at most %d", maxAgeLimit, uint64(maxRecordsLimit))
	}
	return writeState(path, &state{Format: stateFormat, LedgerID: hex.EncodeToString(a.LedgerID[:]),
		ActivationID: hex.EncodeToString(a.ActivationID[:]), Policy: a.Policy, MaxAge: a.MaxAgeSeconds, MaxUnanch: a.MaxRecords,
		TrustedKey: hex.EncodeToString(a.Key), Retired: []string{}, Backend: a.Backend}, true)
}

// anchored returns the ledger records that the stored checkpoints, acknowledged
// or pending, claim.
func anchored(s *state) map[uint64][32]byte {
	want := map[uint64][32]byte{}
	for _, b := range []string{s.Last, s.Pending} {
		if c, err := checkpoint.Parse([]byte(b)); err == nil && c.RecordSeq > 0 {
			want[c.RecordSeq] = c.RecordHash
		}
	}
	return want
}

// Open loads existing state and applies its verdict to the writer before it
// returns. Missing state is an error, restricts the writer and is not recreated.
func Open(c Config) (*Publisher, error) {
	if c.Writer == nil || c.Store == nil || c.SignerFor == nil {
		return nil, errors.New("integrity: writer, store and signer are required")
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Mono == nil {
		base := time.Now()
		c.Mono = func() time.Duration { return time.Since(base) }
	}
	s, err := loadState(c.StatePath)
	if err != nil {
		c.Writer.SetIntegrity(audit.IntegrityGate{Block: "continuity state is missing or unusable"})
		return nil, err
	}
	p := &Publisher{c: c, s: s}
	if reason := authenticate(s); reason != "" && s.Violation == "" {
		s.Violation = reason // restricted by apply below; a later step saves it
	}
	if s.Violation == "" {
		switch err := c.Writer.VerifyAnchors(anchored(s)); {
		case errors.Is(err, audit.ErrAnchorMismatch):
			s.Violation = "the local ledger does not hold the record a checkpoint anchored"
		case err != nil:
			c.Writer.SetIntegrity(audit.IntegrityGate{Block: "the ledger could not be compared with the last checkpoint"})
			return nil, fmt.Errorf("integrity: %w", err)
		}
	}
	// Age since the last acknowledgment: the larger of what was persisted and
	// what the wall clock says; a wall clock behind the record counts as expired.
	age := s.AgeFloor
	switch wall := c.Now().Unix(); {
	case s.LastNumber == 0:
		age = s.MaxAge
	case wall < s.AckWall:
		age = s.MaxAge
	case uint64(wall-s.AckWall) > age: // #nosec G115 -- non-negative here
		age = uint64(wall - s.AckWall) // #nosec G115 -- as above
	}
	if age > s.MaxAge {
		age = s.MaxAge
	}
	p.ackMono = c.Mono() - time.Duration(age)*time.Second // #nosec G115 -- bounded by the configured age
	p.apply()
	return p, nil
}

// authenticate checks that the stored last checkpoint is signed by a key this
// installation trusts and binds the same identities and policy as the state, so
// that editing the state alone cannot change them. Whoever can sign, or restore
// both, is not stopped by this.
func authenticate(s *state) string {
	if s.Last == "" {
		return ""
	}
	c, err := checkpoint.Parse([]byte(s.Last))
	if err != nil || c.Number != s.LastNumber {
		return "the stored last checkpoint is unreadable or misnumbered"
	}
	signed := false
	for _, k := range append([]string{s.TrustedKey}, s.Retired...) {
		if pub, err := hex.DecodeString(k); err == nil && checkpoint.KeyIDOf(pub) == c.KeyID {
			signed = ed25519.Verify(pub, c.SignedBytes(), c.Signature[:])
		}
	}
	switch {
	case !signed:
		return "the stored last checkpoint is not signed by a trusted key (key substitution)"
	case hex.EncodeToString(c.LedgerID[:]) != s.LedgerID || hex.EncodeToString(c.ActivationID[:]) != s.ActivationID:
		return "the stored identities differ from the signed checkpoint"
	case c.Policy != s.Policy || c.MaxAgeSeconds != s.MaxAge || c.MaxUnanchored != s.MaxUnanch:
		return "the stored policy differs from the signed checkpoint"
	}
	return ""
}

func (p *Publisher) age() time.Duration    { return p.c.Mono() - p.ackMono }
func (p *Publisher) maxAge() time.Duration { return time.Duration(p.s.MaxAge) * time.Second } // #nosec G115 -- operator limit

func (p *Publisher) last() (*checkpoint.Checkpoint, error) {
	if p.s.Last == "" {
		return nil, nil
	}
	return checkpoint.Parse([]byte(p.s.Last))
}

// apply tells the writer the current verdict.
func (p *Publisher) apply() {
	g := audit.IntegrityGate{ValidFor: p.maxAge() - p.age()}
	last, err := p.last()
	switch {
	case p.s.Violation != "":
		g.Block = p.s.Violation
	case err != nil:
		g.Block = "stored checkpoint is unreadable"
	case last == nil:
		g.Block = "no checkpoint has been acknowledged"
	case p.s.Policy == checkpoint.PolicyStrict && !p.verified:
		g.Block = "external evidence not yet verified since start"
	default:
		g.MaxSeq = last.RecordSeq + p.s.MaxUnanch
	}
	p.c.Writer.SetIntegrity(g)
}

func (p *Publisher) violate(reason string) (Status, error) {
	p.s.Violation = reason
	p.apply() // restrict first; persisting the verdict may fail
	if err := writeState(p.c.StatePath, p.s, false); err != nil {
		return Violated, fmt.Errorf("integrity: %s (and the verdict could not be saved: %v)", reason, err)
	}
	return Violated, fmt.Errorf("integrity: %s", reason)
}

func (p *Publisher) ledger() (id [16]byte) {
	_, _ = hex.Decode(id[:], []byte(p.s.LedgerID))
	return id
}

// reconcile checks, once per start, that the store still holds what was
// acknowledged and nothing newer than this host knows.
func (p *Publisher) reconcile(ctx context.Context) (Status, error) {
	from := p.s.LastNumber
	if from == 0 {
		from = 1
	}
	entries, err := p.c.Store.List(ctx, p.ledger(), from)
	if err != nil {
		return Unavailable, err
	}
	found := p.s.LastNumber == 0
	for _, e := range entries {
		switch {
		case e.Number == p.s.LastNumber:
			if !bytes.Equal(e.Data, []byte(p.s.Last)) {
				return p.violate("conflicting checkpoint stored at the acknowledged position")
			}
			found = true
		case p.s.Pending != "" && e.Number == p.s.LastNumber+1 && bytes.Equal(e.Data, []byte(p.s.Pending)):
		default:
			return p.violate("the store holds checkpoints this host does not know (rollback of local state, or another publisher)")
		}
	}
	if !found {
		return p.violate("the acknowledged checkpoint is missing from the store")
	}
	p.verified = true
	return Healthy, nil
}

// build signs the next checkpoint over the current durable tip.
func (p *Publisher) build(ctx context.Context) (*checkpoint.Checkpoint, Status, error) {
	last, err := p.last()
	if err != nil {
		return nil, LocalFailed, err
	}
	tip, err := p.c.Writer.DurableTip() // the writer lock is released before signing
	if err != nil {
		return nil, NoTip, err
	}
	c := &checkpoint.Checkpoint{Number: p.s.LastNumber + 1, RecordSeq: tip.Seq, LifecycleID: tip.LifecycleID, Epoch: tip.Epoch,
		LedgerSchema: tip.Schema, Policy: p.s.Policy, MaxAgeSeconds: p.s.MaxAge, MaxUnanchored: p.s.MaxUnanch,
		Kind: checkpoint.KindPeriodic, SignerTime: uint64(max(p.c.Now().Unix(), 0))} // #nosec G115 -- non-negative
	c.LedgerID = p.ledger()
	if _, err := hex.Decode(c.ActivationID[:], []byte(p.s.ActivationID)); err != nil {
		return nil, LocalFailed, err
	}
	if tip.Seq > 0 {
		c.RecordHash = tip.Hash
	}
	if last == nil {
		c.Kind = checkpoint.KindActivation
	} else {
		c.Previous = last.Digest()
		if tip.Seq < last.RecordSeq {
			s, err := p.violate("the local ledger is shorter than the last checkpoint")
			return nil, s, err
		}
		if p.s.NextKey != "" {
			next, err := hex.DecodeString(p.s.NextKey)
			if err != nil {
				return nil, LocalFailed, err
			}
			c.Kind, c.NextKeyID = checkpoint.KindKeyRotation, checkpoint.KeyIDOf(next)
		}
	}
	pub, err := hex.DecodeString(p.s.TrustedKey)
	if err != nil {
		return nil, LocalFailed, err
	}
	signer, err := p.c.SignerFor(pub)
	if err != nil {
		return nil, SignFailed, err
	}
	if !bytes.Equal(signer.PublicKey(), pub) {
		return nil, SignFailed, checkpoint.ErrKeyMismatch
	}
	if err := c.Sign(ctx, signer); err != nil {
		return nil, SignFailed, err
	}
	return c, Pending, nil
}

// Step does at most one publication and updates the writer's eligibility. All
// store calls are bounded by ctx; no ledger lock is held during them.
func (p *Publisher) Step(ctx context.Context) (Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	status, err := p.step(ctx)
	if p.s.Violation != "" {
		p.apply()
		return Violated, err
	}
	p.apply()
	// Before the first acknowledgment there is no evidence to go stale: report the cause.
	if status != Healthy && p.s.LastNumber > 0 && p.age() >= p.maxAge() {
		return Stale, err
	}
	return status, err
}

func (p *Publisher) step(ctx context.Context) (Status, error) {
	if p.s.Violation != "" {
		_ = writeState(p.c.StatePath, p.s, false) // keep the verdict across restarts
		return Violated, errors.New("integrity: " + p.s.Violation)
	}
	if !p.verified {
		if status, err := p.reconcile(ctx); err != nil {
			p.persistAge()
			return status, err
		}
	}
	if p.s.Pending == "" {
		// Nothing new to anchor and the evidence is still young: publish nothing.
		if last, err := p.last(); err == nil && last != nil && p.s.NextKey == "" && p.age() < p.maxAge()/2 {
			if tip, err := p.c.Writer.DurableTip(); err == nil && tip.Seq == last.RecordSeq {
				return Healthy, nil
			}
		}
		c, status, err := p.build(ctx)
		if err != nil {
			p.persistAge()
			return status, err
		}
		b, err := c.Marshal()
		if err != nil {
			return SignFailed, err
		}
		// The exact bytes are durable before they leave, so that an unknown
		// outcome is reconciled against them and never replaced by new ones.
		p.s.Pending = string(b)
		if err := writeState(p.c.StatePath, p.s, false); err != nil {
			if !errors.Is(err, ErrPersistUnknown) {
				p.s.Pending = ""
			}
			return LocalFailed, err
		}
	}
	return p.publish(ctx)
}

func (p *Publisher) publish(ctx context.Context) (Status, error) {
	number, data := p.s.LastNumber+1, []byte(p.s.Pending)
	err := p.c.Store.Put(ctx, p.ledger(), number, data)
	if err != nil {
		stored, ferr := evidence.Find(ctx, p.c.Store, p.ledger(), number)
		switch {
		case errors.Is(ferr, evidence.ErrConflict) || (ferr == nil && !bytes.Equal(stored, data)):
			return p.violate("a different checkpoint is stored at the position being published (conflicting history)")
		case ferr == nil: // identical: it was accepted
		default:
			p.persistAge()
			if errors.Is(err, evidence.ErrUnavailable) {
				return Unavailable, err
			}
			return Unknown, err
		}
	}
	return p.acknowledge()
}

func (p *Publisher) acknowledge() (Status, error) {
	c, err := checkpoint.Parse([]byte(p.s.Pending))
	if err != nil {
		return LocalFailed, err
	}
	next := *p.s
	next.Last, next.LastNumber, next.Pending = p.s.Pending, c.Number, ""
	next.AckWall, next.AgeFloor = p.c.Now().Unix(), 0
	if c.Kind == checkpoint.KindKeyRotation {
		// Only a rotation signed by the trusted key and held by the store moves trust.
		pub, err := hex.DecodeString(next.NextKey)
		if err != nil || checkpoint.KeyIDOf(pub) != c.NextKeyID {
			return p.violate("acknowledged rotation does not name the requested key")
		}
		next.Retired = append(append([]string{}, next.Retired...), next.TrustedKey)
		next.TrustedKey, next.NextKey = next.NextKey, ""
	}
	if err := writeState(p.c.StatePath, &next, false); err != nil {
		return LocalFailed, err // still pending: the next step finds it stored and retries
	}
	p.s = &next
	p.ackMono = p.c.Mono()
	return Healthy, nil
}

// persistAge records how old the evidence has become while it cannot be renewed,
// so that a restart or clock change does not restore the allowance. A failure to
// persist restricts the writer.
func (p *Publisher) persistAge() {
	age := uint64(max(p.age(), 0) / time.Second) // #nosec G115 -- non-negative
	if age <= p.s.AgeFloor || p.s.Violation != "" {
		return
	}
	next := *p.s
	next.AgeFloor = age
	if err := writeState(p.c.StatePath, &next, false); err != nil {
		p.ackMono = p.c.Mono() - p.maxAge()
		return
	}
	p.s = &next
}

// RequestRotation records the operator's decision to move to next. Trust does
// not change until the current key has signed the rotation and it is stored.
func (p *Publisher) RequestRotation(next ed25519.PublicKey) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	enc := hex.EncodeToString(next)
	switch {
	case len(next) != ed25519.PublicKeySize || enc == p.s.TrustedKey:
		return errors.New("integrity: the new key must be a different Ed25519 key")
	case p.s.Violation != "":
		return errors.New("integrity: no rotation while a violation is unresolved")
	case p.s.LastNumber == 0 || p.s.Pending != "":
		return errors.New("integrity: no rotation before activation or while a publication is pending")
	case p.s.NextKey != "" && p.s.NextKey != enc:
		return errors.New("integrity: another rotation is already requested")
	}
	for _, old := range p.s.Retired {
		if old == enc {
			return errors.New("integrity: a retired key is not reused")
		}
	}
	// Once signed in, trust cannot move back: refuse a key this host cannot use.
	signer, err := p.c.SignerFor(next)
	if err != nil {
		return fmt.Errorf("integrity: signing capability for the new key: %w", err)
	}
	if !bytes.Equal(signer.PublicKey(), next) {
		return checkpoint.ErrKeyMismatch
	}
	ns := *p.s
	ns.NextKey = enc
	if err := writeState(p.c.StatePath, &ns, false); err != nil {
		return err
	}
	p.s = &ns
	return nil
}

// TrustedKeys returns the current key first, then retired ones.
func (p *Publisher) TrustedKeys() []ed25519.PublicKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []ed25519.PublicKey
	for _, k := range append([]string{p.s.TrustedKey}, p.s.Retired...) {
		if b, err := hex.DecodeString(k); err == nil {
			out = append(out, b)
		}
	}
	return out
}

// Run steps every interval until ctx ends. Each step has its own deadline, so
// shutdown waits at most that long.
func (p *Publisher) Run(ctx context.Context, interval, stepTimeout time.Duration, report func(Status, error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		sctx, cancel := context.WithTimeout(ctx, stepTimeout)
		status, err := p.Step(sctx)
		cancel()
		if report != nil {
			report(status, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

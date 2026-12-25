//go:build unix

package integrity

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

type memSigner struct{ k ed25519.PrivateKey }

func (s memSigner) PublicKey() ed25519.PublicKey { return s.k.Public().(ed25519.PublicKey) }
func (s memSigner) Sign(_ context.Context, m []byte) ([]byte, error) {
	return ed25519.Sign(s.k, m), nil
}
func newKey(b byte) memSigner {
	seed := make([]byte, 32)
	seed[0] = b
	return memSigner{ed25519.NewKeyFromSeed(seed)}
}

type env struct {
	t        *testing.T
	dir      string
	ledger   string
	sink     *audit.DurableSink
	rec      *audit.Recorder
	store    *evidence.Memory
	keys     []memSigner
	wall     time.Time
	mono     time.Duration
	signFail error
	// wrongSigner, if set, is returned for any requested key.
	wrongSigner checkpoint.Signer
}

// newEnv is a real schema v2 ledger, writer and recorder.
func newEnv(t *testing.T, policy string) *env {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("audit initialization needs root; mandatory qualification runs these as namespace root")
	}
	dir := securefstest.TempDir(t)
	e := &env{t: t, dir: dir, ledger: filepath.Join(dir, "state", "audit.jsonl"), store: &evidence.Memory{},
		keys: []memSigner{newKey(1), newKey(2)}, wall: time.Unix(1_000_000, 0)}
	e.must(audit.InitializeLedger(e.ledger))
	_, err := audit.ActivateSchemaV2(e.ledger, false)
	e.must(err)
	e.open()
	e.must(Initialize(e.state(), Activation{LedgerID: checkpoint.ID{1}, ActivationID: checkpoint.ID{2}, Key: e.keys[0].PublicKey(),
		Policy: policy, MaxAgeSeconds: 600, MaxRecords: 5}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) state() string { return filepath.Join(e.dir, "integrity", "state.json") }

func (e *env) open() {
	e.t.Helper()
	sink, err := audit.OpenDurable(e.ledger)
	e.must(err)
	rec, err := audit.NewRecorder(sink, audit.RecorderOptions{})
	e.must(err)
	rec.Start()
	e.sink, e.rec = sink, rec
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rec.Close(ctx)
		_ = sink.Close()
	})
}

func (e *env) publisher() *Publisher {
	e.t.Helper()
	p, err := Open(Config{StatePath: e.state(), Writer: e.sink, Store: e.store,
		SignerFor: func(pub ed25519.PublicKey) (checkpoint.Signer, error) {
			if e.signFail != nil {
				return nil, e.signFail
			}
			if e.wrongSigner != nil {
				return e.wrongSigner, nil
			}
			for _, k := range e.keys {
				if k.PublicKey().Equal(pub) {
					return k, nil
				}
			}
			return nil, checkpoint.ErrKeyMissing
		},
		Now:  func() time.Time { return e.wall },
		Mono: func() time.Duration { return e.mono },
	})
	e.must(err)
	return p
}

func (e *env) step(p *Publisher, want Status) {
	e.t.Helper()
	got, err := p.Step(context.Background())
	if got != want {
		e.t.Fatalf("step: %s (%v), want %s", got, err, want)
	}
}

// authorize returns the writer's decision for one new protected operation.
func (e *env) authorize() (*audit.Authorization, audit.Operation, error) {
	e.t.Helper()
	id, err := audit.NewOperationID()
	e.must(err)
	op, err := audit.NewSecretReleaseOperation(id, "tester", "p", "s", "")
	e.must(err)
	a, err := e.rec.Authorize(context.Background(), op)
	return a, op, err
}

func (e *env) allowed() {
	e.t.Helper()
	a, op, err := e.authorize()
	e.must(err)
	e.must(a.Consume(context.Background(), op))
}

func (e *env) refused() {
	e.t.Helper()
	if _, _, err := e.authorize(); err == nil {
		e.t.Fatal("a protected operation was authorized")
	}
}

func (e *env) history() []evidence.Entry {
	es, err := e.store.List(context.Background(), [16]byte{1}, 1)
	e.must(err)
	return es
}

func (e *env) independent(anchor *checkpoint.Anchor, extra ...ed25519.PublicKey) Report {
	e.t.Helper()
	r, err := VerifyStore(context.Background(), e.store, checkpoint.Input{LedgerID: checkpoint.ID{1}, Anchor: anchor,
		Keys: append([]ed25519.PublicKey{e.keys[0].PublicKey()}, extra...)}, time.Hour, time.Now())
	e.must(err)
	return r
}

func TestEnforcement_RestrictedUntilAnchoredThenEligible(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	e.allowed() // before integrity is enforced nothing changes
	p := e.publisher()
	e.refused()
	e.step(p, Healthy)
	e.allowed()
	if r := e.independent(nil); r.Verdict != VerdictOK || r.Number != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestEnforcement_GrantIssuedBeforeRestrictionCannotBeUsed(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	a, op, err := e.authorize()
	e.must(err)
	e.store.ForceVersion([16]byte{1}, 1, []byte("other"))
	p2 := e.publisher() // reconciles at its next step
	e.step(p2, Violated)
	if err := a.Consume(context.Background(), op); !errors.Is(err, audit.ErrWriterNotEligible) {
		t.Fatalf("%v", err)
	}
	e.refused()
	// Records that need no authorization, such as outcomes, are still written.
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
}

func TestEnforcement_StaleAndUnanchoredLimits(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyBounded)
	p := e.publisher()
	e.step(p, Healthy)
	for i := 0; i < 6; i++ {
		e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	}
	e.refused() // more than 5 records beyond the checkpoint
	e.step(p, Healthy)
	e.allowed()

	e.store.BeforePut = func(uint64) error { return evidence.ErrUnavailable }
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.mono += 100 * time.Second
	e.step(p, Unavailable)
	// the writer clock is real; the gate carries the remaining allowance
	e.allowed()
	e.mono += 600 * time.Second
	e.step(p, Stale)
	e.refused()
	e.store.BeforePut = nil
	e.step(p, Healthy)
	e.allowed()
}

func TestContinuity_RestartAndClockRollbackDoNotRefillTheAllowance(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyBounded)
	p := e.publisher()
	e.step(p, Healthy)
	e.store.BeforePut = func(uint64) error { return evidence.ErrUnavailable }
	e.store.ListErr = evidence.ErrUnavailable
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.mono = 400 * time.Second
	e.step(p, Unavailable)

	p2 := e.publisher() // restart, wall clock unchanged: the persisted 400s count
	if got := p2.age(); got < 400*time.Second {
		t.Fatalf("age reset to %s", got)
	}
	e.allowed() // bounded: still within the limit
	e.wall = e.wall.Add(-time.Hour)
	p3 := e.publisher()
	if p3.age() < p3.maxAge() {
		t.Fatalf("clock rollback left %s", p3.maxAge()-p3.age())
	}
	e.refused()
}

func TestContinuity_StrictNeedsRemoteVerificationAtStart(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	e.step(e.publisher(), Healthy)
	e.store.ListErr = evidence.ErrUnavailable
	p := e.publisher()
	e.step(p, Unavailable)
	e.refused()
}

func TestContinuity_MissingOrDamagedStateIsNotRecreated(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyBounded)
	e.must(os.Remove(e.state()))
	if _, err := Open(Config{StatePath: e.state(), Writer: e.sink, Store: e.store, SignerFor: func(ed25519.PublicKey) (checkpoint.Signer, error) { return nil, nil }}); !errors.Is(err, ErrStateMissing) {
		t.Fatalf("%v", err)
	}
	e.refused()
	if _, err := os.Stat(e.state()); !os.IsNotExist(err) {
		t.Fatal("state was recreated")
	}
	e.must(os.WriteFile(e.state(), []byte(`{"format":1}`), 0o600))
	if _, err := loadState(e.state()); !errors.Is(err, ErrState) {
		t.Fatalf("%v", err)
	}
}

func TestInitializeNeverReplacesTrust(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	err := Initialize(e.state(), Activation{LedgerID: checkpoint.ID{9}, ActivationID: checkpoint.ID{9}, Key: e.keys[1].PublicKey(),
		Policy: checkpoint.PolicyBounded, MaxAgeSeconds: 1, MaxRecords: 1})
	if err == nil {
		t.Fatal("trust state was replaced")
	}
}

func TestPublication_UnknownOutcomeIsReconciledWithTheSameBytes(t *testing.T) {
	for name, accepted := range map[string]bool{"accepted": true, "not accepted": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, checkpoint.PolicyStrict)
			p := e.publisher()
			if accepted {
				e.store.AfterPut = func(uint64) error { return evidence.ErrUnknown }
				e.step(p, Healthy) // read back and found identical
			} else {
				e.store.BeforePut = func(uint64) error { return evidence.ErrUnknown }
				e.step(p, Unknown)
				pending := p.s.Pending
				e.refused()
				e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
				e.store.BeforePut = nil
				e.step(p, Healthy)
				if string(e.history()[0].Data) != pending {
					t.Fatal("different bytes were published after an unknown outcome")
				}
			}
			if len(e.history()) != 1 {
				t.Fatalf("%d versions", len(e.history()))
			}
		})
	}
}

func TestPublication_CrashAfterAcceptanceIsRecovered(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.store.AfterPut = func(uint64) error { return evidence.ErrUnknown }
	e.store.ListErr = nil
	e.store.BeforePut = nil
	// the response and the read-back are both lost
	e.store.AfterPut = func(uint64) error { e.store.ListErr = evidence.ErrUnavailable; return evidence.ErrUnknown }
	e.step(p, Unknown)
	e.store.AfterPut, e.store.ListErr = nil, nil
	p2 := e.publisher()
	e.step(p2, Healthy)
	if len(e.history()) != 1 || p2.s.LastNumber != 1 {
		t.Fatalf("%d %d", len(e.history()), p2.s.LastNumber)
	}
}

func TestPublication_ConflictAndStoreTamperingAreViolations(t *testing.T) {
	for name, tamper := range map[string]func(e *env, p *Publisher){
		"another publisher took the position": func(e *env, _ *Publisher) { e.store.ForceVersion([16]byte{1}, 2, []byte("x")) },
		"acknowledged checkpoint removed":     func(e *env, _ *Publisher) { e.store.Remove([16]byte{1}, 1) },
		"newer checkpoint unknown locally":    func(e *env, _ *Publisher) { e.store.ForceVersion([16]byte{1}, 7, []byte("x")) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, checkpoint.PolicyBounded)
			p := e.publisher()
			e.step(p, Healthy)
			tamper(e, p)
			e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
			p2 := e.publisher()
			e.step(p2, Violated)
			e.refused()
			// sticky across restart, even when the store looks fine again
			p3 := e.publisher()
			e.refused()
			e.step(p3, Violated)
		})
	}
}

func TestPublication_SigningFailureAndWrongKey(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.signFail = errors.New("signer down")
	e.step(p, SignFailed)
	e.refused()
	e.signFail = nil
	e.keys[0] = newKey(9) // the configured file now holds another key
	e.step(p, SignFailed)
	if len(e.history()) != 0 {
		t.Fatal("something was published")
	}
}

func TestPublication_StatePersistFailureNeverReportsSuccess(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	orig := syncStateDir
	t.Cleanup(func() { syncStateDir = orig })
	syncStateDir = func(string) error { return errors.New("injected") }
	e.step(p, LocalFailed)
	if len(e.history()) != 0 {
		t.Fatal("published before the pending bytes were durable")
	}
	e.refused()
	syncStateDir = orig
	e.step(p, Healthy)
}

func TestPublication_IdleDoesNotGrowTheHistory(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	for i := 0; i < 5; i++ {
		e.step(p, Healthy)
	}
	if len(e.history()) != 1 {
		t.Fatalf("%d", len(e.history()))
	}
}

func TestRotation_TrustMovesOnlyThroughTheOldKeyAndSurvivesInterruption(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	if err := p.RequestRotation(e.keys[1].PublicKey()); err == nil {
		t.Fatal("rotation before activation")
	}
	e.step(p, Healthy)
	e.must(p.RequestRotation(e.keys[1].PublicKey()))
	if !p.TrustedKeys()[0].Equal(e.keys[0].PublicKey()) {
		t.Fatal("a requested key became trusted")
	}
	// interrupted: the store is unreachable, then the process restarts
	e.store.BeforePut = func(uint64) error { return evidence.ErrUnavailable }
	e.step(p, Unavailable)
	e.store.BeforePut = nil
	p2 := e.publisher()
	if !p2.TrustedKeys()[0].Equal(e.keys[0].PublicKey()) {
		t.Fatal("trust moved without acknowledgment")
	}
	e.step(p2, Healthy)
	if !p2.TrustedKeys()[0].Equal(e.keys[1].PublicKey()) || len(p2.TrustedKeys()) != 2 {
		t.Fatalf("%x", p2.TrustedKeys())
	}
	if err := p2.RequestRotation(e.keys[0].PublicKey()); err == nil {
		t.Fatal("a retired key was reused")
	}
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.step(p2, Healthy)
	// the verifier needs its own copy of the new key
	if r := e.independent(nil); r.Verdict != VerdictInvalid {
		t.Fatalf("%+v", r)
	}
	if r := e.independent(nil, e.keys[1].PublicKey()); r.Verdict != VerdictOK || r.Number != 3 {
		t.Fatalf("%+v", r)
	}
}

func TestRotation_UnavailableOldKeyCannotBeReplaced(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	e.must(p.RequestRotation(e.keys[1].PublicKey()))
	e.keys = e.keys[1:] // only the new key exists
	e.step(p, SignFailed)
	if len(e.history()) != 1 {
		t.Fatal("the new key authorized its own installation")
	}
}

func TestIndependentVerifier(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	if r := e.independent(nil); r.Verdict != VerdictMissing {
		t.Fatalf("%+v", r)
	}
	p := e.publisher()
	e.step(p, Healthy)
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.step(p, Healthy)
	c, err := checkpoint.Parse(e.history()[1].Data)
	e.must(err)
	anchor := &checkpoint.Anchor{Number: 2, Digest: c.Digest()}
	if r := e.independent(anchor); r.Verdict != VerdictOK || r.LedgerChecked {
		t.Fatalf("%+v", r)
	}
	r, err := VerifyStore(context.Background(), e.store, checkpoint.Input{LedgerID: checkpoint.ID{1}, Keys: []ed25519.PublicKey{e.keys[0].PublicKey()}}, time.Minute, time.Now().Add(time.Hour))
	e.must(err)
	if r.Verdict != VerdictStale {
		t.Fatalf("%+v", r)
	}
	if b, err := json.Marshal(r); err != nil || !json.Valid(b) {
		t.Fatal(err)
	}
	e.store.Remove([16]byte{1}, 2)
	if r := e.independent(anchor); r.Verdict != VerdictRollback {
		t.Fatalf("%+v", r)
	}
	e.store.ListErr = evidence.ErrUnavailable
	if r := e.independent(anchor); r.Verdict != VerdictUnavailable {
		t.Fatalf("%+v", r)
	}
	e.store.ListErr = nil
	e.store.ForceVersion([16]byte{1}, 1, []byte("x"))
	if r := e.independent(nil); r.Verdict != VerdictConflict {
		t.Fatalf("%+v", r)
	}
}

// Replacing ledger and local integrity state together with an older copy is
// invisible locally; the store and the anchor are what expose it.
func TestRollbackOfAllLocalStateIsDetectedByExternalEvidence(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	old, err := os.ReadFile(e.state())
	e.must(err)
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.step(p, Healthy)
	e.must(os.WriteFile(e.state(), old, 0o600)) // restore the earlier continuity state
	p2 := e.publisher()
	e.step(p2, Violated)
	e.refused()
}

func TestDurableTip_BrokenOrClosedWriterOffersNothing(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	tip, err := e.sink.DurableTip()
	e.must(err)
	records, err := audit.ReadVerified(e.ledger)
	e.must(err)
	if tip.Seq != records[len(records)-1].Seq {
		t.Fatalf("%d", tip.Seq)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.must(e.rec.Close(ctx))
	e.must(e.sink.Close())
	if _, err := e.sink.DurableTip(); !errors.Is(err, audit.ErrNoDurableTip) {
		t.Fatalf("%v", err)
	}
}

func TestPublisherRunStopsWithItsContext(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx, time.Millisecond, time.Second, func(Status, error) { cancel() })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestPublication_SignerReturningAnotherKeyIsNotUsed(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.wrongSigner = newKey(9)
	e.step(p, SignFailed)
	if len(e.history()) != 0 {
		t.Fatal("published with an untrusted key")
	}
}

// The position is taken while this publisher is running, not only at start.
func TestPublication_LiveConflictIsAViolation(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyBounded)
	p := e.publisher()
	e.step(p, Healthy)
	e.store.ForceVersion([16]byte{1}, 2, []byte("another history"))
	e.must(e.sink.Append("auth_logout", "u", "", "", "", "success"))
	e.step(p, Violated)
	e.refused()
}

// Editing the local state alone cannot change the policy, the identities or the
// trusted key behind the last signed checkpoint.
func TestStateTamperingIsAViolation(t *testing.T) {
	for name, edit := range map[string]func(s *state){
		"policy weakened":  func(s *state) { s.Policy = checkpoint.PolicyBounded },
		"allowance raised": func(s *state) { s.MaxAge = 1 << 30 },
		"limit raised":     func(s *state) { s.MaxUnanch = 1 << 30 },
		"ledger identity":  func(s *state) { s.LedgerID = "09000000000000000000000000000000" },
		"key substituted":  func(s *state) { s.TrustedKey = hex.EncodeToString(newKey(9).PublicKey()) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, checkpoint.PolicyStrict)
			e.step(e.publisher(), Healthy)
			st, err := loadState(e.state())
			e.must(err)
			edit(st)
			e.must(writeState(e.state(), st, false))
			p := e.publisher()
			e.refused()
			e.step(p, Violated)
		})
	}
}

// A ledger rewritten to the same length is not the ledger that was anchored.
func TestRewrittenLedgerIsNeverSignedAsContinuation(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	closeLedger := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		e.must(e.rec.Close(ctx))
		e.must(e.sink.Close())
	}
	closeLedger()
	dir := filepath.Dir(e.ledger)
	before := map[string][]byte{}
	files, err := os.ReadDir(dir)
	e.must(err)
	for _, f := range files {
		if f.Type().IsRegular() {
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			e.must(err)
			before[f.Name()] = b
		}
	}
	e.open()
	e.must(e.sink.Append("auth_logout", "real", "", "", "", "success"))
	p = e.publisher()
	e.step(p, Healthy)
	published := len(e.history())
	closeLedger()
	for name, b := range before {
		e.must(os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	e.open()
	e.must(e.sink.Append("auth_logout", "forged", "", "", "", "success"))
	e.must(e.sink.Append("auth_logout", "forged", "", "", "", "success"))
	p = e.publisher()
	e.refused()
	e.step(p, Violated)
	if len(e.history()) != published {
		t.Fatal("the rewritten ledger was anchored")
	}
}

func TestRotation_KeyWithoutSigningCapabilityIsRefused(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	p := e.publisher()
	e.step(p, Healthy)
	if err := p.RequestRotation(newKey(9).PublicKey()); err == nil {
		t.Fatal("a key this host cannot sign with was accepted")
	}
}

// reuploaded shows every version again, as stored two hours later.
type reuploaded struct{ *evidence.Memory }

func (r reuploaded) List(ctx context.Context, l [16]byte, from uint64) ([]evidence.Entry, error) {
	es, err := r.Memory.List(ctx, l, from)
	out := []evidence.Entry{}
	for _, v := range es {
		later := v
		later.StoredAt = v.StoredAt.Add(2 * time.Hour)
		out = append(out, later, v)
	}
	return out, err
}

func TestIndependentVerifier_ReuploadDoesNotRefreshEvidence(t *testing.T) {
	e := newEnv(t, checkpoint.PolicyStrict)
	e.step(e.publisher(), Healthy)
	r, err := VerifyStore(context.Background(), reuploaded{e.store}, checkpoint.Input{LedgerID: checkpoint.ID{1},
		Keys: []ed25519.PublicKey{e.keys[0].PublicKey()}}, time.Hour, time.Now().Add(2*time.Hour))
	e.must(err)
	if r.Verdict != VerdictStale {
		t.Fatalf("%+v", r)
	}
}

package checkpoint

import (
	"crypto/ed25519"
	"errors"
	"fmt"
)

// Verification outcomes are distinct so that callers never treat, say, an
// unreachable history and a rewritten one alike.
var (
	ErrNoCheckpoint = errors.New("checkpoint: no checkpoint to verify")
	ErrUntrustedKey = errors.New("checkpoint: signed by a key that is not trusted for this position")
	ErrRevokedKey   = errors.New("checkpoint: signed by a revoked key after its last good checkpoint")
	ErrSignature    = errors.New("checkpoint: bad signature")
	ErrWrongLedger  = errors.New("checkpoint: belongs to another ledger or activation")
	ErrGap          = errors.New("checkpoint: missing checkpoint in the history")
	ErrLinkage      = errors.New("checkpoint: does not link to its predecessor")
	ErrConflict     = errors.New("checkpoint: two different checkpoints claim the same position")
	ErrRegression   = errors.New("checkpoint: covers fewer records than its predecessor")
	ErrPolicy       = errors.New("checkpoint: policy changed without a policy_change checkpoint")
	ErrChainBehind  = errors.New("checkpoint: the local ledger ends before the checkpointed record (truncation or rollback)")
	ErrChainDiffers = errors.New("checkpoint: the local ledger differs from the checkpointed record")
	ErrReplay       = errors.New("checkpoint: history is older than, or differs from, what was already trusted")
)

// Chain is a local hash chain that has already been verified record by record.
type Chain interface {
	Head() uint64
	HashAt(seq uint64) (Hash, bool)
}

// Anchor is state the verifier trusted earlier, kept where the host being
// checked cannot change it.
type Anchor struct {
	Number uint64
	Digest Hash
}

// Input is everything a verification trusts. None of it may come from the host
// or store that supplied the checkpoints.
type Input struct {
	LedgerID ID
	Keys     []ed25519.PublicKey
	// Revoked maps a key to the last checkpoint number still accepted from it.
	Revoked map[KeyID]uint64
	Anchor  *Anchor
	Chain   Chain
}

// Result describes a verified history. UnanchoredRecords are records after the
// newest checkpoint: nothing here protects them.
type Result struct {
	Latest            *Checkpoint
	UnanchoredRecords uint64
}

// Verify checks a history ordered by number. It starts either at number 1 or at
// the anchor's number. It reads only and changes nothing.
func Verify(in Input, history []*Checkpoint) (Result, error) {
	var res Result
	if len(history) == 0 {
		if in.Anchor != nil {
			return res, fmt.Errorf("%w: nothing was supplied although number %d was trusted", ErrReplay, in.Anchor.Number)
		}
		return res, ErrNoCheckpoint
	}
	if in.Chain == nil {
		return res, errors.New("checkpoint: no local chain to verify against")
	}
	keys := map[KeyID]ed25519.PublicKey{}
	for _, k := range in.Keys {
		if len(k) != ed25519.PublicKeySize {
			return res, fmt.Errorf("%w: malformed trusted key", ErrUntrustedKey)
		}
		keys[KeyIDOf(k)] = k
	}
	var prev *Checkpoint
	anchored := in.Anchor == nil
	for _, c := range history {
		if c == nil {
			return res, fmt.Errorf("%w: nil entry", ErrInvalid)
		}
		if err := c.validate(); err != nil {
			return res, err
		}
		fail := func(e error) (Result, error) { return Result{}, fmt.Errorf("%w (number %d)", e, c.Number) }
		pub, ok := keys[c.KeyID]
		if !ok {
			return fail(ErrUntrustedKey)
		}
		if !ed25519.Verify(pub, c.SignedBytes(), c.Signature[:]) {
			return fail(ErrSignature)
		}
		if last, revoked := in.Revoked[c.KeyID]; revoked && c.Number > last {
			return fail(ErrRevokedKey)
		}
		if c.LedgerID != in.LedgerID {
			return fail(ErrWrongLedger)
		}
		if prev == nil {
			if c.Number != 1 && (in.Anchor == nil || c.Number != in.Anchor.Number) {
				return fail(ErrGap)
			}
		} else {
			if c.Number == prev.Number {
				if c.Digest() != prev.Digest() {
					return fail(ErrConflict)
				}
				continue // the same checkpoint supplied twice
			}
			switch {
			case c.Number != prev.Number+1:
				return fail(ErrGap)
			case c.ActivationID != prev.ActivationID:
				return fail(ErrWrongLedger)
			case c.Previous != prev.Digest():
				return fail(ErrLinkage)
			case c.RecordSeq < prev.RecordSeq:
				return fail(ErrRegression)
			}
			want := prev.KeyID
			if prev.Kind == KindKeyRotation {
				want = prev.NextKeyID
			}
			if c.KeyID != want {
				return fail(ErrUntrustedKey)
			}
			if c.Kind != KindPolicyChange && (c.Policy != prev.Policy || c.MaxAgeSeconds != prev.MaxAgeSeconds || c.MaxUnanchored != prev.MaxUnanchored) {
				return fail(ErrPolicy)
			}
		}
		if c.RecordSeq > in.Chain.Head() {
			return fail(ErrChainBehind)
		}
		if c.RecordSeq > 0 {
			if h, ok := in.Chain.HashAt(c.RecordSeq); !ok || h != c.RecordHash {
				return fail(ErrChainDiffers)
			}
		}
		if in.Anchor != nil && c.Number == in.Anchor.Number {
			if c.Digest() != in.Anchor.Digest {
				return fail(ErrReplay)
			}
			anchored = true
		}
		prev = c
	}
	if !anchored {
		return Result{}, fmt.Errorf("%w: it ends at number %d, number %d was trusted", ErrReplay, prev.Number, in.Anchor.Number)
	}
	res.Latest = prev
	res.UnanchoredRecords = in.Chain.Head() - prev.RecordSeq
	return res, nil
}

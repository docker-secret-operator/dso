package integrity

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
)

// Verdict is the machine-readable result of an independent verification.
type Verdict string

const (
	VerdictOK          Verdict = "ok"
	VerdictStale       Verdict = "stale"
	VerdictMissing     Verdict = "missing"
	VerdictConflict    Verdict = "conflict"
	VerdictRollback    Verdict = "rollback"
	VerdictInvalid     Verdict = "invalid"
	VerdictUnavailable Verdict = "unavailable"
)

// Report is what an independent verifier records and alerts on.
type Report struct {
	Verdict Verdict `json:"verdict"`
	Detail  string  `json:"detail,omitempty"`
	Number  uint64  `json:"latest_number,omitempty"`
	Record  uint64  `json:"latest_record_seq,omitempty"`
	// Unanchored is known only when the ledger was supplied.
	Unanchored uint64 `json:"unanchored_records,omitempty"`
	// LedgerChecked is false for an evidence-only run: record contents were not compared.
	LedgerChecked bool `json:"ledger_checked"`
}

// anyChain accepts every hash, for runs without a copy of the ledger.
type anyChain struct{ seen map[uint64]checkpoint.Hash }

func (anyChain) Head() uint64                              { return ^uint64(0) }
func (a anyChain) HashAt(s uint64) (checkpoint.Hash, bool) { h, ok := a.seen[s]; return h, ok }

// VerifyStore checks the evidence for one ledger without the agent. Everything
// in in (keys, ledger id, anchor, revocations) is the verifier's own. Freshness
// uses the store's clock, never the signer's. It reports and changes nothing.
func VerifyStore(ctx context.Context, store evidence.Store, in checkpoint.Input, maxAge time.Duration, now time.Time) (Report, error) {
	from := uint64(1)
	if in.Anchor != nil {
		from = in.Anchor.Number
	}
	entries, err := store.List(ctx, in.LedgerID, from)
	if err != nil {
		return Report{Verdict: VerdictUnavailable, Detail: err.Error()}, nil
	}
	if len(entries) == 0 {
		v := VerdictMissing
		if in.Anchor != nil {
			v = VerdictRollback
		}
		return Report{Verdict: v, Detail: "no checkpoint in the store"}, nil
	}
	var history []*checkpoint.Checkpoint
	stored := map[uint64]time.Time{} // first stored, so that a re-upload is not fresh
	seen := map[uint64][]byte{}
	chain := anyChain{map[uint64]checkpoint.Hash{}}
	for _, e := range entries {
		if t, ok := stored[e.Number]; !ok || e.StoredAt.Before(t) {
			stored[e.Number] = e.StoredAt
		}
		if prev, ok := seen[e.Number]; ok {
			if !bytes.Equal(prev, e.Data) {
				return Report{Verdict: VerdictConflict, Detail: "different versions at one position", Number: e.Number}, nil
			}
			continue
		}
		seen[e.Number] = e.Data
		c, err := checkpoint.Parse(e.Data)
		if err != nil || c.Number != e.Number {
			return Report{Verdict: VerdictInvalid, Detail: "unreadable or misplaced checkpoint", Number: e.Number}, nil
		}
		if h, ok := chain.seen[c.RecordSeq]; ok && h != c.RecordHash {
			return Report{Verdict: VerdictConflict, Detail: "two hashes claimed for one record", Number: c.Number}, nil
		}
		chain.seen[c.RecordSeq] = c.RecordHash
		history = append(history, c)
	}
	var newest time.Time
	for _, t := range stored {
		if t.After(newest) {
			newest = t
		}
	}
	checked := in.Chain != nil
	if !checked {
		in.Chain = chain
	}
	res, err := checkpoint.Verify(in, history)
	if err != nil {
		v := VerdictInvalid
		switch {
		case errors.Is(err, checkpoint.ErrGap):
			v = VerdictMissing
		case errors.Is(err, checkpoint.ErrConflict), errors.Is(err, checkpoint.ErrLinkage):
			v = VerdictConflict
		case errors.Is(err, checkpoint.ErrReplay), errors.Is(err, checkpoint.ErrChainBehind), errors.Is(err, checkpoint.ErrChainDiffers):
			v = VerdictRollback
		}
		return Report{Verdict: v, Detail: err.Error(), LedgerChecked: checked}, nil
	}
	r := Report{Verdict: VerdictOK, Number: res.Latest.Number, Record: res.Latest.RecordSeq, LedgerChecked: checked}
	if checked {
		r.Unanchored = res.UnanchoredRecords
	}
	if maxAge <= 0 {
		return r, errors.New("integrity: a freshness expectation is required")
	}
	if now.Sub(newest) > maxAge {
		r.Verdict, r.Detail = VerdictStale, "the newest checkpoint is older than expected"
	}
	return r, nil
}

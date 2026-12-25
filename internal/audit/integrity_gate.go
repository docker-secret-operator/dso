package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// IntegrityGate is the current verdict of external checkpoint evidence. It only
// restricts: every other eligibility rule still applies. Protective records and
// outcomes are appended without authorization and are not affected.
type IntegrityGate struct {
	Block    string        // non-empty: refuse every new authorization, with this reason
	ValidFor time.Duration // how long from now the evidence stays fresh
	MaxSeq   uint64        // highest record sequence tolerated before the next checkpoint is acknowledged
}

// SetIntegrity enforces gate from the moment it returns. Because the same
// eligibility check runs when an authorization is issued, after it is persisted
// and at its atomic consumption, a grant issued earlier cannot be used once the
// writer is restricted. There is no way to switch enforcement off again on this
// writer.
func (d *DurableSink) SetIntegrity(g IntegrityGate) {
	until := int64(d.now() + g.ValidFor)
	d.publish(func(s *healthSnap) {
		s.integrityOn, s.integrityBlock, s.integrityUntil, s.integrityMaxSeq = true, g.Block, until, g.MaxSeq
	})
}

func (d *DurableSink) integrityIneligible(s *healthSnap) string {
	switch {
	case s.integrityBlock != "":
		return "audit integrity: " + s.integrityBlock
	case int64(d.now()) >= s.integrityUntil:
		return "audit integrity: external evidence is stale"
	case d.cseq.Load() > s.integrityMaxSeq:
		return "audit integrity: too many records are not yet externally anchored"
	}
	return ""
}

// DurableTip is a consistent snapshot of what is durably on disk.
type DurableTip struct {
	Seq         uint64
	Hash        [sha256.Size]byte
	LifecycleID [16]byte
	Epoch       uint64
	Schema      uint64
}

// ErrNoDurableTip means the writer cannot say what is durable.
var ErrNoDurableTip = errors.New("audit: no confirmed durable tip")

// DurableTip returns the last record whose write, sync and post-sync
// verification all succeeded. seq and hash advance only then, so a failed or
// uncertain append is never included. It does no I/O; it waits for an append in
// progress. A broken or closed writer has no tip to offer.
func (d *DurableSink) DurableTip() (DurableTip, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.broken != nil || d.snap.Load().markerFailed {
		return DurableTip{}, ErrNoDurableTip
	}
	t := DurableTip{Seq: d.seq, Hash: d.prev, Schema: uint64(versionOrOne(d.ver))} // #nosec G115 -- 1 or 2
	d.mkMu.Lock()
	life, epoch := d.mk.Lifecycle.ID, d.mk.Lifecycle.Epoch
	d.mkMu.Unlock()
	raw, err := hex.DecodeString(life)
	if err != nil || len(raw) != len(t.LifecycleID) {
		return DurableTip{}, fmt.Errorf("%w: no lifecycle identity", ErrNoDurableTip)
	}
	copy(t.LifecycleID[:], raw)
	t.Epoch = epoch
	return t, nil
}

func versionOrOne(v int) int {
	if v == schemaV2 {
		return schemaV2
	}
	return 1
}

// ErrAnchorMismatch: the ledger does not hold a record that was anchored.
var ErrAnchorMismatch = errors.New("audit: the ledger does not hold an anchored record")

// VerifyAnchors checks that the ledger still holds each sequence with the given
// hash. A ledger rewritten consistently is a valid chain, so only hashes
// recorded elsewhere can tell it apart. It reads the whole ledger and holds the
// append lock meanwhile.
func (d *DurableSink) VerifyAnchors(want map[uint64][sha256.Size]byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	found := 0
	err := StreamVerified(d.path, func(r Record) error {
		h, ok := want[r.Seq]
		if !ok {
			return nil
		}
		if r.Hash != hex.EncodeToString(h[:]) {
			return ErrAnchorMismatch
		}
		found++
		return nil
	})
	if err == nil && found != len(want) {
		err = ErrAnchorMismatch
	}
	return err
}

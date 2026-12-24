// Package checkpoint defines signed audit checkpoints (format dso-ckpt-v1) and
// verifies a history of them against a local hash chain.
//
// A checkpoint says: the holder of a key observed this ledger with this record
// at this sequence number. A valid signature does not show that a checkpoint is
// the newest one; only state the verifier already trusts can show that. Records
// after the last trusted checkpoint are not protected. Nothing here writes to a
// ledger or activates anything.
package checkpoint

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// Format is the only supported checkpoint format.
	Format = 1
	// MaxEncodedBytes bounds the stored form before it is parsed.
	MaxEncodedBytes = 4096

	domain = "dso-audit-checkpoint-v1\x00"
)

// Policies.
const (
	PolicyStrict  = "strict"
	PolicyBounded = "bounded"
)

// Kinds.
const (
	KindActivation   = "activation"
	KindPeriodic     = "periodic"
	KindCleanClose   = "clean_close"
	KindKeyRotation  = "key_rotation"
	KindPolicyChange = "policy_change"
	KindRecovery     = "recovery"
)

var (
	ErrEncoding    = errors.New("checkpoint: invalid or non-canonical encoding")
	ErrUnsupported = errors.New("checkpoint: unsupported format")
	ErrInvalid     = errors.New("checkpoint: invalid field")
)

// ID is a random 128-bit identity.
type ID [16]byte

// Hash is a SHA-256 value; KeyID is the hash of a raw public key.
type Hash [32]byte

// KeyID names a public key.
type KeyID = Hash

// KeyIDOf returns the identifier of an Ed25519 public key.
func KeyIDOf(pub ed25519.PublicKey) KeyID { return sha256.Sum256(pub) }

// Checkpoint is one signed statement. Every field except Signature is signed.
type Checkpoint struct {
	LedgerID      ID
	ActivationID  ID
	KeyID         KeyID
	Number        uint64
	RecordSeq     uint64
	RecordHash    Hash
	Previous      Hash
	LifecycleID   ID
	Epoch         uint64
	LedgerSchema  uint64
	Policy        string
	MaxAgeSeconds uint64
	MaxUnanchored uint64
	Kind          string
	NextKeyID     KeyID
	SignerTime    uint64 // informational; never proof of freshness
	Signature     [ed25519.SignatureSize]byte
}

// Signer signs checkpoint bytes. It may be backed by a local file or, later, by
// an external service.
type Signer interface {
	PublicKey() ed25519.PublicKey
	Sign(ctx context.Context, message []byte) ([]byte, error)
}

func (c *Checkpoint) validate() error {
	var zeroID ID
	var zero Hash
	bad := func(what string) error { return fmt.Errorf("%w: %s", ErrInvalid, what) }
	switch {
	case c.LedgerID == zeroID || c.ActivationID == zeroID || c.LifecycleID == zeroID:
		return bad("identity is zero")
	case c.KeyID == zero:
		return bad("key_id is zero")
	case c.Number == 0:
		return bad("number is zero")
	case (c.RecordSeq == 0) != (c.RecordHash == zero):
		return bad("record_hash does not match record_seq")
	case (c.Number == 1) != (c.Previous == zero):
		return bad("previous does not match number")
	case c.LedgerSchema != 1 && c.LedgerSchema != 2:
		return bad("ledger_schema")
	case c.Policy != PolicyStrict && c.Policy != PolicyBounded:
		return bad("policy")
	case c.MaxAgeSeconds == 0 || c.MaxUnanchored == 0:
		return bad("limits must be set")
	case (c.Kind == KindActivation) != (c.Number == 1):
		return bad("activation is exactly the first checkpoint")
	case (c.Kind == KindKeyRotation) != (c.NextKeyID != zero):
		return bad("next_key_id belongs to key_rotation only")
	case c.NextKeyID == c.KeyID:
		return bad("rotation to the same key")
	}
	switch c.Kind {
	case KindActivation, KindPeriodic, KindCleanClose, KindKeyRotation, KindPolicyChange, KindRecovery:
		return nil
	}
	return bad("kind")
}

// SignedBytes is the canonical authenticated representation: the domain label,
// then every field as a 4-byte length and its value.
func (c *Checkpoint) SignedBytes() []byte {
	var b bytes.Buffer
	b.WriteString(domain)
	put := func(v []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(v))) // #nosec G115 -- every field is at most 32 bytes or a validated short string
		b.Write(n[:])
		b.Write(v)
	}
	num := func(v uint64) { put(binary.BigEndian.AppendUint64(nil, v)) }
	num(Format)
	put(c.LedgerID[:])
	put(c.ActivationID[:])
	put(c.KeyID[:])
	num(c.Number)
	num(c.RecordSeq)
	put(c.RecordHash[:])
	put(c.Previous[:])
	put(c.LifecycleID[:])
	num(c.Epoch)
	num(c.LedgerSchema)
	put([]byte(c.Policy))
	num(c.MaxAgeSeconds)
	num(c.MaxUnanchored)
	put([]byte(c.Kind))
	put(c.NextKeyID[:])
	num(c.SignerTime)
	return b.Bytes()
}

// Digest identifies a checkpoint; the next one names it in Previous.
func (c *Checkpoint) Digest() Hash { return sha256.Sum256(c.SignedBytes()) }

// Sign sets KeyID from the signer, validates and signs.
func (c *Checkpoint) Sign(ctx context.Context, s Signer) error {
	pub := s.PublicKey()
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: public key", ErrInvalid)
	}
	c.KeyID = KeyIDOf(pub)
	if err := c.validate(); err != nil {
		return err
	}
	msg := c.SignedBytes()
	sig, err := s.Sign(ctx, msg)
	if err != nil {
		return fmt.Errorf("checkpoint: signing: %w", err)
	}
	if !ed25519.Verify(pub, msg, sig) { // an external signer is not trusted to be correct
		return errors.New("checkpoint: the signer returned a signature that does not verify")
	}
	copy(c.Signature[:], sig)
	return nil
}

type wire struct {
	Format        uint64 `json:"format"`
	LedgerID      string `json:"ledger_id"`
	ActivationID  string `json:"activation_id"`
	KeyID         string `json:"key_id"`
	Number        uint64 `json:"number"`
	RecordSeq     uint64 `json:"record_seq"`
	RecordHash    string `json:"record_hash"`
	Previous      string `json:"previous"`
	LifecycleID   string `json:"lifecycle_id"`
	Epoch         uint64 `json:"epoch"`
	LedgerSchema  uint64 `json:"ledger_schema"`
	Policy        string `json:"policy"`
	MaxAgeSeconds uint64 `json:"max_age_seconds"`
	MaxUnanchored uint64 `json:"max_unanchored_records"`
	Kind          string `json:"kind"`
	NextKeyID     string `json:"next_key_id"`
	SignerTime    uint64 `json:"signer_time"`
	Signature     string `json:"signature"`
}

// Marshal returns the one accepted stored form.
func (c *Checkpoint) Marshal() ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	h := hex.EncodeToString
	return json.Marshal(wire{Format, h(c.LedgerID[:]), h(c.ActivationID[:]), h(c.KeyID[:]), c.Number, c.RecordSeq,
		h(c.RecordHash[:]), h(c.Previous[:]), h(c.LifecycleID[:]), c.Epoch, c.LedgerSchema, c.Policy, c.MaxAgeSeconds,
		c.MaxUnanchored, c.Kind, h(c.NextKeyID[:]), c.SignerTime, h(c.Signature[:])})
}

// Parse accepts only input that Marshal would produce byte for byte, which
// rules out unknown, duplicate, missing or reordered keys, other number or hex
// spellings, whitespace and trailing data. It does not verify the signature.
func Parse(in []byte) (*Checkpoint, error) {
	if len(in) > MaxEncodedBytes {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrEncoding, MaxEncodedBytes)
	}
	var w wire
	if err := json.Unmarshal(in, &w); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEncoding, err)
	}
	if w.Format != Format {
		return nil, fmt.Errorf("%w: %d", ErrUnsupported, w.Format)
	}
	c := &Checkpoint{Number: w.Number, RecordSeq: w.RecordSeq, Epoch: w.Epoch, LedgerSchema: w.LedgerSchema,
		Policy: w.Policy, MaxAgeSeconds: w.MaxAgeSeconds, MaxUnanchored: w.MaxUnanchored, Kind: w.Kind, SignerTime: w.SignerTime}
	for _, f := range []struct {
		dst []byte
		src string
	}{
		{c.LedgerID[:], w.LedgerID}, {c.ActivationID[:], w.ActivationID}, {c.KeyID[:], w.KeyID},
		{c.RecordHash[:], w.RecordHash}, {c.Previous[:], w.Previous}, {c.LifecycleID[:], w.LifecycleID},
		{c.NextKeyID[:], w.NextKeyID}, {c.Signature[:], w.Signature},
	} {
		if len(f.src) != 2*len(f.dst) {
			return nil, fmt.Errorf("%w: wrong length", ErrEncoding)
		}
		if _, err := hex.Decode(f.dst, []byte(f.src)); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEncoding, err)
		}
	}
	canonical, err := c.Marshal()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, in) {
		return nil, fmt.Errorf("%w: not in canonical form", ErrEncoding)
	}
	return c, nil
}

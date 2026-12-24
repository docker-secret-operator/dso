package checkpoint

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type seedSigner struct{ k ed25519.PrivateKey }

func signer(b byte) seedSigner {
	return seedSigner{ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, 32))}
}
func (s seedSigner) PublicKey() ed25519.PublicKey {
	return s.k.Public().(ed25519.PublicKey)
}
func (s seedSigner) Sign(_ context.Context, m []byte) ([]byte, error) {
	return ed25519.Sign(s.k, m), nil
}

type chain []Hash // chain[i] is the hash of record i+1

func (c chain) Head() uint64 { return uint64(len(c)) }
func (c chain) HashAt(s uint64) (Hash, bool) {
	if s == 0 || s > uint64(len(c)) {
		return Hash{}, false
	}
	return c[s-1], true
}

func testChain(n int) (c chain) {
	for i := 1; i <= n; i++ {
		c = append(c, Hash{byte(i)})
	}
	return c
}

func sign(t testing.TB, s Signer, c *Checkpoint) *Checkpoint {
	t.Helper()
	if err := c.Sign(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return c
}

func first(t testing.TB, s Signer) *Checkpoint {
	return sign(t, s, &Checkpoint{LedgerID: ID{1}, ActivationID: ID{2}, LifecycleID: ID{3}, Number: 1, RecordSeq: 2,
		RecordHash: Hash{2}, LedgerSchema: 2, Policy: PolicyStrict, MaxAgeSeconds: 60, MaxUnanchored: 100,
		Kind: KindActivation, SignerTime: 1000})
}

func next(t testing.TB, s Signer, p *Checkpoint, seq uint64, edit ...func(*Checkpoint)) *Checkpoint {
	c := *p
	c.Number, c.Previous, c.RecordSeq, c.RecordHash, c.Kind, c.NextKeyID = p.Number+1, p.Digest(), seq, Hash{byte(seq)}, KindPeriodic, Hash{}
	for _, e := range edit {
		e(&c)
	}
	return sign(t, s, &c)
}

// Frozen vectors: any change to the signed representation breaks these.
func TestGoldenVector(t *testing.T) {
	s := signer(1)
	c := first(t, s)
	const wantDigest, wantSignature = "6abc439dac2c99f815392d478dedf9a99db57dad62609f626ed9402e033450a3", "bd7ebc28822c0ca263299605086a642ffe14a962ee73edfe3bd755f3cbf2fa552dc8277a9273806e3a181b5bcc3eb4c2e2b765774f53b3c20b2497d4e7090209"
	d := c.Digest()
	if got := hex.EncodeToString(d[:]); got != wantDigest {
		t.Fatalf("digest %s", got)
	}
	if got := hex.EncodeToString(c.Signature[:]); got != wantSignature {
		t.Fatalf("signature %s", got)
	}
	msg := c.SignedBytes()
	if !strings.HasPrefix(string(msg), "dso-audit-checkpoint-v1\x00\x00\x00\x00\x08\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x10\x01") {
		t.Fatalf("layout %x", msg[:48])
	}
}

func TestEveryFieldIsAuthenticated(t *testing.T) {
	s := signer(1)
	base := first(t, s)
	for name, edit := range map[string]func(*Checkpoint){
		"ledger": func(c *Checkpoint) { c.LedgerID[1] = 9 }, "activation": func(c *Checkpoint) { c.ActivationID[1] = 9 },
		"key": func(c *Checkpoint) { c.KeyID[0] ^= 1 }, "number": func(c *Checkpoint) { c.Number = 2 },
		"seq": func(c *Checkpoint) { c.RecordSeq++ }, "hash": func(c *Checkpoint) { c.RecordHash[1] = 9 },
		"previous": func(c *Checkpoint) { c.Previous[1] = 9 }, "lifecycle": func(c *Checkpoint) { c.LifecycleID[1] = 9 },
		"epoch": func(c *Checkpoint) { c.Epoch++ }, "schema": func(c *Checkpoint) { c.LedgerSchema = 1 },
		"policy": func(c *Checkpoint) { c.Policy = PolicyBounded }, "age": func(c *Checkpoint) { c.MaxAgeSeconds++ },
		"unanchored": func(c *Checkpoint) { c.MaxUnanchored++ }, "kind": func(c *Checkpoint) { c.Kind = KindRecovery },
		"next key": func(c *Checkpoint) { c.NextKeyID[0] = 9 }, "time": func(c *Checkpoint) { c.SignerTime++ },
	} {
		c := *base
		edit(&c)
		if ed25519.Verify(s.PublicKey(), c.SignedBytes(), c.Signature[:]) {
			t.Errorf("%s is not covered by the signature", name)
		}
	}
}

func TestParseAcceptsOnlyTheCanonicalForm(t *testing.T) {
	good, err := first(t, signer(1)).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if c, err := Parse(good); err != nil || c.Number != 1 {
		t.Fatalf("%v", err)
	}
	g := string(good)
	for name, bad := range map[string]string{
		"space": " " + g, "trailing": g + "\n", "second value": g + "{}",
		"unknown key": strings.Replace(g, `{`, `{"x":1,`, 1), "duplicate": strings.Replace(g, `"number":1`, `"number":1,"number":1`, 1),
		"missing": strings.Replace(g, `"epoch":0,`, "", 1), "float": strings.Replace(g, `"number":1`, `"number":1.0`, 1),
		"upper hex": strings.Replace(g, `"ledger_id":"01`, `"ledger_id":"0A`, 1), "case of key": strings.Replace(g, `"number"`, `"Number"`, 1),
		"short hex": strings.Replace(g, `"ledger_id":"01`, `"ledger_id":"`, 1),
		"too large": g + strings.Repeat(" ", MaxEncodedBytes),
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := Parse([]byte(strings.Replace(g, `"format":1`, `"format":2`, 1))); !errors.Is(err, ErrUnsupported) {
		t.Errorf("format 2: %v", err)
	}
}

func FuzzParse(f *testing.F) {
	good, err := first(f, signer(1)).Marshal()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add([]byte(`{"format":1}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		c, err := Parse(in)
		if err != nil {
			return
		}
		out, err := c.Marshal()
		if err != nil || !bytes.Equal(out, in) {
			t.Fatalf("accepted a non-canonical input: %q", in)
		}
	})
}

func TestVerify(t *testing.T) {
	a, b := signer(1), signer(2)
	c1 := first(t, a)
	c2 := next(t, a, c1, 4)
	c3 := next(t, a, c2, 5)
	records := testChain(7)
	input := func() Input {
		return Input{LedgerID: ID{1}, Keys: []ed25519.PublicKey{a.PublicKey()}, Chain: records}
	}
	res, err := Verify(input(), []*Checkpoint{c1, c2, c2, c3})
	if err != nil || res.Latest != c3 || res.UnanchoredRecords != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	anchor := &Anchor{c2.Number, c2.Digest()}
	in := input()
	in.Anchor = anchor
	if _, err := Verify(in, []*Checkpoint{c2, c3}); err != nil {
		t.Fatalf("from anchor: %v", err)
	}
	differs := append(chain(nil), records...)
	differs[3] = Hash{99}
	forged := *c2
	forged.Signature[0] ^= 1
	fork := next(t, a, c1, 3)
	cases := []struct {
		name    string
		edit    func(*Input)
		history []*Checkpoint
		want    error
	}{
		{"empty", nil, nil, ErrNoCheckpoint},
		{"empty with anchor", func(i *Input) { i.Anchor = anchor }, nil, ErrReplay},
		{"older valid history", func(i *Input) { i.Anchor = &Anchor{c3.Number, c3.Digest()} }, []*Checkpoint{c1, c2}, ErrReplay},
		{"other history at the anchor", func(i *Input) { i.Anchor = anchor }, []*Checkpoint{c1, fork}, ErrReplay},
		{"truncated ledger", func(i *Input) { i.Chain = records[:3] }, []*Checkpoint{c1, c2}, ErrChainBehind},
		{"modified record", func(i *Input) { i.Chain = differs }, []*Checkpoint{c1, c2}, ErrChainDiffers},
		{"bad signature", nil, []*Checkpoint{c1, &forged}, ErrSignature},
		{"no trusted key", func(i *Input) { i.Keys = []ed25519.PublicKey{b.PublicKey()} }, []*Checkpoint{c1}, ErrUntrustedKey},
		{"other ledger", func(i *Input) { i.LedgerID = ID{7} }, []*Checkpoint{c1}, ErrWrongLedger},
		{"gap", nil, []*Checkpoint{c1, c3}, ErrGap},
		{"starts late without anchor", nil, []*Checkpoint{c2, c3}, ErrGap},
		{"conflict", nil, []*Checkpoint{c1, c2, fork}, ErrConflict},
		{"wrong predecessor", nil, []*Checkpoint{c1, next(t, a, c1, 4, func(c *Checkpoint) { c.Previous = Hash{8} })}, ErrLinkage},
		{"fewer records", nil, []*Checkpoint{c1, c2, next(t, a, c2, 3)}, ErrRegression},
		{"other activation", nil, []*Checkpoint{c1, next(t, a, c1, 4, func(c *Checkpoint) { c.ActivationID = ID{9} })}, ErrWrongLedger},
		{"silent weakening", nil, []*Checkpoint{c1, next(t, a, c1, 4, func(c *Checkpoint) { c.Policy = PolicyBounded })}, ErrPolicy},
		{"silent longer window", nil, []*Checkpoint{c1, next(t, a, c1, 4, func(c *Checkpoint) { c.MaxAgeSeconds = 1 << 40 })}, ErrPolicy},
		{"revoked", func(i *Input) { i.Revoked = map[KeyID]uint64{c1.KeyID: 1} }, []*Checkpoint{c1, c2}, ErrRevokedKey},
		{"unannounced new key", func(i *Input) { i.Keys = append(i.Keys, b.PublicKey()) }, []*Checkpoint{c1, next(t, b, c1, 4)}, ErrUntrustedKey},
	}
	for _, tc := range cases {
		in := input()
		if tc.edit != nil {
			tc.edit(&in)
		}
		if res, err := Verify(in, tc.history); !errors.Is(err, tc.want) || res.Latest != nil {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestKeyRotationNeedsBothTheStatementAndTrust(t *testing.T) {
	a, b := signer(1), signer(2)
	c1 := first(t, a)
	rot := next(t, a, c1, 3, func(c *Checkpoint) { c.Kind, c.NextKeyID = KindKeyRotation, KeyIDOf(b.PublicKey()) })
	after := next(t, b, rot, 4)
	in := Input{LedgerID: ID{1}, Chain: testChain(4), Keys: []ed25519.PublicKey{a.PublicKey(), b.PublicKey()}}
	if _, err := Verify(in, []*Checkpoint{c1, rot, after}); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(in, []*Checkpoint{c1, rot, next(t, a, rot, 4)}); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("old key after rotation: %v", err)
	}
	in.Keys = in.Keys[:1] // the statement alone does not establish trust
	if _, err := Verify(in, []*Checkpoint{c1, rot, after}); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("untrusted successor: %v", err)
	}
}

func TestSignerIsRedacted(t *testing.T) {
	s := &FileSigner{private: signer(5).k}
	for _, out := range []string{fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %x %s", s, *s, s, s, *s)} {
		if strings.Contains(out, "0505") || strings.Contains(out, "5 5 5") {
			t.Fatalf("key material formatted: %s", out)
		}
	}
}

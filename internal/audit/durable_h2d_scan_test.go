//go:build unix

package audit

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
)

var rePrev = regexp.MustCompile(`"prev_hash":"[0-9a-f]{64}"`)

// A read error is not the end of the ledger. Treating it as one would make startup classify the unread,
// possibly acknowledged, remainder as a torn tail and truncate it.
func TestH2D_ReadErrorIsNotATornTail(t *testing.T) {
	ledger := syntheticLines(t, 3)
	boundary := bytes.IndexByte(ledger, '\n') + 1
	for _, at := range []int{0, boundary, boundary + 7, len(ledger) - 1, len(ledger)} {
		r := io.MultiReader(bytes.NewReader(ledger[:at]), iotest.ErrReader(errors.New("synthetic EIO")))
		good, _, err := scanChain(r, chainState{}, MaxRecordBytes, nil)
		if !errors.Is(err, errLedgerRead) || good != 0 {
			t.Errorf("read error after %d bytes: good=%d err=%v, want errLedgerRead and nothing accepted", at, good, err)
		}
	}
}

// syntheticLines builds n synthetic, correctly chained v1 lines.
func syntheticLines(t testing.TB, n int) []byte {
	t.Helper()
	var out []byte
	var st chainState
	for i := 1; i <= n; i++ {
		rec := Record{Seq: uint64(i), Time: "2026-11-26T00:00:00Z", Event: "secret_fetch", User: "synthetic", Status: "success", Prev: hexLower(st.prev)}
		h := recordHash(st.prev, rec)
		rec.Hash = hexLower(h)
		line, err := encodeLine(rec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, line...)
		st.seq, st.prev, st.ver = rec.Seq, h, schemaV1
	}
	return out
}

// assertScannerMatchesReader is the differential oracle: the scanner's verdict must be exactly what the
// production chain reader would decide about the same bytes.
func assertScannerMatchesReader(t testing.TB, in []byte, r ScanReport) {
	t.Helper()
	good, st, err := scanChain(bytes.NewReader(in), chainState{}, MaxRecordBytes, nil)
	want := ScanCompatible
	switch {
	case err != nil:
		want = ScanIncompatible
	case good < int64(len(in)):
		want = ScanRecoveryRequired
	}
	if r.Verdict != want {
		t.Fatalf("scanner %s (%s, tail %s), reader implies %s (good %d of %d, err %v)", r.Verdict, r.Finding, r.Tail, want, good, len(in), err)
	}
	if err == nil && (r.ChainVerifiedSeq != st.seq || !r.ChainVerified) {
		t.Fatalf("verified seq %d/%v, reader %d", r.ChainVerifiedSeq, r.ChainVerified, st.seq)
	}
	if (r.Verdict == ScanCompatible) != (r.Finding == "") || (r.Verdict != ScanCompatible && r.TipHash != "") {
		t.Fatalf("report inconsistent: %+v", r)
	}
}

func scanBytes(t testing.TB, in []byte) ScanReport {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ledger")
	if err := os.WriteFile(p, in, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := ScanCompatibility(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestH2D_ScannerDifferential_EveryPrefix(t *testing.T) {
	for name, g := range map[string]string{"v1": goldenLedger(2), "mixed v1/v2": goldenLedger(5)} {
		for n := 0; n <= len(g); n++ {
			in := []byte(g[:n])
			r := scanBytes(t, in)
			assertScannerMatchesReader(t, in, r)
			if r.Verdict == ScanIncompatible {
				t.Fatalf("%s prefix %d: a prefix of a good ledger is at worst recoverable: %+v", name, n, r)
			}
		}
	}
}

func TestH2D_ScannerDifferential_Hostile(t *testing.T) {
	one, two := goldenLedger(1), goldenLedger(2)
	l := strings.SplitAfter(two, "\n")
	first, second := l[0], l[1]
	bare := strings.TrimSuffix(second, "\n")
	zero := strings.Repeat("0", 64)
	for _, c := range []struct {
		name, in, verdict, finding string
	}{
		{"complete final record without newline", one + bare, ScanRecoveryRequired, FindingUnterminatedRecord},
		{"torn tail", one + bare[:40], ScanRecoveryRequired, FindingTornTail},
		{"NUL tail", one + "\x00\x00\x00", ScanRecoveryRequired, FindingTornTail},
		{"NUL then text", one + "\x00x", ScanIncompatible, FindingCorruptRecord},
		{"terminated NUL line", one + "\x00\x00\n", ScanIncompatible, FindingCorruptRecord},
		{"wrong previous hash", one + rePrev.ReplaceAllString(second, `"prev_hash":"`+zero+`"`), ScanIncompatible, FindingInvalidChain},
		{"invalid sequence", one + one, ScanIncompatible, FindingInvalidChain},
		{"skipped record", goldenLedger(1) + strings.SplitAfter(goldenLedger(3), "\n")[2], ScanIncompatible, FindingInvalidChain},
		{"v1 after v2", goldenLedger(5) + first, ScanIncompatible, FindingInvalidChain},
		{"record then junk", one + bare + "junk", ScanIncompatible, FindingCorruptRecord},
		{"two records without delimiter", strings.TrimSuffix(first, "\n") + second, ScanIncompatible, FindingCorruptRecord},
		{"duplicate field", one + strings.Replace(second, `"seq":2`, `"seq":2,"seq":2`, 1), ScanIncompatible, FindingCorruptRecord},
		{"unsupported schema", one + strings.Replace(second, `"seq":2`, `"version":9,"seq":2`, 1), ScanIncompatible, FindingUnsupportedSchema},
		{"invalid UTF-8", one + strings.Replace(second, `"seq":2`, "\"x\xff\":1,\"seq\":2", 1), ScanIncompatible, FindingCorruptRecord},
		{"oversized complete", one + strings.Repeat("a", MaxRecordBytes+1) + "\n", ScanIncompatible, FindingOversizedRecord},
		{"oversized incomplete", one + "{" + strings.Repeat("a", MaxRecordBytes+1), ScanIncompatible, FindingOversizedRecord},
		{"blank line", one + "\n", ScanIncompatible, FindingCorruptRecord},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := scanBytes(t, []byte(c.in))
			assertScannerMatchesReader(t, []byte(c.in), r)
			if r.Verdict != c.verdict || r.Finding != c.finding {
				t.Fatalf("got %s/%s want %s/%s (%+v)", r.Verdict, r.Finding, c.verdict, c.finding, r)
			}
		})
	}
}

func TestH2D_ScannerDifferential_LargeLedger(t *testing.T) {
	in := syntheticLines(t, 20000)
	for _, variant := range [][]byte{in, in[:len(in)-1], in[:len(in)-60], append(append([]byte{}, in...), "junk"...)} {
		assertScannerMatchesReader(t, variant, scanBytes(t, variant))
	}
}

func TestH2D_ScannerReadFailureIsInconclusive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ledger")
	if err := os.WriteFile(p, syntheticLines(t, 3), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{0, 100, 254, 300} {
		r, err := scanWith(p, nil, func(src io.Reader) io.Reader {
			return io.MultiReader(io.LimitReader(src, at), iotest.ErrReader(errors.New("synthetic EIO")))
		})
		if err != nil {
			t.Fatal(err)
		}
		if r.Verdict != ScanInconclusive || r.Finding != FindingReadFailed || r.ChainVerified || r.TipHash != "" {
			t.Fatalf("after %d bytes: %+v", at, r)
		}
	}
	// a short read without an error (the file shrank) must never be reported verified either
	r, err := scanWith(p, nil, func(src io.Reader) io.Reader { return io.LimitReader(src, 254) })
	if err != nil || r.Verdict != ScanInconclusive {
		t.Fatalf("short input: %+v %v", r, err)
	}
}

//go:build unix

package audit

import (
	"bytes"
	"strings"
	"testing"
)

// Bounded fuzz targets over synthetic data only (never a runtime ledger). Run with an explicit -fuzztime.

func FuzzDecodeRecord(f *testing.F) {
	for _, l := range goldenLines {
		f.Add([]byte(l))
	}
	f.Add([]byte(`{"seq":1,"seq":2}`))
	f.Add([]byte(`{"version":2}`))
	f.Add([]byte(`{`))
	f.Add([]byte(strings.Repeat("{", 64)))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 2*MaxRecordBytes {
			in = in[:2*MaxRecordBytes]
		}
		rec, err := decodeRecord(in)
		if err != nil {
			return
		}
		// accepted records re-encode, re-decode to the same value and hash deterministically
		line, err := encodeLine(rec)
		if err != nil {
			return // a decodable record may still exceed the writer limit only through escaping differences
		}
		rec2, err := decodeRecord(bytes.TrimSpace(line))
		if err != nil {
			t.Fatalf("re-decode of an accepted record failed: %v\n%q", err, line)
		}
		if rec2 != rec {
			t.Fatalf("round trip changed the record: %+v vs %+v", rec, rec2)
		}
		if recordHash([32]byte{}, rec) != recordHash([32]byte{}, rec2) {
			t.Fatal("hash not deterministic")
		}
	})
}

func FuzzScanChain(f *testing.F) {
	f.Add([]byte(goldenLedger(5)))
	f.Add([]byte(goldenLedger(2) + goldenLines[2][:50]))
	f.Add([]byte(strings.Repeat("a", 100)))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 4*MaxRecordBytes {
			in = in[:4*MaxRecordBytes]
		}
		good, st, err := scanChain(bytes.NewReader(in), chainState{}, MaxRecordBytes, nil)
		if err != nil {
			return
		}
		if good < 0 || good > int64(len(in)) {
			t.Fatalf("good=%d len=%d", good, len(in))
		}
		// the verified prefix is itself a valid ledger with the same tip, and a verified prefix never ends
		// mid-line
		good2, st2, err2 := scanChain(bytes.NewReader(in[:good]), chainState{}, MaxRecordBytes, nil)
		if err2 != nil || good2 != good || st2 != st {
			t.Fatalf("prefix re-scan differs: %d %+v %v", good2, st2, err2)
		}
		if good > 0 && in[good-1] != '\n' {
			t.Fatal("verified prefix must end at a line boundary")
		}
	})
}

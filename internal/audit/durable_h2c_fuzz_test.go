//go:build unix

package audit

import (
	"bytes"
	"testing"
)

func FuzzDecodeMarker(f *testing.F) {
	f.Add([]byte(goldenMarkerNew))
	f.Add([]byte(goldenMarkerFull))
	f.Add([]byte(`{"format":1}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 2*maxMarkerBytes {
			in = in[:2*maxMarkerBytes]
		}
		m, err := decodeMarker(in)
		if err != nil {
			return
		}
		if !bytes.Equal(encodeMarker(m), in) {
			t.Fatalf("an accepted marker must be in canonical form: %q", in)
		}
		if validateMarker(m) != nil {
			t.Fatal("accepted marker fails validation")
		}
	})
}

func FuzzDecodeEvidence(f *testing.F) {
	f.Add([]byte(goldenEvidence))
	f.Add([]byte(`{"format":1}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 2*maxEvidenceBytes {
			in = in[:2*maxEvidenceBytes]
		}
		ev, tail, err := decodeEvidence(in)
		if err != nil {
			return
		}
		if uint64(len(tail)) != ev.Length || ev.Length == 0 || ev.Length > MaxRecordBytes {
			t.Fatal("accepted evidence violates its own bounds")
		}
	})
}

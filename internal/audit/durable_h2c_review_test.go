//go:build unix

package audit

import (
	"strings"
	"testing"
)

// Independent H2-B review regression tests (finding R-1 and the encoding round trips).

func TestReviewR1_TornTailIsOnlyACrashProducibleTail(t *testing.T) {
	// every strict prefix of every golden record (v1 and v2), at EVERY byte offset, is a torn tail
	for i, l := range goldenLines {
		pre := ""
		if i > 0 {
			pre = goldenLedger(i)
		}
		for cut := 1; cut < len(l); cut++ {
			good, st, err := scanString(pre + l[:cut])
			if err != nil || good != int64(len(pre)) || st.seq != uint64(i) {
				t.Fatalf("line %d cut %d: good=%d seq=%d err=%v", i, cut, good, st.seq, err)
			}
		}
	}
	// a NUL-extended tail (zero fill after a power loss) is a torn tail
	if _, st, err := scanString(goldenLedger(1) + strings.Repeat("\x00", 100)); err != nil || st.seq != 1 {
		t.Fatalf("%v %+v", err, st)
	}
	// everything else is NOT crash-producible and must stay a hard ErrChain (never silently dropped)
	g := goldenLines[1]
	for name, tail := range map[string]string{
		"complete record + junk":     g + "garbage",
		"complete record + brace":    g + "}",
		"complete record + NUL":      g + "\x00",
		"two records, no newline":    g + g,
		"record then partial record": g + `{"seq"`,
		"garbage only":               "garbage",
		"whitespace only":            "   ",
		"leading whitespace prefix":  " " + g[:30],
		"non-object json":            `[1,2]`,
		"mixed NUL then text":        "\x00\x00{",
		"complete invalid":           strings.Replace(g, `"user":"alice"`, `"user":"alice","user":"x"`, 1),
	} {
		if _, _, err := scanString(goldenLedger(1) + tail); err == nil {
			t.Errorf("%s: silently classified as a torn tail", name)
		} else {
			isChainErr(t, err)
		}
	}
}

func TestReview_EncodingRoundTripWithEscapedCharacters(t *testing.T) {
	d, _, p := h1aSink(t)
	for _, u := range []string{"<script>&", "line sep ", "tab\tnew\nline", "unicode é世界😀", `quote"back\slash`} {
		res, err := d.AppendEvent(Event{Kind: "auth_login", User: u, Status: "success"})
		if err != nil || res.Outcome != OutcomeDurable {
			t.Fatalf("%q: %+v %v", u, res, err)
		}
	}
	recs := verifyContinuous(t, p, 6)
	if recs[2].User != "line sep " || recs[1].User != "<script>&" {
		t.Fatalf("%+v", recs)
	}
}

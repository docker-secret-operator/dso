//go:build unix

package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// H2-B: versioned schema, canonical hashing, strict decoding, record-size bounds, mixed chains and
// downgrade behavior. Fixtures are synthetic and disposable. The golden lines below were produced
// INDEPENDENTLY of this package (a Python implementation of the documented encodings), so they pin the
// wire format rather than echoing the Go implementation back at itself.

var goldenLines = []string{
	`{"seq":1,"time":"2026-01-02T03:04:05.123456789Z","event":"auth_login","user":"alice","status":"success","prev_hash":"0000000000000000000000000000000000000000000000000000000000000000","hash":"a2d85a3f55c4005c94697a0c7e9c32caf552662b8b5d78266dc8ca610617b55a"}`,
	`{"seq":2,"time":"2026-01-02T03:04:06Z","event":"secret_fetch","user":"alice","provider":"aws","secret_name":"db-pass","container_id":"c1","status":"success","prev_hash":"a2d85a3f55c4005c94697a0c7e9c32caf552662b8b5d78266dc8ca610617b55a","hash":"fc4b1acaef75c5d0777faedc44a0196bea3434ae64281a44fbff74a286c1136b"}`,
	`{"version":2,"seq":3,"time":"2026-01-02T03:04:07.5Z","event":"audit_schema_activation","user":"system","class":"critical","status":"activated","prev_hash":"fc4b1acaef75c5d0777faedc44a0196bea3434ae64281a44fbff74a286c1136b","hash":"a1bfadf55c54edd867ea9a9945cf6f08db7129e5a9f8ecb51f3d2cb38af1bb88"}`,
	`{"version":2,"seq":4,"time":"2026-01-02T03:04:08Z","event":"secret_fetch","user":"bob","class":"critical","provider":"aws","secret_name":"db-pass","container_id":"c2","status":"success","operation_id":"0123456789abcdef0123456789abcdef","prev_hash":"a1bfadf55c54edd867ea9a9945cf6f08db7129e5a9f8ecb51f3d2cb38af1bb88","hash":"b3af32dc2c0fce285d53fafd9b436c74dceded2aa9ea9639bdcbeed5c34a2cc6"}`,
	`{"version":2,"seq":5,"time":"2026-01-02T03:04:09Z","event":"rotate","user":"bob","class":"outcome","status":"failed","incident_id":"fedcba9876543210fedcba9876543210","reason_code":"sync_failed","prev_hash":"b3af32dc2c0fce285d53fafd9b436c74dceded2aa9ea9639bdcbeed5c34a2cc6","hash":"8e9a6fdd5fdf87b125c9a07bc913964a8baa7c9d519f3d158085d43e06dcd249"}`,
}

func goldenLedger(n int) string { return strings.Join(goldenLines[:n], "\n") + "\n" }

func writeLedger(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(ownedDir(t), "audit.jsonl")
	must(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func scanString(s string) (int64, chainState, error) {
	return scanChain(strings.NewReader(s), chainState{}, MaxRecordBytes, nil)
}

func isChainErr(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrChain) {
		t.Fatalf("want ErrChain, got %v", err)
	}
}

// ---- golden vectors -------------------------------------------------------------------------------

func TestH2B_GoldenV1RecordsVerifyUnchanged(t *testing.T) {
	p := writeLedger(t, goldenLedger(2))
	recs, err := ReadVerified(p)
	must(t, err)
	if len(recs) != 2 || recs[0].Version != 0 || recs[1].Version != 0 {
		t.Fatalf("%+v", recs)
	}
	if recs[0].Hash != "a2d85a3f55c4005c94697a0c7e9c32caf552662b8b5d78266dc8ca610617b55a" {
		t.Fatalf("v1 hash drifted: %s", recs[0].Hash)
	}
	// the historical writer output must be reproduced byte for byte by the (unchanged) v1 encoding
	for i, r := range recs {
		line, err := encodeLine(r)
		must(t, err)
		if string(line) != goldenLines[i]+"\n" {
			t.Fatalf("v1 re-encoding changed:\n%s\n%s", line, goldenLines[i])
		}
	}
}

func TestH2B_GoldenMixedChainVerifies(t *testing.T) {
	p := writeLedger(t, goldenLedger(5))
	recs, good, st, err := func() ([]Record, int64, chainState, error) {
		f, e := os.Open(p)
		must(t, e)
		defer func() { _ = f.Close() }()
		return parseChain(f)
	}()
	must(t, err)
	if len(recs) != 5 || st.seq != 5 || st.ver != schemaV2 || good != int64(len(goldenLedger(5))) {
		t.Fatalf("%d %+v %d", len(recs), st, good)
	}
	if recs[2].Event != ActivationEvent || recs[2].Version != schemaV2 || recs[3].OperationID == "" || recs[4].IncidentID == "" {
		t.Fatalf("%+v", recs)
	}
	for i, r := range recs[2:] {
		line, err := encodeLine(r)
		must(t, err)
		if string(line) != goldenLines[i+2]+"\n" {
			t.Fatalf("v2 re-encoding changed:\n%s\n%s", line, goldenLines[i+2])
		}
	}
}

func TestH2B_CanonicalV2HashCoversEverySecurityRelevantField(t *testing.T) {
	var prev [32]byte
	base := Record{Version: 2, Seq: 7, Time: "2026-01-02T03:04:05Z", Event: "secret_fetch", Class: "critical", User: "u",
		Provider: "p", Secret: "s", Container: "c", Status: "success", OperationID: strings.Repeat("a", 32),
		IncidentID: strings.Repeat("b", 32), Reason: "sync_failed"}
	want := recordHashV2(prev, base)
	if want != recordHashV2(prev, base) {
		t.Fatal("hash is not deterministic")
	}
	mut := map[string]func(r *Record){
		"seq": func(r *Record) { r.Seq++ }, "time": func(r *Record) { r.Time = "2026-01-02T03:04:06Z" },
		"event": func(r *Record) { r.Event = "x" }, "class": func(r *Record) { r.Class = "important" },
		"user": func(r *Record) { r.User = "v" }, "provider": func(r *Record) { r.Provider = "q" },
		"secret": func(r *Record) { r.Secret = "t" }, "container": func(r *Record) { r.Container = "d" },
		"status": func(r *Record) { r.Status = "failed" }, "operation_id": func(r *Record) { r.OperationID = strings.Repeat("c", 32) },
		"incident_id": func(r *Record) { r.IncidentID = strings.Repeat("d", 32) }, "reason": func(r *Record) { r.Reason = "other" },
	}
	for name, m := range mut {
		r := base
		m(&r)
		if recordHashV2(prev, r) == want {
			t.Errorf("changing %s does not change the hash", name)
		}
	}
	var p2 [32]byte
	p2[0] = 1
	if recordHashV2(p2, base) == want {
		t.Error("the previous hash is not covered")
	}
	// the stored hash is never an input
	r := base
	r.Hash = strings.Repeat("f", 64)
	if recordHashV2(prev, r) != want {
		t.Error("the record's own hash must not be an input")
	}
	// domain separation: the same fields under v1 hash differently
	if recordHashV1(prev, base) == want {
		t.Error("v1 and v2 hashes must be domain separated")
	}
	// unambiguous boundaries: moving bytes between adjacent fields changes the hash
	a, b := base, base
	a.Provider, a.Secret = "ab", "c"
	b.Provider, b.Secret = "a", "bc"
	if recordHashV2(prev, a) == recordHashV2(prev, b) {
		t.Error("field boundaries are ambiguous")
	}
	// independent re-derivation of the documented encoding
	var in bytes.Buffer
	in.WriteString("dso-audit-v2\x00")
	in.Write(prev[:])
	in.Write([]byte{0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 7})
	for _, s := range []string{base.Time, base.Event, base.Class, base.User, base.Provider, base.Secret, base.Container, base.Status, base.OperationID, base.IncidentID, base.Reason} {
		in.Write([]byte{0, 0, 0, 0, 0, 0, 0, byte(len(s))})
		in.WriteString(s)
	}
	if sha256.Sum256(in.Bytes()) != want {
		t.Error("the implementation does not match the documented canonical encoding")
	}
}

// ---- strict decoding ------------------------------------------------------------------------------

func TestH2B_StrictDecodingRejectsAmbiguousRecords(t *testing.T) {
	v1 := goldenLines[0]
	v2 := goldenLines[3]
	rep := func(s, old, new string) string { return strings.Replace(s, old, new, 1) }
	cases := map[string]string{
		"duplicate key":            rep(v1, `"user":"alice"`, `"user":"alice","user":"mallory"`),
		"duplicate key v2":         rep(v2, `"class":"critical"`, `"class":"critical","class":"critical"`),
		"unknown field v1":         rep(v1, `"status":"success"`, `"status":"success","extra":"x"`),
		"unknown field v2":         rep(v2, `"status":"success"`, `"status":"success","extra":"x"`),
		"case-variant key":         rep(v1, `"user"`, `"User"`),
		"case-variant duplicate":   rep(v1, `"status":"success"`, `"status":"success","Status":"x"`),
		"v2 field in v1":           rep(v1, `"status":"success"`, `"status":"success","class":"critical"`),
		"explicit version 1":       `{"version":1,` + v1[1:],
		"version as string":        rep(v2, `"version":2`, `"version":"2"`),
		"version 3":                rep(v2, `"version":2`, `"version":3`),
		"version float":            rep(v2, `"version":2`, `"version":2.0`),
		"null value":               rep(v1, `"user":"alice"`, `"user":null`),
		"null optional":            rep(v2, `"provider":"aws"`, `"provider":null`),
		"wrong type":               rep(v1, `"user":"alice"`, `"user":5`),
		"seq as string":            rep(v1, `"seq":1`, `"seq":"1"`),
		"seq float":                rep(v1, `"seq":1`, `"seq":1.0`),
		"seq negative":             rep(v1, `"seq":1`, `"seq":-1`),
		"seq exponent":             rep(v1, `"seq":1`, `"seq":1e0`),
		"seq overflow":             rep(v1, `"seq":1`, `"seq":18446744073709551616`),
		"missing required":         rep(v1, `"user":"alice",`, ``),
		"missing required v2":      rep(v2, `"class":"critical",`, ``),
		"trailing garbage":         v1 + "x",
		"trailing second value":    v1 + " " + v1,
		"not an object":            `[` + v1 + `]`,
		"invalid utf8":             rep(v1, "alice", "al\xffice"),
		"v2 empty optional":        rep(v2, `"provider":"aws"`, `"provider":""`),
		"v2 bad class":             rep(v2, `"class":"critical"`, `"class":"urgent"`),
		"v2 uppercase op id":       rep(v2, "0123456789abcdef0123456789abcdef", "0123456789ABCDEF0123456789abcdef"),
		"v2 short op id":           rep(v2, "0123456789abcdef0123456789abcdef", "0123"),
		"v2 fallback incident id":  rep(goldenLines[4], "fedcba9876543210fedcba9876543210", "incident-unavailable"),
		"v2 bad reason":            rep(goldenLines[4], `"sync_failed"`, `"Sync Failed"`),
		"v2 non-canonical time":    rep(v2, "2026-01-02T03:04:08Z", "2026-01-02T03:04:08+00:00"),
		"v2 uppercase hash":        rep(v2, `"hash":"b3af`, `"hash":"B3AF`),
		"v2 oversize field":        rep(v2, `"user":"bob"`, `"user":"`+strings.Repeat("x", MaxEventFieldBytes+1)+`"`),
		"activation with provider": rep(goldenLines[2], `"status":"activated"`, `"status":"activated","provider":"p"`),
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeRecord([]byte(line)); err == nil {
				t.Fatalf("accepted: %s", line)
			} else if !errors.Is(err, ErrChain) {
				t.Fatalf("not an ErrChain: %v", err)
			}
		})
	}
	for _, ok := range []string{v1, v2, goldenLines[2]} {
		if _, err := decodeRecord([]byte(ok)); err != nil {
			t.Fatalf("valid record rejected: %v", err)
		}
	}
}

// chain building helpers: write real, correctly hashed lines for transition tests.
func mkChain(t *testing.T, recs ...Record) string {
	t.Helper()
	var st chainState
	var sb strings.Builder
	for _, r := range recs {
		r.Seq, r.Prev = st.seq+1, hex.EncodeToString(st.prev[:])
		if r.Time == "" {
			r.Time = "2026-01-02T03:04:05Z"
		}
		h := recordHash(st.prev, r)
		r.Hash = hex.EncodeToString(h[:])
		line, err := encodeLine(r)
		must(t, err)
		sb.Write(line)
		st = chainState{seq: r.Seq, prev: h}
	}
	return sb.String()
}

var (
	v1rec = Record{Event: "auth_login", User: "u", Status: "success"}
	actv  = Record{Version: 2, Event: ActivationEvent, User: "system", Class: "critical", Status: "activated"}
	v2rec = Record{Version: 2, Event: "auth_login", User: "u", Class: "critical", Status: "success"}
)

func TestH2B_VersionTransitions(t *testing.T) {
	ok := map[string][]Record{
		"v1 only":                 {v1rec, v1rec},
		"v1 then activation, v2":  {v1rec, v1rec, actv, v2rec, v2rec},
		"v2-only init (activate)": {actv, v2rec},
		"empty":                   {},
	}
	for name, recs := range ok {
		if _, st, err := scanString(mkChain(t, recs...)); err != nil || st.seq != uint64(len(recs)) {
			t.Errorf("%s: %v %+v", name, err, st)
		}
	}
	bad := map[string][]Record{
		"v1 after v2":            {v1rec, actv, v2rec, v1rec},
		"v2 before activation":   {v1rec, v2rec},
		"v2 first, not activate": {v2rec},
		"second activation":      {v1rec, actv, v2rec, actv},
		"activation twice":       {actv, actv},
	}
	for name, recs := range bad {
		if _, _, err := scanString(mkChain(t, recs...)); err == nil {
			t.Errorf("%s accepted", name)
		} else {
			isChainErr(t, err)
		}
	}
	// continuity across the activation: gap and wrong previous hash are refused
	good := strings.Split(strings.TrimSuffix(goldenLedger(5), "\n"), "\n")
	if _, _, err := scanString(strings.Join([]string{good[0], good[1], good[3], good[4]}, "\n") + "\n"); err == nil {
		t.Fatal("a missing activation record must break the chain")
	}
	forged := strings.Replace(good[2], good[1][len(good[1])-70:len(good[1])-6], strings.Repeat("0", 64), 1)
	if _, _, err := scanString(strings.Join([]string{good[0], good[1], forged, good[3]}, "\n") + "\n"); err == nil {
		t.Fatal("broken previous-hash continuity across the activation must be refused")
	}
}

// ---- record size ----------------------------------------------------------------------------------

func TestH2B_ExactRecordSizeBoundary(t *testing.T) {
	r := Record{Seq: 1, Time: "2026-01-02T03:04:05Z", Event: "auth_login", User: "", Status: "success", Prev: strings.Repeat("0", 64)}
	h := recordHash([32]byte{}, r)
	r.Hash = hex.EncodeToString(h[:])
	base, err := encodeLine(r)
	must(t, err)
	// grow User so the encoded line (including the newline) is EXACTLY MaxRecordBytes; the hash is
	// recomputed because User is covered.
	fit := func(extra int) []byte {
		x := r
		x.User = strings.Repeat("u", extra)
		hh := recordHash([32]byte{}, x)
		x.Hash = hex.EncodeToString(hh[:])
		line, err := encodeLine(x)
		if err != nil {
			return nil
		}
		return line
	}
	exact := fit(MaxRecordBytes - len(base))
	if exact == nil || len(exact) != MaxRecordBytes {
		t.Fatalf("exact boundary record rejected or wrong size (%d)", len(exact))
	}
	if fit(MaxRecordBytes-len(base)+1) != nil {
		t.Fatal("max+1 must be refused by the encoder")
	}
	if _, st, err := scanString(string(exact)); err != nil || st.seq != 1 {
		t.Fatalf("a maximum-size record must verify: %v", err)
	}
	over := bytes.Replace(exact, []byte(`"user":"u`), []byte(`"user":"uu`), 1)
	if _, _, err := scanString(string(over)); err == nil {
		t.Fatal("max+1 must be refused by every reader")
	} else {
		isChainErr(t, err)
	}
}

func TestH2B_WriterRefusesOversizeBeforeAnyMutationIncludingEscapeExpansion(t *testing.T) {
	d, _, p := h1aSink(t)
	size := fileSize(t, p)
	// 3000 '<' is 3 KB raw but 18 KB once JSON-escaped (\u003c): the ENCODED size is what is limited.
	res, err := d.AppendEvent(Event{Kind: "auth_login", User: strings.Repeat("<", 3000), Status: "success"})
	if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonPayloadTooLarge || !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("%+v %v", res, err)
	}
	if fileSize(t, p) != size || d.broken != nil {
		t.Fatal("an oversize refusal must not touch the file or fence the writer")
	}
	if st := d.status(); st.State != StateHealthy || st.RejectedEvents != 1 {
		t.Fatalf("a refused Critical request is a rejection, not a loss: %+v", st)
	}
	// plain bytes up to the limit are accepted and verify
	if res, err := d.AppendEvent(Event{Kind: "auth_login", User: strings.Repeat("u", 15000), Status: "success"}); err != nil || res.Outcome != OutcomeDurable {
		t.Fatalf("%+v %v", res, err)
	}
	verifyContinuous(t, p, 2)
}

func TestH2B_InvalidUTF8IsRefusedBeforeWrite(t *testing.T) {
	d, _, p := h1aSink(t)
	size := fileSize(t, p)
	res, err := d.AppendEvent(Event{Kind: "auth_login", User: "bad\xff", Status: "success"})
	if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonEncode || fileSize(t, p) != size {
		t.Fatalf("%+v %v", res, err)
	}
	verifyContinuous(t, p, 1)
}

func TestH2B_ReadersRejectOversizeNeverAsTornTailAndAllocateBoundedMemory(t *testing.T) {
	cases := map[string]string{
		"very long complete line":      strings.Repeat("a", 5<<20) + "\n",
		"very long unterminated line":  strings.Repeat("a", 5<<20),
		"valid then long unterminated": goldenLines[0] + "\n" + strings.Repeat("b", 3<<20),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			var m0, m1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m0)
			_, _, err := scanString(content)
			runtime.ReadMemStats(&m1)
			isChainErr(t, err)
			if grew := m1.TotalAlloc - m0.TotalAlloc; grew > 1<<20 {
				t.Fatalf("parser allocated %d bytes for a corrupt line (must be bounded)", grew)
			}
		})
	}
}

func TestH2B_StartupRefusesOversizeExistingRecordWithoutMutation(t *testing.T) {
	for name, tail := range map[string]string{
		"complete oversize":     strings.Repeat("a", MaxRecordBytes+10) + "\n",
		"unterminated oversize": strings.Repeat("a", MaxRecordBytes+10),
	} {
		t.Run(name, func(t *testing.T) {
			content := goldenLines[0] + "\n" + tail
			p := writeLedger(t, "")
			prepareState(p)
			must(t, os.WriteFile(p, []byte(content), 0o600)) // damaged content in an initialized ledger
			d, err := testOpen(p)
			if err == nil {
				_ = d.Close()
				t.Fatal("startup must refuse an oversize record")
			}
			isChainErr(t, err)
			after, _ := os.ReadFile(p)
			if string(after) != content {
				t.Fatal("startup mutated or truncated a ledger holding an oversize record")
			}
		})
	}
}

func TestH2B_TornTailRuleIsNotWidened(t *testing.T) {
	// syntactically incomplete final line: a torn tail, dropped (unchanged behavior)
	torn := goldenLedger(1) + goldenLines[1][:40]
	good, st, err := scanString(torn)
	if err != nil || st.seq != 1 || good != int64(len(goldenLedger(1))) {
		t.Fatalf("%d %+v %v", good, st, err)
	}
	// a COMPLETE JSON value that is invalid (here a duplicate key) is never a torn tail, terminated or not
	dup := strings.Replace(goldenLines[1], `"user":"alice"`, `"user":"alice","user":"x"`, 1)
	for _, tail := range []string{dup, dup + "\n"} {
		if _, _, err := scanString(goldenLedger(1) + tail); err == nil {
			t.Fatal("complete-but-invalid final record must not be silently dropped")
		}
	}
	p := writeLedger(t, goldenLedger(1)+dup)
	if d, err := testOpen(p); err == nil {
		_ = d.Close()
		t.Fatal("startup must refuse")
	}
	if b, _ := os.ReadFile(p); string(b) != goldenLedger(1)+dup {
		t.Fatal("evidence was truncated")
	}
}

func TestH2B_SequenceExhaustion(t *testing.T) {
	st := chainState{seq: math.MaxUint64, ver: schemaV1}
	// the wrapped value (seq 0) must not be accepted after MaxUint64
	r := Record{Seq: 0, Time: "t", Event: "e", User: "u", Status: "s", Prev: hex.EncodeToString(st.prev[:])}
	h := recordHash(st.prev, r)
	r.Hash = hex.EncodeToString(h[:])
	line, err := encodeLine(r)
	must(t, err)
	if _, _, err := scanChain(bytes.NewReader(line), st, MaxRecordBytes, nil); err == nil {
		t.Fatal("sequence wrap accepted")
	}
	d, _, p := h1aSink(t)
	d.seq = math.MaxUint64
	size := fileSize(t, p)
	res, err := d.AppendEvent(evCrit("x"))
	if err == nil || res.Outcome != OutcomeNotStarted || res.Reason != ReasonSeqExhausted || fileSize(t, p) != size {
		t.Fatalf("%+v %v", res, err)
	}
}

// ---- activation and the sink ----------------------------------------------------------------------

func TestH2B_DefaultWriterStaysV1AndNeverActivatesV2(t *testing.T) {
	d, _, p := h1aSink(t)
	for i := 0; i < 3; i++ {
		must(t, d.Append("auth_login", "u", "", "", "", "success"))
	}
	res, err := d.AppendEvent(Event{Kind: "auth_login", User: "u", Status: "success", OperationID: strings.Repeat("a", 32)})
	if err != nil || res.Outcome != OutcomeDurable {
		t.Fatal(err)
	}
	recs := verifyContinuous(t, p, 5)
	for _, r := range recs {
		if r.Version != 0 || r.Class != "" || r.OperationID != "" {
			t.Fatalf("a default writer must keep writing v1: %+v", r)
		}
	}
	if _, err := d.AppendEvent(Event{Kind: ActivationEvent, User: activationUser, Status: activationStatus}); err == nil {
		t.Fatal("the activation kind is reserved for the explicit activation path")
	}
}

func TestH2B_ExplicitActivationOnIsolatedLedgerThenV2Writes(t *testing.T) {
	d, _, p := h1aSink(t)
	res, err := d.activateSchemaV2()
	if err != nil || res.Outcome != OutcomeDurable {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := d.activateSchemaV2(); err == nil {
		t.Fatal("a second activation must be refused")
	}
	op, inc := strings.Repeat("1", 32), strings.Repeat("2", 32)
	res, err = d.AppendEvent(Event{Kind: "secret_fetch", User: "u", Status: "success", Provider: "aws", OperationID: op, IncidentID: inc, Reason: ReasonSyncFailed})
	if err != nil || res.Outcome != OutcomeDurable {
		t.Fatalf("%+v %v", res, err)
	}
	// untrusted inputs cannot produce an unreadable record
	size := fileSize(t, p)
	for _, bad := range []Event{
		{Kind: "auth_login", User: "u", Status: "success", OperationID: "not-hex"},
		{Kind: "auth_login", User: "u", Status: "success", IncidentID: "incident-unavailable"},
		{Kind: "auth_login", User: "u", Status: "success", Reason: "Has Spaces"},
		{Kind: "auth_login", User: strings.Repeat("u", MaxEventFieldBytes+1), Status: "success"},
	} {
		if r, err := d.AppendEvent(bad); err == nil || r.Outcome != OutcomeNotStarted {
			t.Fatalf("%+v accepted: %+v", bad, r)
		}
	}
	if fileSize(t, p) != size {
		t.Fatal("rejected v2 events must not touch the file")
	}
	recs := verifyContinuous(t, p, 3)
	if recs[1].Event != ActivationEvent || recs[1].Class != "critical" || recs[2].Class != "critical" || recs[2].OperationID != op || recs[2].Reason != "sync_failed" {
		t.Fatalf("%+v", recs)
	}
	// reopening continues in v2 and the v1 form can no longer be appended
	must(t, d.Close())
	d2, err := testOpen(p)
	must(t, err)
	t.Cleanup(func() { _ = d2.Close() })
	if d2.ver != schemaV2 {
		t.Fatalf("ver=%d", d2.ver)
	}
	must(t, d2.Append("auth_logout", "u", "", "", "", "success"))
	if recs := verifyContinuous(t, p, 4); recs[3].Version != schemaV2 || recs[3].Class != "protective" {
		t.Fatalf("%+v", recs[3])
	}
}

// ---- downgrade ------------------------------------------------------------------------------------

// legacyScan is a verbatim replica of the PRE-H2-B startup scanner (baseline 3bc32a4): json.Unmarshal into
// the v1 record (unknown fields ignored), the v1 hash, the same torn-tail rule. It is used to observe what an
// OLD binary does with a ledger containing v2 records.
func legacyScan(r io.Reader) (good int64, seq uint64, err error) {
	var prev [sha256.Size]byte
	br := newLegacyReader(r)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) == 0 && rerr != nil {
			return good, seq, nil
		}
		terminated := len(line) > 0 && line[len(line)-1] == '\n'
		var rec legacyRecord
		if jerr := legacyUnmarshal(bytes.TrimSpace(line), &rec); jerr != nil {
			if !terminated {
				return good, seq, nil
			}
			return 0, seq, ErrChain
		}
		if rec.Seq != seq+1 {
			return 0, seq, ErrChain
		}
		gotPrev, e1 := hex.DecodeString(rec.Prev)
		if e1 != nil || len(gotPrev) != 32 || !bytes.Equal(gotPrev, prev[:]) {
			return 0, seq, ErrChain
		}
		want := recordHashV1(prev, Record{Seq: rec.Seq, Time: rec.Time, Event: rec.Event, User: rec.User, Provider: rec.Provider, Secret: rec.Secret, Container: rec.Container, Status: rec.Status})
		if hex.EncodeToString(want[:]) != rec.Hash {
			return 0, seq, ErrChain
		}
		if !terminated {
			return good, seq, nil
		}
		good += int64(len(line))
		seq, prev = rec.Seq, want
		if rerr != nil {
			return good, seq, nil
		}
	}
}

func TestH2B_OldBinaryRefusesV2LedgersBeforeAnyMutation(t *testing.T) {
	// (a) terminated v2 records: the old parser rejects (hash domain/field mismatch): OpenDurable would fail
	// before any truncation.
	if _, _, err := legacyScan(strings.NewReader(goldenLedger(5))); !errors.Is(err, ErrChain) {
		t.Fatalf("old parser must reject a ledger with v2 records, got %v", err)
	}
	// (b) an unterminated COMPLETE v2 line is also rejected (not mistaken for a torn tail)
	if _, _, err := legacyScan(strings.NewReader(goldenLedger(2) + goldenLines[2])); !errors.Is(err, ErrChain) {
		t.Fatalf("got %v", err)
	}
	// (c) a v2 record torn mid-JSON looks like any torn v1 tail to the old parser: it would drop ONLY that
	// never-acknowledged partial line (it never touches acknowledged records). Documented limit.
	good, seq, err := legacyScan(strings.NewReader(goldenLedger(2) + goldenLines[2][:60]))
	if err != nil || seq != 2 || good != int64(len(goldenLedger(2))) {
		t.Fatalf("%d %d %v", good, seq, err)
	}
	// (d) the current binary reads v1-only ledgers exactly like the old one
	g1, s1, e1 := legacyScan(strings.NewReader(goldenLedger(2)))
	g2, st2, e2 := scanString(goldenLedger(2))
	if e1 != nil || e2 != nil || g1 != g2 || s1 != st2.seq {
		t.Fatal("v1 behavior diverged between old and new parser")
	}
}

type legacyRecord struct {
	Seq       uint64 `json:"seq"`
	Time      string `json:"time"`
	Event     string `json:"event"`
	User      string `json:"user"`
	Provider  string `json:"provider,omitempty"`
	Secret    string `json:"secret_name,omitempty"`
	Container string `json:"container_id,omitempty"`
	Status    string `json:"status"`
	Prev      string `json:"prev_hash"`
	Hash      string `json:"hash"`
}

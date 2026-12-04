package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var authNames = []string{"auth_login", "auth_logout", "session_revoke", "sessions_revoke_others"}

func newLedger(t *testing.T) (*DurableSink, string) {
	t.Helper()
	p := filepath.Join(stateDir(t), "audit.ndjson")
	d, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, p
}

// stateDir returns a private 0700 directory: the writer refuses group/other-writable state directories
// and t.TempDir() itself may be group-writable.
func stateDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func appendN(t *testing.T, d *DurableSink, n int, authEvery int) {
	t.Helper()
	for i := 0; i < n; i++ {
		ev := "manual_rotation_triggered"
		if authEvery > 0 && i%authEvery == 0 {
			ev = authNames[i%len(authNames)]
		}
		if err := d.Append(ev, "webui:user:operator", "aws", "my-database-secret", "ctr-1", "success"); err != nil {
			t.Fatal(err)
		}
	}
}

type countingFile struct {
	activityFile
	n *int64
}

func (c countingFile) Read(b []byte) (int, error) {
	k, err := c.activityFile.Read(b)
	atomic.AddInt64(c.n, int64(k))
	return k, err
}

func countReads(r *ActivityReader) *int64 {
	var n int64
	inner := r.open
	r.open = func(p string) (activityFile, error) {
		f, err := inner(p)
		if err != nil {
			return nil, err
		}
		return countingFile{f, &n}, nil
	}
	return &n
}

func TestActivity_EmptyLedger(t *testing.T) {
	_, p := newLedger(t)
	pg, err := NewActivityReader(p, authNames, 0).Page(25, 0)
	if err != nil || len(pg.Events) != 0 || pg.HasMore || pg.WindowTruncated || pg.VerifiedThroughSeq != 0 {
		t.Fatalf("%+v %v", pg, err)
	}
}

func TestActivity_FiltersToTheRequestedEventsNewestFirst(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 12, 2) // seq 1,3,5,7,9,11 are auth events
	pg, err := NewActivityReader(p, authNames, 0).Page(25, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, e := range pg.Events {
		got = append(got, e.Seq)
		if e.Event == "manual_rotation_triggered" {
			t.Fatalf("unrelated event leaked: %+v", e)
		}
	}
	if fmt.Sprint(got) != "[11 9 7 5 3 1]" || pg.VerifiedThroughSeq != 12 {
		t.Fatalf("order %v through %d", got, pg.VerifiedThroughSeq)
	}
}

func TestActivity_PaginationIsDeterministicAndCoversEveryEventOnce(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 50, 1)
	r := NewActivityReader(p, authNames, 0)
	var all []uint64
	before := uint64(0)
	for pages := 0; ; pages++ {
		pg, err := r.Page(7, before)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range pg.Events {
			all = append(all, e.Seq)
		}
		if !pg.HasMore {
			if pg.NextBeforeSeq != 0 || pg.WindowTruncated {
				t.Fatalf("last page: %+v", pg)
			}
			break
		}
		if pg.NextBeforeSeq != pg.Events[len(pg.Events)-1].Seq {
			t.Fatalf("cursor %d != last seq of page", pg.NextBeforeSeq)
		}
		before = pg.NextBeforeSeq
		if pages > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(all) != 50 {
		t.Fatalf("got %d events", len(all))
	}
	for i, s := range all {
		if s != uint64(50-i) {
			t.Fatalf("position %d seq %d: not strictly descending", i, s)
		}
	}
	// the same cursor always returns the same page
	a, _ := r.Page(7, 30)
	b, _ := r.Page(7, 30)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatal("same cursor, different pages")
	}
}

func TestActivity_CursorEdges(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 5, 1)
	r := NewActivityReader(p, authNames, 0)
	if pg, _ := r.Page(10, 1); len(pg.Events) != 0 || pg.HasMore {
		t.Fatalf("before the first record: %+v", pg)
	}
	if pg, _ := r.Page(10, 999); len(pg.Events) != 5 {
		t.Fatalf("cursor beyond the end: %+v", pg)
	}
	if pg, _ := r.Page(2, 3); len(pg.Events) != 2 || pg.Events[0].Seq != 2 || pg.HasMore != false && pg.NextBeforeSeq == 0 {
		t.Fatalf("%+v", pg)
	}
}

func TestActivity_LimitsAreEnforced(t *testing.T) {
	_, p := newLedger(t)
	r := NewActivityReader(p, authNames, 0)
	for _, n := range []int{-1, 0, MaxActivityPage + 1, 1 << 30} {
		if _, err := r.Page(n, 0); !errors.Is(err, ErrActivityLimit) {
			t.Fatalf("limit %d: %v", n, err)
		}
	}
	if _, err := r.Page(MaxActivityPage, 0); err != nil {
		t.Fatal(err)
	}
}

func TestActivity_ResultCarriesNoHashesProviderSecretOrContainer(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 4, 1)
	pg, _ := NewActivityReader(p, authNames, 0).Page(10, 0)
	b, _ := json.Marshal(pg)
	for _, bad := range []string{"hash", "prev_hash", "provider", "secret_name", "my-database-secret", "container", "ctr-1", "aws"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("%q leaked: %s", bad, b)
		}
	}
}

func TestActivity_WarmCallVerifiesOnlyTheAppendedBytes(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 20000, 4)
	r := NewActivityReader(p, authNames, 0)
	n := countReads(r)
	if _, err := r.Page(25, 0); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	if *n < fi.Size() {
		t.Fatalf("first call read %d of %d bytes: must have verified the whole file", *n, fi.Size())
	}
	// unchanged file: only the last record is re-read for the integrity check
	atomic.StoreInt64(n, 0)
	if _, err := r.Page(25, 0); err != nil {
		t.Fatal(err)
	}
	if *n > 1024 {
		t.Fatalf("unchanged ledger read %d bytes", *n)
	}
	// 5 appended records: read ~ the tip check + the new bytes, not the file
	appendN(t, d, 5, 1)
	atomic.StoreInt64(n, 0)
	pg, err := r.Page(25, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *n > 4096 || pg.VerifiedThroughSeq != 20005 || pg.Events[0].Seq != 20005 {
		t.Fatalf("read %d bytes, through %d, newest %d (file is %d bytes)", *n, pg.VerifiedThroughSeq, pg.Events[0].Seq, fi.Size())
	}
}

func TestActivity_ReplacedOrTruncatedFileForcesFullVerification(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 30, 1)
	r := NewActivityReader(p, authNames, 0)
	if _, err := r.Page(5, 0); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	// replace the ledger with a different valid chain of 3 records (new inode)
	q := filepath.Join(ownedDir(t), "audit.jsonl") // a different directory: a state directory holds one ledger (H2-C)
	d2, err := testOpen(q)
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, d2, 3, 1)
	_ = d2.Close()
	if err := os.Rename(q, p); err != nil {
		t.Fatal(err)
	}
	pg, err := r.Page(25, 0)
	if err != nil || pg.VerifiedThroughSeq != 3 || len(pg.Events) != 3 {
		t.Fatalf("replaced file: %+v %v", pg, err)
	}
	// truncation in place
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	pg, err = r.Page(25, 0)
	if err != nil || pg.VerifiedThroughSeq != 0 || len(pg.Events) != 0 {
		t.Fatalf("truncated file: %+v %v", pg, err)
	}
}

func flipByte(t *testing.T, p string, off int64) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, off); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

func TestActivity_TamperAtTheTipIsCaughtImmediately(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 10, 1)
	r := NewActivityReader(p, authNames, 0)
	if _, err := r.Page(5, 0); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	flipByte(t, p, fi.Size()-30) // inside the last record
	if _, err := r.Page(5, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("tip tamper: %v", err)
	}
}

func TestActivity_TamperInAnOlderRecordIsCaughtByTheFullReverification(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 10, 1)
	r := NewActivityReader(p, authNames, 0)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if _, err := r.Page(5, 0); err != nil {
		t.Fatal(err)
	}
	flipByte(t, p, 40) // inside record 1, same size and inode
	// documented limit: until the periodic full pass the verified prefix is trusted
	if _, err := r.Page(5, 0); err != nil {
		t.Fatalf("within the re-verify window the cache is trusted: %v", err)
	}
	clock = clock.Add(fullReverifyEvery + time.Second)
	if _, err := r.Page(5, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("after the window: %v", err)
	}
	// the failure is not cached: a later call re-verifies and fails again
	if _, err := r.Page(5, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("second call: %v", err)
	}
}

func TestActivity_MalformedRecordsAndSequenceGapsAreIntegrityFailures(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 5, 1)
	_ = d.Close()
	good, _ := os.ReadFile(p)
	lines := strings.SplitAfter(string(good), "\n")
	cases := map[string]string{
		"garbage line":     lines[0] + "this is not json\n" + strings.Join(lines[1:], ""),
		"missing record":   lines[0] + lines[2] + lines[3] + lines[4],
		"swapped records":  lines[1] + lines[0] + lines[2] + lines[3] + lines[4],
		"truncated json":   lines[0] + lines[1][:20] + "\n" + lines[2],
		"empty hash field": strings.Replace(string(good), `"hash":"`, `"hash":"zz`, 1),
		"oversized record": lines[0] + strings.Repeat("x", 2*maxActivityLine) + "\n",
		"binary junk":      lines[0] + "\x00\x01\x02\xff\n",
		"duplicate record": lines[0] + lines[0] + lines[1],
	}
	for name, content := range cases {
		q := filepath.Join(t.TempDir(), "a.ndjson")
		if err := os.WriteFile(q, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := NewActivityReader(q, authNames, 0).Page(10, 0)
		if !errors.Is(err, ErrChain) {
			t.Errorf("%s: want ErrChain, got %v", name, err)
		}
	}
}

func TestActivity_TornFinalLineIsIgnoredThenPickedUpWhenComplete(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 3, 1)
	_ = d.Close()
	full, _ := os.ReadFile(p)
	lines := strings.SplitAfter(string(full), "\n")
	torn := strings.Join(lines[:2], "") + lines[2][:len(lines[2])/2] // third line half-written
	if err := os.WriteFile(p, []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewActivityReader(p, authNames, 0)
	pg, err := r.Page(10, 0)
	if err != nil || pg.VerifiedThroughSeq != 2 || len(pg.Events) != 2 {
		t.Fatalf("torn tail: %+v %v", pg, err)
	}
	if err := os.WriteFile(p, full, 0o600); err != nil { // same inode, now complete
		t.Fatal(err)
	}
	pg, err = r.Page(10, 0)
	if err != nil || pg.VerifiedThroughSeq != 3 || len(pg.Events) != 3 {
		t.Fatalf("completed: %+v %v", pg, err)
	}
}

func TestActivity_IndexIsBoundedAndSaysSoWhenTheWindowIsReached(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 100, 1)
	r := NewActivityReader(p, authNames, 10)
	pg, err := r.Page(10, 0)
	if err != nil || len(pg.Events) != 10 || pg.HasMore || !pg.WindowTruncated || pg.Events[0].Seq != 100 || pg.Events[9].Seq != 91 {
		t.Fatalf("%+v %v", pg, err)
	}
	if got := len(r.st.index); got > 10 {
		t.Fatalf("index holds %d entries, bound is 10", got)
	}
	// a partial page inside the window is not flagged
	if pg, _ := r.Page(5, 0); pg.WindowTruncated || !pg.HasMore {
		t.Fatalf("%+v", pg)
	}
}

func TestActivity_MissingFileIsAnErrorNotAnEmptyLedger(t *testing.T) {
	if _, err := NewActivityReader(filepath.Join(t.TempDir(), "nope"), authNames, 0).Page(5, 0); err == nil || errors.Is(err, ErrChain) {
		t.Fatalf("%v", err)
	}
}

func TestActivity_ConcurrentReadersAndAWriter(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 200, 1)
	r := NewActivityReader(p, authNames, 0)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var failed atomic.Value
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var last uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				pg, err := r.Page(10, 0)
				if err != nil {
					failed.Store(err)
					return
				}
				if pg.VerifiedThroughSeq < last {
					failed.Store(fmt.Errorf("verified seq went backwards: %d -> %d", last, pg.VerifiedThroughSeq))
					return
				}
				last = pg.VerifiedThroughSeq
				for j := 1; j < len(pg.Events); j++ {
					if pg.Events[j].Seq >= pg.Events[j-1].Seq {
						failed.Store(fmt.Errorf("page not strictly descending"))
						return
					}
				}
			}
		}()
	}
	for i := 0; i < 300; i++ {
		if err := d.Append("auth_login", "u", "", "", "", "success"); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if v := failed.Load(); v != nil {
		t.Fatal(v)
	}
	pg, err := r.Page(1, 0)
	if err != nil || pg.VerifiedThroughSeq != 500 {
		t.Fatalf("%+v %v", pg, err)
	}
}

func TestActivity_SharedReaderIsReusedPerPath(t *testing.T) {
	_, p := newLedger(t)
	first, second := SharedActivityReader(p, authNames), SharedActivityReader(p, authNames)
	if first != second {
		t.Fatal("not shared")
	}
}

// The refactor must not have changed what the historical verifier accepts.
func TestScanChain_ParseChainBehaviourIsUnchanged(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 6, 1)
	recs, err := ReadVerified(p)
	if err != nil || len(recs) != 6 || recs[5].Seq != 6 {
		t.Fatalf("%v %d", err, len(recs))
	}
	flipByte(t, p, 25)
	if _, err := ReadVerified(p); !errors.Is(err, ErrChain) {
		t.Fatalf("%v", err)
	}
}

func BenchmarkActivityWarmPage(b *testing.B) {
	dd := filepath.Join(b.TempDir(), "state")
	_ = os.Mkdir(dd, 0o700)
	p := filepath.Join(dd, "a.ndjson")
	d, _ := testOpen(p)
	for i := 0; i < 20000; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	_ = d.Close()
	r := NewActivityReader(p, authNames, 0)
	_, _ = r.Page(25, 0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.Page(25, 0)
	}
}

func TestActivity_OversizedUnterminatedLineIsRejectedNotBuffered(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 3, 1)
	_ = d.Close()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 4*maxActivityLine)); err != nil { // no newline: would pass as a torn tail if unbounded
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := NewActivityReader(p, authNames, 0).Page(5, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("oversized line: %v", err)
	}
}

func TestActivity_AFailedIncrementalVerificationLeavesNoPartialStateBehind(t *testing.T) {
	d, p := newLedger(t)
	appendN(t, d, 5, 1)
	r := NewActivityReader(p, authNames, 0)
	if pg, err := r.Page(50, 0); err != nil || len(pg.Events) != 5 {
		t.Fatalf("%+v %v", pg, err)
	}
	goodSize := func() int64 { fi, _ := os.Stat(p); return fi.Size() }()
	appendN(t, d, 3, 1) // three valid records ...
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("{\"seq\":9,\"bad\":true}\n") // ... then a record that breaks the chain
	_ = f.Close()
	if _, err := r.Page(50, 0); !errors.Is(err, ErrChain) {
		t.Fatalf("want ErrChain, got %v", err)
	}
	// repair: cut the bad line off (the 3 valid records stay); no event may be duplicated or lost
	fi, _ := os.Stat(p)
	lines := fi.Size()
	_ = lines
	data, _ := os.ReadFile(p)
	idx := strings.LastIndex(string(data[:len(data)-1]), "\n") + 1
	if err := os.Truncate(p, int64(idx)); err != nil {
		t.Fatal(err)
	}
	pg, err := r.Page(50, 0)
	if err != nil || len(pg.Events) != 8 || pg.VerifiedThroughSeq != 8 {
		t.Fatalf("after repair: %d events through %d (%v), size before append was %d", len(pg.Events), pg.VerifiedThroughSeq, err, goodSize)
	}
	seen := map[uint64]bool{}
	for _, e := range pg.Events {
		if seen[e.Seq] {
			t.Fatalf("seq %d duplicated: partial state survived a failed verification", e.Seq)
		}
		seen[e.Seq] = true
	}
}

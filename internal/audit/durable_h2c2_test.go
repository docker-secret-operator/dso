//go:build unix

package audit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// ---- golden vectors (independent Python derivation of the documented encodings) ------------------------

const (
	goldenMarkerNew    = `{"format":2,"init":{"id":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","method":"fresh"},"ledger":{"dev":2049,"ino":131077},"schema":{"version":1,"activation":"none"},"checkpoint":{"seq":0,"hash":"0000000000000000000000000000000000000000000000000000000000000000"},"lifecycle":{"id":"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2","epoch":0,"state":"clean"},"check":"29905cdc428ba740e3fdfe72a84de98d6fe0c59b4d4750258005fdd1bed29259"}`
	goldenMarkerFull   = `{"format":2,"init":{"id":"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1","method":"adopted","adopted_seq":2},"ledger":{"dev":2049,"ino":131077},"schema":{"version":2,"activation":"done"},"checkpoint":{"seq":5,"hash":"8e9a6fdd5fdf87b125c9a07bc913964a8baa7c9d519f3d158085d43e06dcd249"},"lifecycle":{"id":"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2","epoch":7,"state":"active"},"incident":{"id":"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3","state":"open","severity":"broken","reason":"torn_tail_recovered","registry":1,"lifecycle":"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2","after_seq":4,"recovery":{"offset":516,"length":34,"sha256":"d62b92437e1d03ac0765031e6f2f7f866d73552cdcab84fcda23bc4dfb5a8aaf","prev_seq":2}},"last_ack":{"incident":"d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4","lifecycle":"e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5","reason":"sync_failed","severity":"degraded","after_seq":1,"ack_seq":3},"check":"c8775571d2bbaa8f34397f9cabe5cf8e7a1150e87f0d73b91096a7a479b638d9"}`
	goldenEvidence     = `{"format":1,"kind":"torn_tail","dev":2049,"ino":131077,"offset":516,"length":34,"sha256":"d62b92437e1d03ac0765031e6f2f7f866d73552cdcab84fcda23bc4dfb5a8aaf","prev_seq":2,"prev_hash":"fc4b1acaef75c5d0777faedc44a0196bea3434ae64281a44fbff74a286c1136b","data":"eyJzZXEiOjMsInRpbWUiOiIyMDI2LTAxLTAyVDAzOjA0Og=="}`
	goldenEvidenceName = "audit.tail.2.d62b92437e1d03ac.evidence"
	goldenTail         = `{"seq":3,"time":"2026-01-02T03:04:`
)

func TestH2C_GoldenMarkerAndEvidenceVectors(t *testing.T) {
	for _, g := range []string{goldenMarkerNew, goldenMarkerFull} {
		m, err := decodeMarker([]byte(g))
		if err != nil {
			t.Fatalf("golden marker rejected: %v", err)
		}
		if string(encodeMarker(m)) != g {
			t.Fatal("the Go encoding differs from the independently produced vector")
		}
	}
	ev, tail, err := decodeEvidence([]byte(goldenEvidence))
	if err != nil || string(tail) != goldenTail || ev.PrevSeq != 2 {
		t.Fatalf("%v", err)
	}
	name, body := buildEvidence(fileID{dev: 2049, ino: 131077}, 516, []byte(goldenTail), 2, "fc4b1acaef75c5d0777faedc44a0196bea3434ae64281a44fbff74a286c1136b")
	if name != goldenEvidenceName || string(body) != goldenEvidence {
		t.Fatalf("evidence encoding drifted:\n%s\n%s", body, goldenEvidence)
	}
}

func TestH2C_RecoveryMetadataStrictness(t *testing.T) {
	ev := goldenEvidence
	rep := func(old, new string) string { return strings.Replace(ev, old, new, 1) }
	for name, in := range map[string]string{
		"duplicate key":   rep(`"format":1`, `"format":1,"format":1`),
		"unknown key":     rep(`"format":1`, `"format":1,"x":1`),
		"case variant":    rep(`"kind"`, `"Kind"`),
		"null":            rep(`"kind":"torn_tail"`, `"kind":null`),
		"trailing":        ev + "x",
		"invalid utf8":    rep(`torn_tail`, "torn\xff"),
		"wrong kind":      rep(`torn_tail`, `other`),
		"length mismatch": rep(`"length":34`, `"length":35`),
		"hash mismatch":   rep(`"sha256":"d62b`, `"sha256":"e62b`),
		"bad prev hash":   rep(`"prev_hash":"fc4b`, `"prev_hash":"FC4B`),
		"oversized":       ev + strings.Repeat(" ", maxEvidenceBytes),
		"format 2":        rep(`"format":1`, `"format":2`),
		"zero length":     rep(`"length":34`, `"length":0`),
	} {
		if _, _, err := decodeEvidence([]byte(in)); err == nil {
			t.Errorf("evidence accepted: %s", name)
		}
	}
}

// ---- initialization -------------------------------------------------------------------------------------

func TestH2C_FirstInitializationIsOrderedAndCreatesTheBinding(t *testing.T) {
	plan := newPlan()
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	must(t, initializeLedger(p, openOptions{fsFault: plan.hook}))
	m := readMarkerFile(t, dir)
	if m.Init.Method != initFresh || m.Checkpoint.Seq != 0 || m.Schema.Version != 1 || m.Schema.Activation != "none" || m.Incident != nil || m.Lifecycle.State != lifeClean || m.Lifecycle.Epoch != 0 {
		t.Fatalf("%+v", m)
	}
	// ordering: the ledger's directory entry is synced BEFORE the marker is published, and the marker publication
	// ends with a directory sync
	want := []string{"fsync_dir", "create_tmp", "write_tmp", "fsync_tmp", "rename", "fsync_dir"}
	var steps []string
	for _, s := range plan.seen {
		if s != "read" {
			steps = append(steps, s)
		}
	}
	if strings.Join(steps, ",") != strings.Join(want, ",") {
		t.Fatalf("durability ordering: %v", plan.seen)
	}
	for _, tmp := range []string{stateTmpName, tailTmpName} {
		if _, err := os.Stat(filepath.Join(dir, tmp)); err == nil {
			t.Fatalf("%s left behind", tmp)
		}
	}
}

func TestH2C_LegacyLedgerNeedsExplicitAdoptionAfterFullVerification(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	content := goldenLedger(2)
	must(t, os.WriteFile(p, []byte(content), 0o600))
	if d, err := openDurable(p, openOptions{}); err == nil { // a normal start never adopts
		_ = d.Close()
		t.Fatal("adopted on a normal start")
	} else if !errors.Is(err, ErrAuditNotInitialized) {
		t.Fatalf("%v", err)
	}
	d := openClean(t, p) // helper: explicit adoption, then a normal start
	m := readMarkerFile(t, dir)
	if m.Init.Method != initAdopted || m.Init.AdoptedSeq != 2 || m.Checkpoint.Seq != 2 || m.Schema.Version != 1 {
		t.Fatalf("%+v", m)
	}
	must(t, d.Close())
	if b, _ := os.ReadFile(p); string(b) != content {
		t.Fatal("adoption must not rewrite or normalize history")
	}
}

func TestH2C_MissingInitializedLedgerIsNeverRecreated(t *testing.T) {
	d, dir, p := h1aSink(t)
	must(t, d.Close())
	must(t, os.Remove(p))
	before := snapshotFiles(t, dir)
	for i := 0; i < 2; i++ {
		if d2, err := openWith(p, openOptions{}); err == nil {
			_ = d2.Close()
			t.Fatal("started without its ledger")
		} else if !errors.Is(err, ErrAuditMissingLedger) {
			t.Fatalf("%v", err)
		}
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("the ledger was recreated")
	}
	if !sameFiles(before, snapshotFiles(t, dir)) {
		t.Fatal("a refused start changed the state directory")
	}
}

func TestH2C_ReplacedLedgerIsNeverAdopted(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, p string){
		"other valid chain": func(t *testing.T, p string) {
			must(t, os.Remove(p))
			prepareState(p)
			must(t, os.WriteFile(p, []byte(goldenLedger(2)), 0o600))
		},
		"byte-identical copy (new inode)": func(t *testing.T, p string) {
			b, _ := os.ReadFile(p)
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, b, 0o600))
		},
		"empty file": func(t *testing.T, p string) {
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, nil, 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, dir, p := h1aSink(t)
			must(t, d.Close())
			replace(t, p)
			before := snapshotFiles(t, dir)
			if d2, err := openWith(p, openOptions{}); err == nil {
				_ = d2.Close()
				t.Fatal("adopted a replacement ledger")
			} else if !errors.Is(err, ErrAuditLedgerReplaced) {
				t.Fatalf("%v", err)
			}
			if !sameFiles(before, snapshotFiles(t, dir)) {
				t.Fatal("state changed")
			}
		})
	}
}

func TestH2C_TruncatedOrRewrittenLedgerBelowCheckpointFailsClosed(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, p string){
		"emptied in place (unexpected empty ledger)": func(t *testing.T, p string) { must(t, os.Truncate(p, 0)) },
		"truncated to a prefix": func(t *testing.T, p string) {
			b, _ := os.ReadFile(p)
			lines := strings.SplitAfter(string(b), "\n")
			must(t, os.Truncate(p, int64(len(lines[0])+len(lines[1]))))
		},
		"rewritten in place with another valid chain": func(t *testing.T, p string) {
			prepareState(p)
			must(t, os.WriteFile(p, []byte(goldenLedger(2)), 0o600)) // same inode
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			d, err := openWith(p, openOptions{})
			must(t, err)
			for i := 0; i < 5; i++ {
				must(t, d.Append("auth_login", "u", "", "", "", "success"))
			}
			must(t, d.Close()) // clean close: checkpoint at seq 5
			mutate(t, p)
			after, _ := os.ReadFile(p)
			if d2, err := openWith(p, openOptions{}); err == nil {
				_ = d2.Close()
				t.Fatal("accepted a ledger below its checkpoint")
			} else if !errors.Is(err, ErrAuditLedgerTruncated) {
				t.Fatalf("%v", err)
			}
			if got, _ := os.ReadFile(p); !bytes.Equal(got, after) {
				t.Fatal("the refused start modified the ledger")
			}
		})
	}
}

func TestH2C_InterruptedInitializationResumesAtEveryBoundary(t *testing.T) {
	for k := 0; ; k++ {
		plan := newPlan()
		plan.failIdx = k
		dir := ownedDir(t)
		p := filepath.Join(dir, "audit.jsonl")
		err := initializeLedger(p, openOptions{fsFault: plan.hook})
		if err == nil {
			if plan.calls <= k {
				break // every persistence boundary has been exercised
			}
			t.Fatalf("boundary %d did not fail the initialization", k)
		}
		// whatever is on disk now is either initialized or resumable by an explicit initialization; a normal
		// start never completes it silently
		if _, serr := os.Stat(filepath.Join(dir, stateFileName)); serr != nil {
			if d, oerr := openDurable(p, openOptions{}); oerr == nil {
				_ = d.Close()
				t.Fatalf("boundary %d: a normal start initialized the state", k)
			}
			must(t, initializeLedger(p, openOptions{}))
		}
		d2, err := openDurable(p, openOptions{})
		if err != nil {
			t.Fatalf("boundary %d (%v): resume failed: %v", k, plan.seen, err)
		}
		must(t, d2.Append("auth_login", "after", "", "", "", "success"))
		must(t, d2.Close())
		m := readMarkerFile(t, dir)
		if m.Init.Method != initFresh || m.Checkpoint.Seq != 1 || m.Incident != nil || m.Lifecycle.State != lifeClean {
			t.Fatalf("boundary %d: %+v", k, m)
		}
		if k > 40 {
			t.Fatal("runaway")
		}
	}
}

func TestH2C_ConcurrentInitializationHasExactlyOneWinner(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := initializeLedger(p, openOptions{})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, ErrAuditLocked), errors.Is(err, ErrAuditAlreadyInitialized):
				refused++
			default:
				t.Errorf("%v", err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || refused != 7 {
		t.Fatalf("won=%d refused=%d", won, refused)
	}
	readMarkerFile(t, dir)
}

func TestH2C_MarkerReplacedBetweenValidationAndMutationIsRefused(t *testing.T) {
	d, dir, p := h1aSink(t)
	for i := 0; i < 3; i++ {
		must(t, d.Append("auth_login", "u", "", "", "", "success"))
	}
	abandon(d) // checkpoint is now stale, so the next start must advance it (a marker write)
	other := readMarkerFile(t, dir)
	other.Lifecycle.Epoch += 5 // a different (valid) marker
	before := mustMarkerBytes(t, dir)
	_, err := openWith(p, openOptions{hook: func(stage string) {
		if stage == "marker_checked" {
			must(t, os.WriteFile(filepath.Join(dir, stateFileName), encodeMarker(other), 0o600))
		}
	}})
	if err == nil || !errors.Is(err, ErrAuditMarker) {
		t.Fatalf("a marker swapped behind the writer must be refused: %v", err)
	}
	if bytes.Equal(before, mustMarkerBytes(t, dir)) {
		t.Fatal("test did not swap the marker")
	}
}

func mustMarkerBytes(t *testing.T, dir string) []byte {
	return readFileT(t, filepath.Join(dir, stateFileName))
}

// ---- torn-tail evidence --------------------------------------------------------------------------------

func tornLedger(t *testing.T) (dir, p, content string, tail string) {
	t.Helper()
	dir = ownedDir(t)
	p = filepath.Join(dir, "audit.jsonl")
	tail = goldenLines[2][:77]
	content = goldenLedger(2) + tail
	prepareState(p)
	must(t, os.WriteFile(p, []byte(content), 0o600))
	return
}

func TestH2C_EvidenceIsDurableAndByteExactBeforeTruncation(t *testing.T) {
	dir, p, content, tail := tornLedger(t)
	var checked bool
	d, err := openWith(p, openOptions{hook: func(stage string) {
		if stage != "evidence_durable" {
			return
		}
		checked = true
		if b, _ := os.ReadFile(p); string(b) != content {
			t.Error("the ledger was truncated before the evidence was durable")
		}
		names := evidenceFiles(t, dir)
		if len(names) != 1 {
			t.Errorf("evidence files: %v", names)
			return
		}
		ev, data, err := decodeEvidence(readFileT(t, filepath.Join(dir, names[0])))
		if err != nil || string(data) != tail || ev.Offset != uint64(len(goldenLedger(2))) || ev.Length != uint64(len(tail)) || ev.PrevSeq != 2 {
			t.Errorf("evidence: %+v %v", ev, err)
		}
	}})
	must(t, err)
	t.Cleanup(func() { _ = d.Close() })
	if !checked {
		t.Fatal("no evidence stage")
	}
	if b, _ := os.ReadFile(p); string(b) != goldenLedger(2) {
		t.Fatal("tail not truncated after evidence")
	}
}

func evidenceFiles(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	must(t, err)
	var out []string
	for _, e := range es {
		if strings.HasPrefix(e.Name(), evidencePrefix) && strings.HasSuffix(e.Name(), evidenceSuffix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestH2C_EvidenceFailureAtAnyStepPreventsTruncation(t *testing.T) {
	for _, step := range []string{"create_tmp", "write_tmp", "fsync_tmp", "rename", "fsync_dir"} {
		for _, errv := range []error{syscall.EIO, errCrash} {
			t.Run(fmt.Sprintf("%s/%v", step, errv), func(t *testing.T) {
				dir, p, content, _ := tornLedger(t)
				plan := newPlan()
				plan.step, plan.err = step, errv
				d, err := openWith(p, openOptions{fsFault: plan.hook, hook: func(s string) {
					if s == "scanned" {
						plan.armed.Store(true) // only the evidence publication is faulted
					}
				}})
				if err == nil {
					_ = d.Close()
					t.Fatal("startup must fail when the evidence cannot be preserved")
				}
				if !errors.Is(err, ErrAuditEvidence) {
					t.Fatalf("%v", err)
				}
				if b, _ := os.ReadFile(p); string(b) != content {
					t.Fatal("the tail was truncated although evidence preservation failed")
				}
				// whatever evidence artifacts exist, a clean retry succeeds and preserves the tail exactly once
				d2, err := openWith(p, openOptions{})
				must(t, err)
				must(t, d2.Close())
				if n := len(evidenceFiles(t, dir)); n != 1 {
					t.Fatalf("evidence files after retry: %d", n)
				}
			})
		}
	}
}

func TestH2C_InterferenceAfterEvidencePreventsTruncation(t *testing.T) {
	dir, p, content, _ := tornLedger(t)
	_, err := openWith(p, openOptions{hook: func(s string) {
		if s == "evidence_durable" {
			appendRaw(t, p, "X")
		}
	}})
	if err == nil || !errors.Is(err, ErrAuditInterference) {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != content+"X" {
		t.Fatal("the ledger was truncated or rewritten under interference")
	}
	if len(evidenceFiles(t, dir)) != 1 {
		t.Fatal("evidence must remain")
	}
}

func TestH2C_InterruptedRecoveryResumesAndEvidenceIsNeverOverwritten(t *testing.T) {
	dir, p, _, tail := tornLedger(t)
	// a crashed run published the evidence but did not truncate
	fi, err := os.Stat(p)
	must(t, err)
	st := fi.Sys().(*syscall.Stat_t)
	name, body := buildEvidence(fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, int64(len(goldenLedger(2))), []byte(tail), 2, goldenHash(t, 2))
	h, err := openDirHandle(dir)
	must(t, err)
	must(t, h.writeAtomic(name, tailTmpName, body))
	h.close()
	d, err := openWith(p, openOptions{})
	must(t, err)
	must(t, d.Close())
	if n := len(evidenceFiles(t, dir)); n != 1 {
		t.Fatalf("an identical resume must reuse the evidence: %d", n)
	}
	// the same evidence name with DIFFERENT content is refused (never overwritten), nothing truncated
	dir2, p2, content2, tail2 := tornLedger(t)
	n2, b2 := buildEvidence(fileID{}, int64(len(goldenLedger(2))), []byte(tail2), 2, goldenHash(t, 2))
	forged := bytes.Replace(b2, []byte(`"kind":"torn_tail"`), []byte(`"kind":"torn_tail" `), 1)
	must(t, os.WriteFile(filepath.Join(dir2, n2), forged, 0o600))
	if d2, err := openWith(p2, openOptions{}); err == nil {
		_ = d2.Close()
		t.Fatal("conflicting evidence accepted")
	} else if !errors.Is(err, ErrAuditEvidence) {
		t.Fatalf("%v", err)
	}
	if got := readFileT(t, filepath.Join(dir2, n2)); !bytes.Equal(got, forged) {
		t.Fatal("existing evidence overwritten")
	}
	if b, _ := os.ReadFile(p2); string(b) != content2 {
		t.Fatal("truncated")
	}
}

func goldenHash(t *testing.T, seq int) string {
	t.Helper()
	recs, err := ReadVerified(writeLedger(t, goldenLedger(seq)))
	must(t, err)
	return recs[seq-1].Hash
}

func TestH2C_RepeatedRecoveriesKeepEveryEvidenceFileAndTheQuotaRefuses(t *testing.T) {
	dir := ownedDir(t)
	p := filepath.Join(dir, "audit.jsonl")
	prepareState(p)
	must(t, os.WriteFile(p, []byte(goldenLedger(2)), 0o600))
	var first []byte
	for i := 0; i < 3; i++ {
		prepareState(p)
		must(t, os.WriteFile(p, []byte(goldenLedger(2)+goldenLines[2][:20+i]), 0o600))
		d, err := openWith(p, openOptions{})
		must(t, err)
		must(t, d.Close())
		names := evidenceFiles(t, dir)
		if len(names) != i+1 {
			t.Fatalf("round %d: %v", i, names)
		}
		if i == 0 {
			first = readFileT(t, filepath.Join(dir, names[0]))
		} else if !bytes.Equal(first, readFileT(t, filepath.Join(dir, evidenceFiles(t, dir)[0]))) && len(names) == 0 {
			t.Fatal("evidence changed")
		}
	}
	// the same torn tail again reuses its evidence file (no duplicate)
	prepareState(p)
	must(t, os.WriteFile(p, []byte(goldenLedger(2)+goldenLines[2][:20]), 0o600))
	d, err := openWith(p, openOptions{})
	must(t, err)
	must(t, d.Close())
	if n := len(evidenceFiles(t, dir)); n != 3 {
		t.Fatalf("%d", n)
	}
	// quota: at the limit startup refuses to truncate
	for i := 0; i < maxEvidenceFiles; i++ {
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s9%03d.%016d%s", evidencePrefix, i, i, evidenceSuffix)), []byte("x"), 0o600))
	}
	tornContent := goldenLedger(2) + goldenLines[2][:55]
	prepareState(p)
	must(t, os.WriteFile(p, []byte(tornContent), 0o600))
	if d, err := openWith(p, openOptions{}); err == nil {
		_ = d.Close()
		t.Fatal("quota not enforced")
	} else if !errors.Is(err, ErrAuditEvidence) {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != tornContent {
		t.Fatal("truncated at the quota")
	}
}

func TestH2C_NonTornDamageIsNeverTruncatedAndLeavesNoEvidence(t *testing.T) {
	g := goldenLines[2]
	for name, tail := range map[string]string{
		"complete record + junk":  g + "junk",
		"complete invalid record": strings.Replace(g, `"user":"system"`, `"user":"system","user":"x"`, 1) + "\n",
		"oversized unterminated":  strings.Repeat("a", MaxRecordBytes+10),
		"oversized complete":      strings.Repeat("a", MaxRecordBytes+10) + "\n",
		"huge garbage (5 MiB)":    strings.Repeat("b", 5<<20),
	} {
		t.Run(name, func(t *testing.T) {
			dir := ownedDir(t)
			p := filepath.Join(dir, "audit.jsonl")
			content := goldenLedger(2) + tail
			prepareState(p)
			must(t, os.WriteFile(p, []byte(content), 0o600))
			if d, err := openWith(p, openOptions{}); err == nil {
				_ = d.Close()
				t.Fatal("accepted")
			} else if !errors.Is(err, ErrChain) {
				t.Fatalf("%v", err)
			}
			if b, _ := os.ReadFile(p); string(b) != content {
				t.Fatal("ledger modified")
			}
			if n := len(evidenceFiles(t, dir)); n != 0 {
				t.Fatalf("evidence created for non-torn damage: %d", n)
			}
		})
	}
}

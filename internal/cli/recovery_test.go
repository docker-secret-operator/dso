package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fileFingerprint is everything about one entry that a write, rename, chmod or
// touch would change.
type fileFingerprint struct {
	Hash  string
	Size  int64
	Mode  os.FileMode
	Mtime time.Time
	Inode uint64
}

func recoverySnapshot(t *testing.T, dir string) map[string]fileFingerprint {
	t.Helper()
	out := map[string]fileFingerprint{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		fp := fileFingerprint{Size: fi.Size(), Mode: fi.Mode(), Mtime: fi.ModTime()}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			fp.Inode = uint64(st.Ino) // #nosec G115 -- inode numbers are non-negative
		}
		if fi.Mode().IsRegular() && fi.Mode().Perm()&0o400 != 0 {
			if b, err := os.ReadFile(p); err == nil {
				sum := sha256.Sum256(b)
				fp.Hash = hex.EncodeToString(sum[:])
			}
		}
		out[e.Name()] = fp
	}
	// The directory itself (mtime changes on any create/rename/delete inside).
	if fi, err := os.Stat(dir); err == nil {
		out["."] = fileFingerprint{Mode: fi.Mode(), Mtime: fi.ModTime()}
	}
	return out
}

func assertRecoveryDirUnchanged(t *testing.T, dir string, before map[string]fileFingerprint) {
	t.Helper()
	after := recoverySnapshot(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("state directory changed by a read-only command:\nbefore %+v\nafter  %+v", before, after)
	}
}

func writeJournal(t *testing.T, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "rotations.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Push mtimes into the past so a rewrite within the same second is visible.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = os.Chtimes(filepath.Join(dir, "rotations.json"), old, old)
	_ = os.Chtimes(dir, old, old)
	return dir
}

func runRecovery(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(append([]string{"recovery"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

func recoveryListJSON(t *testing.T, dir string) (map[string]any, int) {
	t.Helper()
	before := recoverySnapshot(t, dir)
	code, out, stderr := runRecovery(t, "list", "--json", "--state-dir", dir)
	assertRecoveryDirUnchanged(t, dir, before)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("list --json is not JSON: %v\n%s\n%s", err, out, stderr)
	}
	return m, code
}

const (
	critRecord = `"journal:rot-aaa": {"provider_name":"vault","secret_name":"db_password","original_container_id":"c1",
		"original_container_ids":["c1"],"new_container_id":"","rotation_id":"rot-aaa","service_id":"app-web-1",
		"strategy":"rolling","candidate_container_ids":["c2"],"transition":"intent_swap","status":"critical_error",
		"start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:05:00Z",
		"error_message":"Recovery cannot establish a safe state; all workloads preserved, manual recovery required"}`
	inProgRecord = `"journal:rot-bbb": {"provider_name":"vault","secret_name":"api_key","original_container_id":"c3",
		"new_container_id":"","rotation_id":"rot-bbb","service_id":"app-api-1","strategy":"restart",
		"transition":"candidate_created","status":"in_progress","start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:01:00Z"}`
	rollbackRecord = `"journal:rot-ccc": {"provider_name":"vault","secret_name":"api_key","original_container_id":"c4",
		"new_container_id":"","rotation_id":"rot-ccc","status":"rollback_required","transition":"failed",
		"start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:02:00Z"}`
	completedRecord = `"journal:rot-ddd": {"provider_name":"vault","secret_name":"x","original_container_id":"c5",
		"new_container_id":"","rotation_id":"rot-ddd","status":"completed","transition":"completed",
		"start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:02:00Z"}`
	unknownTransRecord = `"journal:rot-eee": {"provider_name":"vault","secret_name":"y","original_container_id":"c6",
		"new_container_id":"","rotation_id":"rot-eee","status":"completed","transition":"teleported",
		"start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:02:00Z"}`
	unknownStatusRecord = `"journal:rot-fff": {"provider_name":"vault","secret_name":"z","original_container_id":"c7",
		"new_container_id":"","rotation_id":"rot-fff","status":"quarantined_by_future_version",
		"start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:02:00Z"}`
	// Legacy key shape (pre operation identity): the agent would migrate it on load.
	legacyRecord = `"vault:db_password:c9": {"provider_name":"vault","secret_name":"db_password","original_container_id":"c9",
		"new_container_id":"","rotation_id":"rot-ggg","status":"in_progress","start_time":"2026-11-20T10:00:00Z","last_update":"2026-11-20T10:02:00Z"}`
)

func records(m map[string]any) []map[string]any {
	var out []map[string]any
	for _, r := range m["records"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func TestRecoveryList_EmptyAndAbsentJournal(t *testing.T) {
	for name, body := range map[string]string{"empty object": "{}", "no file": ""} {
		t.Run(name, func(t *testing.T) {
			dir := writeJournal(t, body)
			m, code := recoveryListJSON(t, dir)
			if code != 0 || m["blocked"] != false || len(records(m)) != 0 {
				t.Fatalf("code=%d doc=%v", code, m)
			}
			want := "ok"
			if body == "" {
				want = "absent"
			}
			if m["journal_state"] != want {
				t.Fatalf("journal_state=%v want %s", m["journal_state"], want)
			}
		})
	}
}

func TestRecoveryList_UnresolvedRecords(t *testing.T) {
	dir := writeJournal(t, "{"+strings.Join([]string{critRecord, inProgRecord, rollbackRecord, completedRecord, unknownTransRecord, unknownStatusRecord}, ",")+"}")
	m, code := recoveryListJSON(t, dir)
	if code != exitRecoveryBlocked || m["blocked"] != true {
		t.Fatalf("code=%d blocked=%v", code, m["blocked"])
	}
	got := map[string]map[string]any{}
	for _, r := range records(m) {
		got[r["rotation_id"].(string)] = r
	}
	if _, listed := got["rot-ddd"]; listed {
		t.Fatal("a resolved, recognized record must not be listed")
	}
	if m["resolved_records"].(float64) != 1 {
		t.Fatalf("resolved_records=%v", m["resolved_records"])
	}
	want := map[string]string{"rot-aaa": "yes", "rot-bbb": "possibly", "rot-ccc": "no", "rot-eee": "no", "rot-fff": "no"}
	for id, blocks := range want {
		r, ok := got[id]
		if !ok {
			t.Fatalf("%s not listed: %v", id, got)
		}
		if r["blocks_new_rotations"] != blocks {
			t.Errorf("%s blocks=%v want %s", id, r["blocks_new_rotations"], blocks)
		}
	}
	crit := got["rot-aaa"]
	if crit["service"] != "app-web-1" || crit["secret"] != "db_password" || crit["provider"] != "vault" ||
		!strings.Contains(crit["error_message"].(string), "manual recovery required") || crit["last_update"] != "2026-11-20T10:05:00Z" {
		t.Fatalf("critical record fields: %v", crit)
	}
	if u := got["rot-eee"]["unrecognized"]; u == nil || !strings.Contains(u.([]any)[0].(string), "teleported") {
		t.Fatalf("unknown transition not flagged: %v", got["rot-eee"])
	}
	if u := got["rot-fff"]["unrecognized"]; u == nil {
		t.Fatalf("unknown status not flagged: %v", got["rot-fff"])
	}
}

func TestRecoveryList_RollbackRequiredOnlyDoesNotBlock(t *testing.T) {
	dir := writeJournal(t, "{"+rollbackRecord+"}")
	m, code := recoveryListJSON(t, dir)
	if code != 0 || len(records(m)) != 1 || m["blocked"] != false {
		t.Fatalf("code=%d doc=%v", code, m)
	}
}

func TestRecoveryList_CorruptJournalIsReportedNeverQuarantined(t *testing.T) {
	dir := writeJournal(t, `{"journal:rot-x": {"status": "critical_error"`) // truncated
	m, code := recoveryListJSON(t, dir)                                     // asserts byte/mtime/inode/listing unchanged
	if code != exitRecoveryUninspectable || m["journal_state"] != "corrupt" || m["all_rotations_blocked"] != true {
		t.Fatalf("code=%d doc=%v", code, m)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".corrupt-") {
			t.Fatalf("read-only command quarantined the journal: %s", e.Name())
		}
	}
}

func TestRecoveryList_LegacyJournalIsNotMigrated(t *testing.T) {
	dir := writeJournal(t, "{"+legacyRecord+"}")
	m, code := recoveryListJSON(t, dir) // asserts nothing written
	if code != exitRecoveryBlocked {
		t.Fatalf("code=%d", code)
	}
	r := records(m)[0]
	if r["journal_key"] != "vault:db_password:c9" || r["key_shape"] != "legacy" {
		t.Fatalf("legacy record not shown verbatim: %v", r)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("read-only command created files (legacy backup?): %v", ents)
	}
}

func TestRecoveryList_UnreadableJournal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a 0000 file")
	}
	dir := writeJournal(t, "{"+critRecord+"}")
	jp := filepath.Join(dir, "rotations.json")
	if err := os.Chmod(jp, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(jp, 0o600) })
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = os.Chtimes(dir, old, old)
	m, code := recoveryListJSON(t, dir)
	if code != exitRecoveryUninspectable || m["journal_state"] != "unreadable" || m["all_rotations_blocked"] != true {
		t.Fatalf("code=%d doc=%v", code, m)
	}
}

func TestRecoveryList_JournalIsADirectory(t *testing.T) {
	dir := writeJournal(t, "")
	if err := os.Mkdir(filepath.Join(dir, "rotations.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	m, code := recoveryListJSON(t, dir)
	if code != exitRecoveryUninspectable || m["journal_state"] != "unreadable" {
		t.Fatalf("code=%d doc=%v", code, m)
	}
}

func TestRecoveryList_MissingStateDirIsNotCreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nope")
	code, out, _ := runRecovery(t, "list", "--json", "--state-dir", dir)
	if code != exitRecoveryUninspectable || !strings.Contains(out, `"state_dir_missing"`) {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("read-only command created the state dir: %v", err)
	}
}

func TestRecoveryList_JSONSchemaStable(t *testing.T) {
	dir := writeJournal(t, "{"+critRecord+"}")
	m, _ := recoveryListJSON(t, dir)
	top := []string{"schema_version", "state_dir", "journal_path", "journal_state", "all_rotations_blocked", "records", "resolved_records", "blocked"}
	for _, k := range top {
		if _, ok := m[k]; !ok {
			t.Errorf("missing top-level key %q", k)
		}
	}
	if m["schema_version"].(float64) != 1 {
		t.Errorf("schema_version=%v", m["schema_version"])
	}
	rec := records(m)[0]
	keys := make([]string, 0, len(rec))
	for k := range rec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"blocks_new_rotations", "candidate_container_ids", "error_message", "journal_key", "key_shape", "last_transition",
		"last_update", "original_container_ids", "provider", "rotation_id", "secret", "service", "status", "strategy"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("record keys changed:\n got %v\nwant %v", keys, want)
	}
}

func TestRecoveryList_TextOutput(t *testing.T) {
	dir := writeJournal(t, "{"+critRecord+"}")
	before := recoverySnapshot(t, dir)
	code, out, _ := runRecovery(t, "list", "--state-dir", dir)
	assertRecoveryDirUnchanged(t, dir, before)
	if code != exitRecoveryBlocked || !strings.Contains(out, "rot-aaa  status=critical_error  blocks=yes") || !strings.Contains(out, "app-web-1") {
		t.Fatalf("code=%d out=%s", code, out)
	}
}

func explainJSON(t *testing.T, dir, id string) (RecoveryExplainOutput, int) {
	t.Helper()
	before := recoverySnapshot(t, dir)
	code, out, stderr := runRecovery(t, "explain", id, "--json", "--state-dir", dir)
	assertRecoveryDirUnchanged(t, dir, before)
	var o RecoveryExplainOutput
	if err := json.Unmarshal([]byte(out), &o); err != nil {
		t.Fatalf("explain --json is not JSON: %v\n%s\n%s", err, out, stderr)
	}
	return o, code
}

func TestRecoveryExplain_CriticalError(t *testing.T) {
	dir := writeJournal(t, "{"+critRecord+","+inProgRecord+"}")
	o, code := explainJSON(t, dir, "rot-aaa")
	if code != exitRecoveryBlocked || !o.Found || len(o.Explanations) != 1 {
		t.Fatalf("code=%d out=%+v", code, o)
	}
	e := o.Explanations[0]
	if e.Blocks != "yes" || e.OperatorOverride ||
		!strings.Contains(e.Why, "unresolved operation rot-aaa (rolling, last intent_swap, status critical_error): Recovery cannot establish") {
		t.Fatalf("explanation: %+v", e)
	}
	if !reflect.DeepEqual(e.MatchedBy, []string{"service app-web-1", "original container c1", "candidate container c2"}) {
		t.Fatalf("guard keys: %v", e.MatchedBy)
	}
	joined := strings.Join(append(append([]string{}, e.RecoveryWillDo...), e.RecoveryWillNot...), " | ")
	if !strings.Contains(joined, "verified healthy") || !strings.Contains(joined, "none exists") {
		t.Fatalf("recovery behaviour not explained: %s", joined)
	}
	for _, ref := range e.Runbook {
		path := strings.SplitN(ref, "#", 2)[0]
		if _, err := os.Stat(filepath.Join("..", "..", path)); err != nil {
			t.Errorf("referenced doc %s does not exist: %v", path, err)
		}
	}
	for _, s := range append([]string{e.Why}, e.RecoveryWillDo...) {
		if strings.Contains(strings.ToLower(s), "edit the journal") || strings.Contains(s, "11b") {
			t.Fatalf("manual journal edit presented as a path: %q", s)
		}
	}
}

func TestRecoveryExplain_SignalCriticalErrorIsNeverAutoReleased(t *testing.T) {
	rec := strings.Replace(critRecord, `"strategy":"rolling"`, `"strategy":"signal"`, 1)
	dir := writeJournal(t, "{"+rec+"}")
	o, code := explainJSON(t, dir, "rot-aaa")
	if code != exitRecoveryBlocked || !strings.Contains(strings.Join(o.Explanations[0].RecoveryWillDo, " "), "never releases") {
		t.Fatalf("code=%d %+v", code, o.Explanations)
	}
}

func TestRecoveryExplain_InProgressRollbackUnknown(t *testing.T) {
	dir := writeJournal(t, "{"+strings.Join([]string{inProgRecord, rollbackRecord, unknownTransRecord, legacyRecord}, ",")+"}")
	cases := []struct {
		id, blocks string
		code       int
		why        string
	}{
		{"rot-bbb", "possibly", exitRecoveryBlocked, "inherited"},
		{"rot-ccc", "no", 0, "does not block"},
		{"rot-eee", "no", 0, "teleported"},
		{"vault:db_password:c9", "possibly", exitRecoveryBlocked, "legacy"}, // addressed by its journal key
		{"rot-ggg", "possibly", exitRecoveryBlocked, "not addressable"},
	}
	for _, tc := range cases {
		o, code := explainJSON(t, dir, tc.id)
		if code != tc.code || len(o.Explanations) != 1 || o.Explanations[0].Blocks != tc.blocks || !strings.Contains(o.Explanations[0].Why, tc.why) {
			t.Errorf("%s: code=%d %+v", tc.id, code, o.Explanations)
		}
	}
}

func TestRecoveryExplain_NotFoundCorruptAndUsage(t *testing.T) {
	dir := writeJournal(t, "{"+critRecord+"}")
	if o, code := explainJSON(t, dir, "rot-zzz"); code != exitRecoveryNotFound || o.Found {
		t.Fatalf("not found: code=%d %+v", code, o)
	}
	bad := writeJournal(t, "not json")
	if o, code := explainJSON(t, bad, "rot-aaa"); code != exitRecoveryUninspectable || o.Journal != "corrupt" || !o.AllBlocked || o.JournalNote == "" {
		t.Fatalf("corrupt: code=%d %+v", code, o)
	}
	for _, args := range [][]string{{"explain"}, {"explain", "a", "b"}, {"explain", "bad id with spaces"}, {"list", "extra"}} {
		if code, _, _ := runRecovery(t, append(args, "--state-dir", dir)...); code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
	}
}

func TestRecoveryExplain_TextOutput(t *testing.T) {
	dir := writeJournal(t, "{"+critRecord+"}")
	before := recoverySnapshot(t, dir)
	code, out, _ := runRecovery(t, "explain", "rot-aaa", "--state-dir", dir)
	assertRecoveryDirUnchanged(t, dir, before)
	for _, want := range []string{"Blocks new rotations: yes", "Operator override available: no", "MANUAL-RECOVERY-RUNBOOK.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if code != exitRecoveryBlocked {
		t.Fatalf("code=%d", code)
	}
}

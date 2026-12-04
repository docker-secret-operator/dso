package deliverydiag

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func journal(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "rotations.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestStatuses(t *testing.T) {
	cases := []struct {
		name, body, want string
		blocked          bool
	}{
		{"verified", `{"a":{"service_id":"web","status":"completed","gated_delivery":true,"delivery_verified":true,"delivered_versions":["hmac:k:m"],"secret_name":"db","secret_version":"v:k:1"}}`, StatusVerified, false},
		{"completed without verification", `{"a":{"service_id":"web","status":"completed"}}`, StatusReported, false},
		{"verified flag but no versions", `{"a":{"service_id":"web","status":"completed","delivery_verified":true}}`, StatusReported, false},
		{"multi-target not finalised", `{"a":{"service_id":"web","status":"completed","delivery_verified":true,"delivered_versions":["x"],"dispatch_targets":3}}`, StatusReported, false},
		{"multi-target finalised", `{"a":{"service_id":"web","status":"completed","delivery_verified":true,"delivered_versions":["x"],"dispatch_targets":3,"dispatch_finalized":true}}`, StatusVerified, false},
		{"in progress", `{"a":{"service_id":"web","status":"in_progress"}}`, StatusPending, false},
		{"critical error blocks", `{"a":{"service_id":"web","status":"critical_error"}}`, StatusBlocked, true},
		{"rollback required", `{"a":{"service_id":"web","status":"rollback_required"}}`, StatusFailed, false},
		{"partial delivery", `{"a":{"service_id":"web","status":"completed","last_transition":"x","transition":"delivery_partial"}}`, StatusFailed, false},
		{"unrecognized status", `{"a":{"service_id":"web","status":"from_the_future"}}`, StatusUnknown, false},
		{"other service only", `{"a":{"service_id":"db","status":"completed"}}`, StatusUnknown, false},
		{"empty journal", `{}`, StatusUnknown, false},
		{"corrupt journal", `{nope`, StatusBlocked, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Diagnose(journal(t, c.body), "web")
			if r.Status != c.want || r.Blocked != c.blocked {
				t.Fatalf("got %s blocked=%v (%s), want %s blocked=%v", r.Status, r.Blocked, r.Reason, c.want, c.blocked)
			}
			if r.Reason == "" || len(r.Limitations) == 0 {
				t.Fatal("reason and limitations must always be present")
			}
		})
	}
}

func TestUnknownWhenEvidenceUnavailable(t *testing.T) {
	if r := Diagnose(journal(t, ""), "web"); r.Status != StatusUnknown || r.JournalState != "absent" {
		t.Fatalf("absent: %+v", r)
	}
	if r := Diagnose(filepath.Join(t.TempDir(), "nope"), "web"); r.Status != StatusUnknown || r.JournalState != "state_dir_missing" {
		t.Fatalf("missing dir: %+v", r)
	}
}

func TestNewestRecordWinsAndCriticalErrorOverrides(t *testing.T) {
	old := `"a":{"service_id":"web","status":"completed","last_update":"2026-01-01T00:00:00Z","delivery_verified":true,"delivered_versions":["x"]}`
	newer := `"b":{"service_id":"web","status":"rollback_required","last_update":"2026-02-01T00:00:00Z"}`
	if r := Diagnose(journal(t, "{"+old+","+newer+"}"), "web"); r.Status != StatusFailed || len(r.Records) != 2 {
		t.Fatalf("newest should win: %+v", r)
	}
	crit := `"c":{"service_id":"web","status":"critical_error","last_update":"2025-01-01T00:00:00Z"}`
	if r := Diagnose(journal(t, "{"+old+","+crit+"}"), "web"); r.Status != StatusBlocked {
		t.Fatalf("critical_error must override: %+v", r)
	}
}

func TestVersionInformationAndUnattributed(t *testing.T) {
	r := Diagnose(journal(t, `{"a":{"service_id":"web","secret_name":"db","provider_name":"vault","status":"completed","secret_version":"kind:kid:42","delivery_verified":true,"delivered_versions":["h1","h2"]},"b":{"status":"completed"}}`), "web")
	if r.Latest == nil || r.Latest.AttemptedVersion != "kind:kid:42" || r.Latest.DeliveredVersionCount != 2 || len(r.Secrets) != 1 || r.Secrets[0] != "db" {
		t.Fatalf("version info: %+v", r.Latest)
	}
	if r.UnattributedRecords != 1 {
		t.Fatalf("unattributed = %d", r.UnattributedRecords)
	}
}

func TestNoSecretMaterialAndReadOnly(t *testing.T) {
	body := `{"a":{"service_id":"web","status":"completed","secret_value":"hunter2-SECRET","password":"hunter2-SECRET","error_message":"token=hunter2-SECRET","delivered_versions":["hmac:k:m"],"delivery_verified":true}}`
	dir := journal(t, body)
	b, _ := json.Marshal(Diagnose(dir, "web"))
	if strings.Contains(string(b), "hunter2-SECRET") || strings.Contains(string(b), dir) {
		t.Fatalf("leak: %s", b)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "rotations.json"))
	ents, _ := os.ReadDir(dir)
	if string(got) != body || len(ents) != 1 {
		t.Fatal("diagnostics modified the state directory")
	}
}

func TestValidService(t *testing.T) {
	for _, ok := range []string{"web", "web-1", "a.b_c"} {
		if !ValidService(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", "-x", "a b", strings.Repeat("a", 200)} {
		if ValidService(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/recoveryview"
)

// recoveryServer returns an authenticated-capable test server whose journal
// lives in a temp state dir. journal == "" leaves rotations.json absent.
func recoveryServer(t *testing.T, journal string) (*RESTServer, string) {
	t.Helper()
	dir := t.TempDir()
	if journal != "" {
		if err := os.WriteFile(filepath.Join(dir, recoveryview.JournalFile), []byte(journal), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := newWebUIServer(t, "tok")
	s.RecoveryStateDir = dir
	return s, dir
}

func getRecovery(t *testing.T, s *RESTServer) (recoveryResponse, *httptest.ResponseRecorder) {
	t.Helper()
	w := do(s, "GET", "/api/recovery", map[string]string{"Authorization": "Bearer tok"})
	var out recoveryResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("response is not JSON: %v\n%s", err, w.Body.String())
		}
	}
	return out, w
}

func TestRecovery_Normal_Absent(t *testing.T) {
	s, _ := recoveryServer(t, "")
	out, w := getRecovery(t, s)
	if w.Code != 200 || out.Journal != recoveryview.JournalAbsent || out.Blocked || len(out.Records) != 0 {
		t.Fatalf("absent journal: code=%d %+v", w.Code, out)
	}
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("bad headers: %v", w.Header())
	}
}

func TestRecovery_Normal_OnlyResolved(t *testing.T) {
	s, _ := recoveryServer(t, `{"a":{"status":"completed","service_id":"web"},"b":{"status":"recovered","service_id":"db"}}`)
	out, _ := getRecovery(t, s)
	if out.Blocked || len(out.Records) != 0 || out.ResolvedCount != 2 {
		t.Fatalf("resolved-only: %+v", out)
	}
}

func TestRecovery_CriticalError_Blocks(t *testing.T) {
	s, _ := recoveryServer(t, `{"k":{"status":"critical_error","service_id":"web","error_message":"boom"}}`)
	out, _ := getRecovery(t, s)
	if !out.Blocked || len(out.Records) != 1 || out.Records[0].Blocks != recoveryview.BlocksYes || out.Records[0].Status != "critical_error" {
		t.Fatalf("critical_error: %+v", out)
	}
}

func TestRecovery_InProgress_PossiblyBlocks(t *testing.T) {
	s, _ := recoveryServer(t, `{"k":{"status":"in_progress","service_id":"web"}}`)
	out, _ := getRecovery(t, s)
	if !out.Blocked || out.Records[0].Blocks != recoveryview.BlocksPossibly {
		t.Fatalf("in_progress: %+v", out)
	}
}

func TestRecovery_UnknownStatus_ListedNotBlocking(t *testing.T) {
	s, _ := recoveryServer(t, `{"k":{"status":"from_the_future","service_id":"web"}}`)
	out, _ := getRecovery(t, s)
	if out.Blocked || len(out.Records) != 1 || len(out.Records[0].Unrecognized) == 0 || out.Records[0].Blocks != recoveryview.BlocksNo {
		t.Fatalf("unknown status: %+v", out)
	}
}

func TestRecovery_Corrupt_AllBlocked_AndFileUntouched(t *testing.T) {
	const bad = `{not json`
	s, dir := recoveryServer(t, bad)
	out, _ := getRecovery(t, s)
	if !out.Blocked || !out.AllBlocked || out.Journal != recoveryview.JournalCorrupt {
		t.Fatalf("corrupt: %+v", out)
	}
	got, err := os.ReadFile(filepath.Join(dir, recoveryview.JournalFile))
	if err != nil || string(got) != bad {
		t.Fatalf("read-only violated: journal changed (%v) %q", err, got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("API created files in state dir: %v", entries)
	}
}

func TestRecovery_StateDirMissing(t *testing.T) {
	s, dir := recoveryServer(t, "")
	s.RecoveryStateDir = filepath.Join(dir, "nope")
	out, w := getRecovery(t, s)
	if w.Code != 200 || out.Journal != recoveryview.JournalStateDirMissing {
		t.Fatalf("missing dir: %d %+v", w.Code, out)
	}
}

func TestRecovery_NoSecretMaterialInResponse(t *testing.T) {
	s, _ := recoveryServer(t, `{"k":{"status":"critical_error","service_id":"web","secret_name":"db","secret_value":"hunter2-SECRET"}}`)
	_, w := getRecovery(t, s)
	if strings.Contains(w.Body.String(), "hunter2-SECRET") {
		t.Fatal("response leaked an unexpected journal field")
	}
}

func TestRecovery_Auth(t *testing.T) {
	s, _ := recoveryServer(t, `{"k":{"status":"critical_error","service_id":"web"}}`)
	if w := do(s, "GET", "/api/recovery", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if w := do(s, "GET", "/api/recovery", map[string]string{"Authorization": "Bearer wrong"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: %d", w.Code)
	}
	if w := do(s, "GET", "/api/recovery", map[string]string{"Authorization": "Bearer tok"}); w.Code != 200 {
		t.Fatalf("bearer: %d", w.Code)
	}
	if w := do(s, "GET", "/api/recovery", nil, login(t, s)); w.Code != 200 {
		t.Fatalf("session cookie: %d", w.Code)
	}
}

func TestRecovery_ReadOnly_MethodsRejected(t *testing.T) {
	s, _ := recoveryServer(t, "")
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		w := do(s, m, "/api/recovery", map[string]string{"Authorization": "Bearer tok"})
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: want 405, got %d", m, w.Code)
		}
		if a := w.Header().Get("Allow"); a != "GET, HEAD" {
			t.Errorf("%s: Allow=%q", m, a)
		}
	}
}

func TestRecovery_NoHostPathsInResponse(t *testing.T) {
	// A directory the journal read cannot traverse yields an error that would
	// normally embed the path; the response must carry neither it nor state_dir.
	s, dir := recoveryServer(t, "")
	if err := os.Mkdir(filepath.Join(dir, recoveryview.JournalFile+"x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, recoveryview.JournalFile+"x")); err != nil {
		t.Fatal(err)
	}
	// rotations.json as a directory: "not a regular file" style error.
	if err := os.Mkdir(filepath.Join(dir, recoveryview.JournalFile), 0o700); err != nil {
		t.Fatal(err)
	}
	_, w := getRecovery(t, s)
	body := w.Body.String()
	if strings.Contains(body, dir) || strings.Contains(body, "state_dir") || strings.Contains(body, "journal_path") {
		t.Fatalf("host path or path field leaked: %s", body)
	}
}

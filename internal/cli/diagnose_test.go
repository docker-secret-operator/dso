package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runDiagnose(t *testing.T, body string, args ...string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "rotations.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := NewDiagnoseCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"delivery"}, append(args, "--state-dir", dir)...))
	err := cmd.Execute()
	if err == nil {
		return out.String(), 0
	}
	return out.String(), exitCodeFor(err)
}

func TestDiagnoseDelivery_ExitCodesAndJSON(t *testing.T) {
	cases := []struct {
		name, body, status string
		code               int
	}{
		{"verified", `{"a":{"service_id":"web","status":"completed","delivery_verified":true,"delivered_versions":["h"]}}`, "delivered_verified", 0},
		{"reported", `{"a":{"service_id":"web","status":"completed"}}`, "reported_unverified", exitDeliveryNotVerified},
		{"pending", `{"a":{"service_id":"web","status":"in_progress"}}`, "pending", exitDeliveryNotVerified},
		{"unknown", "", "unknown", exitDeliveryNotVerified},
		{"failed", `{"a":{"service_id":"web","status":"rollback_required"}}`, "failed", exitDeliveryFailed},
		{"blocked", `{"a":{"service_id":"web","status":"critical_error"}}`, "blocked", exitDeliveryFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, code := runDiagnose(t, c.body, "web", "--json")
			if code != c.code {
				t.Fatalf("exit %d, want %d\n%s", code, c.code, out)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("not JSON: %v\n%s", err, out)
			}
			if doc["delivery_status"] != c.status || doc["service"] != "web" {
				t.Fatalf("doc: %v", doc)
			}
		})
	}
}

func TestDiagnoseDelivery_TextUsageAndNoLeak(t *testing.T) {
	out, code := runDiagnose(t, `{"a":{"service_id":"web","status":"completed","secret_value":"hunter2-SECRET"}}`, "web")
	if code != exitDeliveryNotVerified || !strings.Contains(out, "reported_unverified") || strings.Contains(out, "hunter2-SECRET") {
		t.Fatalf("text: %d\n%s", code, out)
	}
	if _, code := runDiagnose(t, "", "../etc", "--json"); code != 1 {
		t.Fatalf("invalid service should exit 1, got %d", code)
	}
	if _, code := runDiagnose(t, ""); code != 1 {
		t.Fatalf("missing arg should exit 1, got %d", code)
	}
}

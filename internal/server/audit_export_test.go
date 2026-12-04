package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

func exportReq(s *RESTServer) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/audit/export", nil)
	req.Header.Set("Authorization", "Bearer "+hardeningToken)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestAuditExport_DisabledIs503AndAnonymousIs401(t *testing.T) {
	audit.SetDurable(nil)
	s := newWebUIServer(t, hardeningToken)
	if w := exportReq(s); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no sink: %d", w.Code)
	}
	anon := httptest.NewRecorder()
	s.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/audit/export", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", anon.Code)
	}
}

func TestAuditExport_StreamsVerifiedChainAndRefusesTamper(t *testing.T) {
	p := privateLedgerPath(t)
	_ = audit.InitializeLedger(p) // explicit initialization (H2-C-R2)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	_ = d.Append("manual_rotation_triggered", "token:ab12cd34", "", "db", "", "success")
	_ = d.Append("auth_login", "operator", "", "", "", "failure")
	s := newWebUIServer(t, hardeningToken)

	w := exportReq(s)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("export: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if lines := strings.Count(strings.TrimSpace(w.Body.String()), "\n") + 1; lines != 2 {
		t.Fatalf("lines = %d", lines)
	}

	b, _ := os.ReadFile(p)
	_ = os.WriteFile(p, []byte(strings.Replace(string(b), `"status":"success"`, `"status":"failure"`, 1)), 0o600)
	w = exportReq(s)
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "manual_rotation") {
		t.Fatalf("tampered export must be refused without content: %d %q", w.Code, w.Body.String())
	}
}

func TestAuditStatus_ReportsSinkAndFailuresWithoutVerifying(t *testing.T) {
	audit.SetDurable(nil)
	s := newWebUIServer(t, hardeningToken)
	get := func() map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/api/audit/status", nil)
		req.Header.Set("Authorization", "Bearer "+hardeningToken)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("status: %d", w.Code)
		}
		var m map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := get(); m["durable_enabled"] != false {
		t.Fatalf("no sink: %v", m)
	}
	p := privateLedgerPath(t)
	_ = audit.InitializeLedger(p) // explicit initialization (H2-C-R2)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	// A corrupt file must NOT change this cheap status (it never verifies).
	_ = os.WriteFile(p, []byte("garbage\n"), 0o600)
	if m := get(); m["durable_enabled"] != true {
		t.Fatalf("sink installed: %v", m)
	}
	anon := httptest.NewRecorder()
	s.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/audit/status", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", anon.Code)
	}
}

func TestAuditVerify_OutcomesAndAuth(t *testing.T) {
	audit.SetDurable(nil)
	s := newWebUIServer(t, hardeningToken)

	verifyCall := func() map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/api/audit/verify", nil)
		req.Header.Set("Authorization", "Bearer "+hardeningToken)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("verify code = %d", w.Code)
		}
		var m map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// 1. When sink is disabled -> unavailable
	if m := verifyCall(); m["status"] != "unavailable" {
		t.Fatalf("expected unavailable, got: %v", m)
	}

	// 2. Anonymous access is 401
	anon := httptest.NewRecorder()
	s.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/audit/verify", nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anonymous verify, got %d", anon.Code)
	}

	// 3. When sink is enabled with valid chain -> verified
	p := privateLedgerPath(t)
	_ = audit.InitializeLedger(p) // explicit initialization (H2-C-R2)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	_ = d.Append("manual_rotation_triggered", "token:ab12cd34", "", "db", "", "success")
	_ = d.Append("auth_login", "operator", "", "", "", "success")

	m := verifyCall()
	if m["status"] != "verified" || m["record_count"].(float64) != 2 || m["tip_seq"].(float64) != 2 {
		t.Fatalf("expected verified 2 records, got: %v", m)
	}

	// 4. Tampered file -> integrity_failure
	b, _ := os.ReadFile(p)
	_ = os.WriteFile(p, []byte(strings.Replace(string(b), `"status":"success"`, `"status":"failure"`, 1)), 0o600)
	mTampered := verifyCall()
	if mTampered["status"] != "integrity_failure" {
		t.Fatalf("expected integrity_failure, got: %v", mTampered)
	}
}

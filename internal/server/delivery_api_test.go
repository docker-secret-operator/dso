package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/deliverydiag"
)

func getDelivery(t *testing.T, s *RESTServer, path string) (deliverydiag.Report, int, string) {
	t.Helper()
	w := do(s, "GET", path, map[string]string{"Authorization": "Bearer tok"})
	var rep deliverydiag.Report
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
			t.Fatalf("not JSON: %v", err)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("headers: %v", w.Header())
		}
	}
	return rep, w.Code, w.Body.String()
}

func TestDelivery_States(t *testing.T) {
	s, _ := recoveryServer(t, `{"a":{"service_id":"web","secret_name":"db","status":"completed","secret_version":"k:1:7","delivery_verified":true,"delivered_versions":["h"]},"b":{"service_id":"jobs","status":"critical_error"}}`)
	if r, c, _ := getDelivery(t, s, "/api/delivery/web"); c != 200 || r.Status != deliverydiag.StatusVerified || r.Latest == nil || r.Latest.AttemptedVersion != "k:1:7" {
		t.Fatalf("verified: %d %+v", c, r)
	}
	if r, _, _ := getDelivery(t, s, "/api/delivery/jobs"); r.Status != deliverydiag.StatusBlocked || !r.Blocked {
		t.Fatalf("blocked: %+v", r)
	}
	if r, _, _ := getDelivery(t, s, "/api/delivery/never-seen"); r.Status != deliverydiag.StatusUnknown {
		t.Fatalf("unknown service: %+v", r)
	}
}

func TestDelivery_UnknownWhenNoJournal(t *testing.T) {
	s, _ := recoveryServer(t, "")
	if r, c, _ := getDelivery(t, s, "/api/delivery/web"); c != 200 || r.Status != deliverydiag.StatusUnknown {
		t.Fatalf("%d %+v", c, r)
	}
}

func TestDelivery_MissingOrInvalidService(t *testing.T) {
	s, _ := recoveryServer(t, "")
	if _, c, _ := getDelivery(t, s, "/api/delivery/"); c != http.StatusNotFound {
		t.Fatalf("empty service: %d", c)
	}
	for _, p := range []string{"/api/delivery/a%2Fb", "/api/delivery/..", "/api/delivery/-x", "/api/delivery/a%20b"} {
		if _, c, _ := getDelivery(t, s, p); c != http.StatusBadRequest && c != http.StatusNotFound {
			t.Errorf("%s: %d", p, c)
		}
	}
}

func TestDelivery_AuthAndMethods(t *testing.T) {
	s, _ := recoveryServer(t, "")
	if w := do(s, "GET", "/api/delivery/web", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if w := do(s, "GET", "/api/delivery/web", map[string]string{"Authorization": "Bearer wrong"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: %d", w.Code)
	}
	if w := do(s, "GET", "/api/delivery/web", nil, login(t, s)); w.Code != 200 {
		t.Fatalf("cookie: %d", w.Code)
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		w := do(s, m, "/api/delivery/web", map[string]string{"Authorization": "Bearer tok"})
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d Allow=%q", m, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestDelivery_NoSecretsNoPathsAndReadOnly(t *testing.T) {
	body := `{"a":{"service_id":"web","status":"completed","secret_value":"hunter2-SECRET","error_message":"hunter2-SECRET"}}`
	s, dir := recoveryServer(t, body)
	_, _, out := getDelivery(t, s, "/api/delivery/web")
	if strings.Contains(out, "hunter2-SECRET") || strings.Contains(out, dir) {
		t.Fatalf("leak: %s", out)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "rotations.json"))
	if ents, _ := os.ReadDir(dir); string(got) != body || len(ents) != 1 {
		t.Fatal("state dir modified")
	}
}

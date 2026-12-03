package server

import (
	"encoding/json"
	"github.com/docker-secret-operator/dso/internal/audit"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/agent"
)

// readyServer is fully wired (required deps present, healthy journal dir).
func readyServer(t *testing.T) (*RESTServer, string) {
	t.Helper()
	s, dir := recoveryServer(t, "")
	s.TriggerEngine = &fakeRotationEngine{}
	installReadyAudit(t) // durable audit is a required readiness dependency
	return s, dir
}

// installReadyAudit installs a real durable sink in a private directory for the test.
func installReadyAudit(t *testing.T) {
	t.Helper()
	ledger := privateLedgerPath(t)
	_ = audit.InitializeLedger(ledger) // explicit initialization (H2-C-R2)
	d, err := audit.OpenDurable(ledger)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
}

type readyBody struct {
	Status   string            `json:"status"`
	Checks   map[string]string `json:"checks"`
	Optional map[string]string `json:"optional"`
}

func readyz(t *testing.T, s *RESTServer, method string) (readyBody, int, string) {
	t.Helper()
	w := do(s, method, "/readyz", nil) // anonymous on purpose: probes carry no credential
	var b readyBody
	if method == "GET" {
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("headers: %v", w.Header())
		}
	}
	return b, w.Code, w.Body.String()
}

func TestReadyz_Ready(t *testing.T) {
	s, _ := readyServer(t)
	b, code, _ := readyz(t, s, "GET")
	if code != 200 || b.Status != "ready" {
		t.Fatalf("%d %+v", code, b)
	}
	for k, v := range b.Checks {
		if v != "ok" {
			t.Errorf("check %s = %s", k, v)
		}
	}
}

func TestReadyz_NotReady_BareServer(t *testing.T) {
	s := &RESTServer{}
	w := do(s, "GET", "/readyz", nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("bare server: %d", w.Code)
	}
	var b readyBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if b.Status != "not_ready" || b.Checks["config"] != "unavailable" || b.Checks["secret_cache"] != "unavailable" || b.Checks["rotation_engine"] != "unavailable" {
		t.Fatalf("%+v", b)
	}
}

func TestReadyz_PartiallyInitialised_EachRequiredDependency(t *testing.T) {
	for name, mutate := range map[string]func(*RESTServer){
		"config":          func(s *RESTServer) { s.Config = nil },
		"secret_cache":    func(s *RESTServer) { s.Cache = nil },
		"rotation_engine": func(s *RESTServer) { s.TriggerEngine = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := readyServer(t)
			mutate(s)
			b, code, _ := readyz(t, s, "GET")
			if code != http.StatusServiceUnavailable || b.Status != "not_ready" || b.Checks[name] != "unavailable" {
				t.Fatalf("%d %+v", code, b)
			}
			for k, v := range b.Checks {
				if k != name && v != "ok" {
					t.Errorf("unrelated check %s = %s", k, v)
				}
			}
		})
	}
}

func TestReadyz_TypedNilEngineIsNotReady(t *testing.T) {
	s, _ := readyServer(t)
	var typedNil *agent.TriggerEngine
	s.TriggerEngine = typedNil
	if _, code, _ := readyz(t, s, "GET"); code != http.StatusServiceUnavailable {
		t.Fatalf("typed-nil engine must be not ready, got %d", code)
	}
}

func TestReadyz_OptionalDependencyUnavailableStaysReady(t *testing.T) {
	s, _ := readyServer(t) // Reloader nil
	b, code, _ := readyz(t, s, "GET")
	if code != 200 || b.Optional["container_watcher"] != "unavailable" || b.Checks["durable_audit"] != "ok" {
		t.Fatalf("%d %+v", code, b)
	}
	if _, in := b.Optional["durable_audit"]; in {
		t.Fatal("durable_audit is required, not optional")
	}
}

func TestReadyz_NotReadyWithoutDurableAuditOwnership(t *testing.T) {
	s, _ := readyServer(t)
	audit.SetDurable(nil) // the sink is gone (for example closed)
	b, code, _ := readyz(t, s, "GET")
	if code != 503 || b.Status != "not_ready" || b.Checks["durable_audit"] == "ok" {
		t.Fatalf("%d %+v", code, b)
	}
}

func TestReadyz_Journal(t *testing.T) {
	cases := map[string]struct {
		body string
		code int
	}{
		"absent":  {"", 200},
		"healthy": {`{"a":{"service_id":"web","status":"completed"}}`, 200},
		"critical_error_is_per_service_not_unready": {`{"a":{"service_id":"web","status":"critical_error"}}`, 200},
		"corrupt": {`{nope`, 503},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := recoveryServer(t, c.body)
			s.TriggerEngine = &fakeRotationEngine{}
			installReadyAudit(t)
			b, code, _ := readyz(t, s, "GET")
			if code != c.code {
				t.Fatalf("%d, want %d: %+v", code, c.code, b)
			}
			if c.code == 503 && b.Checks["rotation_journal"] != "failed" {
				t.Fatalf("%+v", b)
			}
		})
	}
	t.Run("missing state dir", func(t *testing.T) {
		s, dir := readyServer(t)
		s.RecoveryStateDir = filepath.Join(dir, "nope")
		if _, code, _ := readyz(t, s, "GET"); code != 200 {
			t.Fatalf("missing state dir should not make DSO unready, got %d", code)
		}
	})
}

func TestReadyz_JournalProbeIsCached(t *testing.T) {
	s, dir := readyServer(t)
	if _, code, _ := readyz(t, s, "GET"); code != 200 {
		t.Fatal("setup")
	}
	if err := os.WriteFile(filepath.Join(dir, "rotations.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, code, _ := readyz(t, s, "GET"); code != 200 {
		t.Fatalf("second call within TTL must reuse the cached probe, got %d", code)
	}
}

func TestReadyz_PublicAuthPolicyMatchesHealth(t *testing.T) {
	s := newWebUIServer(t, "0123456789abcdef-token")
	s.TriggerEngine = &fakeRotationEngine{}
	s.RecoveryStateDir = t.TempDir()
	installReadyAudit(t)
	if w := do(s, "GET", "/readyz", nil); w.Code != 200 {
		t.Fatalf("anonymous /readyz with auth enabled = %d (must match /health: public)", w.Code)
	}
	if w := do(s, "GET", "/health", nil); w.Code != 200 {
		t.Fatalf("/health = %d", w.Code)
	}
}

func TestReadyz_HEADAndMethods(t *testing.T) {
	s, _ := readyServer(t)
	if code, n, _ := realHead(t, s, "/readyz", nil); code != 200 || n != 0 {
		t.Fatalf("HEAD: %d body bytes=%d", code, n)
	}
	if code, _, _ := realHead(t, &RESTServer{}, "/readyz", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("HEAD must carry the readiness code, got %d", code)
	}
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		w := do(s, m, "/readyz", nil)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d Allow=%q", m, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestReadyz_NoLeakageAndNoMutation(t *testing.T) {
	body := `{"a":{"service_id":"web-secret-svc","secret_name":"db-pass","status":"critical_error","secret_value":"hunter2-SECRET","error_message":"hunter2-SECRET"}}`
	s, dir := recoveryServer(t, body)
	s.TriggerEngine = &fakeRotationEngine{}
	_, _, out := readyz(t, s, "GET")
	for _, bad := range []string{dir, "hunter2-SECRET", "web-secret-svc", "db-pass", "/var/lib", "journal_path", "state_dir"} {
		if strings.Contains(out, bad) {
			t.Fatalf("response leaked %q: %s", bad, out)
		}
	}
	got, _ := os.ReadFile(filepath.Join(dir, "rotations.json"))
	if ents, _ := os.ReadDir(dir); string(got) != body || len(ents) != 1 {
		t.Fatal("readiness modified the state directory")
	}
}

// realHead issues HEAD through a real net/http server: ResponseRecorder does not
// strip HEAD bodies the way the server does, so it cannot prove HEAD behaviour.
func realHead(t *testing.T, s *RESTServer, path string, hdr map[string]string) (code, bodyBytes int, cacheControl string) {
	t.Helper()
	srv := httptest.NewServer(s)
	defer srv.Close()
	req, err := http.NewRequest(http.MethodHead, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	n, _ := io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, int(n), resp.Header.Get("Cache-Control")
}

// HEAD behaviour for the read-only diagnostics routes whose Allow header
// advertises it.
func TestRecoveryAndDelivery_HEAD(t *testing.T) {
	s, _ := recoveryServer(t, `{"a":{"service_id":"web","status":"completed"}}`)
	hdr := map[string]string{"Authorization": "Bearer tok"}
	for _, p := range []string{"/api/recovery", "/api/delivery/web"} {
		if code, n, cc := realHead(t, s, p, hdr); code != 200 || n != 0 || cc != "no-store" {
			t.Errorf("HEAD %s: %d bytes=%d cc=%q", p, code, n, cc)
		}
		if code, _, _ := realHead(t, s, p, nil); code != http.StatusUnauthorized {
			t.Errorf("anonymous HEAD %s = %d", p, code)
		}
	}
}

// /readyz, /api/recovery and /api/delivery must all inspect the SAME journal
// directory (RecoveryStateDir, wired from the engine's real state dir in
// production), never an assumed default. A non-default dir holding a corrupt
// journal must be seen by all three.
func TestJournalViews_ShareOneNonDefaultStateDir(t *testing.T) {
	s, dir := recoveryServer(t, `{nope`)
	s.TriggerEngine = &fakeRotationEngine{}
	if dir == "/var/lib/dso/state" {
		t.Fatal("test must use a non-default directory")
	}
	if b, code, _ := readyz(t, s, "GET"); code != http.StatusServiceUnavailable || b.Checks["rotation_journal"] != "failed" {
		t.Fatalf("readyz did not inspect the configured dir: %d %+v", code, b)
	}
	if out, _ := getRecovery(t, s); out.Journal != "corrupt" {
		t.Fatalf("recovery did not inspect the configured dir: %+v", out)
	}
	if r, _, _ := getDelivery(t, s, "/api/delivery/web"); r.JournalState != "corrupt" {
		t.Fatalf("delivery did not inspect the configured dir: %+v", r)
	}
}

func TestReadyz_BrokenDurableAuditSinkIsNotReady_AndStatusSaysWhy(t *testing.T) {
	s, _ := readyServer(t)
	orig := durableStatusFn
	t.Cleanup(func() { durableStatusFn = orig })
	// installed and owned, but permanently broken
	durableStatusFn = func() audit.DurableStatus {
		return audit.DurableStatus{Enabled: true, Owned: true, Healthy: false, BrokenReason: "rollback refused: descriptor is not the owned ledger"}
	}
	b, code, _ := readyz(t, s, "GET")
	if code != 503 || b.Status != "not_ready" || b.Checks["durable_audit"] != "failed" {
		t.Fatalf("%d %+v", code, b)
	}
}

func TestAuditStatus_ExposesOwnedHealthyAndBrokenReason(t *testing.T) {
	s := newWebUIServer(t, "")
	c := login(t, s)
	orig := durableStatusFn
	t.Cleanup(func() { durableStatusFn = orig })
	check := func(st audit.DurableStatus, wantHealthy, wantBroken bool) {
		durableStatusFn = func() audit.DurableStatus { return st }
		_, m := getJSON(t, s, "/api/audit/status", c, nil)
		if m["healthy"] != wantHealthy || m["broken"] != wantBroken || m["durable_enabled"] != st.Enabled || m["owned"] != st.Owned {
			t.Fatalf("%+v -> %v", st, m)
		}
		if reason, _ := m["broken_reason"].(string); reason != st.BrokenReason {
			t.Fatalf("reason %q, want %q", reason, st.BrokenReason)
		}
	}
	check(audit.DurableStatus{Enabled: true, Owned: true, Healthy: true}, true, false)
	check(audit.DurableStatus{Enabled: true, Owned: true, BrokenReason: "truncate: input/output error"}, false, true)
	check(audit.DurableStatus{}, false, false)
}

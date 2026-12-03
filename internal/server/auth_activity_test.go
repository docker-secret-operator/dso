package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// privateLedgerPath returns a ledger path inside a private 0700 directory (the writer refuses
// group/other-writable state directories, and t.TempDir() itself may be one).
func privateLedgerPath(t *testing.T) string {
	t.Helper()
	dd := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dd, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dd, "audit.jsonl")
}

// installLedger points the process-wide durable audit sink at a fresh ledger for one test.
func installLedger(t *testing.T) (*audit.DurableSink, string) {
	t.Helper()
	dd := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dd, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dd, "audit.ndjson")
	_ = audit.InitializeLedger(p) // explicit initialization (H2-C-R2)
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	return d, p
}

func activity(t *testing.T, s *RESTServer, query string, c *http.Cookie) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	w, m := getJSON(t, s, "/api/audit/auth-activity"+query, c, nil)
	return w, m
}

func TestAuthActivity_RequiresAuthentication(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	installLedger(t)
	if w, _ := activity(t, s, "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", w.Code)
	}
	// a bearer caller is authorized exactly like the export endpoint
	if w, _ := getJSON(t, s, "/api/audit/auth-activity", nil, map[string]string{"Authorization": "Bearer " + policyTestToken}); w.Code != http.StatusOK {
		t.Fatalf("bearer = %d", w.Code)
	}
	if w, _ := getJSON(t, s, "/api/audit/auth-activity", nil, map[string]string{"Authorization": "Bearer wrong"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d", w.Code)
	}
}

func TestAuthActivity_RejectsUnsafeMethods(t *testing.T) {
	s := newWebUIServer(t, "")
	installLedger(t)
	c := login(t, s)
	w := do(s, http.MethodPost, "/api/audit/auth-activity", map[string]string{"Origin": "http://example.com"}, c)
	if w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusForbidden {
		t.Fatalf("POST = %d", w.Code)
	}
}

func TestAuthActivity_DurableAuditDisabledIs503(t *testing.T) {
	s := newWebUIServer(t, "")
	audit.SetDurable(nil)
	c := login(t, s)
	if w, _ := activity(t, s, "", c); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("= %d", w.Code)
	}
}

func TestAuthActivity_FreshLedgerShowsOnlyTheLoginThatCreatedTheSession(t *testing.T) {
	s := newWebUIServer(t, "")
	installLedger(t)
	c := login(t, s) // the login is itself an audited event
	w, m := activity(t, s, "", c)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	evs := m["events"].([]any)
	if len(evs) != 1 || evs[0].(map[string]any)["event"] != "auth_login" || m["has_more"] != false {
		t.Fatalf("%v", m)
	}
}

func TestAuthActivity_RealLoginsAndRevocationsAppearAndAreRedacted(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	installLedger(t)
	c := login(t, s)
	// a failed login, a second session, and a revocation: all through the real handlers
	do(s, http.MethodPost, "/api/auth/login", nil) // body "{}" -> failure
	c2 := login(t, s)
	do(s, http.MethodPost, "/api/sessions/revoke-others", map[string]string{"Origin": "http://example.com"}, c2)
	w, m := activity(t, s, "?limit=50", c2)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, bad := range []string{`"hash"`, "prev_hash", c.Value, c2.Value, policyTestToken, testPassword, "provider", "secret_name", "container"} {
		if strings.Contains(body, bad) {
			t.Fatalf("%q leaked: %s", bad, body)
		}
	}
	evs := m["events"].([]any)
	var names []string
	for _, e := range evs {
		names = append(names, e.(map[string]any)["event"].(string)+":"+e.(map[string]any)["status"].(string))
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"auth_login:success", "auth_login:failure", "sessions_revoke_others:success"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in %s", want, joined)
		}
	}
	if len(evs) < 4 || evs[0].(map[string]any)["seq"].(float64) <= evs[1].(map[string]any)["seq"].(float64) {
		t.Fatalf("not newest first: %s", joined)
	}
}

// TestEmergencyAccessRemoval_RevokesEveryoneIncludingTheCaller is H2-D.5: unlike revoke-others, the caller's
// own session must not survive.
func TestEmergencyAccessRemoval_RevokesEveryoneIncludingTheCaller(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	installLedger(t)
	c1 := login(t, s)
	c2 := login(t, s)

	w := do(s, http.MethodPost, "/api/sessions/emergency-revoke", map[string]string{"Origin": "http://example.com"}, c1)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var body struct {
		Status  string `json:"status"`
		Revoked int    `json:"revoked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Status != "ok" || body.Revoked != 2 {
		t.Fatalf("got %+v err=%v, want status=ok revoked=2", body, err)
	}

	// OD-D46: this is session revocation only. The bearer credential is a separate, long-lived credential of the
	// same operator and keeps working; a later login succeeds.
	if bw := do(s, http.MethodGet, "/api/secrets", map[string]string{"Authorization": "Bearer " + policyTestToken}); bw.Code != http.StatusOK {
		t.Fatalf("bearer after emergency revoke = %d", bw.Code)
	}

	// Both sessions, the caller's own included, must now be invalid.
	for _, c := range []*http.Cookie{c1, c2} {
		if sw := do(s, http.MethodGet, "/api/auth/session", nil, c); sw.Code != http.StatusUnauthorized {
			t.Fatalf("session %s must be revoked, got %d", c.Value, sw.Code)
		}
	}

	w2, m := activity(t, s, "?limit=10", login(t, s))
	if w2.Code != http.StatusOK {
		t.Fatalf("%d %s", w2.Code, w2.Body.String())
	}
	var names []string
	for _, e := range m["events"].([]any) {
		ev := e.(map[string]any)
		names = append(names, ev["event"].(string)+":"+ev["status"].(string))
	}
	if !strings.Contains(strings.Join(names, ","), "emergency_access_removal:success") {
		t.Fatalf("missing emergency_access_removal:success in %v", names)
	}
}

func TestAuthActivity_ParameterValidation(t *testing.T) {
	s := newWebUIServer(t, "")
	installLedger(t)
	c := login(t, s)
	for q, want := range map[string]int{
		"?limit=0":                         400,
		"?limit=-1":                        400,
		"?limit=101":                       400,
		"?limit=abc":                       400,
		"?limit=1.5":                       400,
		"?limit=99999999999999999999":      400,
		"?before_seq=0":                    400,
		"?before_seq=-3":                   400,
		"?before_seq=abc":                  400,
		"?before_seq=":                     400,
		"?before_seq=18446744073709551616": 400,
		"?limit=100":                       200,
		"?limit=1&before_seq=5":            200,
		"":                                 200,
	} {
		if w, _ := activity(t, s, q, c); w.Code != want {
			t.Errorf("%q = %d, want %d (%s)", q, w.Code, want, strings.TrimSpace(w.Body.String()))
		}
	}
}

func TestAuthActivity_PaginationOverTheWire(t *testing.T) {
	s := newWebUIServer(t, "")
	d, _ := installLedger(t)
	for i := 0; i < 23; i++ {
		_ = d.Append("auth_login", "webui:user:operator", "", "", "", "success")
		_ = d.Append("manual_rotation_triggered", "webui:user:operator", "aws", "db", "", "success") // never listed
	}
	c := login(t, s)
	var seqs []int
	q := "?limit=10"
	for pages := 0; pages < 10; pages++ {
		w, m := activity(t, s, q, c)
		if w.Code != 200 {
			t.Fatalf("%d", w.Code)
		}
		for _, e := range m["events"].([]any) {
			seqs = append(seqs, int(e.(map[string]any)["seq"].(float64)))
		}
		if m["has_more"] != true {
			break
		}
		q = "?limit=10&before_seq=" + strconv.Itoa(int(m["next_before_seq"].(float64)))
	}
	if len(seqs) != 24 { // 23 seeded + the login that created this session
		t.Fatalf("got %d events, want 24: %v", len(seqs), seqs)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] >= seqs[i-1] {
			t.Fatalf("not strictly descending: %v", seqs)
		}
	}
}

func TestAuthActivity_ChainFailureIs500WithoutDetail(t *testing.T) {
	s := newWebUIServer(t, "")
	d, p := installLedger(t)
	for i := 0; i < 5; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	c := login(t, s)
	if w, _ := activity(t, s, "", c); w.Code != 200 {
		t.Fatalf("baseline %d", w.Code)
	}
	data, _ := os.ReadFile(p)
	data[len(data)-20] ^= 0x01 // corrupt the last record
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	w, _ := activity(t, s, "", c)
	if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != "Audit chain verification failed" {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	for _, leak := range []string{"seq", "hash", p} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("error body leaks %q", leak)
		}
	}
}

func TestAuthActivity_ConcurrentRequests(t *testing.T) {
	s := newWebUIServer(t, "")
	d, _ := installLedger(t)
	for i := 0; i < 50; i++ {
		_ = d.Append("auth_login", "u", "", "", "", "success")
	}
	c := login(t, s)
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				req := httptest.NewRequest(http.MethodGet, "/api/audit/auth-activity?limit=10", nil)
				req.RemoteAddr = "192.0.2.10:1234"
				req.AddCookie(c)
				w := httptest.NewRecorder()
				s.ServeHTTP(w, req)
				if w.Code != 200 {
					errs <- w.Body.String()
					return
				}
				var m map[string]any
				if json.Unmarshal(w.Body.Bytes(), &m) != nil || len(m["events"].([]any)) != 10 {
					errs <- "bad body " + w.Body.String()
					return
				}
				_ = d.Append("auth_logout", "u", "", "", "", "success")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func TestAuthActivity_LargeLedgerStaysBounded(t *testing.T) {
	s := newWebUIServer(t, "")
	d, p := installLedger(t)
	for i := 0; i < 30000; i++ {
		ev := "manual_rotation_triggered"
		if i%50 == 0 {
			ev = "auth_login"
		}
		_ = d.Append(ev, "u", "", "", "", "success")
	}
	c := login(t, s)
	fi, _ := os.Stat(p)
	w, m := activity(t, s, "?limit=100", c)
	if w.Code != 200 || len(m["events"].([]any)) != 100 {
		t.Fatalf("%d %d", w.Code, len(m["events"].([]any)))
	}
	if w.Body.Len() > 32<<10 {
		t.Fatalf("response is %d bytes for a %d byte ledger: not bounded", w.Body.Len(), fi.Size())
	}
}

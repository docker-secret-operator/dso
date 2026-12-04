package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/webuiauth"
)

const policyTestToken = "policy-test-bearer-token-do-not-leak-0123456789"

func getJSON(t *testing.T, s *RESTServer, path string, cookie *http.Cookie, hdr map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "192.0.2.10:1234"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w, m
}

func TestAuthPolicy_RequiresAuthentication(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	if w, _ := getJSON(t, s, "/api/auth/policy", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", w.Code)
	}
}

func TestAuthPolicy_ReportsEnforcedPolicy_AndNeverTheToken(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	c := login(t, s)
	w, m := getJSON(t, s, "/api/auth/policy", c, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), policyTestToken) || strings.Contains(w.Body.String(), c.Value) {
		t.Fatalf("response leaks a credential: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("policy must not be cached")
	}
	webui := m["webui"].(map[string]any)
	p := s.WebUIAuth.Policy()
	if int(webui["idle_timeout_seconds"].(float64)) != int(p.IdleTimeout.Seconds()) ||
		int(webui["max_lifetime_seconds"].(float64)) != int(p.MaxLifetime.Seconds()) ||
		int(webui["session_capacity"].(float64)) != webuiauth.MaxConcurrentSessions ||
		webui["cookie_http_only"] != true || webui["cookie_same_site"] != "Strict" || webui["cookie_secure"] != false ||
		int(webui["active_sessions"].(float64)) != 1 || webui["cookie_name"] != webuiauth.CookieName {
		t.Fatalf("webui policy wrong: %v", webui)
	}
	api := m["api"].(map[string]any)
	if api["token_configured"] != true || api["token_fingerprint"] != tokenFingerprint(policyTestToken) {
		t.Fatalf("api auth wrong: %v", api)
	}
	if m["server_time"] == "" || m["server_time"] == nil {
		t.Fatal("server_time missing")
	}
}

func TestAuthPolicy_NoTokenConfigured(t *testing.T) {
	s := newWebUIServer(t, "")
	c := login(t, s)
	_, m := getJSON(t, s, "/api/auth/policy", c, nil)
	api := m["api"].(map[string]any)
	if api["token_configured"] != false {
		t.Fatalf("token reported configured: %v", api)
	}
	if _, has := api["token_fingerprint"]; has {
		t.Fatalf("fingerprint present without a token: %v", api)
	}
}

func TestAuthPolicy_BearerCallerSeesPolicyWithoutLeakingToken(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	w, m := getJSON(t, s, "/api/auth/policy", nil, map[string]string{"Authorization": "Bearer " + policyTestToken})
	if w.Code != http.StatusOK {
		t.Fatalf("bearer = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), policyTestToken) {
		t.Fatal("token leaked to bearer caller")
	}
	if m["api"].(map[string]any)["token_configured"] != true {
		t.Fatal("api state wrong")
	}
}

func TestAuthPolicy_RejectsUnsafeMethods(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	c := login(t, s)
	w := do(s, http.MethodPost, "/api/auth/policy", map[string]string{"Origin": "http://example.com"}, c)
	if w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusForbidden {
		t.Fatalf("POST = %d, want 405/403", w.Code)
	}
}

func TestSessionsList_ExposesClientInfoExpiryAndNeverTheToken(t *testing.T) {
	s := newWebUIServer(t, "")
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"`+testOperator+`","password":"`+testPassword+`"}`))
	req.RemoteAddr = "198.51.100.23:4444"
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Chrome/130.0 Safari/537.36")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var c *http.Cookie
	for _, ck := range w.Result().Cookies() {
		if ck.Name == webuiauth.CookieName {
			c = ck
		}
	}
	if c == nil {
		t.Fatal("no cookie")
	}
	rec, _ := getJSON(t, s, "/api/sessions", c, nil)
	if strings.Contains(rec.Body.String(), c.Value) {
		t.Fatalf("session token in the sessions response: %s", rec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list %v err %v", list, err)
	}
	e := list[0]
	if e["current"] != true || e["status"] != "active" || e["client_ip"] != "198.51.100.23" ||
		!strings.Contains(e["user_agent"].(string), "Chrome/130.0") || e["idle_expires_at"] == "" || e["absolute_expires_at"] == nil {
		t.Fatalf("entry wrong: %v", e)
	}
}

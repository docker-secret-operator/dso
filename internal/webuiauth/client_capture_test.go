package webuiauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newCaptureManager(t *testing.T) *Manager {
	t.Helper()
	hash, err := HashPassword("pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	return NewManager("op", hash, 10*time.Minute)
}

func loginReq(ua, remote, xff string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r.RemoteAddr = remote
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func TestLoginFromRequest_CapturesSanitizedUserAgentAndPeerIP(t *testing.T) {
	m := newCaptureManager(t)
	sess, err := m.LoginFromRequest(loginReq("Mozilla/5.0\x00\x1b[31m (X11; Linux) Firefox/130.0", "198.51.100.7:5555", ""), "op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(sess.UserAgent, "\x00\x1b") {
		t.Fatalf("control characters survived: %q", sess.UserAgent)
	}
	if !strings.Contains(sess.UserAgent, "Firefox/130.0") {
		t.Fatalf("user agent lost: %q", sess.UserAgent)
	}
	if sess.ClientIP != "198.51.100.7" {
		t.Fatalf("client ip = %q", sess.ClientIP)
	}
}

func TestLoginFromRequest_UserAgentIsBounded(t *testing.T) {
	m := newCaptureManager(t)
	sess, err := m.LoginFromRequest(loginReq(strings.Repeat("é", 1000), "198.51.100.7:1", ""), "op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.UserAgent) > maxUserAgentLen {
		t.Fatalf("user agent not bounded: %d bytes", len(sess.UserAgent))
	}
}

func TestClientIP_ForwardedForIsIgnoredUnlessThePeerIsATrustedProxy(t *testing.T) {
	m := newCaptureManager(t)
	// untrusted peer: a spoofed header must not be recorded
	sess, err := m.LoginFromRequest(loginReq("ua", "198.51.100.7:1", "203.0.113.99"), "op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.ClientIP != "198.51.100.7" {
		t.Fatalf("spoofed X-Forwarded-For was recorded: %q", sess.ClientIP)
	}
	// trusted proxy: the real client behind it is recorded
	if err := m.SetTrustedProxies([]string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	sess, err = m.LoginFromRequest(loginReq("ua", "10.0.0.5:1", "203.0.113.99"), "op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.ClientIP != "203.0.113.99" {
		t.Fatalf("client behind a trusted proxy = %q", sess.ClientIP)
	}
}

func TestLogin_WithoutARequestStoresNoClientData(t *testing.T) {
	m := newCaptureManager(t)
	sess, err := m.Login("op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.UserAgent != "" || sess.ClientIP != "" {
		t.Fatalf("unexpected client data: %q %q", sess.UserAgent, sess.ClientIP)
	}
}

func TestValidIP_RejectsNonAddresses(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.9": "203.0.113.9", "::1": "::1", "not-an-ip": "", "": "", "1.2.3.4; DROP": ""} {
		if got := validIP(in); got != want {
			t.Errorf("validIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSnapshots_ExpiryTimesStatusAndNoToken(t *testing.T) {
	m := newCaptureManager(t)
	m.SetMaxLifetime(time.Hour)
	now := time.Now()
	m.now = func() time.Time { return now }
	sess, err := m.LoginFromRequest(loginReq("ua-one", "198.51.100.7:1", ""), "op", "pw-for-capture-test-1")
	if err != nil {
		t.Fatal(err)
	}
	snaps := m.Snapshots()
	if len(snaps) != 1 {
		t.Fatalf("got %d snapshots", len(snaps))
	}
	sn := snaps[0]
	if sn.ID != SessionID(sess.Token) || strings.Contains(sn.ID, sess.Token) {
		t.Fatalf("id %q must be the opaque id, not the token", sn.ID)
	}
	if !sn.IdleExpiresAt.Equal(now.Add(10*time.Minute)) || !sn.AbsoluteExpiresAt.Equal(now.Add(time.Hour)) || sn.Expired {
		t.Fatalf("expiry wrong: %+v", sn)
	}
	now = now.Add(11 * time.Minute) // idle-expired but still held until next use
	if sn := m.Snapshots()[0]; !sn.Expired {
		t.Fatalf("idle-expired session reported active: %+v", sn)
	}
	// reading snapshots never refreshes timers or removes anything
	if len(m.Snapshots()) != 1 {
		t.Fatal("snapshot removed a session")
	}
}

func TestSnapshots_NoAbsoluteCapLeavesItZero(t *testing.T) {
	m := newCaptureManager(t)
	m.SetMaxLifetime(0)
	if _, err := m.Login("op", "pw-for-capture-test-1"); err != nil {
		t.Fatal(err)
	}
	if sn := m.Snapshots()[0]; !sn.AbsoluteExpiresAt.IsZero() {
		t.Fatalf("absolute expiry set without a cap: %v", sn.AbsoluteExpiresAt)
	}
}

func TestPolicy_ReportsEnforcedValues(t *testing.T) {
	m := newCaptureManager(t)
	m.SetMaxLifetime(2 * time.Hour)
	m.Secure = false
	p := m.Policy()
	if p.IdleTimeout != 10*time.Minute || p.MaxLifetime != 2*time.Hour || p.Capacity != MaxConcurrentSessions ||
		p.Secure || p.MaxLoginFailures != maxLoginFailures || p.LoginFailureWindow != loginFailureWindow {
		t.Fatalf("policy %+v", p)
	}
}

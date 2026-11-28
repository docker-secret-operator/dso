//go:build dsosynthetic

package server

// Authentication enforcement against the real audit gate on disposable synthetic schema v2 ledgers. Built only with
// -tags dsosynthetic, which is also the only way schema v2 can be activated outside package audit.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/webuiauth"
)

type authEnv struct {
	s    *RESTServer
	sink *audit.DurableSink
	rec  *audit.Recorder
	p    string
}

// newAuthEnforced builds a server that uses the PRODUCTION login gate over a synthetic ledger.
func newAuthEnforced(t *testing.T, v2 bool, ctl *audit.SyntheticControl) *authEnv {
	t.Helper()
	p := privateLedgerPath(t)
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenSynthetic(p, ctl)
	if err != nil {
		t.Fatal(err)
	}
	if v2 {
		if err := audit.ActivateSyntheticV2(d); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{CriticalDeadline: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	audit.SetDurable(d)
	s := newWebUIServer(t, "")
	s.gate = nil // the production gate
	e := &authEnv{s: s, sink: d, rec: rec, p: p}
	t.Cleanup(func() {
		if ctl != nil {
			ctl.Free()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rec.Close(ctx)
		audit.SetDurable(nil)
		_ = d.Close()
	})
	return e
}

func (e *authEnv) post(ctx context.Context, password string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"`+testOperator+`","password":"`+password+`"}`)).WithContext(ctx)
	r.RemoteAddr = "192.0.2.10:1234"
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	return w
}

// records drains the recorder and returns the ledger.
func (e *authEnv) records(t *testing.T) []audit.Record {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.rec.Close(ctx); err != nil {
		t.Fatal(err)
	}
	recs, err := audit.ReadVerified(e.p)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func assertNoSession(t *testing.T, e *authEnv, w *httptest.ResponseRecorder, wantSessions int) {
	t.Helper()
	if len(w.Result().Cookies()) != 0 || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("a token was disclosed: %v", w.Header())
	}
	if n := e.s.WebUIAuth.ActiveCount(); n != wantSessions {
		t.Errorf("%d sessions, want %d", n, wantSessions)
	}
	if n := e.s.WebUIAuth.PendingCount(); n != 0 {
		t.Errorf("%d pending logins leaked", n)
	}
	if recs, err := audit.ReadVerified(e.p); err == nil {
		for _, r := range recs {
			if r.Event == audit.OutcomeEvent && r.Status == audit.OutcomeSessionCommitted && wantSessions == 0 {
				t.Errorf("a successful-login record without a session: %+v", r)
			}
		}
	}
}

const unavailableBody = `{"error":"authentication_unavailable"}`

func assertUnavailable(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != unavailableBody ||
		w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Retry-After") != "" {
		t.Errorf("unavailable response: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
}

func TestAuthEnforced_SuccessfulLoginIsAuthorizedCommittedAndCorrelated(t *testing.T) {
	e := newAuthEnforced(t, true, nil)
	w := e.post(context.Background(), testPassword)
	if w.Code != http.StatusOK || len(w.Result().Cookies()) != 1 || e.s.WebUIAuth.ActiveCount() != 1 || e.s.WebUIAuth.PendingCount() != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	view, m := activity(t, e.s, "", cookie)
	if events := m["events"].([]any); view.Code != 200 || len(events) != 1 || events[0].(map[string]any)["event"] != "auth_login" || events[0].(map[string]any)["status"] != "success" {
		time.Sleep(200 * time.Millisecond) // the outcome is submitted without waiting
		view, m = activity(t, e.s, "", cookie)
		if events := m["events"].([]any); len(events) != 1 {
			t.Fatalf("activity must show exactly the one completed login: %s", view.Body.String())
		}
	}
	recs := e.records(t)
	var authz, outcome []audit.Record
	for _, r := range recs {
		switch r.Event {
		case audit.AuthorizationEvent:
			authz = append(authz, r)
		case audit.OutcomeEvent:
			outcome = append(outcome, r)
		case "auth_login":
			t.Errorf("a legacy login record was written: %+v", r)
		}
	}
	if len(authz) != 1 || len(outcome) != 1 || authz[0].OperationID == "" || authz[0].OperationID != outcome[0].OperationID ||
		outcome[0].Status != audit.OutcomeSessionCommitted || authz[0].Seq >= outcome[0].Seq {
		t.Fatalf("%+v", recs)
	}
	raw := string(readAll(t, e.p))
	for _, secret := range []string{testPassword, cookie.Value, webuiauth.SessionID(cookie.Value), "$2a$"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("sensitive value in the ledger: %q", secret)
		}
	}
}

func readAll(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAuthEnforced_WrongPasswordAndRateLimit(t *testing.T) {
	e := newAuthEnforced(t, true, nil)
	w := e.post(context.Background(), "wrong")
	if w.Code != http.StatusUnauthorized {
		t.Fatal(w.Code, w.Body.String())
	}
	assertNoSession(t, e, w, 0)
	limited := false
	for i := 0; i < 40 && !limited; i++ {
		limited = e.post(context.Background(), "wrong").Code == http.StatusTooManyRequests
	}
	if !limited || e.post(context.Background(), testPassword).Code != http.StatusTooManyRequests {
		t.Fatal("rate limiting is not effective")
	}
	failures, limitedRecs := 0, 0
	for _, r := range e.records(t) {
		if r.Event == "auth_login" && r.Status == "failure" {
			failures++
		}
		if r.Status == "rate_limited" {
			limitedRecs++
		}
		if r.Event == audit.AuthorizationEvent {
			t.Fatal("a rejected credential was authorized")
		}
	}
	if failures == 0 || limitedRecs == 0 {
		t.Fatal(failures, limitedRecs)
	}
}

// The response must not depend on the password whenever authorization is unavailable.
func TestAuthEnforced_UnavailableLooksTheSameForEveryPassword(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T) *authEnv{
		"v1 ledger": func(t *testing.T) *authEnv { return newAuthEnforced(t, false, nil) },
		"degraded": func(t *testing.T) *authEnv {
			e := newAuthEnforced(t, true, nil)
			e.rec.Enqueue(audit.Event{Kind: "unregistered", Status: "x"})
			return e
		},
		"shutting down": func(t *testing.T) *authEnv { e := newAuthEnforced(t, true, nil); audit.SealAdmission(); return e },
		"recorder closed": func(t *testing.T) *authEnv {
			e := newAuthEnforced(t, true, nil)
			if err := e.rec.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			return e
		},
		"writer closed": func(t *testing.T) *authEnv {
			e := newAuthEnforced(t, true, nil)
			if err := e.rec.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := e.sink.Close(); err != nil {
				t.Fatal(err)
			}
			return e
		},
		"no writer": func(t *testing.T) *authEnv { e := newAuthEnforced(t, true, nil); audit.SetDurable(nil); return e },
		"ledger write fails": func(t *testing.T) *authEnv {
			ctl := &audit.SyntheticControl{}
			e := newAuthEnforced(t, true, ctl)
			ctl.FailWrite(errors.New("synthetic ENOSPC"))
			return e
		},
		"ledger fsync fails": func(t *testing.T) *authEnv {
			ctl := &audit.SyntheticControl{}
			e := newAuthEnforced(t, true, ctl)
			ctl.FailSync(errors.New("synthetic EIO"))
			return e
		},
		"ledger and marker fail": func(t *testing.T) *authEnv {
			ctl := &audit.SyntheticControl{}
			e := newAuthEnforced(t, true, ctl)
			ctl.FailSync(errors.New("synthetic EIO"))
			ctl.FailMarker(errors.New("synthetic EIO"))
			return e
		},
		"storage blocked past the deadline": func(t *testing.T) *authEnv {
			ctl := &audit.SyntheticControl{}
			e := newAuthEnforced(t, true, ctl)
			ctl.BlockSync()
			return e
		},
	} {
		for _, order := range [][]string{{testPassword, "wrong"}, {"wrong", testPassword}} {
			t.Run(name+" first="+order[0], func(t *testing.T) {
				e := prepare(t)
				for _, pw := range order {
					w := e.post(context.Background(), pw)
					assertUnavailable(t, w)
					assertNoSession(t, e, w, 0)
				}
			})
		}
	}
}

// Outages that begin in the middle of one request.
func TestAuthEnforced_OutageDuringTheRequest(t *testing.T) {
	for name, stage := range map[string]string{
		"during credential verification": "available",
		"after verification":             "authorize",
		"after durable authorization":    "consume",
	} {
		for _, pw := range []string{testPassword, "wrong"} {
			if stage != "available" && pw == "wrong" {
				continue
			}
			t.Run(name+" "+pw, func(t *testing.T) {
				e := newAuthEnforced(t, true, nil)
				e.s.gate = &hookedGate{Gate: auditLoginGate{}, stage: stage, hook: func() { audit.SealAdmission() }}
				w := e.post(context.Background(), pw)
				assertUnavailable(t, w)
				assertNoSession(t, e, w, 0)
				if stage == "consume" {
					var got []string
					for _, r := range e.records(t) {
						if r.Event == audit.OutcomeEvent {
							got = append(got, r.Status)
						}
					}
					if len(got) != 1 || got[0] != audit.OutcomeCommitFailed {
						t.Fatalf("outcomes %v", got)
					}
				}
			})
		}
	}
}

// hookedGate injects a transition at a chosen stage of the real gate.
type hookedGate struct {
	webuiauth.Gate
	stage string
	hook  func()
	mu    sync.Mutex
	calls int
}

func (g *hookedGate) Available() error {
	g.mu.Lock()
	g.calls++
	second := g.calls == 2
	g.mu.Unlock()
	if g.stage == "available" && second {
		g.hook()
	}
	return g.Gate.Available()
}

func (g *hookedGate) Admit() (webuiauth.Attempt, error) {
	a, err := g.Gate.Admit()
	if err != nil {
		return nil, err
	}
	return hookedAttempt{a, g}, nil
}

type hookedAttempt struct {
	webuiauth.Attempt
	g *hookedGate
}

func (a hookedAttempt) Authorize(ctx context.Context, u string) (webuiauth.Permit, error) {
	if a.g.stage == "authorize" {
		a.g.hook()
	}
	p, err := a.Attempt.Authorize(ctx, u)
	if err == nil && a.g.stage == "consume" {
		a.g.hook()
	}
	return p, err
}

func TestAuthEnforced_CancellationAndLateDurable(t *testing.T) {
	t.Run("cancelled before commit", func(t *testing.T) {
		e := newAuthEnforced(t, true, nil)
		ctx, cancel := context.WithCancel(context.Background())
		e.s.gate = &hookedGate{Gate: auditLoginGate{}, stage: "consume", hook: cancel}
		w := e.post(ctx, testPassword)
		assertUnavailable(t, w)
		assertNoSession(t, e, w, 0)
		last := ""
		for _, r := range e.records(t) {
			if r.Event == audit.OutcomeEvent {
				last = r.Status
			}
		}
		if last != audit.OutcomeCancelled {
			t.Fatal(last)
		}
	})
	t.Run("storage completes after the deadline", func(t *testing.T) {
		ctl := &audit.SyntheticControl{}
		e := newAuthEnforced(t, true, ctl)
		ctl.BlockSync()
		w := e.post(context.Background(), testPassword)
		assertUnavailable(t, w)
		ctl.Free()
		recs := e.records(t)
		assertNoSession(t, e, w, 0)
		authz := 0
		for _, r := range recs {
			if r.Event == audit.AuthorizationEvent {
				authz++
			}
		}
		// OD-D25: an authorization still in flight past the deadline is an unknown outcome and an incident
		if authz > 1 || e.sink.Status().State == audit.StateHealthy {
			t.Fatal(authz, e.sink.Status().State)
		}
	})
}

func TestAuthEnforced_ExistingSessionsSurviveFailedLoginsAndModeStaysClosed(t *testing.T) {
	ctl := &audit.SyntheticControl{}
	e := newAuthEnforced(t, true, ctl)
	var cookies []*http.Cookie
	for i := 0; i < webuiauth.MaxConcurrentSessions; i++ {
		w := e.post(context.Background(), testPassword)
		if w.Code != http.StatusOK {
			t.Fatal(i, w.Code)
		}
		cookies = append(cookies, w.Result().Cookies()[0])
	}
	ctl.FailSync(errors.New("synthetic EIO"))
	w := e.post(context.Background(), testPassword)
	assertUnavailable(t, w)
	if n := e.s.WebUIAuth.ActiveCount(); n != webuiauth.MaxConcurrentSessions {
		t.Fatal(n)
	}
	for i, c := range cookies {
		if _, err := e.s.WebUIAuth.Validate(c.Value); err != nil {
			t.Fatalf("session %d was lost: %v", i, err)
		}
	}
	// protective actions of an existing session keep working while new Critical operations are refused
	if w := do(e.s, http.MethodPost, "/api/sessions/revoke-others", map[string]string{"Origin": "http://example.com"}, cookies[0]); w.Code != http.StatusOK {
		t.Fatal("revoke-others", w.Code)
	}
	if w := do(e.s, http.MethodPost, "/api/secrets/db/rotate", map[string]string{"Origin": "http://example.com"}, cookies[0]); w.Code == http.StatusAccepted || w.Code == http.StatusOK {
		t.Fatal("rotation admitted", w.Code)
	}
	if w := do(e.s, http.MethodPost, "/api/auth/logout", map[string]string{"Origin": "http://example.com"}, cookies[0]); w.Code != http.StatusOK || e.s.WebUIAuth.ActiveCount() != 0 {
		t.Fatal("logout", w.Code)
	}
}

func TestAuthEnforced_ConcurrentLoginsRespectCapacityAndCorrelate(t *testing.T) {
	e := newAuthEnforced(t, true, nil)
	var wg sync.WaitGroup
	codes := make(chan int, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- e.post(context.Background(), testPassword).Code }()
	}
	wg.Wait()
	close(codes)
	ok := 0
	for c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusServiceUnavailable, http.StatusTooManyRequests:
		default:
			t.Fatal(c)
		}
	}
	if ok == 0 || e.s.WebUIAuth.ActiveCount() > webuiauth.MaxConcurrentSessions || e.s.WebUIAuth.PendingCount() != 0 {
		t.Fatal(ok, e.s.WebUIAuth.ActiveCount())
	}
	byOp := map[string]string{}
	committed := 0
	for _, r := range e.records(t) {
		if r.Event == audit.AuthorizationEvent {
			if _, dup := byOp[r.OperationID]; dup {
				t.Fatal("duplicate operation identity")
			}
			byOp[r.OperationID] = ""
		}
		if r.Event == audit.OutcomeEvent && r.Status == audit.OutcomeSessionCommitted {
			if _, ok := byOp[r.OperationID]; !ok {
				t.Fatal("outcome without its authorization")
			}
			committed++
		}
	}
	if committed != ok {
		t.Fatalf("%d committed records for %d successful logins", committed, ok)
	}
}

type brokenWriter struct{ *httptest.ResponseRecorder }

func (b brokenWriter) Write([]byte) (int, error) { return 0, errors.New("synthetic broken connection") }

func TestAuthEnforced_FailedDeliveryRevokesAndRecords(t *testing.T) {
	e := newAuthEnforced(t, true, nil)
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"`+testOperator+`","password":"`+testPassword+`"}`))
	r.RemoteAddr = "192.0.2.10:1234"
	e.s.ServeHTTP(brokenWriter{httptest.NewRecorder()}, r)
	if n := e.s.WebUIAuth.ActiveCount(); n != 0 {
		t.Fatalf("an undelivered session stays usable: %d", n)
	}
	var got []string
	for _, rec := range e.records(t) {
		if rec.Event == audit.OutcomeEvent {
			got = append(got, rec.Status)
		}
	}
	if len(got) != 2 || got[0] != audit.OutcomeSessionCommitted || got[1] != audit.OutcomeResponseFailed {
		t.Fatal(got)
	}
}

func TestAuthEnforced_OutcomeLossIsAccountedAndSessionStands(t *testing.T) {
	ctl := &audit.SyntheticControl{}
	e := newAuthEnforced(t, true, ctl)
	e.s.gate = &hookedGate{Gate: auditLoginGate{}, stage: "consume", hook: func() { ctl.FailSyncAfterConsume() }}
	w := e.post(context.Background(), testPassword)
	if w.Code != http.StatusOK || e.s.WebUIAuth.ActiveCount() != 1 {
		t.Fatal(w.Code)
	}
	e.records(t)
	st := e.sink.Status()
	if st.State == audit.StateHealthy || st.LostEvents+st.UnknownEvents == 0 {
		t.Fatalf("outcome loss not accounted: %+v", st)
	}
}

// OD-D14/D15: an undelivered session is revoked alone; the activity view keeps commit and revocation distinct,
// never shows an authorization, and the ledger is unchanged by presentation.
func TestAuthEnforced_UndeliveredSessionIsDistinguishableAndOthersSurvive(t *testing.T) {
	e := newAuthEnforced(t, true, nil)
	first := e.post(context.Background(), testPassword)
	if first.Code != http.StatusOK {
		t.Fatal(first.Code)
	}
	keep := first.Result().Cookies()[0]
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"`+testOperator+`","password":"`+testPassword+`"}`))
	r.RemoteAddr = "192.0.2.11:1234"
	e.s.ServeHTTP(brokenWriter{httptest.NewRecorder()}, r)
	if _, err := e.s.WebUIAuth.Validate(keep.Value); err != nil || e.s.WebUIAuth.ActiveCount() != 1 {
		t.Fatal("an unrelated session was affected", err)
	}
	var shown []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && len(shown) < 3; time.Sleep(10 * time.Millisecond) {
		_, m := activity(t, e.s, "", keep)
		shown = shown[:0]
		for _, ev := range m["events"].([]any) {
			shown = append(shown, ev.(map[string]any)["event"].(string)+"/"+ev.(map[string]any)["status"].(string))
		}
	}
	if strings.Join(shown, " ") != "auth_login/response_failed auth_login/success auth_login/success" {
		t.Fatalf("activity view: %v", shown)
	}
	raw := string(readAll(t, e.p))
	if !strings.Contains(raw, `"event":"auth_outcome"`) || !strings.Contains(raw, `"status":"session_committed"`) || !strings.Contains(raw, `"event":"auth_authorization"`) {
		t.Fatal("presentation changed the ledger records")
	}
}

func TestActivityPresentationNeverShowsNonLogins(t *testing.T) {
	var in []audit.AuthEvent
	for _, s := range []string{audit.OutcomeCancelled, audit.OutcomeExpired, audit.OutcomeCommitFailed, audit.OutcomeNotConsumed, audit.OutcomeUnknownState} {
		in = append(in, audit.AuthEvent{Event: audit.OutcomeEvent, Status: s})
	}
	if out := presentAuthActivity(in); len(out) != 0 {
		t.Fatalf("%+v", out)
	}
}

// Rejected and throttled traffic never changes the writer's health, and rate limiting works during an outage.
func TestAuthEnforced_AbuseTrafficAndRateLimiting(t *testing.T) {
	ctl := &audit.SyntheticControl{}
	e := newAuthEnforced(t, true, ctl)
	codes := map[int]int{}
	for i := 0; i < 300; i++ {
		codes[e.post(context.Background(), "wrong").Code]++
	}
	st := e.sink.Status()
	if codes[401] == 0 || codes[429] == 0 || st.State != audit.StateHealthy || st.LostEvents != 0 || audit.Admit(audit.AdmitRotation) != nil {
		t.Fatalf("%v %+v", codes, st)
	}
	if st.TelemetryDropped == 0 || st.TelemetryOffered == 0 {
		t.Fatalf("drops are not observable: %+v", st)
	}
	audit.SealAdmission() // authentication unavailable
	if w := e.post(context.Background(), testPassword); w.Code != http.StatusTooManyRequests && w.Code != http.StatusServiceUnavailable {
		t.Fatal(w.Code)
	}
	if w := e.post(context.Background(), "wrong"); w.Code != http.StatusTooManyRequests {
		t.Fatal("rate limiting is not effective during an outage", w.Code)
	}
}

// OD-D22: with the attempt bound exhausted, or storage stalled, the public answer does not depend on the password.
func TestAuthEnforced_StallAndBoundGiveOneAnswer(t *testing.T) {
	for _, name := range []string{"stalled", "places taken and stalled"} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			for _, pw := range []string{testPassword, "wrong-password"} {
				ctl := &audit.SyntheticControl{}
				e := newAuthEnforced(t, true, ctl)
				if name != "stalled" { // every attempt place taken
					for {
						a, err := audit.AdmitLogin()
						if err != nil {
							break
						}
						t.Cleanup(a.Release)
					}
				}
				ctl.BlockSync()
				start := time.Now()
				w := e.post(context.Background(), pw)
				t.Logf("correct=%t: status %d after %v", pw == testPassword, w.Code, time.Since(start))
				ctl.Free()
				assertUnavailable(t, w)
				assertNoSession(t, e, w, 0)
				seen = append(seen, fmt.Sprint(w.Code, w.Body.String(), w.Header()["Set-Cookie"], w.Header().Get("Cache-Control")))
				// the same durable state for both: degraded only when a record was actually in flight past the deadline
				want := audit.StateHealthy
				if name == "stalled" {
					want = audit.StateDegraded
				}
				if st := e.sink.Status().State; st != want {
					t.Fatal(st)
				}
			}
			if seen[0] != seen[1] {
				t.Fatalf("distinguishable: %q %q", seen[0], seen[1])
			}
		})
	}
}

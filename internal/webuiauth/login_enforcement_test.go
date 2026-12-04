package webuiauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeGate struct {
	available, rejected, authorize, consume error
	admit                                   error
	outage                                  atomic.Bool
	atAuthorize, atConsume                  func()
	mu                                      sync.Mutex
	outcomes                                []string
	authorizations, rejections              atomic.Int32
	consumed                                atomic.Bool
}

func (g *fakeGate) Available() error {
	if g.outage.Load() {
		return errors.New("synthetic outage")
	}
	return g.available
}
func (g *fakeGate) Admit() (Attempt, error)        { return g, g.admit }
func (g *fakeGate) Release()                       {}
func (g *fakeGate) Rejected(context.Context) error { g.rejections.Add(1); return g.rejected }
func (g *fakeGate) Authorize(context.Context, string) (Permit, error) {
	g.authorizations.Add(1)
	if g.atAuthorize != nil {
		g.atAuthorize()
	}
	if g.authorize != nil {
		return nil, g.authorize
	}
	return g, nil
}
func (g *fakeGate) Consume(context.Context) error {
	if g.atConsume != nil {
		g.atConsume()
	}
	if g.consume != nil {
		return g.consume
	}
	g.consumed.Store(true)
	return nil
}
func (g *fakeGate) Outcome(s string) { g.mu.Lock(); g.outcomes = append(g.outcomes, s); g.mu.Unlock() }
func (g *fakeGate) got() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.outcomes, ",")
}

const enfPassword = "pw-for-enforcement-test"

func enfManager(t *testing.T) *Manager {
	t.Helper()
	h, err := HashPassword(enfPassword)
	if err != nil {
		t.Fatal(err)
	}
	return NewManager("op", h, time.Hour)
}

var enfIP atomic.Int32

// enfRequest uses a fresh client address so that throttling never interferes.
func enfRequest(ctx context.Context) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil).WithContext(ctx)
	n := enfIP.Add(1)
	r.RemoteAddr = "198.51." + itoa(int(n/250)) + "." + itoa(int(n%250)+1) + ":1"
	return r
}

func itoa(n int) string {
	if n >= 10 {
		return itoa(n/10) + itoa(n%10)
	}
	return string(rune('0' + n))
}

func clean(t *testing.T, m *Manager, sessions int) {
	t.Helper()
	if m.ActiveCount() != sessions || m.PendingCount() != 0 || len(m.pending) != 0 || len(m.ListSessions()) != sessions {
		t.Fatalf("sessions %d (want %d), pending %d/%d", m.ActiveCount(), sessions, m.PendingCount(), len(m.pending))
	}
}

func TestEnforced_NoGateNoSessionAndCredentialsNotExamined(t *testing.T) {
	m := enfManager(t)
	compared := 0
	old := compareHash
	compareHash = func(h, p []byte) error { compared++; return old(h, p) }
	t.Cleanup(func() { compareHash = old })
	down := &fakeGate{available: errors.New("down")}
	for _, gate := range []Gate{nil, down} {
		for _, pw := range []string{enfPassword, "wrong"} {
			l, err := m.LoginFromRequest(enfRequest(context.Background()), "op", pw, gate)
			if l != nil || !errors.Is(err, ErrAuthUnavailable) {
				t.Fatal(l, err)
			}
		}
	}
	if compared != 0 || down.authorizations.Load() != 0 {
		t.Fatalf("credentials examined %d times during an outage", compared)
	}
	clean(t, m, 0)
}

func TestEnforced_EveryRefusalPublishesNothing(t *testing.T) {
	boom := errors.New("synthetic")
	for name, c := range map[string]struct {
		prepare  func(g *fakeGate, m *Manager, cancel context.CancelFunc)
		password string
		outcome  string
		want     error
	}{
		"authorization refused":       {func(g *fakeGate, _ *Manager, _ context.CancelFunc) { g.authorize = boom }, enfPassword, "", ErrAuthUnavailable},
		"consume refused":             {func(g *fakeGate, _ *Manager, _ context.CancelFunc) { g.consume = boom }, enfPassword, OutcomeCommitFailed, ErrAuthUnavailable},
		"cancelled while authorizing": {func(g *fakeGate, _ *Manager, c context.CancelFunc) { g.atAuthorize = c }, enfPassword, OutcomeCancelled, ErrAuthUnavailable},
		"pending expired": {func(g *fakeGate, m *Manager, _ context.CancelFunc) {
			g.atAuthorize = func() { base := m.now(); m.now = func() time.Time { return base.Add(DefaultPendingLifetime) } }
		}, enfPassword, OutcomeExpired, ErrAuthUnavailable},
		"pending removed": {func(g *fakeGate, m *Manager, _ context.CancelFunc) {
			g.atAuthorize = func() { m.mu.Lock(); clear(m.pending); m.mu.Unlock() }
		}, enfPassword, OutcomeCommitFailed, ErrAuthUnavailable},
		"token generation fails": {func(_ *fakeGate, m *Manager, _ context.CancelFunc) {
			m.token = func() (string, error) { return "", boom }
		}, enfPassword, "", ErrAuthUnavailable},
		"outage begins during verification": {func(g *fakeGate, _ *Manager, _ context.CancelFunc) {
			old := compareHash
			compareHash = func(h, p []byte) error { g.outage.Store(true); compareHash = old; return old(h, p) }
		}, enfPassword, "", ErrAuthUnavailable},
		"outage begins during verification of a wrong password": {func(g *fakeGate, _ *Manager, _ context.CancelFunc) {
			old := compareHash
			compareHash = func(h, p []byte) error { g.outage.Store(true); compareHash = old; return old(h, p) }
		}, "wrong", "", ErrAuthUnavailable},
		"rejection cannot be recorded": {func(g *fakeGate, _ *Manager, _ context.CancelFunc) { g.rejected = boom }, "wrong", "", ErrAuthUnavailable},
		"wrong password":               {func(*fakeGate, *Manager, context.CancelFunc) {}, "wrong", "", ErrInvalidCredentials},
	} {
		t.Run(name, func(t *testing.T) {
			m := enfManager(t)
			g := &fakeGate{}
			existing, err := m.Login("op", enfPassword)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.prepare(g, m, cancel)
			l, err := m.LoginFromRequest(enfRequest(ctx), "op", c.password, g)
			if l != nil || !errors.Is(err, c.want) {
				t.Fatal(l, err)
			}
			if g.got() != c.outcome {
				t.Fatalf("outcome %q, want %q", g.got(), c.outcome)
			}
			if c.password == "wrong" && g.authorizations.Load() != 0 {
				t.Fatal("a wrong password was authorized")
			}
			m.mu.Lock()
			n, p := len(m.sessions), len(m.pending)
			m.mu.Unlock()
			if n != 1 || p != 0 || m.PendingCount() != 0 || m.sessions[existing.Token] == nil {
				t.Fatalf("sessions %d pending %d", n, p)
			}
		})
	}
}

// While a login is pending the session does not exist for anyone, and the token is not usable.
func TestEnforced_PendingSessionIsInvisible(t *testing.T) {
	m := enfManager(t)
	var token string
	var checked bool
	g := &fakeGate{}
	inspect := func() {
		m.mu.Lock()
		for tk := range m.pending {
			token = tk
		}
		visible := len(m.sessions)
		m.mu.Unlock()
		_, err := m.Validate(token)
		if token == "" || visible != 0 || err == nil || m.Peek(token) == nil || m.ActiveCount() != 0 || len(m.ListSessions()) != 0 || len(m.Snapshots()) != 0 {
			t.Errorf("a pending session is observable (err %v)", err)
		}
		checked = true
	}
	g.atAuthorize = inspect
	l, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, g)
	if err != nil || !checked || l.Session.Token != token || g.got() != OutcomeSessionCommitted || !g.consumed.Load() {
		t.Fatal(err, checked, g.got())
	}
	clean(t, m, 1)
}

// The permit is consumed inside the critical section, before the session is visible.
func TestEnforced_ConsumeHappensBeforePublication(t *testing.T) {
	m := enfManager(t)
	g := &fakeGate{}
	g.atConsume = func() {
		if m.mu.TryLock() {
			m.mu.Unlock()
			t.Error("consumed outside the session table lock")
		}
		if len(m.sessions) != 0 {
			t.Error("published before the authorization was consumed")
		}
	}
	if _, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, g); err != nil {
		t.Fatal(err)
	}
}

func TestEnforced_PendingCapacityIsBoundedAndFreed(t *testing.T) {
	m := enfManager(t)
	const strangers = MaxPendingLogins - reservedPendingLogins // the rest is for known clients
	release := make(chan struct{})
	entered := make(chan struct{}, MaxPendingLogins+1)
	g := &fakeGate{}
	g.atAuthorize = func() { entered <- struct{}{}; <-release }
	var wg sync.WaitGroup
	for i := 0; i < strangers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, g)
		}()
	}
	deadline := time.After(30 * time.Second)
	for i := 0; i < strangers; i++ {
		select {
		case <-entered:
		case <-deadline:
			t.Fatal("logins did not reach authorization")
		}
	}
	for _, pw := range []string{enfPassword, "wrong"} { // full: the same answer for every password
		done := make(chan error, 1)
		go func() { _, err := m.LoginFromRequest(enfRequest(context.Background()), "op", pw, g); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrAuthUnavailable) {
				t.Fatal(pw, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a login beyond the pending capacity was not refused")
		}
	}
	if m.PendingCount() != strangers || m.ActiveCount() != 0 {
		t.Fatal(m.PendingCount(), m.ActiveCount())
	}
	close(release)
	wg.Wait()
	clean(t, m, MaxConcurrentSessions)
}

func TestEnforced_DuplicateTokenNeverOverwrites(t *testing.T) {
	m := enfManager(t)
	first, err := m.Login("op", enfPassword)
	if err != nil {
		t.Fatal(err)
	}
	m.token = func() (string, error) { return first.Token, nil }
	g := &fakeGate{}
	if l, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, g); l != nil || !errors.Is(err, ErrAuthUnavailable) || g.authorizations.Load() != 0 {
		t.Fatal(l, err)
	}
	if m.sessions[first.Token] != first {
		t.Fatal("the existing session was replaced or removed")
	}
}

// Regression (H2D1R1-F05): expired sessions occupied capacity, so a new login evicted a LIVE session.
func TestEnforced_ExpiredSessionsNeverCauseALiveEviction(t *testing.T) {
	m := enfManager(t)
	clock := time.Unix(1_700_000_000, 0)
	m.now = func() time.Time { return clock }
	m.idleTimeout = time.Hour
	live, err := m.Login("op", enfPassword) // the oldest, and kept alive
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	for i := 1; i < MaxConcurrentSessions; i++ {
		if _, err := m.Login("op", enfPassword); err != nil {
			t.Fatal(err)
		}
	}
	clock = clock.Add(50 * time.Minute)
	if _, err := m.Validate(live.Token); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(20 * time.Minute) // the other nine are now expired and unreaped
	if _, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, &fakeGate{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Validate(live.Token); err != nil {
		t.Fatalf("the live session was evicted in favour of expired ones: %v", err)
	}
	if len(m.sessions) != 2 {
		t.Fatalf("%d sessions, want the live one and the new one", len(m.sessions))
	}
}

func TestEnforced_RevocationDuringPendingLoginAndFailedDelivery(t *testing.T) {
	m := enfManager(t)
	old, _ := m.Login("op", enfPassword)
	g := &fakeGate{}
	g.atAuthorize = func() { m.LogoutOthers("nothing") }
	l, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, g)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Validate(old.Token); err == nil {
		t.Fatal("a revoked session came back")
	}
	l.ResponseFailed()
	if _, err := m.Validate(l.Session.Token); err == nil || g.got() != OutcomeSessionCommitted+","+OutcomeResponseFailed {
		t.Fatal("undelivered session still usable", g.got())
	}
}

// Password hashing is bounded independently of the pending capacity, and a waiting login that is abandoned never
// examines the credential.
func TestEnforced_PasswordVerificationConcurrencyIsBounded(t *testing.T) {
	m := enfManager(t)
	release := make(chan struct{})
	var running, peak atomic.Int32
	entered := make(chan struct{}, MaxPendingLogins)
	old := compareHash
	compareHash = func([]byte, []byte) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		running.Add(-1)
		return errors.New("synthetic mismatch")
	}
	t.Cleanup(func() { compareHash = old })
	g := &fakeGate{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := func(c context.Context) {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = m.LoginFromRequest(enfRequest(c), "op", "wrong", g) }()
	}
	for i := 0; i < MaxConcurrentVerifications; i++ {
		start(context.Background())
		<-entered
	}
	for i := 0; i < 8; i++ {
		start(ctx)
	}
	select {
	case <-entered:
		t.Fatal("more verifications than the bound")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	for limit := time.Now().Add(5 * time.Second); m.PendingCount() > MaxConcurrentVerifications; time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			close(release)
			t.Fatal("a cancelled login kept waiting for a verification place")
		}
	}
	close(release)
	wg.Wait()
	if peak.Load() != MaxConcurrentVerifications || g.rejections.Load() != MaxConcurrentVerifications || m.PendingCount() != 0 {
		t.Fatal(peak.Load(), g.rejections.Load(), m.PendingCount())
	}
}

// While login is unavailable the failed-login throttle moves the same way for a right and a wrong password.
func TestEnforced_ThrottleStateDoesNotRevealTheCredential(t *testing.T) {
	// No hashing cost, so that the time-based refill of the throttle cannot change the counts.
	old := compareHash
	t.Cleanup(func() { compareHash = old })
	compareHash = func(_, p []byte) error {
		if string(p) == enfPassword {
			return nil
		}
		return errors.New("synthetic mismatch")
	}
	counts := map[string]int{}
	for _, pw := range []string{enfPassword, "wrong"} {
		m := enfManager(t)
		g := &fakeGate{rejected: errors.New("stalled"), authorize: errors.New("stalled")}
		for i := 0; i < 100; i++ {
			r := enfRequest(context.Background())
			r.RemoteAddr = "192.0.2.7:1" // one client: its failure counter is what must not tell them apart
			_, err := m.LoginFromRequest(r, "op", pw, g)
			if errors.Is(err, ErrTooManyLoginAttempts) {
				break
			}
			if !errors.Is(err, ErrAuthUnavailable) {
				t.Fatal(pw, err)
			}
			counts[pw]++
		}
	}
	if counts[enfPassword] != counts["wrong"] || counts["wrong"] >= 20 { // below the global burst: the client limit
		t.Fatalf("%v", counts)
	}
}

func TestEnforced_RefusedAdmissionNeverExaminesTheCredential(t *testing.T) {
	m := enfManager(t)
	old := compareHash
	t.Cleanup(func() { compareHash = old })
	compareHash = func([]byte, []byte) error { t.Fatal("credential examined"); return nil }
	for _, pw := range []string{enfPassword, "wrong"} {
		g := &fakeGate{admit: errors.New("bound reached")}
		if _, err := m.LoginFromRequest(enfRequest(context.Background()), "op", pw, g); !errors.Is(err, ErrAuthUnavailable) {
			t.Fatal(err)
		}
	}
	if m.ActiveCount() != 0 || m.PendingCount() != 0 {
		t.Fatal(m.ActiveCount(), m.PendingCount())
	}
}

// Strangers exhausting the global bucket and their places cannot keep out a client that logged in before (OD-D24).
func TestEnforced_KnownClientIsNotLockedOutByStrangers(t *testing.T) {
	m := enfManager(t)
	known := func(pw string) error {
		r := enfRequest(context.Background())
		r.RemoteAddr = "192.0.2.200:1"
		_, err := m.LoginFromRequest(r, "op", pw, &fakeGate{})
		return err
	}
	if err := known(enfPassword); err != nil {
		t.Fatal(err)
	}
	old := compareHash
	t.Cleanup(func() { compareHash = old })
	compareHash = func(_, p []byte) error {
		if string(p) == enfPassword {
			return nil
		}
		return errors.New("synthetic mismatch")
	}
	refused := false
	for i := 0; i < 100; i++ { // a new address every time
		_, err := m.LoginFromRequest(enfRequest(context.Background()), "op", "wrong", &fakeGate{})
		refused = refused || errors.Is(err, ErrTooManyLoginAttempts)
	}
	if !refused {
		t.Fatal("strangers are not bounded")
	}
	if _, err := m.LoginFromRequest(enfRequest(context.Background()), "op", enfPassword, &fakeGate{}); !errors.Is(err, ErrTooManyLoginAttempts) {
		t.Fatal("an unknown client passed an empty bucket:", err)
	}
	if err := known(enfPassword); err != nil {
		t.Fatal("a known client was locked out:", err)
	}
	for i := 0; i < maxLoginFailures; i++ { // its own failure budget still applies
		if err := known("wrong"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(i, err)
		}
	}
	if err := known("wrong"); !errors.Is(err, ErrTooManyLoginAttempts) {
		t.Fatal(err)
	}
}

// The memory of known clients is bounded and forgets the least recently successful one.
func TestEnforced_KnownClientsAreBounded(t *testing.T) {
	l := newLoginLimiter()
	base := time.Now()
	for i := 0; i < 3*maxKnownClients; i++ {
		l.mu.Lock()
		l.rememberLocked(itoa(i), base.Add(time.Duration(i)))
		l.mu.Unlock()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, newest := l.known[itoa(3*maxKnownClients-1)]; len(l.known) != maxKnownClients || !newest {
		t.Fatal(len(l.known), newest)
	}
}

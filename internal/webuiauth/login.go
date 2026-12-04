package webuiauth

// Authorized session publication (H2-D.2). A session becomes usable only after a Gate has durably authorized
// exactly that login and the permit was consumed inside the session table's critical section.
//
//	limiter -> gate available? -> pending slot -> verify password -> gate available? ->
//	  wrong password: durably record the rejection -> 401 (503 if it cannot be recorded)
//	  right password: token -> pending entry -> Gate.Authorize ->
//	                  [lock] pending still valid, request live, Permit.Consume, publish, reap, evict [unlock]
//	                  -> outcome
//
// There is no other way to create a session, and no setting that skips the gate. A nil gate denies.

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	// MaxPendingLogins bounds logins in progress (and therefore the pending sessions). It is below the audit
	// recorder's critical queue capacity, so logins alone cannot overflow that queue.
	MaxPendingLogins = 16
	// MaxConcurrentVerifications bounds password hashing running at once. A login holding a slot waits for its turn
	// no longer than its request lives.
	MaxConcurrentVerifications = 4
	// DefaultPendingLifetime bounds one pending session, from creation to commit.
	DefaultPendingLifetime = 10 * time.Second
)

// ErrAuthUnavailable is the single answer when a login cannot be authorized, whatever the password.
var ErrAuthUnavailable = errors.New("webuiauth: authentication is temporarily unavailable")

// Outcome states reported to a Permit. The values are those of the audit schema.
const (
	OutcomeSessionCommitted = "session_committed"
	OutcomeCancelled        = "cancelled"
	OutcomeExpired          = "expired"
	OutcomeCommitFailed     = "commit_failed"
	OutcomeResponseFailed   = "response_failed"
)

// Gate is the authorization authority. Every method must return within the request's own bounds.
type Gate interface {
	// Available is a point-in-time check made before any credential is examined.
	Available() error
	// Admit reserves one attempt BEFORE the credential is examined. Its refusal never depends on the credential.
	Admit() (Attempt, error)
}

// Attempt is one admitted login. Exactly one of Rejected or Authorize is used, and both treat an unavailable or
// stalled authority the same way.
type Attempt interface {
	// Rejected durably records one rejected credential.
	Rejected(ctx context.Context) error
	// Authorize durably authorizes one new session for username.
	Authorize(ctx context.Context, username string) (Permit, error)
	// Release returns the attempt's capacity.
	Release()
}

// Permit is a single-use authorization of one session.
type Permit interface {
	// Consume commits the authorization. It must not block on I/O: it runs under the session table lock.
	Consume(ctx context.Context) error
	// Outcome reports what actually happened, without waiting.
	Outcome(state string)
}

type pendingSession struct {
	sess    *Session
	expires time.Time
}

// Login is a committed session together with the means to report a failed delivery.
type Login struct {
	Session *Session
	m       *Manager
	permit  Permit
}

// ResponseFailed revokes the session because the token could not be delivered, and records that. A session
// nobody holds must not stay usable. (A session evicted to make room for it is not restored.)
func (l *Login) ResponseFailed() {
	l.m.Logout(l.Session.Token)
	l.permit.Outcome(OutcomeResponseFailed)
}

// PendingCount is the number of logins in progress.
func (m *Manager) PendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.slots
}

// takeSlot takes one of the logins-in-progress places. The last reservedPendingLogins are for known clients.
func (m *Manager) takeSlot(known bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := MaxPendingLogins
	if !known {
		limit -= reservedPendingLogins
	}
	if m.slots >= limit {
		return false
	}
	m.slots++
	return true
}

// verifyBounded runs one verification and releases its concurrency place, also on panic.
func (m *Manager) verifyBounded(username, password string) error {
	defer func() { <-m.verifying }()
	return m.verify(username, password)
}

// releaseSlot frees the slot and drops the request's pending session, if it was not committed.
func (m *Manager) releaseSlot(token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slots--
	delete(m.pending, token)
}

// LoginFromRequest authenticates and, only with the gate's authorization, publishes one session. Failed-login
// throttling keeps its own accounting whatever the gate does: a wrong password counts as a failure even when the
// rejection cannot be recorded.
func (m *Manager) LoginFromRequest(r *http.Request, username, password string, gate Gate) (*Login, error) {
	res := m.loginLimiter().reserve(m.clientKey(r))
	if res == nil {
		return nil, ErrTooManyLoginAttempts
	}
	defer res.finish(outcomeNeutral) // panic safety net; no-op after an explicit finish
	if gate == nil || gate.Available() != nil {
		return nil, ErrAuthUnavailable // before the credential is looked at
	}
	if !m.takeSlot(res.knownClient()) {
		return nil, ErrAuthUnavailable
	}
	token := ""
	defer func() { m.releaseSlot(token) }()
	attempt, aerr := gate.Admit()
	if aerr != nil || attempt == nil {
		return nil, ErrAuthUnavailable // before the credential is looked at
	}
	defer attempt.Release()

	ctx := r.Context()
	select {
	case m.verifying <- struct{}{}:
	case <-ctx.Done():
		return nil, ErrAuthUnavailable // the credential was not examined
	}
	verr := m.verifyBounded(username, password)
	if verr != nil {
		res.finish(outcomeFailure)
		if gate.Available() != nil || attempt.Rejected(ctx) != nil {
			return nil, ErrAuthUnavailable
		}
		return nil, ErrInvalidCredentials
	}
	// Until a session is published the throttle counts this attempt exactly like a rejected one, so that its state
	// never tells a correct password from a wrong one while login is unavailable.
	defer res.finish(outcomeFailure) // no-op after the success below
	if gate.Available() != nil || ctx.Err() != nil {
		return nil, ErrAuthUnavailable
	}
	t, err := m.token()
	if err != nil {
		return nil, ErrAuthUnavailable
	}
	token = t
	now := m.now()
	sess := &Session{Token: t, Username: username, CreatedAt: now, LastSeenAt: now,
		UserAgent: sanitizeUserAgent(r.UserAgent()), ClientIP: validIP(m.clientIP(r))}
	m.mu.Lock()
	_, clash := m.sessions[t]
	if _, dup := m.pending[t]; dup || clash {
		m.mu.Unlock()
		token = "" // not ours to remove
		return nil, ErrAuthUnavailable
	}
	m.pending[t] = &pendingSession{sess: sess, expires: now.Add(m.pendingLifetime)}
	m.mu.Unlock()

	permit, err := attempt.Authorize(ctx, username)
	if err != nil || permit == nil {
		return nil, ErrAuthUnavailable
	}
	if state := m.commit(ctx, t, permit); state != OutcomeSessionCommitted {
		permit.Outcome(state)
		return nil, ErrAuthUnavailable
	}
	res.finish(outcomeSuccess)
	permit.Outcome(OutcomeSessionCommitted)
	return &Login{Session: sess, m: m, permit: permit}, nil
}

// commit is the session publication boundary: one critical section of the session table in which the permit is
// consumed and the session becomes visible. Nothing is evicted unless the new session is published.
func (m *Manager) commit(ctx context.Context, token string, permit Permit) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending[token]
	switch {
	case p == nil:
		return OutcomeCommitFailed
	case ctx.Err() != nil:
		return OutcomeCancelled
	case !m.now().Before(p.expires):
		return OutcomeExpired
	}
	if err := permit.Consume(ctx); err != nil { // the linearization point
		switch {
		case ctx.Err() != nil:
			return OutcomeCancelled
		default:
			return OutcomeCommitFailed
		}
	}
	delete(m.pending, token)
	now := m.now()
	p.sess.CreatedAt, p.sess.LastSeenAt = now, now
	m.sessions[token] = p.sess
	m.reapExpiredLocked(now)
	for len(m.sessions) > MaxConcurrentSessions {
		m.evictOldestLocked(token)
	}
	return OutcomeSessionCommitted
}

// reapExpiredLocked removes expired sessions, so that they never occupy capacity and never cause a live session
// to be evicted.
func (m *Manager) reapExpiredLocked(now time.Time) {
	for token, s := range m.sessions {
		if m.expiredLocked(s, now) {
			delete(m.sessions, token)
		}
	}
}

func (m *Manager) expiredLocked(s *Session, now time.Time) bool {
	return now.Sub(s.LastSeenAt) > m.idleTimeout || (m.maxLifetime > 0 && now.Sub(s.CreatedAt) > m.maxLifetime)
}

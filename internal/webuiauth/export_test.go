package webuiauth

import (
	"context"
	"net/http"
)

// permitAll is a TEST-ONLY gate for the session and throttling tests, which do not exercise authorization.
type permitAll struct{}

func (permitAll) Available() error                                  { return nil }
func (permitAll) Rejected(context.Context) error                    { return nil }
func (permitAll) Authorize(context.Context, string) (Permit, error) { return permitAll{}, nil }
func (permitAll) Consume(context.Context) error                     { return nil }
func (permitAll) Outcome(string)                                    {}

// Login is a test helper: one authorized login without throttling state of its own.
func (m *Manager) Login(username, password string) (*Session, error) {
	if err := m.verify(username, password); err != nil {
		return nil, err
	}
	t, err := m.token()
	if err != nil {
		return nil, err
	}
	now := m.now()
	sess := &Session{Token: t, Username: username, CreatedAt: now, LastSeenAt: now}
	m.mu.Lock()
	m.pending[t] = &pendingSession{sess: sess, expires: now.Add(m.pendingLifetime)}
	m.mu.Unlock()
	if m.commit(context.Background(), t, permitAll{}) != OutcomeSessionCommitted {
		return nil, ErrAuthUnavailable
	}
	return sess, nil
}

// testLogin runs the real request flow with the permissive gate.
func (permitAll) Admit() (Attempt, error) { return permitAll{}, nil }
func (permitAll) Release()                {}

func (m *Manager) testLogin(r *http.Request, username, password string) (*Session, error) {
	l, err := m.LoginFromRequest(r, username, password, permitAll{})
	if err != nil {
		return nil, err
	}
	return l.Session, nil
}

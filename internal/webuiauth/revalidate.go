package webuiauth

import (
	"net"
	"net/http"
)

// Peek reports whether token is still a live session WITHOUT refreshing its
// idle timer (unlike Validate). It is for long-lived connections (WebSocket)
// that must notice logout, revocation, idle expiry and absolute-lifetime
// expiry; using Validate there would let an open socket keep an otherwise idle
// session alive forever.
func (m *Manager) Peek(token string) error {
	_, err := m.peek(token)
	return err
}

// IsBackground reports whether r was not caused by the operator: a poll the
// WebUI marked as made without input, or a live-feed (re)connect. A client can
// only shorten its own session with the marker, never extend it.
func IsBackground(r *http.Request) bool {
	return r.Header.Get("X-DSO-Background") == "1" || r.URL.Path == "/api/events/ws"
}

// ValidateRequest is Validate for an HTTP request: background requests are
// authenticated without refreshing the idle timer.
func (m *Manager) ValidateRequest(r *http.Request) (*Session, error) {
	if IsBackground(r) {
		return m.peek(TokenFromRequest(r))
	}
	return m.Validate(TokenFromRequest(r))
}

func (m *Manager) peek(token string) (*Session, error) {
	if token == "" {
		return nil, ErrNoSession
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[token]
	if !ok {
		return nil, ErrNoSession
	}
	now := m.now()
	if now.Sub(sess.LastSeenAt) > m.idleTimeout ||
		(m.maxLifetime > 0 && now.Sub(sess.CreatedAt) > m.maxLifetime) {
		delete(m.sessions, token)
		return nil, ErrSessionExpired
	}
	return sess, nil
}

// PeerIsTrustedProxy reports whether the socket peer of r is one of the
// configured webui.trusted_proxies. It is the same trust decision clientKey
// uses for X-Forwarded-For; no new proxy trust is introduced.
func (m *Manager) PeerIsTrustedProxy(r *http.Request) bool {
	ip := net.ParseIP(clientKeyFromRequest(r))
	if ip == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.trustedProxies) > 0 && m.isTrustedProxy(ip)
}

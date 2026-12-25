package server

import (
	"context"
	"net/http"
	"net/http/httptest"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/webuiauth"
)

// testGate is a TEST-ONLY permissive gate for handler tests that are not about authorization. It reports the
// legacy audit events those tests read. The enforcement tests use the production gate (RESTServer.gate == nil).
type testGate struct{ user string }

func (testGate) Available() error { return nil }
func (testGate) Admit() (webuiauth.Attempt, error) {
	return testGate{}, nil
}
func (testGate) Release() {}
func (testGate) Throttled() {
	audit.Log(context.Background(), "auth_login", actorUnauthenticated, "", "", "", "rate_limited")
}
func (testGate) Rejected(ctx context.Context) error {
	audit.Log(ctx, "auth_login", actorUnauthenticated, "", "", "", "failure")
	return nil
}
func (testGate) Authorize(_ context.Context, user string) (webuiauth.Permit, error) {
	return testGate{user: user}, nil
}
func (testGate) Consume(context.Context) error { return nil }
func (g testGate) Outcome(state string) {
	if state == webuiauth.OutcomeSessionCommitted {
		audit.Log(context.Background(), "auth_login", webuiActor(g.user).Name, "", "", "", "success")
	}
}

func loginSession(s *RESTServer, user, password string) (*webuiauth.Session, error) {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	l, err := s.WebUIAuth.LoginFromRequest(r, user, password, testGate{})
	if err != nil {
		return nil, err
	}
	return l.Session, nil
}

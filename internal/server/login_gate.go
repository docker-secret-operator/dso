package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/webuiauth"
)

// auditLoginGate binds session publication to the durable audit writer. It is the only gate production code
// uses; there is no configuration that replaces or disables it.
type auditLoginGate struct{}

func (auditLoginGate) Throttled()       { audit.RecordLoginThrottled() }
func (auditLoginGate) Available() error { return audit.LoginAvailable() }
func (auditLoginGate) Admit() (webuiauth.Attempt, error) {
	a, err := audit.AdmitLogin()
	if err != nil {
		return nil, err
	}
	return auditLoginAttempt{a}, nil
}

type auditLoginAttempt struct{ *audit.LoginAttempt }

func (a auditLoginAttempt) Authorize(ctx context.Context, user string) (webuiauth.Permit, error) {
	p, err := a.LoginAttempt.Authorize(ctx, webuiActor(user).Name)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *RESTServer) loginGate() webuiauth.Gate {
	if s.gate != nil {
		return s.gate // set only by tests of this package
	}
	return auditLoginGate{}
}

// authUnavailableCode is the one stable code of an unavailable login, identical for every password.
const authUnavailableCode = "authentication_unavailable"

func writeAuthUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": authUnavailableCode})
}

// writeModeRefused answers a Critical request refused by the operational-mode barrier, without detail.
func writeModeRefused(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "operation_unavailable"})
}

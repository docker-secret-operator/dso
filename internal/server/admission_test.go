package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/config"
)

func TestAdmissionBarrier_RotationRefused(t *testing.T) {
	s := newWebUIServer(t, policyTestToken)
	s.Config = &config.Config{Secrets: []config.SecretMapping{{Name: "db"}}}
	d, _ := installLedger(t)
	d.Seal()
	if err := audit.Admit(audit.AdmitRotation); err == nil {
		t.Fatal("precondition")
	}
	w := do(s, http.MethodPost, "/api/secrets/db/rotate", map[string]string{"Authorization": "Bearer " + policyTestToken})
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != `{"error":"operation_unavailable"}` {
		t.Fatal(w.Code, w.Body.String())
	}
}

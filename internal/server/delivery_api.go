package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/docker-secret-operator/dso/internal/deliverydiag"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"go.uber.org/zap"
)

// handleDelivery serves GET /api/delivery/{service}: the same read-only,
// evidence-only document as `dso diagnose delivery <service> --json`. It never
// returns secret values or host paths, never contacts Docker or a provider, and
// never touches the journal. Statuses describe what the journal RECORDS; even
// delivered_verified is not an inspection of the secret now mounted in a running
// container. Auth and method gating happen before this runs.
func (s *RESTServer) handleDelivery(w http.ResponseWriter, r *http.Request) {
	service := strings.TrimPrefix(r.URL.Path, "/api/delivery/")
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case service == "":
		http.Error(w, "service name required", http.StatusNotFound)
		return
	case !deliverydiag.ValidService(service):
		http.Error(w, "invalid service name", http.StatusBadRequest)
		return
	}
	dir := s.RecoveryStateDir
	if dir == "" {
		dir = recoveryview.DefaultStateDir
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(deliverydiag.Diagnose(dir, service)); err != nil {
		s.Logger.Error("Failed to encode delivery response", zap.Error(err))
	}
}

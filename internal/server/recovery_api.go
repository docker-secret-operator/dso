package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"go.uber.org/zap"
)

// recoveryResponse is the GET /api/recovery document: the `dso recovery list
// --json` shape (same field names, same meaning) minus the host-specific
// "state_dir" and "journal_path". Those are operator-local detail the browser
// has no use for, and an API response should not disclose internal paths; the
// CLI keeps them. Error text has the state directory redacted for the same reason.
type recoveryResponse struct {
	Schema        int                   `json:"schema_version"`
	Journal       string                `json:"journal_state"`
	JournalError  string                `json:"journal_error,omitempty"`
	AllBlocked    bool                  `json:"all_rotations_blocked"`
	Records       []recoveryview.Record `json:"records"`
	ResolvedCount int                   `json:"resolved_records"`
	Evidence      []string              `json:"preserved_files,omitempty"`
	Blocked       bool                  `json:"blocked"`
}

// handleRecovery serves the rotation-recovery view. It is strictly read-only:
// it reads the agent journal through recoveryview.Load (which never writes,
// quarantines or follows non-regular files) and exposes no mutation. It runs
// behind the global auth gate like every other /api route.
func (s *RESTServer) handleRecovery(w http.ResponseWriter, _ *http.Request) {
	dir := s.RecoveryStateDir
	if dir == "" {
		dir = recoveryview.DefaultStateDir
	}
	rep := recoveryview.Load(dir)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	resp := recoveryResponse{
		Schema: rep.Schema, Journal: rep.Journal, AllBlocked: rep.AllBlocked, Records: rep.Records,
		ResolvedCount: rep.ResolvedCount, Evidence: rep.Evidence, Blocked: rep.Blocked(),
		JournalError: strings.ReplaceAll(rep.JournalError, dir, "<state-dir>"),
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.Logger.Error("Failed to encode recovery response", zap.Error(err))
	}
}

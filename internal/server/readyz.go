package server

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"go.uber.org/zap"
)

// Readiness vs liveness
//
// /health answers "is the process up and serving HTTP?" and is always 200.
// /readyz answers "is this agent able to safely serve DSO's intended
// operations right now?" and is 503 when it is not. A container orchestrator
// should restart on /health failing and merely withhold traffic on /readyz.
//
// REQUIRED conditions (any failure => 503 "not_ready"):
//
//	config            the agent configuration is loaded
//	secret_cache      the secret cache is initialised
//	rotation_engine   the managed rotation engine is running (without it every
//	                  rotation route fails closed with 503)
//	rotation_journal  the rotation journal is not corrupt or unreadable (the
//	                  agent then blocks EVERY rotation until it is resolved).
//	                  An absent journal or state directory is fine: nothing has
//	                  been recorded yet. A per-service critical_error is not a
//	                  readiness failure: it blocks one service, and is reported
//	                  by /api/recovery and /api/delivery/{service}.
//
// OPTIONAL conditions (reported, never affect the status code):
//
//	container_watcher the Docker container watcher is wired
//	durable_audit     the durable audit file sink is installed
//
// Not checked: a live Docker or provider round-trip. Readiness reflects wiring
// and recorded state, not a probe of external systems, so it stays cheap and
// side-effect free on an unauthenticated route.
//
// Like /health, /readyz is public (orchestrator probes carry no credential),
// so the body is deliberately coarse: fixed vocabulary only, no paths, no
// error text, no versions, no service or secret names.

const (
	readyOK          = "ok"
	readyUnavailable = "unavailable"
	readyFailed      = "failed"
	readyDisabled    = "disabled"

	// journalCheckTTL bounds how often an unauthenticated caller can make the
	// handler read the journal from disk.
	journalCheckTTL = 5 * time.Second
)

type readyzResponse struct {
	Status   string            `json:"status"` // ready | not_ready
	Checks   map[string]string `json:"checks"`
	Optional map[string]string `json:"optional"`
}

type journalProbe struct {
	mu     sync.Mutex
	at     time.Time
	result string
}

func (p *journalProbe) check(dir string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.at.IsZero() && time.Since(p.at) < journalCheckTTL {
		return p.result
	}
	switch recoveryview.LoadStates(dir).Journal {
	case recoveryview.JournalCorrupt, recoveryview.JournalUnreadable:
		p.result = readyFailed
	default:
		p.result = readyOK
	}
	p.at = time.Now()
	return p.result
}

func okIf(b bool) string {
	if b {
		return readyOK
	}
	return readyUnavailable
}

func (s *RESTServer) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	dir := s.RecoveryStateDir
	if dir == "" {
		dir = recoveryview.DefaultStateDir
	}
	_, engineOK := s.rotationEngine()
	resp := readyzResponse{
		Checks: map[string]string{
			"config":           okIf(s.Config != nil),
			"secret_cache":     okIf(s.Cache != nil),
			"rotation_engine":  okIf(engineOK),
			"rotation_journal": s.journal.check(dir),
			// Durable audit is an integrity requirement (agent.audit.durable=required).
			"durable_audit": durableAuditCheck(),
		},
		Optional: map[string]string{
			"container_watcher": okIf(s.Reloader != nil),
		},
	}
	resp.Status = "ready"
	code := http.StatusOK
	for _, v := range resp.Checks {
		if v != readyOK {
			resp.Status, code = "not_ready", http.StatusServiceUnavailable
			break
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.Logger.Error("Failed to encode readyz response", zap.Error(err))
	}
}

// durableStatusFn is the durable audit health source; a variable only so tests can present a broken sink.
var durableStatusFn = audit.CurrentDurableStatus

// durableAuditCheck reports the required durable audit sink: ok only when it is installed, owned and not
// permanently broken; "failed" for a sink that is installed but cannot be trusted to persist events.
func durableAuditCheck() string {
	st := durableStatusFn()
	switch {
	case !st.Enabled:
		return readyUnavailable
	case !st.Healthy:
		return readyFailed
	}
	return readyOK
}

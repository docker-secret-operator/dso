package cli

import (
	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/observability"
)

// auditRuntimeSamples supplies the runtime metrics. The evidence directory is read once, here: evidence is
// only created while a writer opens the ledger, and a scrape must never wait for storage.
func auditRuntimeSamples(auditPath string, engine func() *agent.TriggerEngine) func() []observability.RuntimeSample {
	state, stateErr := audit.InspectState(auditPath)
	return func() []observability.RuntimeSample {
		var out []observability.RuntimeSample
		add := func(name string, v float64, labels ...string) {
			out = append(out, observability.RuntimeSample{Name: name, Labels: labels, Value: v})
		}
		flag := map[bool]float64{true: 1}
		s := audit.CurrentRuntimeStats()
		add("dso_audit_authorization_failures_total", float64(s.AuthorizationRefusals))
		for k, v := range s.Outcomes {
			add("dso_audit_operation_outcomes_total", float64(v), k.Kind, k.State)
		}
		if s.Installed {
			add("dso_audit_state", float64(s.State-audit.StateHealthy))
			add("dso_audit_incident_open", flag[s.IncidentOpen])
			add("dso_audit_verification_age_seconds", s.VerifiedAgeSeconds)
			add("dso_audit_write_in_progress_seconds", s.WriteInProgressSeconds)
			add("dso_audit_active_producers", float64(s.ActiveProducers))
			add("dso_audit_draining", flag[s.Draining])
			for _, q := range s.Queues {
				add("dso_audit_queue_depth", float64(q.Depth), q.Name)
				add("dso_audit_queue_capacity", float64(q.Capacity), q.Name)
			}
		}
		if stateErr == nil {
			add("dso_audit_evidence_files", float64(len(state.Evidence)))
			add("dso_audit_evidence_files_limit", float64(state.EvidenceLimit))
		}
		if e := engine(); e != nil && e.StateTracker != nil {
			if n, ok := e.StateTracker.ReconciliationRequired(); ok {
				add("dso_rotations_reconciliation_required", float64(n))
			}
		}
		return out
	}
}

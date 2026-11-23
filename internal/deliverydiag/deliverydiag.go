// Package deliverydiag answers, read-only and from recorded evidence only, "what
// do we know about secret delivery for this service?".
//
// Evidence source: the agent's rotation journal (<state-dir>/rotations.json),
// read through recoveryview. It is NOT a live probe: nothing here talks to
// Docker, a provider or the central ledger, and no secret value is ever read
// (the journal stores opaque version identities only). A status therefore means
// "what the journal records", never "what is true in the container now".
package deliverydiag

import (
	"regexp"
	"sort"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"github.com/docker-secret-operator/dso/internal/rotation"
)

// SchemaVersion of the diagnostics document (CLI --json and GET /api/delivery/{service}).
const SchemaVersion = 1

// Delivery statuses. Exactly one describes the service.
const (
	// StatusVerified: the newest journal record for the service completed AND the
	// agent recorded that every delivered file was probed (secrets_delivered).
	StatusVerified = "delivered_verified"
	// StatusReported: the newest record completed, but the journal holds no
	// verification evidence (ungated/legacy delivery, or a multi-target dispatch
	// not finalised). Delivery was reported, not independently verified.
	StatusReported = "reported_unverified"
	// StatusPending: a rotation is recorded as in progress (or awaiting rollback).
	StatusPending = "pending"
	// StatusBlocked: the guard refuses new rotations/deliveries for the service
	// (critical_error), or for every service (journal unreadable/corrupt).
	StatusBlocked = "blocked"
	// StatusFailed: the newest record ended in a recorded failure, partial
	// delivery or rollback.
	StatusFailed = "failed"
	// StatusUnknown: evidence is unavailable or does not cover this service. An
	// absent record is never read as successful delivery.
	StatusUnknown = "unknown"
)

// Record is the delivery-relevant, secret-free summary of one journal record.
type Record struct {
	RotationID            string    `json:"rotation_id,omitempty"`
	Secret                string    `json:"secret,omitempty"`
	Provider              string    `json:"provider,omitempty"`
	Strategy              string    `json:"strategy,omitempty"`
	Status                string    `json:"status"`
	Transition            string    `json:"last_transition,omitempty"`
	OperationState        string    `json:"operation_state,omitempty"`
	LastUpdate            time.Time `json:"last_update"`
	AttemptedVersion      string    `json:"attempted_version,omitempty"` // opaque journal identity, never a value
	GatedDelivery         bool      `json:"gated_delivery"`
	DeliveryVerified      bool      `json:"delivery_verified"`
	DeliveredVersionCount int       `json:"delivered_version_count"`
	DispatchTargets       int       `json:"dispatch_targets,omitempty"`
	DispatchFinalized     bool      `json:"dispatch_finalized"`
}

// Report is the diagnostics document.
type Report struct {
	Schema       int      `json:"schema_version"`
	Service      string   `json:"service"`
	Status       string   `json:"delivery_status"`
	Reason       string   `json:"reason"`
	JournalState string   `json:"journal_state"`
	Blocked      bool     `json:"blocked"`
	Secrets      []string `json:"secrets"`
	// Latest is the newest record for the service (nil when none is recorded).
	Latest *Record `json:"latest,omitempty"`
	// Records are every record attributed to the service, newest first.
	Records []Record `json:"records"`
	// UnattributedRecords counts journal records with no service_id (written by
	// older releases): they may concern this service but cannot be attributed.
	UnattributedRecords int      `json:"unattributed_records"`
	Limitations         []string `json:"limitations"`
}

var serviceNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// ValidService reports whether name is acceptable as a service identifier.
func ValidService(name string) bool { return serviceNameRE.MatchString(name) }

var baseLimitations = []string{
	"Evidence is the agent rotation journal only; no live probe of Docker, the provider or the central ledger was made.",
	"Whether the running container currently holds the delivered secret is not verified here.",
	"Desired-versus-applied version equality is not asserted: only the attempted version identity and the count of verified delivered versions are reported.",
}

// Diagnose reads the journal in stateDir read-only and reports delivery state for service.
func Diagnose(stateDir, service string) Report {
	return fromStates(recoveryview.LoadStates(stateDir), service)
}

func fromStates(res recoveryview.StatesResult, service string) Report {
	rep := Report{
		Schema: SchemaVersion, Service: service, JournalState: res.Journal,
		Secrets: []string{}, Records: []Record{}, Limitations: append([]string(nil), baseLimitations...),
	}
	switch res.Journal {
	case recoveryview.JournalStateDirMissing, recoveryview.JournalAbsent:
		rep.Status, rep.Reason = StatusUnknown, "no rotation journal exists, so no delivery has been recorded; this is not evidence of delivery"
		return rep
	case recoveryview.JournalUnreadable, recoveryview.JournalCorrupt:
		rep.Status, rep.Blocked = StatusBlocked, true
		rep.Reason = "the rotation journal is " + res.Journal + "; the agent blocks every rotation until it is resolved, and delivery state cannot be established"
		return rep
	}

	type rec struct {
		r *agent.RotationState
		k string
	}
	var mine []rec
	secrets := map[string]bool{}
	for k, r := range res.States {
		if r == nil {
			continue
		}
		if r.ServiceID == "" {
			rep.UnattributedRecords++
			continue
		}
		if r.ServiceID != service {
			continue
		}
		mine = append(mine, rec{r, k})
		if r.SecretName != "" {
			secrets[r.SecretName] = true
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].r.LastUpdate.Equal(mine[j].r.LastUpdate) {
			return mine[i].r.LastUpdate.After(mine[j].r.LastUpdate)
		}
		return mine[i].k < mine[j].k
	})
	for s := range secrets {
		rep.Secrets = append(rep.Secrets, s)
	}
	sort.Strings(rep.Secrets)
	for _, m := range mine {
		rep.Records = append(rep.Records, summarize(m.r))
	}
	if rep.UnattributedRecords > 0 {
		rep.Limitations = append(rep.Limitations, "Some journal records carry no service_id and cannot be attributed to any service; they are counted but not interpreted.")
	}
	// An unresolved critical_error anywhere in this service's records blocks it
	// regardless of what a newer record says (the guard refuses the service).
	for _, m := range mine {
		if m.r.Status == "critical_error" {
			rep.Status, rep.Blocked = StatusBlocked, true
			rep.Reason = "a rotation record for this service is in critical_error; the guard refuses new rotations of it until it is resolved (see `dso recovery explain`)"
			rep.Latest = &rep.Records[0]
			return rep
		}
	}
	if len(mine) == 0 {
		rep.Status, rep.Reason = StatusUnknown, "no journal record exists for this service; absence of a record is not evidence of delivery"
		return rep
	}
	rep.Latest = &rep.Records[0]
	rep.Status, rep.Reason = classify(mine[0].r)
	return rep
}

func classify(r *agent.RotationState) (status, reason string) {
	switch r.Status {
	case "in_progress":
		return StatusPending, "a rotation is recorded as in progress; delivery has not been recorded as finished (it blocks new rotations if inherited from a previous agent process)"
	case "rollback_required":
		return StatusFailed, "the latest rotation was recorded as requiring rollback; delivery did not complete"
	case "completed", "recovered":
		switch r.Transition {
		case rotation.TrDeliveryPartial:
			return StatusFailed, "delivery was recorded as partial: some, not all, files were delivered"
		case rotation.TrFailed, rotation.TrRolledBack, rotation.TrSignalFailed:
			return StatusFailed, "the latest rotation recorded transition " + r.Transition + "; delivery did not complete"
		}
		if r.DeliveryVerified && len(r.DeliveredVersions) > 0 && (r.DispatchTargets <= 1 || r.DispatchFinalized) {
			return StatusVerified, "the journal records every delivered file as delivered and probed (secrets_delivered) for a completed rotation"
		}
		if r.DispatchTargets > 1 && !r.DispatchFinalized {
			return StatusReported, "the rotation is recorded as completed but its multi-target dispatch was not finalised, so one target's evidence does not prove the whole dispatch"
		}
		return StatusReported, "the rotation is recorded as completed but the journal holds no delivery-verification evidence (ungated or legacy delivery)"
	}
	return StatusUnknown, "the latest record has an unrecognized status; this binary cannot interpret it"
}

func summarize(r *agent.RotationState) Record {
	return Record{
		RotationID: r.RotationID, Secret: r.SecretName, Provider: r.ProviderName, Strategy: r.Strategy,
		Status: r.Status, Transition: r.Transition, OperationState: r.OperationState, LastUpdate: r.LastUpdate,
		AttemptedVersion: r.SecretVersion, GatedDelivery: r.GatedDelivery, DeliveryVerified: r.DeliveryVerified,
		DeliveredVersionCount: len(r.DeliveredVersions), DispatchTargets: r.DispatchTargets, DispatchFinalized: r.DispatchFinalized,
	}
}

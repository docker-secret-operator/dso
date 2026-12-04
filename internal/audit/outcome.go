package audit

// Outcome is the persistence outcome of ONE audit request. It is distinct from writer health: a writer can
// become Broken while the current request's outcome is Unknown. Outcomes are never inferred from error text.
type Outcome int

const (
	// OutcomeDurable: write succeeded with a valid byte count, sync succeeded, post-sync ownership and size
	// verification succeeded, and the committed in-memory state advanced.
	OutcomeDurable Outcome = iota + 1
	// OutcomeNotStarted: rejected or cancelled before any persistence attempt; nothing was written.
	OutcomeNotStarted
	// OutcomeFailed: persistence was attempted and the implementation can ESTABLISH the record was not
	// committed (a verified, durably synced rollback).
	OutcomeFailed
	// OutcomeUnknown: persistence started but its final outcome cannot be established (in-flight deadline,
	// invalid write count, failed rollback, post-sync interference). Never retried automatically.
	OutcomeUnknown
)

func (o Outcome) String() string {
	switch o {
	case OutcomeDurable:
		return "durable"
	case OutcomeNotStarted:
		return "not_started"
	case OutcomeFailed:
		return "failed"
	case OutcomeUnknown:
		return "unknown"
	}
	return "invalid"
}

// Result is the typed result of one append or recorder request.
type Result struct {
	Outcome Outcome
	Reason  ReasonCode // stable code; ReasonNone for Durable
	Seq     uint64     // sequence number when Durable
	// Late is set when persistence completed AFTER the request's effective deadline. A late result is never
	// authorization: durable persistence and authorization eligibility are separate (see Authorizes).
	Late bool
}

// Authorizes reports whether the result may authorize the guarded operation: durable AND not late. A Durable
// result that completed after the deadline (Late) does not authorize anything.
func (r Result) Authorizes() bool { return r.Outcome == OutcomeDurable && !r.Late }

// Event is the metadata-only content of one audit record (never a secret value).
type Event struct {
	Kind, User, Provider, Secret, Container, Status string
	// OperationID and IncidentID are 32 lowercase hex characters; Reason is a stable code. They are written
	// only to a v2 ledger (a v1 ledger has no place for them and drops them).
	OperationID, IncidentID string
	Reason                  ReasonCode
}

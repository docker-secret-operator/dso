package audit

// EventClass is the audit class of an event. The class is NEVER chosen by a caller: it is looked up in
// the central registry from the (kind, status) pair, so a caller cannot downgrade a Critical event.
type EventClass int

const (
	// ClassCritical: access-granting or new privileged operations. Authorization: the operation may only
	// proceed once the event is durable (enforced from H2-D; H2-A only provides the mechanism).
	ClassCritical EventClass = iota + 1
	// ClassProtective: operations that remove access or protect runtime consistency. Never blocked by audit.
	ClassProtective
	// ClassOutcome: describes an operation that has ALREADY happened; must be recorded truthfully.
	ClassOutcome
	// ClassImportant: denials, failures and security-relevant observations.
	ClassImportant
	// ClassInformational: best effort.
	ClassInformational
)

func (c EventClass) String() string {
	switch c {
	case ClassCritical:
		return "critical"
	case ClassProtective:
		return "protective"
	case ClassOutcome:
		return "outcome"
	case ClassImportant:
		return "important"
	case ClassInformational:
		return "informational"
	}
	return "unclassified"
}

// Mandatory reports whether losing the event (or not knowing whether it was recorded) is an audit
// incident. Everything except Informational is mandatory.
func (c EventClass) Mandatory() bool { return c != ClassInformational }

// Event names and statuses used by existing call sites (a copy of the server package's constants; the
// registry test pins them). Reserved future events have no entry and are therefore unclassified.
type classKey struct{ kind, status string }

var registry = map[classKey]EventClass{
	{"secret_fetch", "success"}:                    ClassCritical,
	{"secret_fetch", "failed"}:                     ClassImportant,
	{"ipc_call", "denied"}:                         ClassImportant,
	{"auth_login", "success"}:                      ClassCritical,
	{"auth_login", "failure"}:                      ClassImportant,
	{"auth_login", "rate_limited"}:                 ClassImportant,
	{"auth_logout", "success"}:                     ClassProtective,
	{"session_revoke", "success"}:                  ClassProtective,
	{"sessions_revoke_others", "success"}:          ClassProtective,
	{"emergency_access_removal", "success"}:        ClassProtective,
	{"operation_interrupt", "resolved"}:             ClassProtective,
	{"operation_interrupt", "unresolved"}:           ClassProtective,
	{"vault_list", "success"}:                       ClassImportant,
	{"manual_rotation_triggered", "success"}:       ClassCritical,
	{"manual_rotation_triggered", "failure"}:       ClassImportant,
	{"test_notification_sent", "*"}:                ClassInformational,
	{"rotate", "*"}:                                ClassOutcome,
	{ActivationEvent, activationStatus}:            ClassCritical,
	{AuthorizationEvent, authorizedStatus}:         ClassCritical,
	{SecretAuthorizationEvent, authorizedStatus}:   ClassCritical,
	{SecretOutcomeEvent, "*"}:                      ClassOutcome,
	{RotationAuthorizationEvent, authorizedStatus}: ClassCritical,
	{RotationOutcomeEvent, "*"}:                    ClassOutcome,
	{DeliveryAuthorizationEvent, authorizedStatus}: ClassCritical,
	{DeliveryOutcomeEvent, "*"}:                    ClassOutcome,
	{OutcomeEvent, "*"}:                            ClassOutcome,
	{LifecycleEvent, lifecycleStatus}:              ClassCritical,
	{AckEvent, ackStatus}:                          ClassProtective,
}

// Classify returns the class of (kind, status) from the central registry. An exact (kind, status) entry
// wins over a (kind, "*") entry. ok is false for an unregistered event: callers must NOT treat that as
// Informational (the sink treats it as mandatory and counts it; the recorder rejects it).
func Classify(kind, status string) (EventClass, bool) {
	if c, ok := registry[classKey{kind, status}]; ok {
		return c, true
	}
	if c, ok := registry[classKey{kind, "*"}]; ok {
		return c, true
	}
	return 0, false
}

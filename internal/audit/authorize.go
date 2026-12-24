//go:build unix

package audit

// Operation-bound authorization foundation (H2-D.1). NOT connected to any production call site.
//
// An Authorization says: "the Critical audit record of THIS operation was durably persisted, in time, by this
// writer lifecycle, and the writer was still eligible at the instant the authorization was consumed". It adds
// no second state machine: eligibility is read from the writer's own health snapshot.
//
// Linearization: Consume succeeds by a compare-and-swap on the SAME atomic snapshot through which every
// incident, seal and close transition is published. The two are therefore totally ordered: a consumption
// either precedes a transition (the operation was authorized before it and counts as started) or follows it
// (refused). No writer mutex is held by Consume, and none is held across the guarded operation. An operation
// that already consumed its authorization is NOT cancelled by a later incident.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrNotAuthorized-family errors of the authorization foundation. None of them is retried automatically.
	ErrOperationInvalid       = errors.New("audit: invalid operation")
	ErrAuthorizationRefused   = errors.New("audit: authorization refused")
	ErrAuthorizationInvalid   = errors.New("audit: invalid authorization")
	ErrAuthorizationMismatch  = errors.New("audit: authorization belongs to a different operation")
	ErrAuthorizationUsed      = errors.New("audit: authorization already used")
	ErrAuthorizationExpired   = errors.New("audit: authorization expired")
	ErrAuthorizationCancelled = errors.New("audit: authorization cancelled")
	ErrWriterNotEligible      = errors.New("audit: the writer is not eligible to authorize")
)

type opKind int

const (
	opNone opKind = iota
	opLogin
	opSecretRelease
	opManualRotation
	opRotation
	opRedelivery
)

// Operation is a trusted description of one Critical operation. It can only be built by the constructors
// below, which fix the event kind, status and therefore the class: request data can never select them.
// Operations are comparable; every field is part of the authorization binding.
type Operation struct {
	kind                           opKind
	id                             string
	actor, provider, secret, scope string
}

// NewOperationID returns a secure 32-hex-character operation identity, or an error (no fallback).
func NewOperationID() (string, error) {
	return (&DurableSink{}).newIncidentID(nil)
}

// OperationID returns the operation identity.
func (o Operation) OperationID() string { return o.id }

func opField(name, v string, required bool) error {
	if v == "" {
		if required {
			return fmt.Errorf("%w: %s is required", ErrOperationInvalid, name)
		}
		return nil
	}
	if len(v) > MaxEventFieldBytes || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: %s is not a valid metadata field", ErrOperationInvalid, name) // never echo the value
	}
	return nil
}

func newOperation(o Operation) (Operation, error) {
	if !isLowerHex(o.id, 32) || o.id == strings.Repeat("0", 32) {
		return Operation{}, fmt.Errorf("%w: operation identity", ErrOperationInvalid)
	}
	if err := opField("actor", o.actor, true); err != nil {
		return Operation{}, err
	}
	needSecret := o.kind == opSecretRelease || o.kind == opManualRotation || o.kind == opRotation || o.kind == opRedelivery
	if err := opField("secret", o.secret, needSecret); err != nil {
		return Operation{}, err
	}
	if err := opField("provider", o.provider, o.kind == opSecretRelease); err != nil {
		return Operation{}, err
	}
	if err := opField("scope", o.scope, false); err != nil {
		return Operation{}, err
	}
	if oversize(o.event()) {
		return Operation{}, fmt.Errorf("%w: event too large", ErrOperationInvalid)
	}
	return o, nil
}

// NewLoginOperation describes one session publication for an already verified user.
func NewLoginOperation(id, actor string) (Operation, error) {
	return newOperation(Operation{kind: opLogin, id: id, actor: actor})
}

// NewSecretReleaseOperation describes one release of the named secret to one destination (scope, for example
// a container id; empty for a reply to the requesting actor). It never takes a secret value.
func NewSecretReleaseOperation(id, actor, provider, secretName, scope string) (Operation, error) {
	return newOperation(Operation{kind: opSecretRelease, id: id, actor: actor, provider: provider, secret: secretName, scope: scope})
}

// NewManualRotationOperation describes one operator-requested rotation.
func NewManualRotationOperation(id, actor, secretName string) (Operation, error) {
	return newOperation(Operation{kind: opManualRotation, id: id, actor: actor, secret: secretName})
}

// event is the audit record of the operation. The zero Operation yields an unregistered (refused) event.
func (o Operation) event() Event {
	ev := Event{User: o.actor, Provider: o.provider, Secret: o.secret, Container: o.scope, OperationID: o.id, Status: "success"}
	switch o.kind {
	case opLogin:
		ev.Kind, ev.Status = AuthorizationEvent, authorizedStatus
	case opSecretRelease:
		ev.Kind, ev.Status = SecretAuthorizationEvent, authorizedStatus
	case opManualRotation:
		ev.Kind = "manual_rotation_triggered"
	case opRotation:
		ev.Kind, ev.Status = RotationAuthorizationEvent, authorizedStatus
	case opRedelivery:
		ev.Kind, ev.Status = DeliveryAuthorizationEvent, authorizedStatus
	}
	return ev
}

type grant struct {
	sink     *DurableSink
	op       Operation
	lifeID   string
	deadline time.Time
	clock    func() time.Time
	gaps     uint64
	ctx      context.Context
	used     atomic.Bool
}

// Authorization is a single-use, in-memory permit. It cannot be built outside this package (a zero value is
// invalid), has no serialized form, and copies share the single use.
type Authorization struct{ g *grant }

// eligible reports why the snapshot does not permit authorization under lifecycle life ("" = it does).
func (d *DurableSink) ineligible(s *healthSnap, life string) string {
	switch {
	case s.closed || s.closing || !s.retained:
		return "writer closing or closed"
	case s.sealed:
		return "admission sealed"
	case s.state != StateHealthy:
		return "writer " + s.state.String()
	case s.markerFailed:
		return "state marker failed"
	case !s.lifeActive || s.lifeID == "":
		return "no durable active lifecycle"
	case s.lifeID != life:
		return "different lifecycle"
	case !s.v2:
		return "the audit schema cannot carry a durable operation identity"
	case d.now()-time.Duration(s.lastVerified) > staleFactor*d.interval:
		return "ownership verification is stale"
	case s.integrityOn:
		return d.integrityIneligible(s)
	}
	return ""
}

// refusedResult keeps the typed persistence result of an authorization refused after submission, so that the
// caller can record what became of a record that may exist.
type refusedResult struct {
	res   Result
	cause error
}

func (e *refusedResult) Error() string {
	msg := fmt.Sprintf("%v: outcome %s, late %v (%s)", ErrAuthorizationRefused, e.res.Outcome, e.res.Late, e.res.Reason)
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}
func (e *refusedResult) Unwrap() []error { return []error{ErrAuthorizationRefused, e.cause} }

// Authorize persists the operation's Critical record through the recorder and, only for a Durable result that
// arrived before the effective deadline on an eligible writer, returns an Authorization that expires at that
// same deadline. ctx cancellation also voids an unconsumed authorization.
func (r *Recorder) Authorize(ctx context.Context, op Operation) (a *Authorization, err error) {
	defer func() {
		if err != nil {
			authorizationRefusals.Add(1)
		}
	}()
	return r.authorizeWith(ctx, op, func(c context.Context) Result { return r.submit(c, op.event(), ClassCritical, true) })
}

func (r *Recorder) authorizeWith(ctx context.Context, op Operation, persist func(context.Context) Result) (*Authorization, error) {
	if op.kind == opNone {
		return nil, ErrOperationInvalid
	}
	d := r.sink
	s := d.snap.Load()
	life := s.lifeID
	if why := d.ineligible(s, life); why != "" {
		return nil, fmt.Errorf("%w: %w: %s", ErrAuthorizationRefused, ErrWriterNotEligible, why)
	}
	deadline := r.effectiveDeadline(ctx)
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	res := persist(dctx)
	if !res.Authorizes() || !r.clock().Before(deadline) || ctx.Err() != nil {
		return nil, &refusedResult{res: res}
	}
	if d.afterDurable != nil {
		d.afterDurable()
	}
	if why := d.ineligible(d.snap.Load(), life); why != "" {
		return nil, &refusedResult{res: res, cause: fmt.Errorf("%w: %s", ErrWriterNotEligible, why)}
	}
	if d.snap.Load().gaps != s.gaps {
		return nil, &refusedResult{res: res, cause: fmt.Errorf("%w: verification freshness was interrupted", ErrWriterNotEligible)}
	}
	return &Authorization{g: &grant{sink: d, op: op, lifeID: life, deadline: deadline, clock: r.clock, ctx: ctx, gaps: s.gaps}}, nil
}

// Consume uses the authorization for op, immediately before the operation's first security-sensitive action.
// It succeeds at most once. Any refusal after the identity check burns the authorization.
func (a *Authorization) Consume(ctx context.Context, op Operation) error {
	if a == nil || a.g == nil {
		return ErrAuthorizationInvalid
	}
	g := a.g
	if op != g.op {
		return ErrAuthorizationMismatch
	}
	if !g.used.CompareAndSwap(false, true) {
		return ErrAuthorizationUsed
	}
	d := g.sink
	for {
		if ctx.Err() != nil || g.ctx.Err() != nil {
			return ErrAuthorizationCancelled
		}
		old := d.snap.Load()
		if why := d.ineligible(old, g.lifeID); why != "" {
			return fmt.Errorf("%w: %s", ErrWriterNotEligible, why)
		}
		if old.gaps != g.gaps {
			return fmt.Errorf("%w: verification freshness was interrupted", ErrWriterNotEligible)
		}
		if !g.clock().Before(g.deadline) {
			return ErrAuthorizationExpired
		}
		next := *old
		sat(&next.consumed)
		if d.consumeHook != nil {
			d.consumeHook()
		}
		if d.snap.CompareAndSwap(old, &next) { // the linearization point
			return nil
		}
	}
}

// Seal permanently stops this writer instance from authorizing (first step of an orderly shutdown). Appends
// keep working so that accepted mandatory events can still be recorded.
func (d *DurableSink) Seal() { d.publish(func(s *healthSnap) { s.sealed = true }) }

// ForbidClean permanently prevents Close from recording a clean lifecycle (an incomplete shutdown).
func (d *DurableSink) ForbidClean() { d.publish(func(s *healthSnap) { s.noClean = true }) }

// SetCleanDeadline forbids a clean lifecycle unless finalization reaches its publication before t. A
// publication already inside a filesystem call cannot be cancelled.
func (d *DurableSink) SetCleanDeadline(t time.Time) { d.cleanBy.Store(t.UnixNano()) }

func (d *DurableSink) cleanDeadlinePassed() bool {
	by := d.cleanBy.Load()
	return by != 0 && time.Now().UnixNano() >= by
}

// OperationType is the trusted type of an Operation.
type OperationType int

const (
	OperationLogin          = OperationType(opLogin)
	OperationSecretRelease  = OperationType(opSecretRelease)
	OperationManualRotation = OperationType(opManualRotation)
)

// Type returns the operation type (0 for the invalid zero Operation).
func (o Operation) Type() OperationType { return OperationType(o.kind) }

// Status returns this writer's lock-free status.
func (d *DurableSink) Status() DurableStatus { return d.status() }

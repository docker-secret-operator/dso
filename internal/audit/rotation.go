//go:build unix

package audit

// Durable rotation intent (H2-D.4). One authorization covers one managed rotation: the rotated secret, the other
// secrets that the same destination containers need again, and those containers, from the moment it is consumed until
// Finish. It permits acquiring the cached values of the named secrets and delivering to those containers, nothing else.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

const (
	// RotationAuthorizationEvent records the intent permission, never progress or success.
	RotationAuthorizationEvent = "rotation_authorization"
	// RotationOutcomeEvent records how the authorized rotation ended.
	RotationOutcomeEvent = "rotation_outcome"
	// DeliveryAuthorizationEvent and DeliveryOutcomeEvent are the same pair for one re-delivery.
	DeliveryAuthorizationEvent = "delivery_authorization"
	DeliveryOutcomeEvent       = "delivery_outcome"
)

// Terminal states of one rotation. RotationNotExecuted: authorized, but no destination was changed.
const (
	RotationCommitted   = "committed"
	RotationFailed      = "failed"
	RotationNotExecuted = "not_executed"
	RotationUnknown     = "unknown"
	RotationCancelled   = "cancelled"
	RotationExpired     = "expired"
	RotationNotConsumed = "not_consumed"
)

var rotationOutcomeStatuses = map[string]bool{RotationCommitted: true, RotationFailed: true, RotationNotExecuted: true,
	RotationUnknown: true, RotationCancelled: true, RotationExpired: true, RotationNotConsumed: true}

// maxRotationDestinations bounds the containers of one authorization.
const maxRotationDestinations = 64

// RotationSpec is the scope of one rotation. ID is the rotation identity the journal uses ("rot-" and 16 hex digits).
// Secret is the rotated one. CoDelivered names the unchanged secrets that the destinations also use and therefore
// receive again; the ledger records all of them, the rotated one first.
type RotationSpec struct {
	ID, Actor, Provider, Secret string
	CoDelivered                 []string
	Destinations                []string
}

// maxRotationSecrets bounds the secret set of one authorization.
const maxRotationSecrets = 64

// rotationSecrets is the validated secret set, the rotated secret first.
func rotationSecrets(rotated string, co []string) ([]string, error) {
	rest := slices.Clone(co)
	slices.Sort(rest)
	rest = slices.DeleteFunc(slices.Compact(rest), func(s string) bool { return s == rotated })
	all := append([]string{rotated}, rest...)
	if len(all) > maxRotationSecrets || slices.ContainsFunc(all, func(s string) bool { return s == "" || strings.Contains(s, ",") }) {
		return nil, fmt.Errorf("%w: rotation secrets", ErrOperationInvalid)
	}
	return all, nil
}

type rotationKey struct{}

// RotationAuthorization is the open grant of one rotation.
type RotationAuthorization struct {
	secrets      []string
	extendable   bool // a rotation may add the replacement of a destination; a re-delivery never does
	mu           sync.Mutex
	destinations []string // the authorized containers, plus replacements registered for them (guarded by mu)
	closed       atomic.Bool
	finish       func(state string)
}

// RotationOperationID is the ledger operation identity of a journal rotation identity.
func RotationOperationID(rotationID string) (string, error) {
	hex, ok := strings.CutPrefix(rotationID, "rot-")
	if !ok || !isLowerHex(hex, 16) || hex == strings.Repeat("0", 16) {
		return "", fmt.Errorf("%w: rotation identity", ErrOperationInvalid)
	}
	return strings.Repeat("0", 16) + hex, nil
}

// destinationSummary records which containers were authorized, within the bounded field size.
func destinationSummary(ids []string) string {
	s := strings.Join(ids, ",")
	if len(s) <= MaxEventFieldBytes && utf8.ValidString(s) {
		return s
	}
	return fmt.Sprintf("%d destinations", len(ids))
}

// BeginRotation durably records the intent of one rotation, consumes the authorization and returns a context carrying
// the grant. Nothing of the rotation may happen unless it succeeds. The caller must call Finish exactly once, whatever
// happens next; until then the rotation is a registered audit producer.
func BeginRotation(ctx context.Context, spec RotationSpec) (context.Context, *RotationAuthorization, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	refuse := func(cause error) (context.Context, *RotationAuthorization, error) {
		return ctx, nil, fmt.Errorf("%w: %w", ErrSecretNotAuthorized, cause)
	}
	d := durable.Load()
	if d == nil {
		if testBypass() { // always false in a release build
			return ctx, &RotationAuthorization{finish: func(string) {}}, nil
		}
		return refuse(errors.New("no durable audit writer"))
	}
	r := d.rec.Load()
	if r == nil {
		return refuse(errors.New("no running recorder"))
	}
	if len(spec.Destinations) == 0 || len(spec.Destinations) > maxRotationDestinations || slices.Contains(spec.Destinations, "") {
		return refuse(fmt.Errorf("%w: rotation destinations", ErrOperationInvalid))
	}
	dests := slices.Clone(spec.Destinations)
	slices.Sort(dests)
	id, err := RotationOperationID(spec.ID)
	if err != nil {
		return refuse(err)
	}
	secrets, err := rotationSecrets(spec.Secret, spec.CoDelivered)
	if err != nil {
		return refuse(err)
	}
	op, err := newOperation(Operation{kind: opRotation, id: id, actor: spec.Actor, provider: spec.Provider,
		secret: strings.Join(secrets, ","), scope: destinationSummary(dests)})
	if err != nil {
		return refuse(err)
	}
	return beginGrant(ctx, r, op, secrets, dests, true, RotationOutcomeEvent)
}

// beginGrant authorizes op durably, consumes the authorization and returns the context carrying the grant.
func beginGrant(ctx context.Context, r *Recorder, op Operation, secrets, dests []string, extendable bool, outcomeKind string) (context.Context, *RotationAuthorization, error) {
	pctx, done := Producing(ctx)
	submit := func(state string) {
		countOutcome(strings.TrimSuffix(outcomeKind, "_outcome"), state)
		r.enqueue(Event{Kind: outcomeKind, User: op.actor, Provider: op.provider, Secret: op.secret, Container: op.scope,
			Status: state, OperationID: op.id}, true)
	}
	fail := func(state string, cause error) (context.Context, *RotationAuthorization, error) {
		if state != "" {
			submit(state)
		}
		done()
		return ctx, nil, fmt.Errorf("%w: %w", ErrSecretNotAuthorized, cause)
	}
	grant, err := r.Authorize(pctx, op)
	if err != nil {
		var rr *refusedResult
		state := ""
		if errors.As(err, &rr) {
			switch rr.res.Outcome {
			case OutcomeUnknown:
				state = RotationUnknown
			case OutcomeDurable:
				state = RotationNotConsumed
			}
		}
		return fail(state, err)
	}
	if err := grant.Consume(pctx, op); err != nil { // the operation-start linearization point
		switch {
		case errors.Is(err, ErrAuthorizationCancelled):
			return fail(RotationCancelled, err)
		case errors.Is(err, ErrAuthorizationExpired):
			return fail(RotationExpired, err)
		}
		return fail(RotationNotConsumed, err)
	}
	a := &RotationAuthorization{secrets: secrets, destinations: dests, extendable: extendable}
	a.finish = func(state string) {
		if !rotationOutcomeStatuses[state] {
			state = RotationUnknown
		}
		submit(state)
		done()
	}
	return context.WithValue(pctx, rotationKey{}, a), a, nil
}

// DeliverySpec is the scope of one re-delivery: the cached values of these secrets into this one container.
type DeliverySpec struct {
	Actor, Provider string
	Secrets         []string
	Destination     string
}

// BeginDelivery authorizes one re-delivery to a container that waits for its secrets. It is a new Critical operation,
// never a continuation of an earlier one. Its records are delivery_authorization and delivery_outcome; the final states
// are those of a rotation, RotationCommitted meaning delivered and released. Same contract as BeginRotation, except that
// its destinations cannot be extended.
func BeginDelivery(ctx context.Context, spec DeliverySpec) (context.Context, *RotationAuthorization, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	refuse := func(cause error) (context.Context, *RotationAuthorization, error) {
		return ctx, nil, fmt.Errorf("%w: %w", ErrSecretNotAuthorized, cause)
	}
	d := durable.Load()
	if d == nil {
		if testBypass() { // always false in a release build
			return ctx, &RotationAuthorization{finish: func(string) {}}, nil
		}
		return refuse(errors.New("no durable audit writer"))
	}
	r := d.rec.Load()
	if r == nil {
		return refuse(errors.New("no running recorder"))
	}
	secrets := slices.Clone(spec.Secrets)
	slices.Sort(secrets)
	secrets = slices.Compact(secrets)
	if spec.Destination == "" || len(secrets) == 0 || slices.ContainsFunc(secrets, func(s string) bool { return s == "" || strings.Contains(s, ",") }) {
		return refuse(fmt.Errorf("%w: delivery scope", ErrOperationInvalid))
	}
	id, err := NewOperationID()
	if err != nil {
		return refuse(err)
	}
	op, err := newOperation(Operation{kind: opRedelivery, id: id, actor: spec.Actor, provider: spec.Provider,
		secret: strings.Join(secrets, ","), scope: spec.Destination})
	if err != nil {
		return refuse(err)
	}
	return beginGrant(ctx, r, op, secrets, []string{spec.Destination}, false, DeliveryOutcomeEvent)
}

// Finish closes the grant and records the outcome. Only the first call counts. A lost outcome degrades the writer; it
// never changes what the rotation did and never causes it to be repeated.
func (a *RotationAuthorization) Finish(state string) {
	if a == nil || a.finish == nil || !a.closed.CompareAndSwap(false, true) {
		return
	}
	a.finish(state)
}

func openRotation(ctx context.Context) *RotationAuthorization {
	if ctx == nil || ctx.Err() != nil {
		return nil
	}
	a, _ := ctx.Value(rotationKey{}).(*RotationAuthorization)
	if a == nil || a.closed.Load() || len(a.secrets) == 0 {
		return nil
	}
	return a
}

// RequireRotation succeeds only inside the open rotation of exactly this secret.
func RequireRotation(ctx context.Context, secret string) error {
	if testBypass() {
		return nil
	}
	if a := openRotation(ctx); a != nil && slices.Contains(a.secrets, secret) {
		return nil
	}
	return ErrSecretNotAuthorized
}

// RequireDelivery succeeds only inside an open rotation that names this container as a destination. It is the check
// at every point that writes secret material into a container.
func RequireDelivery(ctx context.Context, containerID string) error {
	if testBypass() {
		return nil
	}
	if a := openRotation(ctx); a != nil && a.hasDestination(containerID) {
		return nil
	}
	return ErrSecretNotAuthorized
}

func (a *RotationAuthorization) hasDestination(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return id != "" && slices.Contains(a.destinations, id)
}

// AddDestination lets the open rotation also deliver to the container that replaces one of its destinations. It is for
// the trusted rotation code that created the replacement, after creating it; the replaced container must already be a
// destination, so a rotation can never be extended to an unrelated one. The ledger records the authorized containers;
// replacements are recorded by the rotation journal.
func AddDestination(ctx context.Context, replaced, replacement string) error {
	if testBypass() {
		return nil
	}
	a := openRotation(ctx)
	if a == nil || replacement == "" {
		return ErrSecretNotAuthorized
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.extendable || !slices.Contains(a.destinations, replaced) || len(a.destinations) >= 2*maxRotationDestinations {
		return ErrSecretNotAuthorized
	}
	if !slices.Contains(a.destinations, replacement) {
		a.destinations = append(a.destinations, replacement)
	}
	return nil
}

//go:build unix

package audit

// Secret-operation authorization (H2-D.3). The only operation that can be authorized today is the release of one
// named secret to one authenticated requester by the process that owns the audit writer. Every other secret
// acquisition or materialization calls RequireSecret without such a grant and is therefore denied.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

const (
	// SecretAuthorizationEvent records permission only, never acquisition or delivery.
	SecretAuthorizationEvent = "secret_authorization"
	// SecretOutcomeEvent records what actually happened under one authorization.
	SecretOutcomeEvent = "secret_outcome"
)

// Terminal states of one secret operation.
const (
	// SecretAcquired: obtained and handed to the reply; transmission to the requester was not observed.
	SecretAcquired          = "acquired"
	SecretDelivered         = "delivered"
	SecretAcquisitionFailed = "acquisition_failed"
	SecretDeliveryFailed    = "delivery_failed"
	SecretPartial           = "partial"
	SecretCancelled         = "cancelled"
	SecretExpired           = "expired"
	SecretNotConsumed       = "not_consumed"
	SecretUnknown           = "unknown"
)

var secretOutcomeStatuses = map[string]bool{SecretAcquired: true, SecretDelivered: true, SecretAcquisitionFailed: true,
	SecretDeliveryFailed: true, SecretPartial: true, SecretCancelled: true, SecretExpired: true, SecretNotConsumed: true,
	SecretUnknown: true}

// ErrSecretNotAuthorized: the secret action was not started (or its use was refused).
var ErrSecretNotAuthorized = errors.New("audit: secret operation is not authorized")

type secretKey struct{}

type activeSecret struct {
	provider, secret string
	closed           atomic.Bool
}

// RequireSecret is the check at every secret acquisition and materialization point: it succeeds only inside the
// ReleaseSecret operation that was authorized for exactly this provider and secret. Pass empty names where no
// operation can be authorized.
func RequireSecret(ctx context.Context, provider, secret string) error {
	if testBypass() {
		return nil
	}
	if ctx != nil {
		if a, _ := ctx.Value(secretKey{}).(*activeSecret); a != nil && !a.closed.Load() && ctx.Err() == nil &&
			a.provider == provider && a.secret == secret && secret != "" {
			return nil
		}
	}
	return ErrSecretNotAuthorized
}

// ReleaseSecret authorizes one release of secret from provider to actor, runs release exactly once and records what
// it reports. release does not run unless a durable authorization was consumed. Its context carries the grant that
// RequireSecret accepts, only until it returns. No audit lock is held while it runs. Nothing is retried. A lost
// outcome degrades the writer and never changes the returned result.
func ReleaseSecret(ctx context.Context, actor, provider, secret string, release func(context.Context) (state string, err error)) error {
	return ReleaseSecretScoped(ctx, actor, provider, secret, "", release)
}

// ReleaseSecretScoped is ReleaseSecret with the operation's destination or action recorded in the
// authorization binding and in both audit records (their container field), so that, for example, a
// vault deletion is distinguishable from a disclosure of the same secret.
func ReleaseSecretScoped(ctx context.Context, actor, provider, secret, scope string, release func(context.Context) (state string, err error)) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, done := Producing(ctx)
	defer done()
	refuse := func(cause error) error { return fmt.Errorf("%w: %w", ErrSecretNotAuthorized, cause) }
	d := durable.Load()
	if d == nil {
		if testBypass() { // always false in a release build
			_, err := release(ctx)
			return err
		}
		return refuse(errors.New("no durable audit writer"))
	}
	r := d.rec.Load()
	if r == nil {
		return refuse(errors.New("no running recorder"))
	}
	id, err := NewOperationID()
	if err != nil {
		return refuse(err)
	}
	op, err := NewSecretReleaseOperation(id, actor, provider, secret, scope)
	if err != nil {
		return refuse(err)
	}
	outcome := func(state string) {
		countOutcome("secret", state)
		r.enqueue(Event{Kind: SecretOutcomeEvent, User: op.actor, Provider: op.provider, Secret: op.secret,
			Container: op.scope, Status: state, OperationID: op.id}, true)
	}
	grant, err := r.Authorize(ctx, op)
	if err != nil {
		var rr *refusedResult
		if errors.As(err, &rr) {
			switch rr.res.Outcome {
			case OutcomeUnknown:
				outcome(SecretUnknown)
			case OutcomeDurable:
				outcome(SecretNotConsumed)
			}
		}
		return refuse(err)
	}
	if err := grant.Consume(ctx, op); err != nil { // the operation-start linearization point
		switch {
		case errors.Is(err, ErrAuthorizationCancelled):
			outcome(SecretCancelled)
		case errors.Is(err, ErrAuthorizationExpired):
			outcome(SecretExpired)
		default:
			outcome(SecretNotConsumed)
		}
		return refuse(err)
	}
	active := &activeSecret{provider: op.provider, secret: op.secret}
	state := SecretUnknown // kept if release panics
	defer func() {
		active.closed.Store(true)
		if !secretOutcomeStatuses[state] {
			state = SecretUnknown
		}
		outcome(state)
	}()
	state, err = release(context.WithValue(ctx, secretKey{}, active))
	return err
}

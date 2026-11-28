//go:build unix

package audit

// Authentication boundary over the durable writer (H2-D.2). These are the only paths that write the
// producer-reserved authentication kinds.

import (
	"context"
	"errors"
	"sync/atomic"
)

// ErrLoginUnavailable: no new login can be authorized now. It deliberately says nothing about why to the client;
// the wrapped error is for local diagnostics.
var ErrLoginUnavailable = errors.New("audit: authentication authorization is unavailable")

const unauthenticatedActor = "unauthenticated"

func loginRecorder() (*Recorder, error) {
	d := durable.Load()
	if d == nil {
		return nil, errors.New("no durable audit writer")
	}
	r := d.rec.Load()
	if r == nil || r.life.Load() != recLifeRunning {
		return nil, errors.New("no running recorder")
	}
	s := d.snap.Load()
	if why := d.ineligible(s, s.lifeID); why != "" {
		return nil, errors.New(why)
	}
	return r, nil
}

// LoginAvailable reports whether a new login could currently be authorized (a point-in-time check; the attempt's
// own record and Consume decide).
func LoginAvailable() error {
	if _, err := loginRecorder(); err != nil {
		return errors.Join(ErrLoginUnavailable, err)
	}
	return nil
}

// LoginAttempt is one admitted login. It is admitted BEFORE the credential is examined and holds the capacity to
// persist exactly one record, whichever way the verification ends (OD-D22). It authorizes nothing by itself.
type LoginAttempt struct {
	r              *Recorder
	life           string
	gaps           uint64
	used, released atomic.Bool
}

// AdmitLogin reserves one login attempt, or refuses it independently of any credential: writer not eligible, append
// in progress for more than half the authorization deadline (a stall), or too many attempts in progress. There is no
// time-window bound here: a refusal lasts only while the condition does (fairness and rate limits belong to the
// caller, which knows the client).
func AdmitLogin() (*LoginAttempt, error) {
	r, err := loginRecorder()
	if err != nil {
		return nil, errors.Join(ErrLoginUnavailable, err)
	}
	s := r.sink.snap.Load()
	r.mu.Lock()
	var why string
	switch {
	case r.life.Load() != recLifeRunning:
		why = "no running recorder"
	case !r.busySince.IsZero() && r.clock().Sub(r.busySince) >= r.opts.CriticalDeadline/2:
		why = "audit storage is not answering"
	case r.loginReserved >= telemetryCap:
		why = "too many login attempts in progress"
	}
	if why != "" {
		r.mu.Unlock()
		return nil, errors.Join(ErrLoginUnavailable, errors.New(why))
	}
	r.loginReserved++
	r.mu.Unlock()
	return &LoginAttempt{r: r, life: s.lifeID, gaps: s.gaps}, nil
}

// Release returns the attempt's capacity (not its place in the window). Safe to call more than once.
func (a *LoginAttempt) Release() {
	if a == nil || a.r == nil || !a.released.CompareAndSwap(false, true) {
		return
	}
	a.r.mu.Lock()
	a.r.loginReserved--
	a.r.mu.Unlock()
}

func (a *LoginAttempt) take() bool {
	return a != nil && a.r != nil && !a.released.Load() && a.used.CompareAndSwap(false, true)
}

// stillEligible is the final check shared by both ways an attempt can end.
func (a *LoginAttempt) stillEligible() error {
	d := a.r.sink
	s := d.snap.Load()
	if why := d.ineligible(s, a.life); why != "" {
		return errors.New(why)
	}
	if s.gaps != a.gaps {
		return errors.New("verification freshness was interrupted")
	}
	return nil
}

// Rejected records the rejected credential. The caller answers "invalid credentials" only on nil; every storage or
// writer problem yields the same error as for a correct password.
func (a *LoginAttempt) Rejected(ctx context.Context) error {
	if !a.take() {
		return ErrLoginUnavailable
	}
	a.r.sink.tel.offered.Add(1)
	ev := Event{Kind: "auth_login", User: unauthenticatedActor, Status: telemetryLoginRejected}
	res := a.r.submitLogin(ctx, ev, ClassImportant, true)
	if res.Outcome != OutcomeDurable || res.Late {
		return ErrLoginUnavailable
	}
	if err := a.stillEligible(); err != nil {
		return errors.Join(ErrLoginUnavailable, err)
	}
	return nil
}

// LoginPermit is the single-use permission to publish one session, bound to one durable operation identity.
type LoginPermit struct {
	r     *Recorder
	op    Operation
	grant *Authorization
}

// Authorize durably records the authorization of one new session for actor and returns the permit. When the record
// may exist although no permit is returned, the corresponding outcome is submitted.
func (a *LoginAttempt) Authorize(ctx context.Context, actor string) (*LoginPermit, error) {
	if !a.take() {
		return nil, ErrLoginUnavailable
	}
	r := a.r
	id, err := NewOperationID()
	if err != nil {
		return nil, errors.Join(ErrLoginUnavailable, err)
	}
	op, err := NewLoginOperation(id, actor)
	if err != nil {
		return nil, errors.Join(ErrLoginUnavailable, err)
	}
	p := &LoginPermit{r: r, op: op}
	p.grant, err = r.authorizeWith(ctx, op, func(c context.Context) Result {
		return r.submitLogin(c, op.event(), ClassCritical, false)
	})
	if err == nil {
		if e := a.stillEligible(); e != nil {
			p.Outcome(OutcomeNotConsumed)
			return nil, errors.Join(ErrLoginUnavailable, e)
		}
		return p, nil
	}
	var rr *refusedResult
	if errors.As(err, &rr) {
		switch {
		case rr.res.Outcome == OutcomeUnknown:
			p.Outcome(OutcomeUnknownState)
		case rr.res.Outcome == OutcomeDurable:
			p.Outcome(OutcomeNotConsumed)
		}
	}
	return nil, errors.Join(ErrLoginUnavailable, err)
}

// OperationID is the durable identity shared by the authorization and every outcome record.
func (p *LoginPermit) OperationID() string { return p.op.id }

// Consume commits the permission, immediately before the session is published. See Authorization.Consume.
func (p *LoginPermit) Consume(ctx context.Context) error {
	if p == nil || p.grant == nil {
		return ErrAuthorizationInvalid
	}
	return p.grant.Consume(ctx, p.op)
}

// Outcome submits what actually happened, without waiting for storage. It is mandatory: a rejected or lost
// submission is counted and degrades the writer; it never changes what happened to the session.
func (p *LoginPermit) Outcome(status string) {
	p.r.enqueue(Event{Kind: OutcomeEvent, User: p.op.actor, Status: status, OperationID: p.op.id}, true)
}

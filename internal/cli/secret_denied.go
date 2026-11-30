package cli

import (
	"context"
	"fmt"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// requireLocalSecretUse guards CLI-local actions that decrypt, reveal, write or materialize stored secrets,
// when the action resolves an unbounded, dynamically-discovered set of secrets (a whole compose file, a whole
// vault migration) rather than one named secret -- audit.ReleaseSecret's per-secret grant does not fit that
// shape. It uses the SAME coarse admission barrier TriggerReconciliation already uses for its own "iterate
// every configured secret" operation (audit.Admit), not a per-operation Authorization.
//
// This does NOT call audit.RequireDurable: that latch is process-wide and irreversible, so a shared helper
// must never set it on a caller's behalf (doing so once contaminates every later check in the same process,
// including unrelated callers that never asked for durable audit). Callers that need a fail-closed guarantee
// establish their own writer first (see startAuditFoundation in up.go/migrate.go, called before this); once
// they do, Admit correctly consults that real writer's health. A caller that never does so gets Admit's
// documented "outside the barrier" behavior -- the same limit this check always had. There is no direct
// fallback and no privileged bypass.
func requireLocalSecretUse(ctx context.Context) error {
	_ = ctx
	if err := audit.Admit(audit.AdmitSecretFetch); err != nil {
		return fmt.Errorf("denied: this local secret operation has no durable audit writer established in this process: %w", err)
	}
	return nil
}

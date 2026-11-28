package cli

import (
	"context"
	"fmt"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// requireLocalSecretUse guards CLI-local actions that decrypt, reveal, write or materialize stored secrets. The CLI
// has no audit writer and no agent-mediated operation exists for these actions, so they are denied (H2-D.3). There is
// no direct fallback and no privileged bypass.
func requireLocalSecretUse(ctx context.Context) error {
	if err := audit.RequireSecret(ctx, "", ""); err != nil {
		return fmt.Errorf("denied: this local secret operation cannot yet be authorized through the agent: %w", err)
	}
	return nil
}

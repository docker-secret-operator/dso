package watcher

import (
	"context"
	"fmt"
	"strings"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/internal/util"
	"github.com/docker/docker/api/types/container"
	"go.uber.org/zap"
)

// replacementAuthorized reports why a container may not be replaced (restart of a standalone container, or rolling)
// by the current rotation (nil: it may).
// It is checked before any change:
//   - the container is a destination of the open rotation;
//   - every secret it uses is the rotated one, because the replacement receives all of them.
//
// An original that itself carries the startup gate is allowed. Rollback only starts it again; it then waits at its gate
// until redeliverRestored authorizes a delivery of its own. The rotation's grant is never used for that.
func replacementAuthorized(ctx context.Context, target *TargetContainer, inspect container.InspectResponse) error {
	if audit.RequireSecret(ctx, "", "") == nil {
		return nil // only in dsotest builds
	}
	if err := audit.RequireDelivery(ctx, target.ID); err != nil {
		return err
	}
	for _, name := range target.Secrets {
		if err := audit.RequireRotation(ctx, strings.TrimSpace(name)); err != nil {
			return fmt.Errorf("secret %q is outside this rotation: %w", strings.TrimSpace(name), err)
		}
	}
	if inspect.Config == nil {
		return fmt.Errorf("%w: the container configuration is unavailable", audit.ErrSecretNotAuthorized)
	}
	return nil
}

// redeliverRestored serves a gated original that a failed rotation restarted. It runs after the rotation released the
// service, as an ordinary re-delivery: its own authorization, the operation guard and the audit mode all apply, and any
// refusal leaves the gate closed. The delivered values are the ones currently cached, not those of the earlier start.
func (r *ReloaderController) redeliverRestored(ctx context.Context, id, name string, labels map[string]string) {
	cctx, cancel := rotation.CleanupContext(ctx)
	defer cancel()
	res := r.redeliverGated(cctx, id, name, labels)
	r.Logger.Info("Restored original waits at its startup gate: re-delivery attempted",
		zap.String("id", util.ShortID(id)), zap.String("result", string(res)))
}

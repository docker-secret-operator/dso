package centralsvc

// Mandatory authorization for central-store mutations and lifecycle operations (OD-D49). It reuses the audit
// package's per-operation grant: nothing is read from, decrypted in or written to the store unless a durable
// authorization naming the actor, operation, scope and store was consumed. The store's own audit table is not
// a substitute.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/store"
)

// lifecycleProvider names authorizations that act on a whole store rather than on one project.
const lifecycleProvider = "central-store"

// PathRef identifies a file in an authorization record without an unbounded path.
func PathRef(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	sum := sha256.Sum256([]byte(abs))
	base := filepath.Base(abs)
	if len(base) > 48 {
		base = base[:48]
	}
	return base + "#" + hex.EncodeToString(sum[:8])
}

// AuthorizeLifecycle runs one store lifecycle operation (init, migrate, adopt, backup, restore) under a durable
// authorization. run reports an audit outcome state; an empty state with an error is recorded as unknown.
func AuthorizeLifecycle(ctx context.Context, actor, operation string, run func(context.Context) (string, error)) error {
	return audit.ReleaseSecretScoped(ctx, actor, lifecycleProvider, "*", operation, func(ctx context.Context) (string, error) {
		state, err := run(ctx)
		switch {
		case state != "":
			return state, err
		case err != nil:
			return audit.SecretUnknown, err
		}
		return audit.SecretDelivered, nil
	})
}

// authorized runs one mutation of project (and environment, when not empty) under a durable authorization.
// subject is the secret name, or "*" for a project or environment operation. A failure that is known to have
// changed nothing is recorded as failed; any other failure as unknown. Nothing is retried.
func (s *Service) authorized(ctx context.Context, actor, project, environment, subject, operation string, run func(context.Context) error) error {
	provider := s.centralProvider(project, environment)
	if environment == "" {
		provider = s.centralProvider(project, "-")
	}
	if subject == "" {
		subject = "*"
	}
	if s.StoreRef != "" {
		operation += " @" + s.StoreRef
	}
	return audit.ReleaseSecretScoped(ctx, actor, provider, subject, operation, func(ctx context.Context) (string, error) {
		err := run(ctx)
		switch {
		case err == nil:
			return audit.SecretDelivered, nil
		case errors.Is(err, store.ErrNotFound), errors.Is(err, ErrWrongRootKey), errors.Is(err, ErrBindingCorrupt), errors.Is(err, ErrSchemaNotCurrent):
			return audit.SecretAcquisitionFailed, err
		}
		return audit.SecretUnknown, err
	})
}

// actor is the caller recorded for operations whose signature carries none.
func (s *Service) actorName() string {
	if s.Actor != "" {
		return s.Actor
	}
	return "local"
}

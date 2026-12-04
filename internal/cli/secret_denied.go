package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/vault"
)

// Local-mode vault access from a CLI process. A command that touches the vault itself (up, migrate) first
// establishes its own durable audit writer and then uses the same durable per-operation authorization as the
// agent. A whole-command admission check is not an authorization: the vault is opened, initialized or written
// only inside an authorized operation, and without an eligible writer it is refused. There is no direct
// fallback and no privileged bypass.

// localActor is the trusted identity of a local command: the real UID of this process.
func localActor() string { return fmt.Sprintf("uid:%d", os.Getuid()) }

// localAuditPath is the ledger a local-mode command takes ownership of: the agent's own.
func localAuditPath() string {
	if testDurableAuditPath != nil {
		return testDurableAuditPath()
	}
	return agent.DurableAuditPath()
}

// openLocalVault authorizes opening (and therefore decrypting) the vault for one project and action, then
// opens it. With initialize set, a vault that cannot be loaded is created first, as 'migrate' promises on a
// first run; the project-wide authorization is recorded under the secret name "*".
func openLocalVault(ctx context.Context, scope, project string, initialize bool) (v *vault.Vault, err error) {
	err = audit.ReleaseSecretScoped(ctx, localActor(), project, "*", scope, func(context.Context) (string, error) {
		var lerr error
		v, lerr = vault.LoadDefault()
		if lerr != nil && initialize {
			if ierr := vault.InitDefault(); ierr == nil {
				fmt.Println("Initialized a new local DSO vault.")
				v, lerr = vault.LoadDefault()
			}
		}
		if lerr != nil {
			return audit.SecretAcquisitionFailed, lerr
		}
		return audit.SecretAcquired, nil
	})
	if err != nil {
		return nil, err
	}
	return v, nil
}

// setLocalVault performs one authorized vault write.
func setLocalVault(ctx context.Context, v *vault.Vault, project, path, value string) error {
	return audit.ReleaseSecretScoped(ctx, localActor(), project, path, "vault:set", func(context.Context) (string, error) {
		switch err := v.Set(project, path, value); {
		case err == nil:
			return audit.SecretDelivered, nil
		case vault.IsCommitted(err):
			return audit.SecretUnknown, err
		default:
			return audit.SecretDeliveryFailed, err
		}
	})
}

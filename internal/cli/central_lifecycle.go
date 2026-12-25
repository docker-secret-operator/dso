package cli

// Explicit central-store lifecycle commands (OD-D50). No other command migrates or adopts a store.

import (
	"errors"
	"fmt"

	"github.com/docker-secret-operator/dso/internal/centralsvc"
	"github.com/spf13/cobra"
)

func centralMigrateCmd(f *centralFlags) *cobra.Command {
	return &cobra.Command{
		Use: "migrate", Args: cobra.NoArgs, Short: "Explicitly migrate an existing central store to the current schema",
		Long: `Upgrades the schema of an existing central store. This is the only command that
migrates one. Before changing anything it writes a verified pre-migration copy of
the database beside it (<db>.pre-migration-v<N>-*.bak); the authorization for the
migration covers that copy. It does not adopt an unbound store: run
'dso central adopt' afterwards if needed.

Offline only: stop the agent. Requires an initialized, activated audit ledger
('dso audit init --schema-v2'). A failure may leave the schema partly migrated;
inspect it and the pre-migration copy before doing anything else.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return f.storeLifecycle(cmd, "central:migrate with pre-migration copy beside ", func() error {
				kp, err := f.keyProvider(cmd)
				if err != nil {
					return err
				}
				from, to, err := centralsvc.Migrate(cmd.Context(), f.db, kp)
				if errors.Is(err, centralsvc.ErrAlreadyCurrent) {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Nothing to migrate: schema %d is current.\n", from)
					return nil
				}
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Migrated schema %d to %d.\n", from, to)
				return nil
			})
		},
	}
}

func centralAdoptCmd(f *centralFlags) *cobra.Command {
	return &cobra.Command{
		Use: "adopt", Args: cobra.NoArgs, Short: "Explicitly bind an existing unbound central store to this root key",
		Long: `Establishes the missing key binding of a current-schema store. The key must
unwrap every project data key already in it. A store bound to another key, or
with a damaged binding, is refused and never overwritten.

Offline only: stop the agent. Requires an initialized, activated audit ledger.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return f.storeLifecycle(cmd, "central:adopt ", func() error {
				kp, err := f.keyProvider(cmd)
				if err != nil {
					return err
				}
				err = centralsvc.Adopt(cmd.Context(), f.db, kp)
				if errors.Is(err, centralsvc.ErrAlreadyCurrent) {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Nothing to adopt: the store is already bound to this key.")
					return nil
				}
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Store bound to the configured root key.")
				return nil
			})
		},
	}
}

// storeLifecycle runs an operation on an existing store under a durable authorization naming it.
func (f *centralFlags) storeLifecycle(cmd *cobra.Command, operation string, run func() error) error {
	if err := f.requireCommon(); err != nil {
		return err
	}
	if err := requireExistingDatabase(f.db, "run dso central init first", "symlinks and directories are not accepted"); err != nil {
		return err
	}
	return f.lifecycle(cmd, operation+centralsvc.PathRef(f.db), func() (string, error) { return "", run() })
}

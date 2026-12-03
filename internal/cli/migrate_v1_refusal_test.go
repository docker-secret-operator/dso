package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// On a ledger that cannot carry a durable operation identity, a confirmed migration is refused and
// neither creates a vault nor writes the migrated compose file.
func TestSecretEnforced_MigrateOnV1LedgerChangesNothing(t *testing.T) {
	setupIsolatedProject(t, "basic")
	secretEnforced(t)
	var err error
	captureStdout(t, func() { err = runMigrate(migrateOptions{confirm: true, envFileFlag: ".env"}) })
	if !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(os.Getenv("HOME"), ".dso", "vault.enc"), migratedComposeFilename} {
		if _, serr := os.Stat(p); serr == nil {
			t.Error("created despite the refusal:", p)
		}
	}
}

package cli

import (
	"os"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// requireAuthorizingLedger activates schema v2 on a disposable ledger through the production activation,
// which is root-only. 'make test-security-qualification' runs these tests as namespace-local root and fails
// if they do not execute.
func requireAuthorizingLedger(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED without root: run by scripts/qualify-security.sh")
	}
	if _, err := audit.ActivateSchemaV2(path, false); err != nil {
		t.Fatal(err)
	}
}

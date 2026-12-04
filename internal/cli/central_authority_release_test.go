package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// Release behaviour: without an eligible writer the real authority refuses.
func TestSecretEnforced_CentralAuthorityNeedsAnInitializedLedger(t *testing.T) {
	secretEnforced(t)
	_, p := stateDir(t)
	testDurableAuditPath = func() string { return p }
	t.Cleanup(func() { testDurableAuditPath = nil; audit.SetDurable(nil) })
	if _, err := realCentralAuthority(); err == nil || !strings.Contains(err.Error(), "exclusive ownership") {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("a ledger was created")
	}
}

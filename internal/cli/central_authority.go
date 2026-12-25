package cli

import (
	"fmt"

	"github.com/docker-secret-operator/dso/internal/auditgate"
	"go.uber.org/zap"
)

// centralAuthority gives a central command that discloses, mutates or administers a store its audit writer: it
// takes exclusive ownership of the audit ledger for the command's duration. The agent does not hold the
// central store's key or database for these commands, so they are offline-only; while an agent owns the ledger they
// are refused, and nothing runs without a writer. Tests of unrelated command behaviour replace it.
var centralAuthority = func() (func(), error) {
	_, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: localAuditPath()})
	if err != nil {
		return nil, fmt.Errorf("this central operation needs exclusive ownership of an initialized audit ledger (stop the agent first): %w", err)
	}
	return teardown, nil
}

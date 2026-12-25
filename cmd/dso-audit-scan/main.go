//go:build unix

// Command dso-audit-scan is a standalone, READ-ONLY compatibility scanner for a durable audit ledger. It takes
// no lock and never writes. Scan a quiescent ledger or a consistent snapshot. Exit codes: 0 compatible,
// 10 incompatible, 11 unreadable, 12 unstable (the file changed during the scan), 13 recovery required,
// 14 inconclusive.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/docker-secret-operator/dso/internal/audit"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: dso-audit-scan <ledger path>")
		return 2
	}
	rep, err := audit.ScanCompatibility(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "dso-audit-scan: cannot read the ledger")
		return 11
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		return 11
	}
	switch rep.Verdict {
	case audit.ScanCompatible:
		return 0
	case audit.ScanUnstable:
		return 12
	case audit.ScanRecoveryRequired:
		return 13
	case audit.ScanInconclusive:
		return 14
	}
	return 10
}

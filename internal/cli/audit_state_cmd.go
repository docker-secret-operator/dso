//go:build unix

package cli

// `dso audit init` and `dso audit adopt` (H2-D.1): the explicit, root-only, host-local command boundary over the
// existing library operations. They never start the agent, repair or truncate a ledger, acknowledge an incident,
// activate a schema or overwrite existing state, and there is no force option.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/docker-secret-operator/dso/internal/audit"
)

const exitAuditStateRefused = 14 // initialization or adoption was refused; nothing was published

// auditStateJSON is the stable --json document of `audit init` and `audit adopt`.
type auditStateJSON struct {
	Status string `json:"status"` // initialized | adopted | refused
	Code   string `json:"code,omitempty"`
}

// auditStateDeps are injected so that tests never need root or a real installation.
type auditStateDeps struct {
	euid  func() int
	init  func(path string) error
	adopt func(path string, req audit.AdoptRequest) error
}

func defaultAuditStateDeps() auditStateDeps {
	return auditStateDeps{euid: os.Geteuid, init: audit.InitializeLedger, adopt: audit.AdoptLegacyLedger}
}

// auditStateCode maps an error to a stable code; error texts (which can contain paths) are not printed.
func auditStateCode(err error) string {
	for _, m := range []struct {
		err  error
		code string
	}{
		{audit.ErrNotAuthorized, "not_authorized"}, {audit.ErrAuditAlreadyInitialized, "already_initialized"},
		{audit.ErrAdoptionRefused, "adoption_refused"}, {audit.ErrAuditUnexpectedState, "unexpected_existing_state"},
		{audit.ErrAuditLocked, "ledger_owned_by_another_process"}, {audit.ErrAuditUnsafePath, "unsafe_path"},
		{audit.ErrAuditMarker, "state_marker_problem"}, {os.ErrNotExist, "path_missing"},
	} {
		if errors.Is(err, m.err) {
			return m.code
		}
	}
	return "failed"
}

var auditStateText = map[string]string{
	"not_authorized":                  "this command must be run as root on the host",
	"invalid_path":                    "--ledger must be an absolute, clean path to a file named audit.jsonl",
	"confirmation_required":           "the explicit confirmation flags are missing",
	"already_initialized":             "audit state already exists here; initialization never replaces it",
	"adoption_refused":                "the ledger does not satisfy the adoption requirements or does not match the confirmed record count and tip hash",
	"unexpected_existing_state":       "existing ledger content or evidence was found; nothing was changed",
	"ledger_owned_by_another_process": "another process (the agent?) owns this ledger",
	"unsafe_path":                     "the state directory or a state file does not meet the ownership and permission policy",
	"state_marker_problem":            "the state marker could not be examined or published",
	"path_missing":                    "the state directory (or the ledger to adopt) does not exist; it is not created",
	"failed":                          "the operation failed; inspect the state before retrying",
}

func reportAuditState(out io.Writer, asJSON bool, status, code string) error {
	doc := auditStateJSON{Status: status, Code: code}
	if asJSON {
		if err := json.NewEncoder(out).Encode(doc); err != nil {
			return err
		}
	} else if code == "" {
		_, _ = fmt.Fprintf(out, "Audit state: %s. The agent was not started.\n", status)
	} else {
		_, _ = fmt.Fprintf(out, "Audit state: REFUSED (%s): %s\n", code, auditStateText[code])
	}
	if code != "" {
		return &exitCodeError{exitAuditStateRefused, fmt.Errorf("audit state refused: %s", code)}
	}
	return nil
}

func validLedgerPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && filepath.Base(p) == "audit.jsonl"
}

func newAuditStateCmds(deps auditStateDeps) []*cobra.Command {
	var (
		ledger, tip            string
		records                uint64
		newInstall, provenance bool
		asJSON                 bool
	)
	// run applies the checks common to both commands, then the operation.
	run := func(cmd *cobra.Command, confirmed bool, status string, op func() error) error {
		out := cmd.OutOrStdout()
		switch {
		case deps.euid() != 0:
			return reportAuditState(out, asJSON, "refused", "not_authorized")
		case !validLedgerPath(ledger):
			return reportAuditState(out, asJSON, "refused", "invalid_path")
		case !confirmed:
			return reportAuditState(out, asJSON, "refused", "confirmation_required")
		}
		// The library would create a missing directory with its own defaults; the command never does, so the
		// directory (and its parents' ownership and mode) stays a deliberate installation step.
		if _, err := os.Lstat(filepath.Dir(ledger)); err != nil {
			return reportAuditState(out, asJSON, "refused", auditStateCode(err))
		}
		if err := op(); err != nil {
			return reportAuditState(out, asJSON, "refused", auditStateCode(err))
		}
		return reportAuditState(out, asJSON, status, "")
	}
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize NEW audit state (root, host-local, explicit)",
		Args:  cobra.NoArgs,
		Long: `Creates the durable audit state of a NEW installation in an existing, protected
state directory. It refuses if a state marker, ledger content or recovery
evidence already exists, and never overwrites anything. An interrupted
initialization (an empty ledger without a marker) is completed.

This is not recovery. Do not use it to replace state that was lost: record that
loss and follow your recovery procedure.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, newInstall, "initialized", func() error { return deps.init(ledger) })
		},
	}
	initCmd.Flags().BoolVar(&newInstall, "confirm-new-installation", false, "confirm that this is a new installation with no earlier audit history")
	adoptCmd := &cobra.Command{
		Use:   "adopt",
		Short: "Adopt a legacy audit ledger (root, host-local, explicit)",
		Args:  cobra.NoArgs,
		Long: `Binds new audit state to a ledger written before the state marker existed. Under
exclusive ownership the whole chain is verified and must equal the record count
and tip hash you confirm. No ledger byte is changed; a torn tail, an invalid
record or existing state is refused.

The confirmed count and tip only identify the ledger you inspected. They do NOT
prove that it is authentic, complete or not rolled back. If you hold an
independently stored earlier record count and hash, compare it first.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, provenance && records > 0 && tip != "", "adopted", func() error {
				return deps.adopt(ledger, audit.AdoptRequest{ConfirmProvenance: provenance, ExpectedRecords: records, ExpectedTipHash: tip})
			})
		},
	}
	adoptCmd.Flags().Uint64Var(&records, "expect-records", 0, "the record count of the ledger you inspected")
	adoptCmd.Flags().StringVar(&tip, "expect-tip", "", "the tip hash (64 lowercase hex) of the ledger you inspected")
	adoptCmd.Flags().BoolVar(&provenance, "confirm-legacy-provenance", false, "confirm that this ledger is this installation's own legacy audit history")
	for _, c := range []*cobra.Command{initCmd, adoptCmd} {
		c.Flags().StringVar(&ledger, "ledger", "", "absolute path of the audit ledger (no default)")
		c.Flags().BoolVar(&asJSON, "json", false, "print the result as one JSON document")
		c.SilenceUsage = true
	}
	return []*cobra.Command{initCmd, adoptCmd}
}

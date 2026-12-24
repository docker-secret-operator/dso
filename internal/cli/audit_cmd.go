package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
)

// auditFileVerifyJSON is the stable --json document of `dso audit verify`.
type auditFileVerifyJSON struct {
	Status      string  `json:"status"` // verified | integrity_failure | unavailable
	RecordCount *int    `json:"record_count,omitempty"`
	TipSeq      *uint64 `json:"tip_seq,omitempty"`
	Reason      string  `json:"reason,omitempty"`
}

// NewAuditCmd is `dso audit`: inspection of the agent's durable audit file, and explicit state setup.
func NewAuditCmd() *cobra.Command {
	parent := &cobra.Command{Use: "audit", Short: "Inspect and set up the agent's durable audit file"}
	var (
		file   string
		asJSON bool
	)
	verify := &cobra.Command{
		Use:   "verify",
		Short: "Verify the agent's durable audit file hash chain (read-only)",
		Args:  cobra.NoArgs,
		Long: `Recomputes the hash chain of the agent's durable audit file
(default ` + "/var/lib/dso/state/audit.jsonl" + `) and reports whether it is internally
consistent. It never modifies, creates or repairs the file. This is NOT the
central store's audit log; see ` + "`dso central audit verify`" + ` for that.

An unterminated final line (a write that was never acknowledged, for example
interrupted by a crash) is ignored, exactly as the agent ignores it on restart.

Exit status:
  0   verified (an empty file is verified)
  1   usage error, or any other command failure
  10  integrity failure: a record, link or sequence number does not match
  11  verification unavailable: the file is missing, unreadable, or not a
      regular file; this is not evidence of tampering
Codes 10 and 11 are shared with ` + "`dso central audit verify`" + `.

--json prints exactly one document on stdout, also on failure.

Limitations. The chain is unkeyed: anyone who can write the file can recompute
it, so "verified" does NOT prove authenticity. It cannot detect deletion of the
newest records, replacement by an older valid copy, or events that happened
while the agent could not persist them (see dso_audit_durable_write_failures_total).
The audit file is best effort, not a guaranteed or fail-closed audit trail.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := file
			if path == "" {
				path = agent.DurableAuditPath()
			}
			doc, failure := verifyAuditFile(path)
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(doc); err != nil {
					return err
				}
				return failure
			}
			switch doc.Status {
			case "verified":
				_, _ = fmt.Fprintf(out, "Audit file: VERIFIED (%d records)\n", *doc.RecordCount)
				_, _ = fmt.Fprintln(out, "Note: the chain is unkeyed. This does not prove authenticity, and cannot detect deleted newest records, rollback to an older valid copy, or events lost while persistence was unavailable.")
			case "integrity_failure":
				_, _ = fmt.Fprintln(out, "Audit file: INTEGRITY FAILURE")
				_, _ = fmt.Fprintf(out, "Reason: %s\n", printableUntrusted(doc.Reason))
			default:
				_, _ = fmt.Fprintln(out, "Audit file: VERIFICATION UNAVAILABLE (this is not evidence of tampering)")
				_, _ = fmt.Fprintf(out, "Reason: %s\n", printableUntrusted(doc.Reason))
			}
			return failure
		},
	}
	verify.Flags().StringVar(&file, "file", "", "audit file to verify (default: the agent's durable audit file)")
	verify.Flags().BoolVar(&asJSON, "json", false, "print the result as one JSON document")
	parent.AddCommand(verify)

	var (
		expFile string
		expOut  string
	)
	export := &cobra.Command{
		Use:   "export",
		Short: "Export the agent's durable audit file as verified NDJSON (read-only)",
		Args:  cobra.NoArgs,
		Long: `Verifies the whole hash chain of the agent's durable audit file and, only if it
verifies, writes every record as one JSON object per line (NDJSON), the same
format as GET /api/audit/export. Nothing is written to stdout on failure, so a
broken or unreadable file can never produce an export that looks valid. The
audit file itself is never modified.

By default the export goes to stdout. With --output FILE it is written to a new
file (mode 0600); an existing file is never overwritten.

Exit status is the same as ` + "`dso audit verify`" + `: 10 integrity failure, 11 unavailable.

The chain is unkeyed and the audit file is best effort; an export is not proof
of authenticity or completeness (see ` + "`dso audit verify --help`" + `).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := expFile
			if path == "" {
				path = agent.DurableAuditPath()
			}
			doc, failure := verifyAuditFile(path)
			if failure != nil {
				return failure
			}
			// The records are staged in a private file first, so a failure leaves no partial export behind.
			stage := ""
			if expOut != "" {
				if _, err := os.Lstat(expOut); err == nil {
					return fmt.Errorf("cannot create output file: %s already exists", expOut)
				}
				stage = filepath.Dir(expOut)
			}
			spool, err := audit.SpoolVerified(path, stage, *doc.RecordCount, func(w io.Writer, r audit.Record) error {
				return json.NewEncoder(w).Encode(r) // #nosec G117 -- Record carries the secret name only
			})
			if err != nil {
				return &exitCodeError{exitAuditUnavailable, fmt.Errorf("audit export failed, nothing was written: %s", printableUntrusted(err.Error()))}
			}
			defer func() { _ = spool.Close(); _ = os.Remove(spool.Name()) }()
			if expOut != "" {
				// link(2) never replaces an existing file
				if err := os.Link(spool.Name(), expOut); err != nil {
					return fmt.Errorf("cannot create output file: %w", err)
				}
				return nil
			}
			_, err = io.Copy(cmd.OutOrStdout(), spool)
			return err
		},
	}
	export.Flags().StringVar(&expFile, "file", "", "audit file to export (default: the agent's durable audit file)")
	export.Flags().StringVar(&expOut, "output", "", "write to this new file (mode 0600) instead of stdout")
	parent.AddCommand(export)

	var incFile string
	incident := &cobra.Command{
		Use:   "incident",
		Short: "Show the ledger's open incident and last acknowledgment, if any (read-only)",
		Args:  cobra.NoArgs,
		Long: `Reads the agent's durable audit marker and reports whether an incident is
currently open, and the most recent acknowledgment recorded, if any. It takes
no lock and never conflicts with a running agent: unlike 'dso audit ack', this
is safe to run at any time.

An open incident's ID and lifecycle are exactly what 'dso audit ack' needs.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := incFile
			if path == "" {
				path = agent.DurableAuditPath()
			}
			open, lastAck, err := audit.InspectIncident(path)
			if err != nil {
				return &exitCodeError{exitAuditUnavailable, fmt.Errorf("incident inspection unavailable: %s", printableUntrusted(err.Error()))}
			}
			out := cmd.OutOrStdout()
			if open != nil {
				_, _ = fmt.Fprintf(out, "Open incident: %s (lifecycle %s, severity %s, reason %s)\n", open.ID, open.Lifecycle, open.Severity, open.Reason)
				_, _ = fmt.Fprintf(out, "Acknowledge with: dso audit ack %s %s\n", open.ID, open.Lifecycle)
			} else {
				_, _ = fmt.Fprintln(out, "No open incident.")
			}
			if lastAck != nil {
				_, _ = fmt.Fprintf(out, "Last acknowledgment: incident %s, lifecycle %s, severity %s, reason %s\n", lastAck.Incident, lastAck.Lifecycle, lastAck.Severity, lastAck.Reason)
			}
			return nil
		},
	}
	incident.Flags().StringVar(&incFile, "file", "", "audit file whose directory to inspect (default: the agent's durable audit file)")
	parent.AddCommand(incident)

	var ackFile string
	ack := &cobra.Command{
		Use:   "ack <incident-id> <lifecycle-id>",
		Short: "Acknowledge the ledger's open incident (root-only, offline)",
		Args:  cobra.ExactArgs(2),
		Long: `Acknowledges the open incident named by <incident-id>, recorded in writer
lifecycle <lifecycle-id>. Both are shown by 'dso audit incident'.

This is an OFFLINE, root-only operation: it takes the ledger's exclusive lock,
so it fails while the agent is running. It never repairs, truncates or resets
anything; it only records that the incident was seen. Acknowledging the wrong
incident or lifecycle id is refused, not silently ignored. Repeating it after
success is a no-op.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ackFile
			if path == "" {
				path = agent.DurableAuditPath()
			}
			if err := audit.AcknowledgeIncident(path, args[0], args[1]); err != nil {
				return &exitCodeError{exitAuditUnavailable, fmt.Errorf("acknowledgment refused: %s", printableUntrusted(err.Error()))}
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Incident acknowledged.")
			return nil
		},
	}
	ack.Flags().StringVar(&ackFile, "file", "", "audit file whose ledger to acknowledge against (default: the agent's durable audit file)")
	parent.AddCommand(ack)

	parent.AddCommand(newAuditStatusCmds()...)
	parent.AddCommand(newAuditStateCmds(defaultAuditStateDeps())...)
	parent.AddCommand(newAuditIntegrityCmd())
	return parent
}

// verifyAuditFile never modifies the file and returns the stable document plus
// the exit-coded error for a non-verified outcome.
func verifyAuditFile(path string) (auditFileVerifyJSON, error) {
	unavailable := func(reason string, err error) (auditFileVerifyJSON, error) {
		return auditFileVerifyJSON{Status: "unavailable", Reason: reason},
			&exitCodeError{exitAuditUnavailable, fmt.Errorf("audit file verification unavailable: %s (detail: %s)", reason, printableUntrusted(err.Error()))}
	}
	st, err := os.Lstat(path)
	if err != nil {
		return unavailable("the audit file could not be read", err)
	}
	if !st.Mode().IsRegular() {
		return unavailable("the audit path is not a regular file", errors.New("not a regular file"))
	}
	n, tip := 0, uint64(0)
	err = audit.StreamVerified(path, func(r audit.Record) error { n, tip = n+1, r.Seq; return nil })
	if errors.Is(err, audit.ErrChain) {
		return auditFileVerifyJSON{Status: "integrity_failure", Reason: err.Error()},
			&exitCodeError{exitAuditIntegrityFailure, fmt.Errorf("audit file integrity failure: %s", printableUntrusted(err.Error()))}
	}
	if err != nil {
		return unavailable("the audit file could not be read", err)
	}
	return auditFileVerifyJSON{Status: "verified", RecordCount: &n, TipSeq: &tip}, nil
}

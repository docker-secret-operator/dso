package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"github.com/spf13/cobra"
)

// Exit statuses of `dso recovery list|explain`, in addition to 0 (nothing
// listed/explained blocks rotation) and 1 (usage error or other failure).
const (
	exitRecoveryBlocked       = 20 // a record blocks (or may block) new rotations
	exitRecoveryUninspectable = 21 // the journal could not be read or decoded, or the state dir is missing
	exitRecoveryNotFound      = 22 // explain: no record has that rotation id or journal key
)

// recoveryIDPattern accepts rotation ids (rot-<hex>) and journal keys
// (journal:<id>, dup:..., ambiguous:..., provider:secret:ids).
var recoveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:,/@-]{1,1000}$`)

// Runbook references (paths relative to the repository root; all exist).
const (
	runbookPath         = "docs/operations/MANUAL-RECOVERY-RUNBOOK.md"
	runbookIdentify     = runbookPath + "#1-identify-an-unresolved-operation"
	runbookInspect      = runbookPath + "#2-inspect-the-affected-service-and-the-journal"
	runbookStopAgent    = runbookPath + "#7-when-to-stop-the-agent-to-prevent-concurrent-mutation"
	runbookDecide       = runbookPath + "#9-decide-whether-manual-intervention-is-safe"
	runbookReleaseByRec = runbookPath + "#11a-release-by-recovery-preferred-no-edit"
	crashTestsDoc       = "docs/testing/REAL-PROCESS-CRASH-TESTS.md"
)

const recoveryExitHelp = `
This command is strictly read-only: it opens the journal read-only and never
changes it, the state directory, or any Docker resource. In particular it never
quarantines a corrupt journal or migrates a legacy one (the agent does that at
its next start).

Exit status:
  0   nothing shown blocks new rotations
  1   usage error or other failure
  20  a record blocks, or may block, new rotations (critical_error, or in_progress)
  21  the journal could not be inspected (state dir missing, unreadable, corrupt)
  22  explain only: no record has that rotation id or journal key`

// NewRecoveryCmd creates the read-only `dso recovery` group.
func NewRecoveryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recovery",
		Short: "Inspect unresolved rotation recovery records, and safely interrupt one",
		Long: `'list' and 'explain' inspect the agent's rotation journal (<state-dir>/rotations.json)
read-only; they change nothing and need no running agent.

'interrupt' is different (H2-D.5): it asks the RUNNING agent to apply its own
conservative recovery engine -- the same one that runs automatically at
start-up -- to one named operation right now, instead of waiting for the next
restart. It is root-only, protective (it only ever restores the original or
recognizes an already-complete state; it never delivers a new secret), and an
ambiguous result is reported as unresolved, never as a successful rollback.` + recoveryExitHelp,
	}
	cmd.AddCommand(newRecoveryStatusCmd(), newRecoveryListCmd(), newRecoveryExplainCmd(), newRecoveryInterruptCmd())
	return cmd
}

// newRecoveryInterruptCmd is 'dso recovery interrupt <rotation-id>' (H2-D.5: safe operation interruption and
// explicit protective rollback, unified -- see api.InterruptRequest's doc comment for why these are one
// action, not two). Unlike list/explain, this dials the live agent: it reuses performAutomaticRecovery's own
// engine (internal/agent/trigger.go's newRecoveryHandler + recoverSingleRotation) rather than a second
// implementation, so reconciling results with 'dso recovery explain <id>' reflects the SAME logic.
func newRecoveryInterruptCmd() *cobra.Command {
	var socket string
	cmd := &cobra.Command{
		Use:   "interrupt <rotation-id>",
		Short: "Ask the running agent to safely interrupt one rotation (root-only, protective)",
		Args:  cobra.ExactArgs(1),
		Long: `Asks the running agent to apply its conservative recovery engine to the named
operation (the rotation_id or journal_key shown by 'dso recovery list') right
now. The engine decides what is safe: it may restore the original container,
recognize the operation as already complete, or -- when ownership, journal
provenance or live routing cannot be positively established -- leave the
record unchanged and report it unresolved. This command never reports an
unresolved outcome as a successful rollback.

For an operation that is still executing, the request is a cooperative
cancellation (OD-D47): the next forward step is refused, cleanup and protective
rollback still run, and nothing in flight is forcibly stopped. Secret
acquisition before an operation ID exists, gate redelivery and local 'up' cannot
be interrupted this way; a restart already in health verification may finish it
before settling. Cancellation is not a rollback, and an unknown outcome needs
reconciliation.

Exit status:
  0   resolved: a safe end state was established (or the record was already
      gone, retired by a later committed rotation)
  1   usage error, or the command could not reach the agent
  22  found, but unresolved: unchanged, retry later or use manual recovery`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rotationID := args[0]
			if !recoveryIDPattern.MatchString(rotationID) {
				return errors.New("invalid rotation id: use the rotation_id or journal_key shown by 'dso recovery list'")
			}
			socketPath := socket
			if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
				socketPath = custom
			}
			client, err := injector.NewAgentClient(socketPath)
			if err != nil {
				return fmt.Errorf("agent not available: %w\n\nEnsure 'docker dso up' or 'dso-agent' is running", err)
			}
			defer func() { _ = client.Close() }()

			resp, err := client.InterruptOperation(rotationID)
			if err != nil {
				return fmt.Errorf("interrupt request failed: %w", err)
			}
			out := cmd.OutOrStdout()
			if !resp.Found {
				_, _ = fmt.Fprintf(out, "No record found for %q.\n", rotationID)
				return &exitCodeError{exitRecoveryNotFound, fmt.Errorf("no such record: %s", rotationID)}
			}
			if resp.Cancelled {
				_, _ = fmt.Fprintf(out, "Cancellation accepted: %s\n", resp.Reason)
			}
			if resp.Resolved {
				_, _ = fmt.Fprintf(out, "Resolved. status=%s operation_state=%s\n", resp.Status, resp.OperationState)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Unresolved: %s (status=%s operation_state=%s)\n", resp.Reason, resp.Status, resp.OperationState)
			return &exitCodeError{exitRecoveryBlocked, fmt.Errorf("unresolved: %s", resp.Reason)}
		},
	}
	cmd.Flags().StringVar(&socket, "agent-socket", "/run/dso/dso.sock", "Agent socket path")
	return cmd
}

func recoveryFlags(cmd *cobra.Command, jsonOut *bool, stateDir *string) {
	cmd.Flags().BoolVar(jsonOut, "json", false, "Output as JSON")
	cmd.Flags().StringVar(stateDir, "state-dir", recoveryview.DefaultStateDir, "Agent state directory holding rotations.json")
}

// RecoveryListOutput is the `dso recovery list --json` document.
type RecoveryListOutput struct {
	recoveryview.Report
	Blocked bool `json:"blocked"`
}

func newRecoveryListCmd() *cobra.Command {
	var jsonOut bool
	var stateDir string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List unresolved, blocked and unrecognized rotation records",
		Long: `List journal records that are unresolved (in_progress, rollback_required,
critical_error) or that this binary does not recognise (unknown status or
transition), with whether each blocks new rotations of its service.

blocks_new_rotations:
  yes       critical_error: the operation guard refuses rotations of the service
  possibly  in_progress: blocks if the record was inherited from a previous agent
            process and recovery did not resolve it; a rotation running in the
            live agent does not block (this view cannot tell the two apart)
  no        rollback_required and unrecognized statuses (the guard ignores them)` + recoveryExitHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep := recoveryview.Load(stateDir)
			out := RecoveryListOutput{Report: rep, Blocked: rep.Blocked()}
			if jsonOut {
				if err := writeRecoveryJSON(cmd.OutOrStdout(), out); err != nil {
					return err
				}
			} else {
				writeRecoveryListText(cmd.OutOrStdout(), rep)
			}
			return recoveryExit(rep, rep.Blocked())
		},
	}
	recoveryFlags(cmd, &jsonOut, &stateDir)
	return cmd
}

// Explanation is the per-record part of `dso recovery explain --json`.
type Explanation struct {
	Record           recoveryview.Record `json:"record"`
	Blocks           string              `json:"blocks_new_rotations"`
	Why              string              `json:"why"`
	MatchedBy        []string            `json:"guard_matches_on,omitempty"`
	RecoveryWillDo   []string            `json:"automatic_recovery_will"`
	RecoveryWillNot  []string            `json:"automatic_recovery_will_not"`
	OperatorOverride bool                `json:"operator_override_available"`
	Runbook          []string            `json:"references"`
}

// RecoveryExplainOutput is the `dso recovery explain --json` document.
type RecoveryExplainOutput struct {
	Schema       int           `json:"schema_version"`
	Query        string        `json:"query"`
	StateDir     string        `json:"state_dir"`
	Journal      string        `json:"journal_state"`
	JournalError string        `json:"journal_error,omitempty"`
	AllBlocked   bool          `json:"all_rotations_blocked"`
	Found        bool          `json:"found"`
	Explanations []Explanation `json:"explanations"`
	JournalNote  string        `json:"journal_note,omitempty"`
}

func newRecoveryExplainCmd() *cobra.Command {
	var jsonOut bool
	var stateDir string
	cmd := &cobra.Command{
		Use:   "explain <rotation-id>",
		Short: "Explain why a rotation record blocks and what recovery will do",
		Long: `Explain one journal record, addressed by its rotation id (rot-...) or, for a
record without one, by its journal key as shown by 'dso recovery list'.` + recoveryExitHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if !recoveryIDPattern.MatchString(id) {
				return errors.New("invalid rotation id: use the rotation_id or journal_key shown by 'dso recovery list'")
			}
			rep, recs, err := recoveryview.Find(stateDir, id)
			out := RecoveryExplainOutput{
				Schema: recoveryview.SchemaVersion, Query: id, StateDir: stateDir, Journal: rep.Journal,
				JournalError: rep.JournalError, AllBlocked: rep.AllBlocked, Found: len(recs) > 0,
				Explanations: []Explanation{},
			}
			if rep.Journal != recoveryview.JournalOK {
				out.JournalNote = journalNote(rep)
			}
			blocked := rep.AllBlocked
			for _, r := range recs {
				e := explainRecord(r)
				if e.Blocks != recoveryview.BlocksNo {
					blocked = true
				}
				out.Explanations = append(out.Explanations, e)
			}
			if jsonOut {
				if werr := writeRecoveryJSON(cmd.OutOrStdout(), out); werr != nil {
					return werr
				}
			} else {
				writeRecoveryExplainText(cmd.OutOrStdout(), out)
			}
			if errors.Is(err, recoveryview.ErrNotFound) {
				return &exitCodeError{exitRecoveryNotFound, fmt.Errorf("no journal record matches %q in %s", id, rep.JournalPath)}
			}
			if err != nil {
				return err
			}
			return recoveryExit(rep, blocked)
		},
	}
	recoveryFlags(cmd, &jsonOut, &stateDir)
	return cmd
}

func recoveryExit(rep recoveryview.Report, blocked bool) error {
	switch rep.Journal {
	case recoveryview.JournalOK, recoveryview.JournalAbsent:
	default:
		return &exitCodeError{exitRecoveryUninspectable, fmt.Errorf("journal %s: %s: %s", rep.JournalPath, rep.Journal, rep.JournalError)}
	}
	if blocked {
		return &exitCodeError{exitRecoveryBlocked, errors.New("unresolved rotation records block, or may block, new rotations")}
	}
	return nil
}

func writeRecoveryJSON(out io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, string(escapeJSONNonPrintable(b)))
	return nil
}

func journalNote(rep recoveryview.Report) string {
	switch rep.Journal {
	case recoveryview.JournalCorrupt:
		return "The journal cannot be decoded. The agent blocks EVERY rotation while this is so; at its next start it moves the file aside as rotations.json.corrupt-<time> and performs no automatic recovery. This command left the file untouched. See " + runbookIdentify + "."
	case recoveryview.JournalUnreadable:
		return "The journal exists but cannot be read by this user (try with the agent's privileges). If the agent cannot read it either, it blocks EVERY rotation and leaves the file in place. See " + runbookIdentify + "."
	case recoveryview.JournalStateDirMissing:
		return "No state directory: the agent has not run with this --state-dir, so there is nothing to recover here (or the path is wrong)."
	case recoveryview.JournalAbsent:
		return "No rotations.json: no rotation operation has been recorded."
	}
	return ""
}

func explainRecord(r recoveryview.Record) Explanation {
	e := Explanation{
		Record: r, Blocks: r.Blocks,
		RecoveryWillNot: []string{
			"take any action from this command: 'dso recovery' is read-only",
			"accept an operator override, acknowledgement or force flag: none exists (the guard has no timer and no override)",
			"re-run the rotation, re-deliver secret files or re-send a reload signal on its own",
		},
		Runbook: []string{runbookIdentify, runbookInspect, runbookDecide},
	}
	if r.Blocks != recoveryview.BlocksNo {
		e.MatchedBy = guardKeys(r)
	}
	signal := r.Strategy == "signal"

	switch r.Status {
	case "critical_error":
		e.Why = fmt.Sprintf("unresolved operation %s (%s, last %s, status critical_error)%s: the operation guard refuses every new rotation of a service matching this record",
			orDash(r.RotationID), orDash(r.Strategy), orDash(r.Transition), colonMsg(r.ErrorMessage))
		if signal {
			e.RecoveryWillDo = []string{"leave the record as critical_error: automatic recovery never releases an interrupted signal-strategy rotation (it always ends it as manual)"}
			e.RecoveryWillNot = append(e.RecoveryWillNot, "release this record automatically: escalate to a maintainer (no supported operator path exists in this build)")
		} else {
			e.RecoveryWillDo = []string{"re-examine the record at every agent start and mark it recovered (releasing the block) only when Docker proves a verified healthy, owned workload holds the service; otherwise keep it critical_error and the service degraded"}
		}
		e.Runbook = append(e.Runbook, runbookStopAgent, runbookReleaseByRec)
	case "in_progress":
		e.Why = "in_progress: if this record was already in the journal when the running agent started (inherited from a previous process) and recovery did not resolve it, the guard refuses new rotations of the matching service; a rotation in flight in the running agent does not block. This read-only view cannot tell which applies."
		if signal {
			e.RecoveryWillDo = []string{"at the next agent start, mark an interrupted signal rotation critical_error (manual): no re-delivery and no re-signal"}
		} else {
			e.RecoveryWillDo = []string{"at the next agent start, examine the record against Docker: recovered when a verified healthy workload exists, otherwise critical_error (blocks)"}
		}
		e.Runbook = append(e.Runbook, runbookReleaseByRec)
	case "rollback_required":
		e.Why = "rollback_required: an attempt failed; this does not block new rotations by itself"
		e.RecoveryWillDo = []string{"examine the record at every agent start (it is never expired by age): recovered when a verified healthy workload exists, otherwise critical_error (which then blocks)"}
	case "completed", "recovered":
		e.Why = r.Status + ": resolved; does not block"
		e.RecoveryWillDo = []string{"nothing: resolved records are only aged out of the journal after the retention period"}
	default:
		e.Why = fmt.Sprintf("status %q is not one this binary knows: the guard blocks only critical_error and inherited in_progress, and recovery examines only in_progress, rollback_required and critical_error, so this record is ignored by both", r.Status)
		e.RecoveryWillDo = []string{"nothing: the record is not examined (it may have been written by a different DSO version)"}
	}
	if len(r.Unrecognized) > 0 {
		e.Why += ". Unrecognized: " + strings.Join(r.Unrecognized, ", ") + " (written by a different DSO version, or damaged); treat the service as unresolved and inspect it"
	}
	if r.KeyShape != "operation" {
		e.Why += fmt.Sprintf(". Journal key shape %q: this record is not addressable by rotation id and is resolved only by recovery of its own slot", r.KeyShape)
	}
	e.Runbook = append(e.Runbook, crashTestsDoc)
	return e
}

// guardKeys are the identifiers the operation guard matches against this
// record (service_id, original and candidate container IDs).
func guardKeys(r recoveryview.Record) []string {
	var keys []string
	if r.Service != "" {
		keys = append(keys, "service "+r.Service)
	}
	for _, id := range r.OriginalIDs {
		keys = append(keys, "original container "+id)
	}
	for _, id := range r.CandidateIDs {
		keys = append(keys, "candidate container "+id)
	}
	return keys
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func colonMsg(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	return ": " + s
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func writeRecoveryListText(out io.Writer, rep recoveryview.Report) {
	p := func(format string, a ...any) { _, _ = fmt.Fprint(out, sanitizeLine(fmt.Sprintf(format, a...))+"\n") }
	p("Journal: %s (%s)", rep.JournalPath, rep.Journal)
	if rep.JournalError != "" {
		p("  error: %s", rep.JournalError)
	}
	if n := journalNote(rep); n != "" {
		p("  %s", n)
	}
	for _, f := range rep.Evidence {
		p("  preserved file: %s", f)
	}
	if rep.Journal != recoveryview.JournalOK {
		return
	}
	if len(rep.Records) == 0 {
		p("No unresolved records (%d resolved record(s) not shown). Nothing blocks rotation.", rep.ResolvedCount)
		return
	}
	for _, r := range rep.Records {
		p("")
		p("%s  status=%s  blocks=%s", orDash(r.RotationID), orDash(r.Status), r.Blocks)
		p("  journal key:  %s (%s)", r.Key, r.KeyShape)
		p("  secret:       %s / %s", orDash(r.Provider), orDash(r.Secret))
		p("  service:      %s  strategy=%s", orDash(r.Service), orDash(r.Strategy))
		if len(r.OriginalIDs)+len(r.CandidateIDs) > 0 {
			p("  containers:   original=%s candidate=%s", strings.Join(r.OriginalIDs, ","), strings.Join(r.CandidateIDs, ","))
		}
		p("  last:         %s at %s", orDash(r.Transition), fmtTime(r.LastUpdate))
		if r.ErrorMessage != "" {
			p("  error:        %s", r.ErrorMessage)
		}
		if len(r.Unrecognized) > 0 {
			p("  unrecognized: %s", strings.Join(r.Unrecognized, ", "))
		}
	}
	p("")
	p("%d record(s) shown, %d resolved not shown. Run 'dso recovery explain <rotation-id>' for details.", len(rep.Records), rep.ResolvedCount)
}

func writeRecoveryExplainText(out io.Writer, o RecoveryExplainOutput) {
	p := func(format string, a ...any) { _, _ = fmt.Fprint(out, sanitizeLine(fmt.Sprintf(format, a...))+"\n") }
	p("Journal: %s/rotations.json (%s)", o.StateDir, o.Journal)
	if o.JournalError != "" {
		p("  error: %s", o.JournalError)
	}
	if o.JournalNote != "" {
		p("  %s", o.JournalNote)
	}
	if o.Journal == recoveryview.JournalOK && !o.Found {
		p("No record matches %q.", o.Query)
	}
	for _, e := range o.Explanations {
		r := e.Record
		p("")
		p("Record %s (journal key %s)", orDash(r.RotationID), r.Key)
		p("  secret %s / %s, service %s, strategy %s, status %s, last %s at %s",
			orDash(r.Provider), orDash(r.Secret), orDash(r.Service), orDash(r.Strategy), orDash(r.Status), orDash(r.Transition), fmtTime(r.LastUpdate))
		p("Blocks new rotations: %s", e.Blocks)
		p("Why: %s", e.Why)
		if len(e.MatchedBy) > 0 {
			p("Guard matches on: %s", strings.Join(e.MatchedBy, "; "))
		}
		p("Automatic recovery will:")
		for _, s := range e.RecoveryWillDo {
			p("  - %s", s)
		}
		p("Will not:")
		for _, s := range e.RecoveryWillNot {
			p("  - %s", s)
		}
		p("Operator override available: no")
		p("References:")
		for _, s := range e.Runbook {
			p("  - %s", s)
		}
	}
}

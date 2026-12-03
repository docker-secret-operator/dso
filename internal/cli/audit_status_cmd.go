package cli

import (
	"fmt"
	"sort"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"github.com/spf13/cobra"
)

// newAuditStatusCmds returns 'dso audit status' and 'dso audit evidence': read-only, lock-free inspection of
// the durable state. Neither initializes, adopts, repairs or activates anything.
func newAuditStatusCmds() []*cobra.Command {
	inspect := func(file string) (audit.StateInfo, error) {
		if file == "" {
			file = agent.DurableAuditPath()
		}
		info, err := audit.InspectState(file)
		if err != nil {
			return info, &exitCodeError{exitAuditUnavailable, fmt.Errorf("audit state inspection unavailable: %s", printableUntrusted(err.Error()))}
		}
		return info, nil
	}
	var statusFile, evFile string
	status := &cobra.Command{
		Use:   "status",
		Short: "Show initialization, schema, lifecycle and incident state from the durable marker (read-only)",
		Args:  cobra.NoArgs,
		Long: `Reads the durable state marker next to the audit file. It takes no lock, so it
is safe while the agent runs. It reports what is on disk, not the live health of
a running writer (see 'docker dso status' and the dso_audit_* metrics), and it
does not verify the hash chain (see 'dso audit verify').`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := inspect(statusFile)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !info.Initialized {
				_, _ = fmt.Fprintf(out, "Initialized: no (explicit initialization or legacy adoption is required)\nEvidence files: %d of %d\n", len(info.Evidence), info.EvidenceLimit)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Initialized: yes (%s)\n", info.InitMethod)
			_, _ = fmt.Fprintf(out, "Schema: v%d (activation %s); per-operation secret authorization requires v2\n", info.SchemaVersion, info.SchemaActivation)
			_, _ = fmt.Fprintf(out, "Last checkpoint: record %d\n", info.CheckpointSeq)
			_, _ = fmt.Fprintf(out, "Writer lifecycle: %s (epoch %d); 'active' means running now or not cleanly stopped\n", info.LifecycleState, info.LifecycleEpoch)
			_, _ = fmt.Fprintf(out, "Open incident: %t\n", info.IncidentOpen)
			_, _ = fmt.Fprintf(out, "Evidence files: %d of %d\n", len(info.Evidence), info.EvidenceLimit)
			return nil
		},
	}
	status.Flags().StringVar(&statusFile, "file", "", "audit file whose directory to inspect (default: the agent's durable audit file)")
	evidence := &cobra.Command{
		Use:   "evidence",
		Short: "List preserved torn-tail evidence files (read-only; contents are not printed)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := inspect(evFile)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Evidence files: %d of %d\n", len(info.Evidence), info.EvidenceLimit)
			for _, e := range info.Evidence {
				_, _ = fmt.Fprintf(out, "  %s  %d bytes\n", printableUntrusted(e.Name), e.Size)
			}
			return nil
		},
	}
	evidence.Flags().StringVar(&evFile, "file", "", "audit file whose directory to inspect (default: the agent's durable audit file)")
	return []*cobra.Command{status, evidence}
}

func newRecoveryStatusCmd() *cobra.Command {
	var jsonOut bool
	var stateDir string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Summarize the rotation journal: unresolved records by status (read-only)",
		Long:  "Counts the records 'dso recovery list' would show, by status." + recoveryExitHelp,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep := recoveryview.Load(stateDir)
			counts := map[string]int{}
			for _, r := range rep.Records {
				counts[r.Status]++
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				if err := writeRecoveryJSON(out, map[string]any{"journal_state": rep.Journal, "all_rotations_blocked": rep.AllBlocked,
					"unresolved_by_status": counts, "resolved_records": rep.ResolvedCount}); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(out, "Journal: %s\nAll rotations blocked: %t\nUnresolved or unrecognized: %d\nResolved: %d\n",
					rep.Journal, rep.AllBlocked, len(rep.Records), rep.ResolvedCount)
				keys := make([]string, 0, len(counts))
				for k := range counts {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					_, _ = fmt.Fprintf(out, "  %s: %d\n", printableUntrusted(k), counts[k])
				}
			}
			return recoveryExit(rep, rep.Blocked())
		},
	}
	recoveryFlags(cmd, &jsonOut, &stateDir)
	return cmd
}

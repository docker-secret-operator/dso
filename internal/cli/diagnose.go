package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/docker-secret-operator/dso/internal/deliverydiag"
	"github.com/docker-secret-operator/dso/internal/recoveryview"
	"github.com/spf13/cobra"
)

// Exit statuses of `dso diagnose delivery`, in addition to 0 and 1. They do not
// collide with the other commands' (3-4, 10-17, 20-22).
const (
	exitDeliveryNotVerified = 30 // pending, reported_unverified or unknown: delivery is NOT established
	exitDeliveryFailed      = 31 // failed or blocked
)

// NewDiagnoseCmd creates the read-only `dso diagnose` group.
func NewDiagnoseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diagnose",
		Short: "Read-only diagnostics from recorded evidence",
	}
	cmd.AddCommand(newDiagnoseDeliveryCmd())
	return cmd
}

func newDiagnoseDeliveryCmd() *cobra.Command {
	var jsonOut bool
	var stateDir string
	cmd := &cobra.Command{
		Use:   "delivery <service>",
		Short: "Show what the rotation journal records about secret delivery for a service",
		Long: `Report what the agent's rotation journal (<state-dir>/rotations.json) records
about secret delivery for one service. It is a record of what the agent wrote,
not a live probe: it does not contact Docker, a provider or the central ledger,
never reads a secret value, and never changes the journal or any resource.

IMPORTANT: every status describes what the journal RECORDS. "delivered_verified"
means the agent recorded having probed the delivered files when it delivered
them; it does not mean DSO has inspected the secret currently mounted in a
running container.

delivery_status:
  delivered_verified   completed, and every delivered file was recorded as probed
  reported_unverified  completed, but the journal holds no verification evidence
  pending              a rotation is recorded as in progress
  blocked              the guard refuses rotations of the service (critical_error,
                       or an unreadable/corrupt journal blocking every service)
  failed               the latest record ended in failure, partial delivery or rollback
  unknown              no journal, or no record for this service (never read as success)

Exit status:
  0   delivered_verified
  1   usage error or other failure
  30  pending, reported_unverified or unknown (delivery is not established)
  31  failed or blocked`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !deliverydiag.ValidService(args[0]) {
				return fmt.Errorf("invalid service name %q", args[0])
			}
			rep := deliverydiag.Diagnose(stateDir, args[0])
			if jsonOut {
				if err := writeRecoveryJSON(cmd.OutOrStdout(), rep); err != nil {
					return err
				}
			} else {
				writeDeliveryText(cmd.OutOrStdout(), rep)
			}
			switch rep.Status {
			case deliverydiag.StatusVerified:
				return nil
			case deliverydiag.StatusFailed, deliverydiag.StatusBlocked:
				return &exitCodeError{exitDeliveryFailed, errors.New("delivery " + rep.Status)}
			}
			return &exitCodeError{exitDeliveryNotVerified, errors.New("delivery not established: " + rep.Status)}
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&stateDir, "state-dir", recoveryview.DefaultStateDir, "Agent state directory holding rotations.json")
	return cmd
}

func writeDeliveryText(out io.Writer, r deliverydiag.Report) {
	p := func(f string, a ...any) { _, _ = fmt.Fprintf(out, f+"\n", a...) }
	p("Service:         %s", r.Service)
	p("Delivery status: %s", r.Status)
	p("Reason:          %s", r.Reason)
	p("Journal:         %s", r.JournalState)
	if len(r.Secrets) > 0 {
		p("Secrets:         %v", r.Secrets)
	}
	if l := r.Latest; l != nil {
		p("Latest record:   %s (status %s, transition %s, updated %s)", orDash(l.RotationID), l.Status, orDash(l.Transition), fmtTime(l.LastUpdate))
		p("  verified: %t, gated: %t, delivered versions recorded: %d, attempted version: %s", l.DeliveryVerified, l.GatedDelivery, l.DeliveredVersionCount, orDash(l.AttemptedVersion))
	}
	if r.UnattributedRecords > 0 {
		p("Records without a service id (not attributed): %d", r.UnattributedRecords)
	}
	p("Limitations:")
	for _, l := range r.Limitations {
		p("  - %s", l)
	}
}

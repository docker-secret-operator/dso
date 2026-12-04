package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
)

// NewSystemCmd creates the system management command
func NewSystemCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "system",
		Short: "System-level DSO management",
		Long: `Manage DSO agent and system-level operations.

System provides commands to manage the DSO agent service, view logs, and handle system-level tasks.

Examples:
  docker dso system status              # Show agent service status
  docker dso system enable              # Enable agent service
  docker dso system disable             # Disable agent service
  docker dso system restart             # Restart agent service
  docker dso system logs                # View agent logs`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(newSystemStatusCmd())
	cmd.AddCommand(newSystemEnableCmd())
	cmd.AddCommand(newSystemDisableCmd())
	cmd.AddCommand(newSystemRestartCmd())
	cmd.AddCommand(newSystemLogsCmd())
	cmd.AddCommand(newSystemSetupCmd())
	cmd.AddCommand(newSystemDoctorCmd())

	return cmd
}

// ════════════════════════════════════════════════════════════════════════════
// SYSTEM STATUS SUBCOMMAND
// ════════════════════════════════════════════════════════════════════════════

func newSystemStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show DSO agent service status",
		Long: `Display the current state of the dso-agent systemd service, as reported by
systemd (LoadState, ActiveState, SubState, UnitFileState). Read-only; root is
not required.

The service is reported as "running" only when systemd reports
ActiveState=active and SubState=running.

Exit status (mirrors the LSB status convention used by systemctl):
  0  the service is running
  3  the unit is installed but not running (stopped, failed, starting,
     restarting, stopping, reloading, or active without a running main process)
  4  the unit is not installed (systemd reports LoadState=not-found)
  1  the state could not be determined (systemd unavailable on this host,
     permission denied, or an unexpected systemctl error)

Examples:
  docker dso system status              # Show agent service status`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSystemStatus(cmd.Context(), cmd.OutOrStdout(), systemCmdRunner)
		},
	}
}

// Exit statuses of `docker dso system status`, in addition to 0 (running) and 1
// (state unknown: systemd unavailable, permission denied, unexpected error).
// They mirror the LSB status codes `systemctl status` itself uses.
const (
	exitServiceNotRunning   = 3
	exitServiceNotInstalled = 4
)

// agentUnit is the systemd unit `docker dso system ...` manages.
const agentUnit = "dso-agent" // the systemd service unit name, not a command

// commandRunner is the seam `docker dso system status` uses to run systemctl and
// journalctl, so tests can substitute a fake and never touch the host.
type commandRunner interface {
	// LookPath reports whether the named executable is available.
	LookPath(name string) (string, error)
	// Run executes name with args and returns its stdout and stderr.
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

type execCommandRunner struct{}

func (execCommandRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var stdout, stderr bytes.Buffer
	// #nosec G204 -- name is a fixed systemd tool ("systemctl"/"journalctl")
	// and args are fixed strings plus the constant agentUnit
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// systemCmdRunner is the runner used by the real command.
var systemCmdRunner commandRunner = execCommandRunner{}

// serviceStatus is the interpreted systemd state of the agent unit.
type serviceStatus struct {
	State         string // running, exited, stopped, failed, starting, restarting, stopping, reloading, active, not-running, not-installed, systemd-unavailable, permission-denied, unknown
	Summary       string // one-line human description of what is true
	LoadState     string
	ActiveState   string
	SubState      string
	UnitFileState string
	Result        string
	Detail        string // underlying systemctl error text, when any
}

func (s serviceStatus) exitCode() int {
	switch s.State {
	case "running":
		return 0
	case "not-installed":
		return exitServiceNotInstalled
	case "systemd-unavailable", "permission-denied", "unknown":
		return 1
	default:
		return exitServiceNotRunning
	}
}

// querySystemdUnit asks systemd for the unit's state and interprets it.
func querySystemdUnit(ctx context.Context, r commandRunner, unit string) serviceStatus {
	if _, err := r.LookPath("systemctl"); err != nil {
		return serviceStatus{
			State:   "systemd-unavailable",
			Summary: "systemctl was not found: this host is not managed by systemd (for example macOS or a container), so the agent service state cannot be determined",
			Detail:  err.Error(),
		}
	}

	stdout, stderr, err := r.Run(ctx, "systemctl", "show", unit, "--no-pager",
		"--property=LoadState,ActiveState,SubState,UnitFileState,Result")
	if err != nil {
		return classifySystemctlError(stdout, stderr, err)
	}

	props := parseSystemctlShow(stdout)
	st := serviceStatus{
		LoadState:     props["LoadState"],
		ActiveState:   props["ActiveState"],
		SubState:      props["SubState"],
		UnitFileState: props["UnitFileState"],
		Result:        props["Result"],
	}
	if st.LoadState == "not-found" {
		st.State = "not-installed"
		st.Summary = "the " + unit + " unit is not installed (systemd reports LoadState=not-found)"
		return st
	}
	if st.ActiveState == "" {
		st.State = "unknown"
		st.Summary = "systemctl returned no ActiveState for " + unit + "; the state could not be determined"
		st.Detail = strings.TrimSpace(stdout)
		return st
	}
	st.State, st.Summary = interpretActiveState(st.ActiveState, st.SubState, st.Result)
	return st
}

// interpretActiveState maps systemd's ActiveState/SubState to what is true.
// It reports "running" only for ActiveState=active with SubState=running.
func interpretActiveState(active, sub, result string) (string, string) {
	switch active {
	case "active":
		switch sub {
		case "running":
			return "running", "running"
		case "exited":
			return "exited", "active (exited): the unit's process has exited; systemd still marks the unit active (oneshot/RemainAfterExit), but no agent process is running"
		default:
			return "active", fmt.Sprintf("active (%s): systemd marks the unit active but no running main process is reported", sub)
		}
	case "reloading":
		return "reloading", "reloading: systemd is reloading the unit"
	case "inactive":
		return "stopped", fmt.Sprintf("stopped (inactive/%s)", sub)
	case "failed":
		if result != "" && result != "success" {
			return "failed", fmt.Sprintf("failed (%s, result=%s)", sub, result)
		}
		return "failed", fmt.Sprintf("failed (%s)", sub)
	case "activating":
		if sub == "auto-restart" {
			return "restarting", "restarting: the agent exited and systemd will restart it (activating/auto-restart)"
		}
		return "starting", fmt.Sprintf("starting (activating/%s): not running yet", sub)
	case "deactivating":
		return "stopping", fmt.Sprintf("stopping (deactivating/%s)", sub)
	default:
		return "not-running", fmt.Sprintf("not running: systemd reports ActiveState=%s SubState=%s", active, sub)
	}
}

// classifySystemctlError interprets a failed `systemctl show`.
func classifySystemctlError(stdout, stderr string, err error) serviceStatus {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		msg = strings.TrimSpace(stdout)
	}
	if msg == "" {
		msg = err.Error()
	}
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "not been booted with systemd"),
		strings.Contains(lower, "failed to connect to bus"),
		strings.Contains(lower, "host is down"),
		strings.Contains(lower, "systemd is not running"):
		return serviceStatus{State: "systemd-unavailable", Summary: "systemd is not running on this host (not booted with systemd, or its bus is unreachable), so the agent service state cannot be determined", Detail: msg}
	case strings.Contains(lower, "could not be found"), strings.Contains(lower, "no such unit"):
		return serviceStatus{State: "not-installed", Summary: "the " + agentUnit + " unit is not installed", Detail: msg}
	case strings.Contains(lower, "access denied"),
		strings.Contains(lower, "permission denied"),
		strings.Contains(lower, "interactive authentication required"):
		return serviceStatus{State: "permission-denied", Summary: "permission denied while querying systemd; the state could not be determined", Detail: msg}
	default:
		return serviceStatus{State: "unknown", Summary: "systemctl failed; the agent service state could not be determined", Detail: msg}
	}
}

// parseSystemctlShow parses `systemctl show` KEY=VALUE output.
func parseSystemctlShow(out string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			props[k] = v
		}
	}
	return props
}

// runSystemStatus prints the interpreted unit state and returns an
// exitCodeError when the service is not running (see the command's Long).
func runSystemStatus(ctx context.Context, w io.Writer, r commandRunner) error {
	st := querySystemdUnit(ctx, r, agentUnit)

	lines := []string{"", "DSO agent service (" + agentUnit + ")", "  State:    " + st.Summary}
	if st.ActiveState != "" {
		lines = append(lines, fmt.Sprintf("  systemd:  LoadState=%s ActiveState=%s SubState=%s", st.LoadState, st.ActiveState, st.SubState))
	}
	if st.UnitFileState != "" {
		lines = append(lines, "  Enabled:  "+st.UnitFileState)
	}
	if st.Detail != "" {
		lines = append(lines, "  Detail:   "+st.Detail)
	}
	if st.State != "running" && st.State != "systemd-unavailable" && st.State != "not-installed" {
		if out, _, err := r.Run(ctx, "journalctl", "-u", agentUnit, "-n", "1", "--no-pager", "-o", "cat"); err == nil {
			if last := strings.TrimSpace(out); last != "" {
				lines = append(lines, "  Last log: "+last)
			}
		}
	}
	lines = append(lines, "")
	if _, err := fmt.Fprintln(w, strings.Join(lines, "\n")); err != nil {
		return err
	}

	code := st.exitCode()
	if code == 0 {
		return nil
	}
	return &exitCodeError{code: code, err: fmt.Errorf("%s: %s", agentUnit, st.Summary)}
}

// ════════════════════════════════════════════════════════════════════════════
// SYSTEM ENABLE SUBCOMMAND
// ════════════════════════════════════════════════════════════════════════════

func newSystemEnableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "enable",
		Short: "Enable DSO agent service",
		Long: `Enable and start the DSO agent systemd service.

The service will start automatically on boot and restart on failure.

Examples:
  sudo docker dso system enable              # Enable and start agent`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return enableSystemService()
		},
	}
}

func enableSystemService() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("system commands require root privileges (run with sudo)")
	}

	fmt.Println()
	fmt.Print("  Enabling DSO agent service... ")

	cmd := exec.Command("systemctl", "enable", "--now", "dso-agent")
	if err := cmd.Run(); err != nil {
		fmt.Println("✗")
		return fmt.Errorf("failed to enable service: %w", err)
	}

	fmt.Println("✓")
	fmt.Println()
	fmt.Println("✓ DSO agent service enabled and started")
	fmt.Println()
	fmt.Println("Next steps:")
	fmt.Println("  docker dso system status              # Check service status")
	fmt.Println("  docker dso system logs                # View service logs")
	fmt.Println("  docker dso doctor                     # Validate environment")
	fmt.Println()

	return nil
}

// ════════════════════════════════════════════════════════════════════════════
// SYSTEM DISABLE SUBCOMMAND
// ════════════════════════════════════════════════════════════════════════════

func newSystemDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Disable DSO agent service",
		Long: `Disable and stop the DSO agent systemd service.

The service will no longer start automatically on boot.

Examples:
  sudo docker dso system disable              # Disable and stop agent`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return disableSystemService()
		},
	}
}

func disableSystemService() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("system commands require root privileges (run with sudo)")
	}

	fmt.Println()
	fmt.Print("  Disabling DSO agent service... ")

	cmd := exec.Command("systemctl", "disable", "--now", "dso-agent")
	if err := cmd.Run(); err != nil {
		fmt.Println("✗")
		return fmt.Errorf("failed to disable service: %w", err)
	}

	fmt.Println("✓")
	fmt.Println()
	fmt.Println("✓ DSO agent service disabled and stopped")
	fmt.Println()

	return nil
}

// ════════════════════════════════════════════════════════════════════════════
// SYSTEM RESTART SUBCOMMAND
// ════════════════════════════════════════════════════════════════════════════

func newSystemRestartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart DSO agent service",
		Long: `Restart the DSO agent systemd service.

Useful for applying configuration changes or recovering from errors.

Examples:
  sudo docker dso system restart              # Restart agent service`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return restartSystemService()
		},
	}
}

func restartSystemService() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("system commands require root privileges (run with sudo)")
	}

	fmt.Println()
	fmt.Print("  Restarting DSO agent service... ")

	cmd := exec.Command("systemctl", "restart", "dso-agent")
	if err := cmd.Run(); err != nil {
		fmt.Println("✗")
		return fmt.Errorf("failed to restart service: %w", err)
	}

	fmt.Println("✓")
	fmt.Println()
	fmt.Println("✓ DSO agent service restarted")
	fmt.Println()

	return nil
}

// ════════════════════════════════════════════════════════════════════════════
// SYSTEM LOGS SUBCOMMAND
// ════════════════════════════════════════════════════════════════════════════

func newSystemLogsCmd() *cobra.Command {
	var (
		lines     int
		follow    bool
		priority  string
		sinceflag string
	)

	cmd := &cobra.Command{
		Use:   "logs",
		Short: "View DSO agent service logs",
		Long: `Display DSO agent service logs from the systemd journal.

Use -f/--follow to monitor logs in real-time.
Use -n/--lines to control how many log lines to display.
Use -p/--priority to filter by log level (alert, crit, err, warning, notice, info, debug).

Examples:
  docker dso system logs                      # Show recent logs
  docker dso system logs -f                   # Follow logs in real-time
  docker dso system logs -n 50                # Show last 50 lines
  docker dso system logs -p err               # Show only errors`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return showSystemLogs(lines, follow, priority, sinceflag)
		},
	}

	cmd.Flags().IntVarP(&lines, "lines", "n", 20, "Number of log lines to display")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow logs in real-time (Ctrl+C to exit)")
	cmd.Flags().StringVarP(&priority, "priority", "p", "", "Filter by priority (alert, crit, err, warning, notice, info, debug)")
	cmd.Flags().StringVarP(&sinceflag, "since", "S", "", "Show logs since (e.g., '1h', '30m', '1h 30m')")

	return cmd
}

func showSystemLogs(lines int, follow bool, priority, since string) error {
	args := []string{"-u", "dso-agent", "--no-pager"}

	if follow {
		args = append(args, "-f")
	} else {
		args = append(args, "-n", fmt.Sprintf("%d", lines))
	}

	if priority != "" {
		args = append(args, "-p", priority)
	}

	if since != "" {
		args = append(args, "--since", since)
	}

	cmd := exec.Command("journalctl", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to show logs: %w", err)
	}

	return nil
}

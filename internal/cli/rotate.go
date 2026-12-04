package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/rpc"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/spf13/cobra"
)

// Exit statuses of `dso rotate`, in addition to 0 (the agent reconciled the
// secret without error) and 1 (usage or validation error, or any other failure).
const (
	exitRotateAgentUnreachable = 14 // the agent socket could not be reached
	exitRotateUnknownSecret    = 15 // the agent's configuration has no secret of that name
	exitRotateFailed           = 16 // the agent reported an error, or the call timed out (outcome unknown)
	exitRotateRefused          = 17 // the agent's IPC authorization refused the call
)

// rotateSecretNamePattern is the secret-name syntax the REST rotate endpoint
// accepts (internal/server.secretNamePattern, unexported there). It only rejects
// garbage shapes; the agent's configuration is the authoritative existence check.
var rotateSecretNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

const defaultAgentSocket = "/run/dso/dso.sock"

// RotateResult is the `dso rotate --json` document. It never carries a secret
// value: only the secret's name and the agent's per-secret outcome.
type RotateResult struct {
	Secret     string `json:"secret"`
	Outcome    string `json:"outcome"`         // rotation_dispatched, no_rotation, failed, unknown_secret, agent_unreachable, refused, timeout
	Rotated    bool   `json:"rotated"`         // the agent started a rotation dispatch for a changed value
	Checked    int    `json:"secrets_checked"` // secrets the agent fetched from their provider
	Error      string `json:"error,omitempty"` // agent- or transport-reported error text
	DurationMS int64  `json:"duration_ms"`     // wall time of the synchronous call
	Note       string `json:"note,omitempty"`  // what the outcome does and does not prove
	ExitCode   int    `json:"exit_code"`       // the process exit status this run returns
	Socket     string `json:"agent_socket"`    // the socket that was used
	Hint       string `json:"remediation,omitempty"`
}

// NewRotateCmd creates `dso rotate <secret>`.
func NewRotateCmd() *cobra.Command {
	var (
		jsonOut bool
		timeout time.Duration
		socket  string
	)
	cmd := &cobra.Command{
		Use:   "rotate <secret>",
		Short: "Rotate one secret now through the running agent",
		Long: `Ask the running DSO agent to rotate one secret now.

This is the CLI rotation verb. It is a thin wrapper over the same agent call as
'docker dso sync --secret <name>' (IPC Agent.TriggerReconciliation): the agent fetches
the secret from its provider and, when the value differs from the one it last
applied, dispatches a rotation through its normal rotation engine (the same
strategies, operation guard, journal and events as every other rotation). There
is no second rotation engine and no privileged path: the call is subject to the
agent socket's IPC authorization like 'docker dso sync'.

What it does NOT do: it does not force a restart when the provider value is
unchanged ("no_rotation"). The WebUI/REST force-rotate (POST
/api/secrets/{name}/rotate, bearer or session auth) is the only forced path.

'rotated: true' means a rotation dispatch was STARTED. Its outcome is reported
asynchronously (docker dso logs, docker dso watch, WebUI events). A rotation refused by the
operation guard (an unresolved recovery record for the service) is not visible in
this synchronous reply: check 'dso recovery list'.

Exit status:
  0   the agent reconciled the secret without error (rotated or unchanged)
  1   usage or validation error (bad secret name), or another failure
  14  the agent socket could not be reached
  15  the agent's configuration has no secret of that name
  16  the agent reported an error for the secret, or the call timed out
  17  the agent's IPC authorization refused the call

Examples:
  docker dso rotate db_password
  docker dso rotate db_password --json
  docker dso rotate db_password --timeout 60s`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s := socket
			if !cmd.Flags().Changed("agent-socket") {
				if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
					s = custom
				}
			}
			return runRotate(cmd.OutOrStdout(), args[0], s, timeout, jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "How long to wait for the agent's reply")
	cmd.Flags().StringVar(&socket, "agent-socket", defaultAgentSocket, "Agent socket path (DSO_SOCKET_PATH overrides the default)")
	return cmd
}

func runRotate(out io.Writer, secret, socket string, timeout time.Duration, jsonOut bool) error {
	if !rotateSecretNamePattern.MatchString(secret) {
		// Do not echo the rejected argument: an operator may have pasted a value.
		return errors.New("invalid secret name: use 1-255 characters from A-Z a-z 0-9 _ . - (the secret's NAME, never its value)")
	}
	if timeout <= 0 {
		return errors.New("--timeout must be positive")
	}

	res := RotateResult{Secret: secret, Socket: socket}
	start := time.Now()
	classifyRotate(&res, socket, secret, timeout)
	res.DurationMS = time.Since(start).Milliseconds()

	if jsonOut {
		b, err := json.MarshalIndent(res, "", "  ") // #nosec G117 -- Secret is the validated secret NAME, never a value (see RotateResult)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, string(escapeJSONNonPrintable(b)))
	} else {
		writeRotateText(out, res)
	}
	if res.ExitCode == 0 {
		return nil
	}
	msg := res.Outcome
	if res.Error != "" {
		msg += ": " + res.Error
	}
	return &exitCodeError{res.ExitCode, fmt.Errorf("rotate %s: %s", secret, msg)}
}

// classifyRotate performs the agent call and fills the outcome and exit code.
func classifyRotate(res *RotateResult, socket, secret string, timeout time.Duration) {
	client, err := injector.NewAgentClientWithTimeout(socket, timeout)
	if err != nil {
		res.Outcome, res.ExitCode = "agent_unreachable", exitRotateAgentUnreachable
		res.Error = err.Error()
		res.Hint = "start the agent ('docker dso up' or the dso-agent service) or pass --agent-socket"
		return
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// The same call `docker dso sync --secret` makes (sync.go).
	r, err := triggerReconciliation(ctx, client, secret)
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		res.Outcome, res.ExitCode = "timeout", exitRotateFailed
		res.Error = err.Error()
		res.Note = "the agent did not reply in time; a rotation may still be running: check 'docker dso logs' before retrying"
		return
	case err != nil && isIPCPermissionDenied(err):
		res.Outcome, res.ExitCode = "refused", exitRotateRefused
		res.Error = err.Error()
		res.Hint = "the agent socket refused this caller; run as a user the agent's IPC authorization allows"
		return
	case err != nil:
		res.Outcome, res.ExitCode = "failed", exitRotateFailed
		res.Error = err.Error()
		return
	}

	res.Checked = r.SecretsChecked
	res.Rotated = r.SecretsRotated > 0
	switch {
	case len(r.FailedSecrets) > 0:
		res.Outcome, res.ExitCode = "failed", exitRotateFailed
		res.Error = strings.Join(r.FailedSecrets, "; ")
	case r.SecretsChecked == 0:
		res.Outcome, res.ExitCode = "unknown_secret", exitRotateUnknownSecret
		res.Error = fmt.Sprintf("secret %q is not configured on the agent", secret)
	case res.Rotated:
		res.Outcome = "rotation_dispatched"
		res.Note = "a rotation dispatch was started; its outcome is reported asynchronously (docker dso logs, docker dso watch)"
	default:
		res.Outcome = "no_rotation"
		res.Note = "the provider value is unchanged, was adopted as the baseline, or the rotation was deferred; nothing was restarted. If you expected a rotation, check 'dso recovery list' for a blocked service"
	}
}

// isIPCPermissionDenied reports the agent's IPC authorization refusal
// (internal/agent errIPCPermissionDenied, returned over net/rpc as text).
func isIPCPermissionDenied(err error) bool {
	var se rpc.ServerError
	return errors.As(err, &se) && strings.HasPrefix(string(se), "permission denied")
}

func writeRotateText(out io.Writer, r RotateResult) {
	_, _ = fmt.Fprintf(out, "Secret:   %s\n", r.Secret)
	_, _ = fmt.Fprintf(out, "Outcome:  %s\n", r.Outcome)
	if r.Error != "" {
		_, _ = fmt.Fprintf(out, "Error:    %s\n", sanitizeLine(r.Error))
	}
	if r.Note != "" {
		_, _ = fmt.Fprintf(out, "Note:     %s\n", r.Note)
	}
	if r.Hint != "" {
		_, _ = fmt.Fprintf(out, "Fix:      %s\n", r.Hint)
	}
}

// sanitizeLine drops control characters from agent-supplied text before it is
// written to a terminal.
func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

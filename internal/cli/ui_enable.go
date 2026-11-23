package cli

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/docker-secret-operator/dso/internal/uiconfig"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

// `docker dso ui enable` and `docker dso ui disable` (Phase 3).
//
// They change only the webui: block of the effective dso.yaml, through
// internal/uiconfig (line-level edits, never a re-serialisation), with a backup, an
// ownership-preserving atomic replace and a full validation of the result before
// anything is written. Credentials are generated or read here and never leave this
// process: they are not put in argv, the environment, logs or error text. Elevation to
// root, when the file requires it, is an explicit, consented `sudo` re-run of the same
// command (the re-run generates and shows its own credentials; nothing secret crosses
// the process boundary). A restart is offered with a clear warning and only ever
// performed through the existing `docker dso system restart` implementation.

const defaultUIUsername = "operator"

// uiMutateEnv is everything enable/disable touch outside pure computation, so tests can
// substitute fakes for the terminal, sudo, systemd restart and polling.
type uiMutateEnv struct {
	ui        uiEnv
	euid      func() int
	stdin     io.Reader
	stdinTTY  func() bool
	stdoutTTY func() bool
	openTTY   func() (io.WriteCloser, error)
	prompt    func(question string) (string, error)
	restart   func() error
	// planElevation establishes that sudo and this executable may be trusted to run as root
	// (see ui_trust.go); it fails closed. elevate runs the plan.
	planElevation func() (elevationPlan, error)
	elevate       func(ctx context.Context, plan elevationPlan, argv []string) (int, error)
	// readSecret reads one line from the terminal WITHOUT echo.
	readSecret func(prompt string) ([]byte, error)
	// needsRoot reports whether this user cannot replace path while keeping its owner.
	needsRoot    func(path string) bool
	fileOps      uiconfig.FileOps
	cost         int
	rand         io.Reader
	pollAttempts int
	pollSleep    func(time.Duration)
	out          io.Writer
}

// newUIMutateEnv builds the real environment; tests replace it.
var newUIMutateEnv = defaultUIMutateEnv

func defaultUIMutateEnv(cmd *cobra.Command, addr string) uiMutateEnv {
	return uiMutateEnv{
		ui:        newUIEnv(addr),
		euid:      os.Geteuid,
		stdin:     cmd.InOrStdin(),
		stdinTTY:  func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },  // #nosec G115 -- small OS file descriptor
		stdoutTTY: func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }, // #nosec G115 -- small OS file descriptor
		openTTY: func() (io.WriteCloser, error) {
			return os.OpenFile("/dev/tty", os.O_WRONLY, 0) // the controlling terminal only
		},
		// ONE buffered reader for the whole command run: a reader per prompt would discard
		// whatever it had already buffered (a paste, or several answers typed ahead).
		prompt:  newPrompter(os.Stdin, cmd.OutOrStdout()),
		restart: restartSystemService,
		planElevation: func() (elevationPlan, error) {
			return planElevation(realTrustFS(), os.Executable)
		},
		elevate: sudoRerun,
		readSecret: func(prompt string) ([]byte, error) {
			return readHiddenPassword(int(os.Stdin.Fd()), os.Stderr, prompt) // #nosec G115 -- small OS file descriptor
		},
		needsRoot:    needsRootToReplace,
		fileOps:      uiconfig.DefaultFileOps(),
		cost:         uiconfig.BcryptCost,
		rand:         uiconfig.RandomReader,
		pollAttempts: 20,
		pollSleep:    time.Sleep,
		out:          cmd.OutOrStdout(),
	}
}

// uiOwner returns the owning uid of a file.
func uiOwner(fi os.FileInfo) (int, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("file ownership is not available on this platform")
	}
	return int(st.Uid), nil
}

// needsRootToReplace is true when the file is owned by someone else or its directory is
// not writable by this user: replacing it would then fail or change ownership.
func needsRootToReplace(path string) bool {
	if os.Geteuid() == 0 {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return true
	}
	if id, err := uiOwner(fi); err != nil || id != os.Geteuid() {
		return true
	}
	return unix.Access(filepath.Dir(path), unix.W_OK|unix.X_OK) != nil
}

// newPrompter returns a prompt function over ONE shared buffered reader.
func newPrompter(in io.Reader, out io.Writer) func(string) (string, error) {
	r := bufio.NewReader(in)
	return func(q string) (string, error) {
		_, _ = fmt.Fprint(out, q)
		line, err := r.ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		return strings.ToLower(strings.TrimSpace(line)), nil
	}
}

// readHiddenPassword reads one line from the terminal on fd with echo disabled.
func readHiddenPassword(fd int, out io.Writer, prompt string) ([]byte, error) {
	_, _ = fmt.Fprint(out, prompt)
	b, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(out)
	if err != nil {
		return nil, errors.New("could not read the password from the terminal")
	}
	return b, nil
}

// readTerminalPasswordTwice collects a password typed on a terminal (no echo) and has the
// user repeat it, so a typo cannot lock them out of the dashboard.
func readTerminalPasswordTwice(env uiMutateEnv) ([]byte, error) {
	a, err := env.readSecret("New Web UI password (input is hidden): ")
	if err != nil {
		return nil, err
	}
	b, err := env.readSecret("Repeat the password: ")
	if err != nil {
		uiconfig.Wipe(a)
		return nil, err
	}
	defer uiconfig.Wipe(b)
	if subtle.ConstantTimeCompare(a, b) != 1 {
		uiconfig.Wipe(a)
		return nil, errors.New("the two passwords did not match; nothing was changed")
	}
	return a, nil
}

func (e uiMutateEnv) interactive() bool { return e.stdinTTY() && e.stdoutTTY() }

func (e uiMutateEnv) printf(f string, a ...any) { _, _ = fmt.Fprintf(e.out, f, a...) }

func yes(s string) bool { return s == "y" || s == "yes" }

// dockerDSOLine renders the command a user should run, in the repository's required form.
func dockerDSOLine(args []string) string {
	if len(args) > 0 && args[0] == "dso" {
		args = args[1:]
	}
	return "docker dso " + strings.Join(args, " ")
}

// ---- shared preparation --------------------------------------------------------

type uiChange struct {
	path     string
	data     []byte
	state    uiconfig.State
	validErr error
}

// prepareChange reads and gates the configuration. done is true when a consented
// elevated re-run already did the work (so the caller must return nil).
func prepareChange(ctx context.Context, env uiMutateEnv, r uiReport, tolerateWebUIProblem bool, sub string, flags []string) (c uiChange, done bool, err error) {
	c.path = r.Config.Path
	data, rerr := uiconfig.ReadConfig(c.path)
	permDenied := errors.Is(rerr, fs.ErrPermission)
	switch {
	case rerr == nil:
	case errors.Is(rerr, fs.ErrNotExist):
		return c, false, fmt.Errorf("there is no configuration at %s: set DSO up first with: docker dso setup", c.path)
	case permDenied:
	default:
		return c, false, fmt.Errorf("the configuration could not be read: %w", rerr)
	}

	if env.euid() != 0 && (permDenied || env.needsRoot(c.path)) {
		done, err := elevate(ctx, env, c.path, sub, flags)
		return c, done, err
	}
	if permDenied {
		return c, false, fmt.Errorf("permission denied reading %s", c.path)
	}
	c.data = data

	st, ierr := uiconfig.Inspect(data)
	if ierr != nil {
		return c, false, fmt.Errorf("%s cannot be safely edited: %w", c.path, ierr)
	}
	c.state = st
	_, c.validErr = dsoConfig.ParseAndValidate(data)
	if c.validErr != nil {
		msg := strings.TrimPrefix(c.validErr.Error(), "validation failed: ")
		webui := strings.HasPrefix(msg, "webui.")
		if !(webui && tolerateWebUIProblem) {
			if webui {
				return c, false, fmt.Errorf("the Web UI configuration is invalid (%s); nothing was changed. To replace its credentials explicitly, run: docker dso ui enable --reset-password", msg)
			}
			// Never echo unrelated configuration values: report generically.
			return c, false, errors.New("the configuration does not validate, so it was not touched; run: docker dso config validate")
		}
	}
	return c, false, nil
}

// elevate offers to re-run the command under sudo. It first establishes that doing so is
// safe (ui_trust.go); if it is not, nothing is offered and the user gets the exact command to
// run themselves. Consent is always asked, whatever other flags were given.
func elevate(ctx context.Context, env uiMutateEnv, path, sub string, flags []string) (bool, error) {
	cfg := path
	if abs, err := filepath.Abs(path); err == nil {
		cfg = abs
	}
	manual := manualCommand(cfg, sub, flags)
	env.printf("Changing %s needs root privileges.\n", path)
	if !env.interactive() {
		return false, fmt.Errorf("not changed: re-run as root: %s", manual)
	}
	plan, perr := env.planElevation()
	if perr != nil {
		env.printf("Automatic elevation is not available: %v\n", perr)
		return false, fmt.Errorf("not changed: run it as root yourself: %s", manual)
	}
	ans, err := env.prompt("Re-run this command with sudo now? [y/N] ")
	if err != nil || !yes(ans) {
		return false, fmt.Errorf("not changed: re-run as root: %s", manual)
	}
	code, err := env.elevate(ctx, plan, elevatedArgv(cfg, sub, flags))
	if err != nil {
		return false, fmt.Errorf("could not run sudo: %w", err)
	}
	if code != 0 {
		return true, &exitCodeError{code, errors.New("the elevated command did not succeed (see its output above)")}
	}
	return true, nil
}

// ---- restart and verification ----------------------------------------------------

func (e uiMutateEnv) waitFor(ctx context.Context, wantServing bool) (uiReport, bool) {
	var rr uiReport
	for i := 0; i < e.pollAttempts; i++ {
		rr = gatherUI(ctx, e.ui)
		if (rr.State == uiServing) == wantServing {
			return rr, true
		}
		e.pollSleep(time.Second)
	}
	return rr, false
}

// restartFlags are the ONLY ways to decide the agent restart without being asked.
// restart authorises it explicitly (for non-interactive use); no declines it. Neither is
// implied by any other flag, in particular not by --yes, which only confirms a credential purge.
type restartFlags struct{ restart, no bool }

func printServingURL(env uiMutateEnv, url string) {
	env.printf("DSO Web UI is available: %s\n", url)
	if _, port, err := net.SplitHostPort(strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")); err == nil {
		env.printf("Reaching a remote server? From your workstation: ssh -L %s:127.0.0.1:%s user@host   then open http://127.0.0.1:%s/\n", port, port, port)
	}
}

// offerRestart explains and, with consent, restarts the agent, then verifies the result.
// wantServing is the state the user asked for (enable: serving; disable: not serving).
func offerRestart(ctx context.Context, env uiMutateEnv, r uiReport, rf restartFlags, wantServing bool) error {
	agentManaged := r.Agent.State == "running"
	switch {
	case agentManaged:
	case r.Probe.RespondsLikeDSO:
		env.printf("Restart required: Yes -- the running agent is not a systemd service here; restart the agent process you started.\n")
		return nil
	default:
		env.printf("Agent: not running. It was not started. Start it separately (for example: sudo docker dso system enable), then check: docker dso ui status\n")
		return nil
	}

	env.printf("Restart required: Yes -- the agent reads its configuration only when it starts.\n")
	if rf.no {
		env.printf("Skipped (--no-restart). Apply it later with: sudo docker dso system restart\n")
		return nil
	}
	doRestart := rf.restart
	if !doRestart {
		if !env.interactive() {
			env.printf("Not restarted (no terminal and no --restart). Apply it with: sudo docker dso system restart\n")
			return nil
		}
		env.printf("\nRestarting the DSO agent will:\n" +
			"  - briefly interrupt managed traffic through DSO's in-process proxy (if you use dso.host_ports)\n" +
			"  - end all active dashboard sessions (operators sign in again)\n" +
			"  - not touch any other service\n\n")
		ans, err := env.prompt("Restart the DSO agent now? [y/N] ")
		doRestart = err == nil && yes(ans)
		if !doRestart {
			env.printf("Not restarted. Apply it later with: sudo docker dso system restart\n")
			return nil
		}
	}
	if env.euid() != 0 {
		env.printf("Restarting needs root. Run: sudo docker dso system restart\n")
		return nil
	}
	if err := env.restart(); err != nil {
		env.printf("\nConfiguration: written.\nAgent restart: FAILED (%v)\nWeb UI: not available. Check: docker dso system logs\n", err)
		return fmt.Errorf("the configuration was written but the agent restart failed: %w", err)
	}
	rr, ok := env.waitFor(ctx, wantServing)
	switch {
	case ok && wantServing:
		printServingURL(env, rr.URL)
		return nil
	case ok:
		env.printf("The Web UI is no longer being served.\n")
		return nil
	case wantServing:
		env.printf("Configuration: written. Agent: restarted. Web UI: NOT answering yet (%s).\nCheck: docker dso ui status\n", rr.Headline)
		return &exitCodeError{exitUINotServing, errors.New("the agent restarted but the Web UI is not answering yet")}
	default:
		env.printf("Configuration: written. Agent: restarted, but the Web UI still answers. Check: docker dso ui status\n")
		return &exitCodeError{exitUINotServing, errors.New("the Web UI is still being served after the restart")}
	}
}

// ---- enable ----------------------------------------------------------------------

type uiEnableOptions struct {
	resetPassword bool
	passwordStdin bool
	passwordFile  string
	restartFlags
}

func writeCredentialsBlock(tty io.Writer, user string, pw []byte) error {
	_, err := fmt.Fprintf(tty, "\n  Operator credentials -- shown once, on this terminal only\n"+
		"    Username: %s\n    Password: %s\n\n"+
		"  Store the password in a password manager now; it cannot be shown again.\n"+
		"  A terminal recording or scrollback can capture it. Replace it any time with:\n"+
		"    docker dso ui enable --reset-password\n\n", user, pw)
	return err
}

// enableFlags / disableFlags rebuild the command's flags for the elevated re-run and for the
// manual command shown to the user. They contain no secret: a password is never a flag.
func (o uiEnableOptions) flags(addr string) []string {
	var f []string
	if o.resetPassword {
		f = append(f, "--reset-password")
	}
	if o.passwordStdin {
		f = append(f, "--password-stdin")
	}
	if o.passwordFile != "" {
		pf := o.passwordFile
		if abs, err := filepath.Abs(pf); err == nil {
			pf = abs
		}
		f = append(f, "--password-file", pf)
	}
	return append(f, o.restartFlags.flags(addr)...)
}

func (rf restartFlags) flags(addr string) []string {
	var f []string
	if rf.restart {
		f = append(f, "--restart")
	}
	if rf.no {
		f = append(f, "--no-restart")
	}
	if addr != "" {
		f = append(f, "--api-addr", addr)
	}
	return f
}

func (o uiDisableOptions) flags(addr string) []string {
	var f []string
	if o.purge {
		f = append(f, "--purge-credentials")
	}
	if o.yes {
		f = append(f, "--yes")
	}
	return append(f, o.restartFlags.flags(addr)...)
}

func (rf restartFlags) validate() error {
	if rf.restart && rf.no {
		return errors.New("--restart and --no-restart cannot be combined")
	}
	return nil
}

// writeConfigReporting replaces the configuration and reports the outcome ACCURATELY from the
// writer's explicit state, never from guessing. A nil return means the new configuration is in
// place and verified (possibly with a durability warning that has already been printed).
func writeConfigReporting(env uiMutateEnv, path string, orig, updated []byte, done string) error {
	w, err := uiconfig.WriteConfig(path, orig, updated, env.fileOps)
	var de *uiconfig.DurabilityError
	switch {
	case err == nil:
		env.printf("%s Backup of the previous file: %s\n", done, w.BackupPath)
		return nil
	case errors.As(err, &de) && w.State == uiconfig.StateReplaced:
		env.printf("%s Backup of the previous file: %s\n", done, w.BackupPath)
		env.printf("WARNING: the new configuration is in place and verified, but the directory sync that makes the replacement durable failed (%v).\n"+
			"         It is probably already durable; if this host loses power soon, check it again with: docker dso ui status\n", de.Err)
		return nil
	}
	switch w.State {
	case uiconfig.StateRestored:
		return fmt.Errorf("the configuration was not updated; it was replaced, failed verification and the original was restored (backup: %s): %w", w.BackupPath, err)
	case uiconfig.StateIndeterminate:
		return fmt.Errorf("the configuration is in an UNCERTAIN state: it was replaced, failed verification, and restoring the original also failed. Restore it from the backup %s: %w", w.BackupPath, err)
	default:
		return fmt.Errorf("the configuration was not updated: %w", err)
	}
}

func runUIEnable(ctx context.Context, env uiMutateEnv, o uiEnableOptions) error {
	if err := o.restartFlags.validate(); err != nil {
		return err
	}
	if o.passwordStdin && o.passwordFile != "" {
		return errors.New("--password-stdin and --password-file cannot be combined")
	}
	supplied := o.passwordStdin || o.passwordFile != ""

	env.printf("\nDSO Web UI setup\n\n")
	r := gatherUI(ctx, env.ui)
	switch {
	case r.State == uiUnsupported:
		return &exitCodeError{exitUIUnsupported, fmt.Errorf("%s. %s", r.Headline, strings.Join(r.NextSteps, " "))}
	case r.State == uiAgentNotInstalled:
		return errors.New("the DSO agent service is not installed; install it first with: docker dso setup")
	case !r.Assets.Embedded:
		return fmt.Errorf("this dso binary does not contain the dashboard assets (%s missing); install a build that includes them", strings.Join(r.Assets.Missing, ", "))
	case r.PortNote != "" && !r.Probe.RespondsLikeDSO:
		return errors.New("the agent's address is held by another program, so enabling the dashboard would not make it reachable and a restart could stop the agent from starting; free the port first (see: docker dso ui status)")
	}
	env.printf("  Checking agent mode           OK\n  Checking Web UI assets        OK (%d pages embedded)\n  Checking local port           OK\n", r.Assets.Pages)

	c, done, err := prepareChange(ctx, env, r, o.resetPassword, "enable", o.flags(env.ui.addrFlag))
	if err != nil || done {
		return err
	}
	env.printf("  Checking configuration        OK (%s)\n", c.path)

	st := c.state
	_, costErr := bcrypt.Cost([]byte(st.Hash))
	hashValid := st.HashSet && costErr == nil
	if st.HashSet && !hashValid && !o.resetPassword {
		return errors.New("webui.password_hash exists but is not a valid bcrypt hash; nothing was changed. To replace the credentials explicitly, run: docker dso ui enable --reset-password")
	}
	needHash := !st.HashSet || o.resetPassword
	if supplied && !needHash {
		return errors.New("credentials already exist and were not changed; to replace them, add --reset-password")
	}
	alreadyOK := c.validErr == nil && st.Present && st.EnabledSet && st.Enabled && st.UsernameSet && hashValid && !o.resetPassword

	var (
		pw        []byte
		generated bool
		tty       io.WriteCloser
		username  = st.Username
		edit      = uiconfig.Edit{Enable: true}
	)
	if !alreadyOK {
		if !st.UsernameSet {
			username = defaultUIUsername
			edit.SetUsername = &username
		}
		if needHash {
			switch {
			case o.passwordStdin:
				if env.stdinTTY() {
					// Standard input is a terminal: a plain read would ECHO the password.
					pw, err = readTerminalPasswordTwice(env)
				} else {
					pw, err = uiconfig.ReadPasswordStdin(env.stdin)
				}
			case o.passwordFile != "":
				pw, err = uiconfig.ReadPasswordFile(o.passwordFile)
			default:
				// Opening the terminal BEFORE generating or writing anything: a password nobody
				// can see must never be set.
				tty, err = env.openTTY()
				if err != nil {
					return errors.New("there is no controlling terminal to show a generated password on; provide credentials instead with --password-stdin or --password-file")
				}
				defer func() { _ = tty.Close() }()
				generated = true
				pw, err = uiconfig.GeneratePassword(env.rand)
			}
			if err != nil {
				return err
			}
			defer uiconfig.Wipe(pw)
			if !generated {
				if err := uiconfig.ValidateSuppliedPassword(pw); err != nil {
					return err
				}
			}
			h, err := uiconfig.HashPassword(pw, env.cost)
			if err != nil {
				return err
			}
			edit.SetPasswordHash = &h
		}

		res, err := uiconfig.Apply(c.data, edit)
		if err != nil {
			return fmt.Errorf("%s cannot be updated safely: %w", c.path, err)
		}
		if _, verr := dsoConfig.ParseAndValidate(res.Data); verr != nil {
			return errors.New("the resulting configuration would not validate, so nothing was written (this is a bug; please report it)")
		}
		if res.Changed {
			env.printf("\n")
			if err := writeConfigReporting(env, c.path, c.data, res.Data, "Configuration updated."); err != nil {
				return err
			}
		}
		switch {
		case generated:
			if err := writeCredentialsBlock(tty, username, pw); err != nil {
				return errors.New("the configuration was updated but the credentials could not be shown; set new ones with: docker dso ui enable --reset-password")
			}
			env.printf("Credentials: generated and shown above on your terminal.\n")
		case needHash:
			env.printf("Credentials: set from the %s you provided. Username: %s\n", map[bool]string{true: "standard input", false: "password file"}[o.passwordStdin], username)
		default:
			env.printf("Credentials: the existing username and password were kept.\n")
		}
	} else {
		env.printf("\nThe Web UI is already enabled with credentials; nothing in the configuration was changed.\n")
	}

	// Is the dashboard actually serving? Configuration alone never counts.
	cur := gatherUI(ctx, env.ui)
	if cur.State == uiServing {
		printServingURL(env, cur.URL)
		return nil
	}
	env.printf("Dashboard: not serving yet.\n")
	return offerRestart(ctx, env, cur, o.restartFlags, true)
}

// ---- disable ---------------------------------------------------------------------

type uiDisableOptions struct {
	purge bool
	// yes confirms the destructive credential purge. It is NOT consent to restart the agent:
	// that is --restart (or an interactive "y"), decided separately.
	yes bool
	restartFlags
}

func runUIDisable(ctx context.Context, env uiMutateEnv, o uiDisableOptions) error {
	if err := o.restartFlags.validate(); err != nil {
		return err
	}
	env.printf("\nDSO Web UI -- disable\n\n")
	r := gatherUI(ctx, env.ui)
	if r.State == uiUnsupported {
		return &exitCodeError{exitUIUnsupported, fmt.Errorf("%s. %s", r.Headline, strings.Join(r.NextSteps, " "))}
	}

	c, done, err := prepareChange(ctx, env, r, true, "disable", o.flags(env.ui.addrFlag))
	if err != nil || done {
		return err
	}
	st := c.state
	enabled := st.Present && st.EnabledSet && st.Enabled
	hasCreds := st.UsernameSet || st.HashSet
	switch {
	case !enabled && !(o.purge && hasCreds):
		env.printf("The Web UI is already disabled in the configuration; nothing was changed.\n")
	default:
		if o.purge && hasCreds && !o.yes {
			if !env.interactive() {
				return errors.New("--purge-credentials removes the stored username and password hash; confirm interactively or add --yes")
			}
			ans, perr := env.prompt("This removes the stored Web UI username and password hash. Continue? [y/N] ")
			if perr != nil || !yes(ans) {
				return errors.New("not changed: credentials were not purged")
			}
		}
		edit := uiconfig.Edit{Disable: true, Purge: o.purge}
		res, err := uiconfig.Apply(c.data, edit)
		if err != nil {
			return fmt.Errorf("%s cannot be updated safely: %w", c.path, err)
		}
		if _, verr := dsoConfig.ParseAndValidate(res.Data); verr != nil {
			return errors.New("the resulting configuration would not validate, so nothing was written")
		}
		if res.Changed {
			if err := writeConfigReporting(env, c.path, c.data, res.Data, "Configuration updated: the Web UI is disabled."); err != nil {
				return err
			}
			if o.purge {
				env.printf("Credentials: removed from the configuration.\n")
			} else {
				env.printf("Credentials: kept (re-enable later with: docker dso ui enable).\n")
			}
		}
	}

	cur := gatherUI(ctx, env.ui)
	if cur.State != uiServing {
		env.printf("Dashboard: not being served.\n")
		return nil
	}
	env.printf("Dashboard: the running agent is STILL serving it (it reads its configuration only when it starts).\n")
	return offerRestart(ctx, env, cur, o.restartFlags, false)
}

// ---- cobra wiring ------------------------------------------------------------------

func newUIEnableCmd() *cobra.Command {
	var o uiEnableOptions
	var addr string
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "Enable the Web UI and set up its operator login",
		Long: `Enable DSO's browser dashboard in the agent configuration and create the operator
login, without installing htpasswd or editing YAML by hand.

It checks the environment, reads and validates the effective configuration, adds or
updates only the webui: section (comments, ordering and every other setting are kept
byte for byte), backs the file up, replaces it atomically with its original owner and
permissions, and then tells you whether the agent must be restarted.

Credentials. When the configuration has no password hash, a random password is generated
(28 characters, bcrypt cost 12) and shown ONCE, on your controlling terminal only -- never
on standard output, in a log, in an argument or in the environment. Without a terminal it
refuses to generate one; use --password-stdin or --password-file. Existing credentials are
never changed unless you add --reset-password.

Restart. The agent reads its configuration at start-up, so a running agent must be
restarted. You are asked first (it briefly interrupts managed traffic through the
in-process proxy and ends dashboard sessions); the default answer is no. In scripts, the
only way to restart without being asked is the explicit --restart flag; --no-restart
declines it; nothing else (in particular not --yes) authorises a restart. A stopped agent
is never started. The command re-checks the dashboard afterwards and only then reports
its URL.

Passwords. --password-stdin reads a pipe; if standard input is a terminal the password
is read with echo disabled and must be typed twice. --password-file must be a regular file
owned by you or root with no group or other permissions (chmod 600); it is opened without
following symlinks.

Privileges. If the configuration is root-owned, and this executable and sudo are both
root-owned and not writable by anyone else, you are asked before the command re-runs itself
with sudo (with an explicit --config, so the same file is edited); nothing secret passes
between the two runs. Otherwise, or without a terminal, it prints the exact sudo command
for you to run instead. The dashboard stays bound to loopback; for a remote server use an
SSH tunnel.

Examples:
  docker dso ui enable
  printf %s "$PASSWORD" | sudo docker dso ui enable --password-stdin --restart
  sudo docker dso ui enable --password-file /root/dso-ui-password --no-restart
  docker dso ui enable --reset-password

Local mode and the Docker image do not run the dashboard; this command says so and stops.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateAPIAddrFlag(addr); err != nil {
				return err
			}
			return runUIEnable(cmd.Context(), newUIMutateEnv(cmd, addr), o)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&o.resetPassword, "reset-password", false, "Replace existing credentials with a new password (never implicit)")
	f.BoolVar(&o.passwordStdin, "password-stdin", false, "Read the password from standard input: a pipe, or (on a terminal) a hidden prompt typed twice; never an argument")
	f.StringVar(&o.passwordFile, "password-file", "", "Read the password from a file you or root own with no group/other permissions (chmod 600); never followed through a symlink")
	f.BoolVar(&o.no, "no-restart", false, "Do not restart the agent; apply the change later")
	f.BoolVar(&o.restart, "restart", false, "Authorise restarting the agent without asking (the only non-interactive way to restart)")
	f.StringVar(&addr, "api-addr", "", "Loopback address of the agent REST API to check (default: from the agent's systemd unit, else "+defaultAPIAddr+")")
	return cmd
}

func newUIDisableCmd() *cobra.Command {
	var o uiDisableOptions
	var addr string
	cmd := &cobra.Command{
		Use:   "disable",
		Short: "Disable the Web UI (keeps the credentials by default)",
		Long: `Set webui.enabled to false in the agent configuration. The username, password hash and
every other setting are kept (and comments and ordering are preserved byte for byte)
unless you add --purge-credentials. The same backup and atomic replacement as enable apply.

The agent reads its configuration at start-up: until it is restarted it keeps serving the
dashboard. If it is running you are asked before it is restarted (the same warning as
enable; default no). --restart authorises it without asking and --no-restart declines it.
The agent is never stopped. --yes confirms the credential purge only; it never authorises a
restart.

Examples:
  docker dso ui disable
  sudo docker dso ui disable --restart
  sudo docker dso ui disable --purge-credentials --yes --no-restart`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateAPIAddrFlag(addr); err != nil {
				return err
			}
			return runUIDisable(cmd.Context(), newUIMutateEnv(cmd, addr), o)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&o.purge, "purge-credentials", false, "Also remove the stored username and password hash (asks for confirmation)")
	f.BoolVar(&o.yes, "yes", false, "Confirm the credential purge without asking (does NOT authorise a restart)")
	f.BoolVar(&o.no, "no-restart", false, "Do not restart the agent; apply the change later")
	f.BoolVar(&o.restart, "restart", false, "Authorise restarting the agent without asking (the only non-interactive way to restart)")
	f.StringVar(&addr, "api-addr", "", "Loopback address of the agent REST API to check (default: from the agent's systemd unit, else "+defaultAPIAddr+")")
	return cmd
}

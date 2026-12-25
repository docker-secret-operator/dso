package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"

	"github.com/docker-secret-operator/dso/internal/uiconfig"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

// ---- harness ---------------------------------------------------------------------

type ttyBuf struct {
	bytes.Buffer
	closed bool
}

func (t *ttyBuf) Close() error { t.closed = true; return nil }

type harness struct {
	t        *testing.T
	sc       *scenario
	dir      string
	cfg      string
	out      bytes.Buffer
	tty      ttyBuf
	ttyErr   error
	env      uiMutateEnv
	answers  []string
	asked    []string
	restarts int
	restartE error
	onRest   func()
	elevated [][]string // argv of each (fake) elevation
	plans    []elevationPlan
	planErr  error // when set, planElevation refuses (an untrusted executable)
	elevCode int
	secrets  [][]byte // hidden terminal reads, in order
	hidden   []string // prompts the hidden reader was asked
}

const cfgNoWebUI = `# DSO configuration -- keep this comment
providers:
  p:
    type: env   # inline comment
agent:
  cache: true
# trailing comment
`

func cfgWithWebUI(enabled bool, user, hash string) string {
	return `# DSO configuration
providers:
  p:
    type: env
webui:
  # operator login
  enabled: ` + map[bool]string{true: "true", false: "false"}[enabled] + `   # toggle
` + userLine(user) + hashLine(hash) + `agent:
  cache: true
# trailing comment
`
}
func userLine(u string) string {
	if u == "" {
		return ""
	}
	return "  username: " + u + "\n"
}
func hashLine(h string) string {
	if h == "" {
		return ""
	}
	return "  password_hash: \"" + h + "\"\n"
}

// newHarness: an agent-mode host, agent running under systemd, UI NOT serving yet, a real
// config file, an interactive terminal, and every external effect faked.
func newHarness(t *testing.T, content string) *harness {
	t.Helper()
	h := &harness{t: t, sc: base(t)}
	h.dir = t.TempDir()
	h.cfg = filepath.Join(h.dir, "dso.yaml")
	if err := os.WriteFile(h.cfg, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.cfg, 0o640); err != nil {
		t.Fatal(err)
	}
	h.sc.net.login = uiHTTPResult{Status: 401, Body: []byte("Unauthorized")}
	h.sc.env.readFile = os.ReadFile
	h.sc.env.configSrc = func() ConfigSource { return ConfigSource{Path: h.cfg, Kind: ConfigFromFlag} }
	h.env = uiMutateEnv{
		ui:        h.sc.env,
		euid:      func() int { return 0 },
		stdin:     strings.NewReader(""),
		stdinTTY:  func() bool { return true },
		stdoutTTY: func() bool { return true },
		openTTY: func() (io.WriteCloser, error) {
			if h.ttyErr != nil {
				return nil, h.ttyErr
			}
			return &h.tty, nil
		},
		prompt: func(q string) (string, error) {
			h.asked = append(h.asked, q)
			if len(h.answers) == 0 {
				return "", io.EOF
			}
			a := h.answers[0]
			h.answers = h.answers[1:]
			return a, nil
		},
		restart: func() error {
			h.restarts++
			if h.restartE != nil {
				return h.restartE
			}
			if h.onRest != nil {
				h.onRest()
			}
			return nil
		},
		planElevation: func() (elevationPlan, error) {
			if h.planErr != nil {
				return elevationPlan{}, h.planErr
			}
			return elevationPlan{sudo: "/usr/bin/sudo", exe: "/usr/local/bin/dso"}, nil
		},
		elevate: func(_ context.Context, p elevationPlan, argv []string) (int, error) {
			h.plans = append(h.plans, p)
			h.elevated = append(h.elevated, append([]string(nil), argv...))
			return h.elevCode, nil
		},
		readSecret: func(q string) ([]byte, error) {
			h.hidden = append(h.hidden, q)
			if len(h.secrets) == 0 {
				return nil, errors.New("no more hidden input")
			}
			b := h.secrets[0]
			h.secrets = h.secrets[1:]
			return b, nil
		},
		needsRoot:    func(string) bool { return false },
		fileOps:      uiconfig.DefaultFileOps(),
		cost:         bcrypt.MinCost,
		rand:         uiconfig.RandomReader,
		pollAttempts: 3,
		out:          &h.out,
	}
	h.env.pollSleep = func(time.Duration) {}
	// a restart brings the dashboard up
	h.onRest = func() { h.sc.net.login = loginPage() }
	return h
}

func (h *harness) enable(o uiEnableOptions) error {
	h.env.ui = h.sc.env
	return runUIEnable(context.Background(), h.env, o)
}
func (h *harness) disable(o uiDisableOptions) error {
	h.env.ui = h.sc.env
	return runUIDisable(context.Background(), h.env, o)
}
func (h *harness) file() string { b, _ := os.ReadFile(h.cfg); return string(b) }
func (h *harness) state() uiconfig.State {
	st, err := uiconfig.Inspect([]byte(h.file()))
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}
func (h *harness) backups() []string {
	m, _ := filepath.Glob(h.cfg + ".bak-*")
	return m
}
func (h *harness) mustBeValid() {
	h.t.Helper()
	if _, err := dsoConfig.ParseAndValidate([]byte(h.file())); err != nil {
		h.t.Fatalf("configuration invalid after the command: %v\n%s", err, h.file())
	}
}

// passwordFromTTY extracts the displayed password.
func (h *harness) passwordFromTTY() string {
	for _, l := range strings.Split(h.tty.String(), "\n") {
		if i := strings.Index(l, "Password: "); i >= 0 {
			return strings.TrimSpace(l[i+len("Password: "):])
		}
	}
	return ""
}

func (h *harness) mustNotLeak(secrets ...string) {
	h.t.Helper()
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if strings.Contains(h.out.String(), s) {
			h.t.Fatalf("a secret appeared on stdout:\n%s", h.out.String())
		}
	}
}

// ---- enable: configuration cases --------------------------------------------------

func TestEnable_FreshConfig_GeneratesCredentials_ShownOnlyOnTTY_RestartVerified(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.answers = []string{"y"}
	orig := h.file()
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	pw := h.passwordFromTTY()
	if len(pw) < 24 {
		t.Fatalf("no generated password on the terminal:\n%s", h.tty.String())
	}
	if !strings.Contains(h.tty.String(), "Username: operator") || !strings.Contains(h.tty.String(), "terminal recording") {
		t.Fatalf("tty:\n%s", h.tty.String())
	}
	h.mustNotLeak(pw)
	if !strings.HasPrefix(h.file(), orig) {
		t.Fatalf("existing content (comments, order) must be an exact prefix:\n%s", h.file())
	}
	st := h.state()
	if !st.Enabled || st.Username != "operator" || bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte(pw)) != nil {
		t.Fatalf("%+v", st)
	}
	h.mustBeValid()
	if h.restarts != 1 || !strings.Contains(h.out.String(), "DSO Web UI is available: http://127.0.0.1:8471/") || !strings.Contains(h.out.String(), "ssh -L 8471:127.0.0.1:8471") {
		t.Fatalf("restarts=%d\n%s", h.restarts, h.out.String())
	}
	if len(h.backups()) != 1 {
		t.Fatalf("backups: %v", h.backups())
	}
	if b, _ := os.ReadFile(h.backups()[0]); string(b) != orig {
		t.Fatal("the backup must hold the original")
	}
	if !h.tty.closed {
		t.Fatal("the terminal handle must be closed")
	}
}

func TestEnable_DisabledUIWithValidCredentials_OnlyEnabledChanges_NoNewPassword(t *testing.T) {
	hs := hashOf(t, "existing-password-1")
	orig := cfgWithWebUI(false, "bob", hs)
	h := newHarness(t, orig)
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.file() != strings.Replace(orig, "enabled: false   # toggle", "enabled: true   # toggle", 1) {
		t.Fatalf("only the enabled value may change:\n%s", h.file())
	}
	if h.tty.Len() != 0 {
		t.Fatalf("no credentials must be shown when none were created:\n%s", h.tty.String())
	}
	if !strings.Contains(h.out.String(), "the existing username and password were kept") {
		t.Fatalf("\n%s", h.out.String())
	}
	h.mustBeValid()
}

func TestEnable_AlreadyEnabledAndServing_IsANoOp(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	h := newHarness(t, orig)
	h.sc.net.login = loginPage()
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.file() != orig || len(h.backups()) != 0 || h.restarts != 0 || h.tty.Len() != 0 {
		t.Fatal("an already-enabled, serving UI must not be touched")
	}
	if !strings.Contains(h.out.String(), "already enabled") || !strings.Contains(h.out.String(), "available: http://127.0.0.1:8471/") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestEnable_AlreadyEnabledButNotServing_OffersRestartWithoutChangingConfig(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	h := newHarness(t, orig)
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.file() != orig || len(h.backups()) != 0 {
		t.Fatal("configuration must be untouched")
	}
	if h.restarts != 1 || !strings.Contains(h.out.String(), "is available") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestEnable_CustomUsernamePreserved_WhenOnlyTheHashIsMissing(t *testing.T) {
	h := newHarness(t, "providers:\n  p:\n    type: env\nwebui:\n  enabled: false\n  username: bob\n")
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	st := h.state()
	if st.Username != "bob" || !st.Enabled || !st.HashSet || !strings.Contains(h.tty.String(), "Username: bob") {
		t.Fatalf("%+v\n%s", st, h.tty.String())
	}
	h.mustBeValid()
}

func TestEnable_ResetPassword_ReplacesOnlyTheHash(t *testing.T) {
	old := hashOf(t, "old-password-123")
	h := newHarness(t, cfgWithWebUI(true, "bob", old))
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{resetPassword: true}); err != nil {
		t.Fatal(err)
	}
	pw := h.passwordFromTTY()
	st := h.state()
	if st.Hash == old || st.Username != "bob" || bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte(pw)) != nil {
		t.Fatalf("%+v", st)
	}
	if bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte("old-password-123")) == nil {
		t.Fatal("the old password must stop working")
	}
	if strings.Contains(h.file(), old) {
		t.Fatal("the old hash must be gone")
	}
	h.mustBeValid()
}

func TestEnable_NeverResetsImplicitly_AndCredentialFlagsNeedReset(t *testing.T) {
	old := hashOf(t, "old-password-123")
	orig := cfgWithWebUI(false, "bob", old)
	h := newHarness(t, orig)
	h.env.stdin = strings.NewReader("a-brand-new-password\n")
	err := h.enable(uiEnableOptions{passwordStdin: true})
	if err == nil || !strings.Contains(err.Error(), "--reset-password") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != orig || len(h.backups()) != 0 {
		t.Fatal("nothing may change")
	}
}

func TestEnable_InvalidHash_RefusedUnlessExplicitReset(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", "this-is-not-a-bcrypt-hash")
	h := newHarness(t, orig)
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "--reset-password") {
		t.Fatalf("err = %v\n%s", err, h.out.String())
	}
	if h.file() != orig {
		t.Fatal("an invalid-hash configuration must not be modified implicitly")
	}
	if strings.Contains(h.out.String()+err.Error(), "this-is-not-a-bcrypt-hash") {
		t.Fatal("the bad value was echoed")
	}
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{resetPassword: true}); err != nil {
		t.Fatalf("explicit repair must work: %v", err)
	}
	h.mustBeValid()
}

func TestEnable_InvalidOverallConfig_RefusedWithoutModification(t *testing.T) {
	orig := "providers:\n  p:\n    type: SUPER-SECRET-BAD-TYPE\n"
	h := newHarness(t, orig)
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "does not validate") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != orig || len(h.backups()) != 0 || h.tty.Len() != 0 {
		t.Fatal("must not touch an invalid configuration")
	}
	if strings.Contains(err.Error()+h.out.String(), "SUPER-SECRET-BAD-TYPE") {
		t.Fatal("an unrelated value was echoed")
	}
}

func TestEnable_UnsupportedYAMLStructure_IsRefused(t *testing.T) {
	orig := "providers:\n  p: {type: env}\nwebui: {enabled: false}\n"
	h := newHarness(t, orig)
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "cannot be updated safely") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != orig || h.tty.Len() != 0 {
		t.Fatal("untouched")
	}
}

func TestEnable_IsIdempotent(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	after1, n1 := h.file(), len(h.backups())
	h.tty.Reset()
	h.out.Reset()
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.file() != after1 || len(h.backups()) != n1 || h.tty.Len() != 0 {
		t.Fatal("a second enable must change nothing")
	}
}

// ---- credentials -------------------------------------------------------------------

func TestEnable_PasswordStdin_NoTerminalNeeded(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.ttyErr = errors.New("no tty") // proves the terminal is not used
	h.env.stdinTTY = func() bool { return false }
	h.env.stdin = strings.NewReader("my-chosen-password-1\n")
	if err := h.enable(uiEnableOptions{passwordStdin: true, restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	st := h.state()
	if bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte("my-chosen-password-1")) != nil {
		t.Fatal("hash does not match the supplied password")
	}
	h.mustNotLeak("my-chosen-password-1", st.Hash)
	if h.tty.Len() != 0 || !strings.Contains(h.out.String(), "Username: operator") {
		t.Fatalf("\n%s", h.out.String())
	}
	h.mustBeValid()
}

func TestEnable_PasswordFile_ModeChecked(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.ttyErr = errors.New("no tty")
	pf := filepath.Join(h.dir, "pw")
	if err := os.WriteFile(pf, []byte("file-password-12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.enable(uiEnableOptions{passwordFile: pf, restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	if bcrypt.CompareHashAndPassword([]byte(h.state().Hash), []byte("file-password-12345")) != nil {
		t.Fatal("hash mismatch")
	}
	// A world-readable password file is refused and nothing changes.
	h2 := newHarness(t, cfgNoWebUI)
	bad := filepath.Join(h2.dir, "pw")
	_ = os.WriteFile(bad, []byte("file-password-12345\n"), 0o644)
	_ = os.Chmod(bad, 0o644)
	if err := h2.enable(uiEnableOptions{passwordFile: bad}); err == nil || !strings.Contains(err.Error(), "group or other") {
		t.Fatalf("%v", err)
	}
	if h2.file() != cfgNoWebUI {
		t.Fatal("config must be untouched")
	}
}

func TestEnable_WeakOrConflictingCredentialInput_IsRejected(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.stdin = strings.NewReader("short\n")
	if err := h.enable(uiEnableOptions{passwordStdin: true}); err == nil || strings.Contains(err.Error(), "short") {
		t.Fatalf("%v", err)
	}
	if h.file() != cfgNoWebUI {
		t.Fatal("untouched")
	}
	if err := h.enable(uiEnableOptions{passwordStdin: true, passwordFile: "x"}); err == nil {
		t.Fatal("stdin + file must conflict")
	}
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true, no: true}}); err == nil {
		t.Fatal("--restart + --no-restart must conflict")
	}
}

func TestEnable_NoControllingTerminal_RefusesToGenerateAndWritesNothing(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.ttyErr = errors.New("open /dev/tty: no such device")
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "--password-stdin or --password-file") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != cfgNoWebUI || len(h.backups()) != 0 {
		t.Fatal("a password nobody can see must never be set")
	}
}

func TestEnable_DefaultCostIsTwelve_AndNoPasswordFlagOrEnvVarExists(t *testing.T) {
	cmd := NewUICmd()
	env := defaultUIMutateEnv(cmd, "")
	if env.cost != 12 {
		t.Fatalf("cost = %d", env.cost)
	}
	en, _, err := cmd.Find([]string{"enable"})
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"password", "pw", "pass", "token", "secret"} {
		if en.Flags().Lookup(banned) != nil {
			t.Fatalf("a --%s flag must not exist", banned)
		}
	}
	for _, want := range []string{"reset-password", "password-stdin", "password-file", "no-restart", "restart"} {
		if en.Flags().Lookup(want) == nil {
			t.Fatalf("--%s missing", want)
		}
	}
	if en.Flags().Lookup("yes") != nil {
		t.Fatal("enable has no destructive step to confirm, so it must not have --yes (it no longer authorises a restart)")
	}
	dis, _, _ := cmd.Find([]string{"disable"})
	for _, want := range []string{"purge-credentials", "no-restart", "restart", "yes"} {
		if dis.Flags().Lookup(want) == nil {
			t.Fatalf("disable --%s missing", want)
		}
	}
	for _, sub := range cmd.Commands() {
		if sub.Name() == "start" || sub.Name() == "restart" {
			t.Fatalf("`ui %s` must not exist", sub.Name())
		}
	}
}

// ---- safe writing ----------------------------------------------------------------

func TestEnable_PreservesModeOwnerAndMakesA0600Backup(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	fi0, _ := os.Stat(h.cfg)
	id0, _ := uiOwner(fi0)
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	fi1, _ := os.Stat(h.cfg)
	id1, _ := uiOwner(fi1)
	if fi1.Mode().Perm() != 0o640 || id1 != id0 {
		t.Fatalf("mode %v owner %d (was %d)", fi1.Mode().Perm(), id1, id0)
	}
	bfi, _ := os.Stat(h.backups()[0])
	if bfi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", bfi.Mode().Perm())
	}
}

func TestEnable_WriteFailure_LeavesOriginal_AndShowsNoPassword(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.fileOps.Rename = func(string, string) error { return errors.New("simulated disk failure") }
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "was not updated") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != cfgNoWebUI {
		t.Fatal("the original must be untouched")
	}
	if h.tty.Len() != 0 {
		t.Fatal("credentials that were not stored must never be displayed")
	}
	if h.restarts != 0 {
		t.Fatal("no restart after a failed write")
	}
}

func TestEnable_ConcurrentModification_IsDetected(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.fileOps.BeforeRename = func(p string) { _ = os.WriteFile(p, []byte(cfgNoWebUI+"# edited by someone else\n"), 0o640) }
	err := h.enable(uiEnableOptions{})
	if !errors.Is(err, uiconfig.ErrConcurrentModification) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(h.file(), "edited by someone else") || strings.Contains(h.file(), "webui:") || h.tty.Len() != 0 {
		t.Fatal("the concurrent edit must survive and nothing may be shown")
	}
}

// ---- environment gates -------------------------------------------------------------

func TestEnable_UnsupportedEnvironmentsStopBeforeAnyChange(t *testing.T) {
	cases := map[string]func(*harness){
		"local mode": func(h *harness) {
			h.sc.env.detectMode = func() (string, string) { return "local", "auto-detected (~/.dso/vault.enc)" }
			h.sc.runner.state = "not-installed"
			h.sc.net.listening = false
		},
		"container": func(h *harness) {
			h.sc.env.inContainer = func() bool { return true }
			h.sc.runner.noSystemctl = true
			h.sc.net.listening = false
		},
		"no systemd / macOS": func(h *harness) {
			h.sc.env.goos = "darwin"
			h.sc.runner.noSystemctl = true
			h.sc.net.listening = false
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, cfgNoWebUI)
			setup(h)
			err := h.enable(uiEnableOptions{})
			if exitCodeFor(err) != exitUIUnsupported {
				t.Fatalf("err = %v (code %d)", err, exitCodeFor(err))
			}
			if h.file() != cfgNoWebUI || len(h.backups()) != 0 || h.tty.Len() != 0 {
				t.Fatal("no change allowed")
			}
		})
	}
}

func TestEnable_AgentNotInstalled_MissingAssets_PortHeldByAnotherProgram(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.sc.runner.state = "not-installed"
	h.sc.net.listening = false
	if err := h.enable(uiEnableOptions{}); err == nil || !strings.Contains(err.Error(), "docker dso setup") {
		t.Fatalf("%v", err)
	}
	h2 := newHarness(t, cfgNoWebUI)
	h2.sc.env.assets = func() (fs.FS, error) { return nil, errors.New("none") }
	if err := h2.enable(uiEnableOptions{}); err == nil || !strings.Contains(err.Error(), "dashboard assets") {
		t.Fatalf("%v", err)
	}
	h3 := newHarness(t, cfgNoWebUI)
	h3.sc.net.health = uiHTTPResult{Status: 200, Body: []byte("not dso")}
	if err := h3.enable(uiEnableOptions{}); err == nil || !strings.Contains(err.Error(), "held by another program") {
		t.Fatalf("%v", err)
	}
	for _, x := range []*harness{h, h2, h3} {
		if x.file() != cfgNoWebUI || len(x.backups()) != 0 {
			t.Fatal("no change allowed")
		}
	}
}

func TestEnable_MissingConfigFile_PointsToSetup(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	_ = os.Remove(h.cfg)
	if err := h.enable(uiEnableOptions{}); err == nil || !strings.Contains(err.Error(), "docker dso setup") {
		t.Fatalf("%v", err)
	}
}

// ---- privilege handling --------------------------------------------------------------

// ---- restart lifecycle ---------------------------------------------------------------

func TestEnable_RestartDeclined_DashboardStaysUnavailable_AndSaysSo(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || !strings.Contains(h.out.String(), "Dashboard: not serving yet") || strings.Contains(h.out.String(), "is available") {
		t.Fatalf("restarts=%d\n%s", h.restarts, h.out.String())
	}
	if !strings.Contains(strings.Join(h.asked, "|"), "Restart the DSO agent now? [y/N]") || !strings.Contains(h.out.String(), "interrupt managed traffic") || !strings.Contains(h.out.String(), "end all active dashboard sessions") {
		t.Fatalf("the consent request must warn about traffic and sessions:\n%s", h.out.String())
	}
}

func TestEnable_NoRestartFlag_And_YesFlag_And_NonInteractive(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || len(h.asked) != 0 || !strings.Contains(h.out.String(), "Skipped (--no-restart)") {
		t.Fatalf("--no-restart: %d %v", h.restarts, h.asked)
	}

	h = newHarness(t, cfgNoWebUI)
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 1 || len(h.asked) != 0 || !strings.Contains(h.out.String(), "is available") {
		t.Fatalf("--restart: %d %v\n%s", h.restarts, h.asked, h.out.String())
	}

	h = newHarness(t, cfgNoWebUI)
	h.env.stdinTTY = func() bool { return false }
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || len(h.asked) != 0 || !strings.Contains(h.out.String(), "no terminal and no --restart") {
		t.Fatalf("non-interactive must never restart implicitly: %d\n%s", h.restarts, h.out.String())
	}
}

func TestEnable_AgentStopped_IsNeverStarted(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.sc.runner.state = "stopped"
	h.sc.net.listening = false
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 {
		t.Fatal("a stopped agent must not be started or restarted")
	}
	if !strings.Contains(h.out.String(), "It was not started") || strings.Contains(h.out.String(), "is available") {
		t.Fatalf("\n%s", h.out.String())
	}
	for _, c := range h.sc.runner.calls {
		if c[1] != "show" {
			t.Fatalf("unexpected systemd call %v", c)
		}
	}
	if !h.state().Enabled {
		t.Fatal("the configuration must still be enabled")
	}
}

func TestEnable_AgentRunningOutsideSystemd_NoSystemdRestart(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.sc.runner.state = "not-installed"
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || !strings.Contains(h.out.String(), "not a systemd service here") {
		t.Fatalf("restarts=%d\n%s", h.restarts, h.out.String())
	}
}

func TestEnable_RestartFailure_DistinguishesWrittenFromAvailable(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.restartE = errors.New("Job for dso-agent.service failed")
	err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}})
	if err == nil || !strings.Contains(err.Error(), "configuration was written but the agent restart failed") {
		t.Fatalf("err = %v", err)
	}
	o := h.out.String()
	if !strings.Contains(o, "Configuration: written.") || !strings.Contains(o, "Agent restart: FAILED") || !strings.Contains(o, "Web UI: not available") || strings.Contains(o, "is available") {
		t.Fatalf("\n%s", o)
	}
	if !h.state().Enabled {
		t.Fatal("configuration must remain enabled")
	}
}

func TestEnable_RestartSucceedsButDashboardNeverAnswers_IsNotReportedAvailable(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.onRest = func() {} // the agent "restarts" but the UI never comes up
	err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}})
	if exitCodeFor(err) != exitUINotServing {
		t.Fatalf("err = %v code %d", err, exitCodeFor(err))
	}
	if strings.Contains(h.out.String(), "is available") || !strings.Contains(h.out.String(), "NOT answering yet") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestEnable_NonRootUserWithWritableConfig_CannotRestart_SoSaysWhat(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.euid = func() int { return 1000 } // can write the file, is not root
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || !strings.Contains(h.out.String(), "Restarting needs root. Run: sudo docker dso system restart") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestEnable_OnlyTheAgentIsEverRestarted_ViaTheExistingMechanism(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	_ = h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}})
	if h.restarts != 1 {
		t.Fatalf("exactly one restart expected, got %d", h.restarts)
	}
	for _, c := range h.sc.runner.calls {
		for _, a := range c {
			if a == "restart" || a == "start" || a == "stop" {
				t.Fatalf("service-changing systemd call %v", c)
			}
		}
	}
	src, err := os.ReadFile("system_mgmt.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `exec.Command("systemctl", "restart", "dso-agent")`) {
		t.Fatal("the shared restart implementation must restart only the dso-agent service")
	}
	if defaultUIMutateEnv(NewUICmd(), "").restart == nil {
		t.Fatal("restart must be wired")
	}
}

// ---- disable ---------------------------------------------------------------------------

func serving(h *harness) { h.sc.net.login = loginPage() }

func TestDisable_EnabledUI_KeepsCredentialsAndOtherSettings_RestartConsent(t *testing.T) {
	hs := hashOf(t, "existing-password-1")
	orig := cfgWithWebUI(true, "bob", hs)
	h := newHarness(t, orig)
	serving(h)
	h.answers = []string{"y"}
	h.onRest = func() { h.sc.net.login = uiHTTPResult{Status: 401} } // after the restart it no longer serves
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	if h.file() != strings.Replace(orig, "enabled: true   # toggle", "enabled: false   # toggle", 1) {
		t.Fatalf("only the enabled value may change:\n%s", h.file())
	}
	if len(h.backups()) != 1 || h.restarts != 1 || !strings.Contains(h.out.String(), "no longer being served") || !strings.Contains(h.out.String(), "Credentials: kept") {
		t.Fatalf("restarts=%d\n%s", h.restarts, h.out.String())
	}
	h.mustBeValid()
}

func TestDisable_AlreadyDisabled_IsANoOp(t *testing.T) {
	orig := cfgWithWebUI(false, "bob", hashOf(t, "existing-password-1"))
	h := newHarness(t, orig)
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.file() != orig || len(h.backups()) != 0 || h.restarts != 0 || !strings.Contains(h.out.String(), "already disabled") {
		t.Fatalf("\n%s", h.out.String())
	}
	h2 := newHarness(t, cfgNoWebUI) // no block at all
	if err := h2.disable(uiDisableOptions{}); err != nil || h2.file() != cfgNoWebUI {
		t.Fatalf("%v", err)
	}
}

func TestDisable_RunningAgentDeclined_SaysItStillServes_AndNeverStopsIt(t *testing.T) {
	h := newHarness(t, cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1")))
	serving(h)
	h.answers = []string{"n"}
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || !strings.Contains(h.out.String(), "STILL serving") {
		t.Fatalf("\n%s", h.out.String())
	}
	for _, c := range h.sc.runner.calls {
		if c[1] != "show" {
			t.Fatalf("disable must never stop or restart anything itself: %v", c)
		}
	}
}

func TestDisable_StoppedAgent_NoRestartOffered(t *testing.T) {
	h := newHarness(t, cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1")))
	h.sc.runner.state = "stopped"
	h.sc.net.listening = false
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || len(h.asked) != 0 || !strings.Contains(h.out.String(), "not being served") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestDisable_PurgeCredentials_NeedsConfirmation(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	// non-interactive without --yes: refused, unchanged
	h := newHarness(t, orig)
	h.env.stdinTTY = func() bool { return false }
	if err := h.disable(uiDisableOptions{purge: true}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("%v", err)
	}
	if h.file() != orig {
		t.Fatal("untouched")
	}
	// interactive 'n': unchanged
	h = newHarness(t, orig)
	h.answers = []string{"n"}
	if err := h.disable(uiDisableOptions{purge: true}); err == nil || h.file() != orig {
		t.Fatalf("%v", err)
	}
	// interactive 'y' then restart 'n'
	h = newHarness(t, orig)
	h.answers = []string{"y", "n"}
	if err := h.disable(uiDisableOptions{purge: true}); err != nil {
		t.Fatal(err)
	}
	st := h.state()
	if st.UsernameSet || st.HashSet || st.Enabled || strings.Contains(h.file(), "bob") {
		t.Fatalf("credentials remain:\n%s", h.file())
	}
	for _, keep := range []string{"# operator login", "enabled: false   # toggle", "# trailing comment", "type: env", "cache: true"} {
		if !strings.Contains(h.file(), keep) {
			t.Fatalf("lost %q:\n%s", keep, h.file())
		}
	}
	h.mustBeValid()
	// --yes confirms without prompting
	h = newHarness(t, orig)
	if err := h.disable(uiDisableOptions{purge: true, yes: true}); err != nil {
		t.Fatal(err)
	}
	if len(h.asked) != 0 || h.state().HashSet {
		t.Fatalf("asked=%v", h.asked)
	}
}

func TestDisable_ToleratesAnInvalidWebUIBlock_ThatDisablingFixes(t *testing.T) {
	h := newHarness(t, cfgWithWebUI(true, "bob", "not-a-hash"))
	h.answers = []string{"n"}
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	h.mustBeValid()
	// but an unrelated invalid configuration is refused untouched
	orig := "providers:\n  p:\n    type: NOPE\n"
	h2 := newHarness(t, orig)
	if err := h2.disable(uiDisableOptions{}); err == nil || h2.file() != orig {
		t.Fatalf("%v", err)
	}
}

func TestDisable_WriteFailure_LeavesOriginal(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	h := newHarness(t, orig)
	h.env.fileOps.Rename = func(string, string) error { return errors.New("simulated") }
	if err := h.disable(uiDisableOptions{}); err == nil || h.file() != orig || h.restarts != 0 {
		t.Fatalf("%v", err)
	}
}

func TestDisable_UnsupportedEnvironment(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.sc.env.inContainer = func() bool { return true }
	h.sc.runner.noSystemctl = true
	h.sc.net.listening = false
	if err := h.disable(uiDisableOptions{}); exitCodeFor(err) != exitUIUnsupported {
		t.Fatalf("%v", err)
	}
}

// ---- security ------------------------------------------------------------------------------

func TestSecurity_PasswordAndHashAppearOnlyWhereIntended(t *testing.T) {
	envBefore := strings.Join(os.Environ(), "\x00")
	h := newHarness(t, cfgNoWebUI)
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatal(err)
	}
	pw, hs := h.passwordFromTTY(), h.state().Hash
	if len(pw) < 24 || hs == "" {
		t.Fatal("setup")
	}
	// stdout: neither the password nor the hash.
	if strings.Contains(h.out.String(), pw) || strings.Contains(h.out.String(), hs) {
		t.Fatalf("stdout leaked a secret:\n%s", h.out.String())
	}
	// the terminal block shows the password but not the hash.
	if strings.Contains(h.tty.String(), hs) {
		t.Fatal("the hash must not be displayed")
	}
	// no elevation argv exists in this flow, and any that could be built holds no secret.
	for _, a := range elevatedArgv(h.cfg, "enable", uiEnableOptions{}.flags("")) {
		if strings.Contains(a, pw) || strings.Contains(a, hs) {
			t.Fatal("argv leaked a secret")
		}
	}
	// the environment is unchanged.
	if strings.Join(os.Environ(), "\x00") != envBefore || strings.Contains(strings.Join(os.Environ(), ""), pw) {
		t.Fatal("the environment changed or contains the password")
	}
	// the stored plaintext does not exist anywhere in the config or backups.
	for _, f := range append(h.backups(), h.cfg) {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), pw) {
			t.Fatalf("plaintext password stored in %s", f)
		}
	}
}

func TestSecurity_ErrorsNeverContainSuppliedPasswords(t *testing.T) {
	for name, fn := range map[string]func(h *harness) error{
		"too long": func(h *harness) error {
			h.env.stdin = strings.NewReader(strings.Repeat("A", 90) + "\n")
			return h.enable(uiEnableOptions{passwordStdin: true})
		},
		"write failure": func(h *harness) error {
			h.env.stdin = strings.NewReader("a-valid-password-XYZ\n")
			h.env.fileOps.Rename = func(string, string) error { return errors.New("boom") }
			return h.enable(uiEnableOptions{passwordStdin: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, cfgNoWebUI)
			err := fn(h)
			if err == nil {
				t.Fatal("expected an error")
			}
			all := err.Error() + h.out.String()
			if strings.Contains(all, "a-valid-password-XYZ") || strings.Contains(all, strings.Repeat("A", 20)) {
				t.Fatalf("a password leaked into output or an error:\n%s", all)
			}
		})
	}
}

// ---- command level -----------------------------------------------------------------------

func TestCommand_EnableAndDisable_WireFlagsAndExitCodes(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	old := newUIMutateEnv
	newUIMutateEnv = func(cmd *cobra.Command, addr string) uiMutateEnv { e := h.env; e.ui = h.sc.env; return e }
	t.Cleanup(func() { newUIMutateEnv = old })

	run := func(args ...string) (string, int) {
		cmd := NewUICmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			return out.String(), exitCodeFor(err)
		}
		return out.String(), 0
	}
	if _, code := run("enable", "--restart", "--no-restart"); code == 0 {
		t.Fatal("conflicting flags must fail")
	}
	if _, code := run("enable", "--password", "x"); code == 0 {
		t.Fatal("--password must not exist")
	}
	if _, code := run("start"); code == 0 {
		t.Fatal("ui start must not exist")
	}
	h.env.stdin = strings.NewReader("")
	if _, code := run("enable", "--no-restart"); code != 0 {
		t.Fatal("enable --no-restart should succeed")
	}
	if !h.state().Enabled {
		t.Fatal("not enabled")
	}
	if _, code := run("disable", "--no-restart"); code != 0 {
		t.Fatal("disable should succeed")
	}
	if h.state().Enabled {
		t.Fatal("not disabled")
	}
}

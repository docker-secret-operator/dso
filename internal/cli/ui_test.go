package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"golang.org/x/crypto/bcrypt"

	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

const (
	testUser   = "alice-operator"
	testBcrypt = "$2y$12$" // prefix only; real hashes are generated per test
)

// ---- fakes -------------------------------------------------------------------

// fakeRunner is a commandRunner that records every command so tests can prove the UI
// commands only ever ask systemd to `show` state.
type fakeRunner struct {
	mu          sync.Mutex
	noSystemctl bool
	state       string // running | stopped | not-installed
	execStart   string // value of the ExecStart property
	calls       [][]string
}

func (f *fakeRunner) LookPath(string) (string, error) {
	if f.noSystemctl {
		return "", errors.New("not found")
	}
	return "/bin/systemctl", nil
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.mu.Unlock()
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "ExecStart") {
		return "ExecStart=" + f.execStart + "\n", "", nil
	}
	switch f.state {
	case "not-installed":
		return "LoadState=not-found\nActiveState=inactive\nSubState=dead\n", "", nil
	case "stopped":
		return "LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=enabled\n", "", nil
	default:
		return "LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\n", "", nil
	}
}

type fakeNet struct {
	mu        sync.Mutex
	dials     int
	listening bool
	health    uiHTTPResult
	readyz    uiHTTPResult
	login     uiHTTPResult
	gets      []string
}

func (n *fakeNet) get(_ context.Context, url string) (uiHTTPResult, error) {
	n.mu.Lock()
	n.gets = append(n.gets, url)
	n.mu.Unlock()
	switch {
	case strings.HasSuffix(url, "/health"):
		return n.health, nil
	case strings.HasSuffix(url, "/readyz"):
		return n.readyz, nil
	case strings.HasSuffix(url, "/login"):
		return n.login, nil
	}
	return uiHTTPResult{Status: 404}, nil
}

func (n *fakeNet) dial(context.Context, string) error {
	n.mu.Lock()
	n.dials++
	n.mu.Unlock()
	if n.listening {
		return nil
	}
	return errors.New("connection refused")
}

func dsoHealth() uiHTTPResult { return uiHTTPResult{Status: 200, Body: []byte(`{"status":"up"}`)} }
func readyOK() uiHTTPResult   { return uiHTTPResult{Status: 200, Body: []byte(`{"status":"ready"}`)} }
func loginPage() uiHTTPResult {
	return uiHTTPResult{Status: 200, ContentType: "text/html; charset=utf-8", Body: []byte("<!DOCTYPE html><html><body>Sign in</body></html>")}
}

func goodAssets() fs.FS {
	return fstest.MapFS{
		"index.html": {Data: []byte("<html>")}, "login.html": {Data: []byte("<html>")},
		"recovery.html": {Data: []byte("<html>")}, "delivery.html": {Data: []byte("<html>")},
	}
}

func hashOf(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

func webuiYAML(enabled bool, user, hash string) []byte {
	// providers: is the minimum the loader needs for the file to be valid at all.
	return []byte(fmt.Sprintf("providers:\n  p:\n    type: env\nwebui:\n  enabled: %t\n  username: %s\n  password_hash: %q\n", enabled, user, hash))
}

type scenario struct {
	env    uiEnv
	runner *fakeRunner
	net    *fakeNet
	files  map[string][]byte
}

// base is a healthy, serving system; tests then break one thing.
func base(t *testing.T) *scenario {
	t.Helper()
	s := &scenario{
		runner: &fakeRunner{state: "running"},
		net:    &fakeNet{listening: true, health: dsoHealth(), readyz: readyOK(), login: loginPage()},
		files:  map[string][]byte{"/etc/dso/dso.yaml": webuiYAML(true, testUser, hashOf(t, "correct horse battery"))},
	}
	s.env = uiEnv{
		goos:        "linux",
		runner:      s.runner,
		inContainer: func() bool { return false },
		detectMode:  func() (string, string) { return "agent", "auto-detected (/etc/dso/dso.yaml)" },
		configSrc:   func() ConfigSource { return ConfigSource{Path: "/etc/dso/dso.yaml", Kind: ConfigFromSystem} },
		readFile: func(p string) ([]byte, error) {
			if b, ok := s.files[p]; ok {
				return b, nil
			}
			return nil, fs.ErrNotExist
		},
		assets:  func() (fs.FS, error) { return goodAssets(), nil },
		httpGet: s.net.get,
		dial:    s.net.dial,
	}
	return s
}

func (s *scenario) run() uiReport { return gatherUI(context.Background(), s.env) }

func joinNext(r uiReport) string { return strings.Join(r.NextSteps, " | ") }

// ---- states --------------------------------------------------------------------

func TestUI_Serving_VerifiedURL_AuthConfigured(t *testing.T) {
	r := base(t).run()
	if r.State != uiServing || r.URL != "http://127.0.0.1:8471/" || !r.Config.Auth.Configured || r.Probe.Ready != "ready" {
		t.Fatalf("%+v", r)
	}
}

func TestUI_FreshInstallation_NothingSetUp(t *testing.T) {
	s := base(t)
	s.runner.state = "not-installed"
	s.files = nil
	s.net.listening = false
	r := s.run()
	if r.State != uiAgentNotInstalled || r.URL != "" || !strings.Contains(joinNext(r), "docker dso setup") {
		t.Fatalf("%+v", r)
	}
	if r.Config.Readable || !strings.Contains(r.Config.Problem, "does not exist") {
		t.Fatalf("config: %+v", r.Config)
	}
}

func TestUI_Disabled_ConfiguredButOff(t *testing.T) {
	s := base(t)
	s.files["/etc/dso/dso.yaml"] = webuiYAML(false, "", "")
	s.net.listening = false
	r := s.run()
	if r.State != uiNotEnabled || r.URL != "" || !strings.Contains(joinNext(r), "docs/webui.md#enabling-it") {
		t.Fatalf("%+v", r)
	}
}

func TestUI_EnabledAndAgentRunning_ButNotServing_NeedsRestart(t *testing.T) {
	// Configured is not the same as serving: the agent reads its config at start.
	s := base(t)
	s.net.login = uiHTTPResult{Status: 401, Body: []byte("Unauthorized")}
	r := s.run()
	if r.State != uiEnabledNotServing || r.URL != "" || !strings.Contains(joinNext(r), "docker dso system restart") {
		t.Fatalf("%+v", r)
	}
	if r.Config.WebUIEnable == nil || !*r.Config.WebUIEnable || r.Probe.UIServing {
		t.Fatal("configured/serving flags are wrong")
	}
}

func TestUI_EnabledButAgentStopped(t *testing.T) {
	s := base(t)
	s.runner.state = "stopped"
	s.net.listening = false
	r := s.run()
	if r.State != uiAgentStopped || r.URL != "" || !strings.Contains(joinNext(r), "docker dso system enable") {
		t.Fatalf("%+v", r)
	}
}

func TestUI_UnreachableAgent_RunningButNothingListening(t *testing.T) {
	s := base(t)
	s.net.listening = false
	r := s.run()
	if r.State != uiEnabledNotServing || !strings.Contains(joinNext(r), "nothing accepts connections") || r.Probe.Listening {
		t.Fatalf("%+v", r)
	}
}

func TestUI_InvalidWebUIConfig(t *testing.T) {
	for name, yml := range map[string][]byte{
		"enabled with a hash that is not bcrypt": webuiYAML(true, testUser, "plaintext-password-oops"),
		"enabled with no hash":                   webuiYAML(true, testUser, ""),
		"enabled with no username":               webuiYAML(true, "", hashOf(t, "x")),
	} {
		t.Run(name, func(t *testing.T) {
			s := base(t)
			s.files["/etc/dso/dso.yaml"] = yml
			s.net.listening = false
			r := s.run()
			if r.State != uiConfigInvalid {
				t.Fatalf("state %s: %+v", r.State, r)
			}
			if r.Config.Auth.Configured || r.URL != "" {
				t.Fatalf("must not claim auth is configured or a URL: %+v", r)
			}
			var all bytes.Buffer
			writeUIShort(&all, r)
			writeUIDetail(&all, r)
			if strings.Contains(all.String(), "plaintext-password-oops") {
				t.Fatal("invalid hash value was echoed")
			}
		})
	}
}

func TestUI_UnparseableConfig_IsReportedNotGuessed(t *testing.T) {
	s := base(t)
	s.files["/etc/dso/dso.yaml"] = []byte("this: is: not: [valid yaml")
	s.net.listening = false
	r := s.run()
	if r.State != uiConfigInvalid {
		t.Fatalf("%+v", r)
	}
}

func TestUI_ConfigNotReadable_NoEscalation(t *testing.T) {
	s := base(t)
	s.env.readFile = func(string) ([]byte, error) { return nil, fs.ErrPermission }
	s.net.listening = false
	r := s.run()
	if r.State != uiUnknown || !strings.Contains(joinNext(r), "sudo docker dso ui status") {
		t.Fatalf("%+v", r)
	}
	for _, c := range s.runner.calls {
		if c[0] == "sudo" {
			t.Fatal("the command must never escalate privileges itself")
		}
	}
}

func TestUI_MissingEmbeddedAssets(t *testing.T) {
	s := base(t)
	s.env.assets = func() (fs.FS, error) { return fstest.MapFS{"recovery.html": {Data: []byte("<html>")}}, nil }
	s.net.login = uiHTTPResult{Status: 401}
	r := s.run()
	if r.Assets.Embedded || len(r.Assets.Missing) != 2 {
		t.Fatalf("assets: %+v", r.Assets)
	}
	if r.State != uiEnabledNotServing || !strings.Contains(joinNext(r), "includes the dashboard assets") {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(strings.Join(r.Notes, " "), "does not contain the dashboard assets") {
		t.Fatalf("notes: %v", r.Notes)
	}
	s.env.assets = func() (fs.FS, error) { return nil, errors.New("embed error") }
	if r2 := s.run(); r2.Assets.Embedded || len(r2.Assets.Missing) != 2 {
		t.Fatalf("assets error: %+v", r2.Assets)
	}
}

func TestUI_EmbeddedAssetInventory(t *testing.T) {
	r := base(t).run()
	if !r.Assets.Embedded || r.Assets.Pages != 4 || !r.Assets.HasRecover || !r.Assets.HasDeliver {
		t.Fatalf("%+v", r.Assets)
	}
}

// ---- environments --------------------------------------------------------------

func TestUI_LocalMode(t *testing.T) {
	s := base(t)
	s.env.detectMode = func() (string, string) { return "local", "auto-detected (~/.dso/vault.enc)" }
	s.runner.state = "not-installed"
	s.net.listening = false
	r := s.run()
	if r.State != uiUnsupported || !strings.Contains(r.Headline, "local mode") || !strings.Contains(joinNext(r), "setup --mode agent") {
		t.Fatalf("%+v", r)
	}
}

func TestUI_NoSystemd_AndMacOS(t *testing.T) {
	s := base(t)
	s.runner.noSystemctl = true
	s.net.listening = false
	if r := s.run(); r.State != uiUnsupported || !strings.Contains(r.Headline, "systemd") {
		t.Fatalf("linux without systemd: %+v", r)
	}
	s2 := base(t)
	s2.env.goos = "darwin"
	s2.runner.noSystemctl = true
	s2.net.listening = false
	r := s2.run()
	if r.State != uiUnsupported || r.Environment.OS != "darwin" || !strings.Contains(joinNext(r), "ssh -L") {
		t.Fatalf("macOS: %+v", r)
	}
}

func TestUI_DockerContainer(t *testing.T) {
	s := base(t)
	s.env.inContainer = func() bool { return true }
	s.runner.noSystemctl = true
	s.net.listening = false
	r := s.run()
	if r.State != uiUnsupported || !strings.Contains(r.Headline, "container") || !r.Environment.Container {
		t.Fatalf("%+v", r)
	}
}

func TestUI_EvidenceBeatsEnvironmentAssumption(t *testing.T) {
	// If the dashboard is genuinely answering, say so, even on a host with no systemd.
	s := base(t)
	s.env.goos = "darwin"
	s.runner.noSystemctl = true
	if r := s.run(); r.State != uiServing || r.URL == "" {
		t.Fatalf("%+v", r)
	}
}

func TestUI_PortOccupiedByAnotherProgram(t *testing.T) {
	s := base(t)
	s.net.health = uiHTTPResult{Status: 200, ContentType: "text/html", Body: []byte("<html>some other server</html>")}
	s.net.login = uiHTTPResult{Status: 404}
	r := s.run()
	if r.Probe.RespondsLikeDSO || r.PortNote == "" || !strings.Contains(r.PortNote, "ss -ltnp") || !strings.Contains(r.PortNote, ":8471") {
		t.Fatalf("%+v", r)
	}
	if r.State != uiEnabledNotServing || !strings.Contains(joinNext(r), "held by another program") || r.URL != "" {
		t.Fatalf("%+v", r)
	}
	// With the agent stopped, the conflict is still reported.
	s2 := base(t)
	s2.runner.state = "stopped"
	s2.net.health = uiHTTPResult{Status: 200, Body: []byte("nope")}
	if r2 := s2.run(); r2.PortNote == "" || r2.State != uiAgentStopped {
		t.Fatalf("%+v", r2)
	}
}

// ---- address -------------------------------------------------------------------

func TestUI_AddressSources(t *testing.T) {
	s := base(t)
	if r := s.run(); r.Address.Value != "127.0.0.1:8471" || !strings.Contains(r.Address.Source, "default") {
		t.Fatalf("default: %+v", r.Address)
	}
	s.runner.execStart = "{ path=/usr/local/bin/dso ; argv[]=/usr/local/bin/dso agent --api-addr 127.0.0.1:9000 ; ignore_errors=no ; }"
	if r := s.run(); r.Address.Value != "127.0.0.1:9000" || !strings.Contains(r.Address.Source, "systemd unit") || r.URL != "http://127.0.0.1:9000/" {
		t.Fatalf("unit: %+v url=%s", r.Address, r.URL)
	}
	s.runner.execStart = "{ path=/usr/local/bin/dso ; argv[]=/usr/local/bin/dso agent --api-addr=127.0.0.1:9100 ; }"
	if r := s.run(); r.Address.Value != "127.0.0.1:9100" {
		t.Fatalf("= form: %+v", r.Address)
	}
	s.env.addrFlag = "127.0.0.1:7777"
	if r := s.run(); r.Address.Value != "127.0.0.1:7777" || r.Address.Source != "--api-addr flag" {
		t.Fatalf("flag: %+v", r.Address)
	}
}

func TestUI_WildcardBindFromTheUnitIsProbedOnLoopback(t *testing.T) {
	s := base(t)
	s.runner.execStart = "{ path=/usr/local/bin/dso ; argv[]=/usr/local/bin/dso agent --api-addr 0.0.0.0:8471 ; }"
	r := s.run()
	if r.URL != "http://127.0.0.1:8471/" {
		t.Fatalf("url %s", r.URL)
	}
	for _, g := range s.net.gets {
		if !strings.HasPrefix(g, "http://127.0.0.1:8471/") {
			t.Fatalf("probe went to %s", g)
		}
	}
}

// ---- secrets -------------------------------------------------------------------

func TestUI_NeverPrintsUsernameHashOrPassword(t *testing.T) {
	s := base(t)
	hash := string(s.files["/etc/dso/dso.yaml"])
	_ = hash
	cfgHash := ""
	for _, line := range strings.Split(string(s.files["/etc/dso/dso.yaml"]), "\n") {
		if strings.Contains(line, "password_hash") {
			cfgHash = strings.Trim(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]), `"`)
		}
	}
	if len(cfgHash) < 50 {
		t.Fatal("test setup: no hash found")
	}
	for name, st := range map[string]func(*scenario){
		"serving":       func(*scenario) {},
		"not serving":   func(s *scenario) { s.net.login = uiHTTPResult{Status: 401} },
		"agent stopped": func(s *scenario) { s.runner.state = "stopped"; s.net.listening = false },
	} {
		t.Run(name, func(t *testing.T) {
			s := base(t)
			s.files["/etc/dso/dso.yaml"] = webuiYAML(true, testUser, cfgHash)
			st(s)
			r := s.run()
			var out bytes.Buffer
			writeUIShort(&out, r)
			writeUIDetail(&out, r)
			if err := writeRecoveryJSON(&out, r); err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{testUser, cfgHash, cfgHash[7:], "correct horse battery", "$2y$"} {
				if strings.Contains(out.String(), secret) {
					t.Fatalf("output leaked %q", secret)
				}
			}
			if r.Config.Auth.PasswordHash != "valid" || !r.Config.Auth.UsernameSet {
				t.Fatalf("auth status: %+v", r.Config.Auth)
			}
		})
	}
}

func TestUI_NonWebUIValidationErrorsAreNotEchoed(t *testing.T) {
	s := base(t)
	// A value that fails validation elsewhere in the file must not appear in output
	// (the loader's own error text for it does echo the value: 'invalid type ...').
	s.files["/etc/dso/dso.yaml"] = []byte("providers:\n  p:\n    type: SUPER-SECRET-NOT-A-TYPE\nwebui:\n  enabled: false\n")
	s.net.listening = false
	// Precondition: the loader's own error text DOES echo the value, so the guard is what stops the leak.
	if _, err := dsoConfig.ParseAndValidate(s.files["/etc/dso/dso.yaml"]); err == nil || !strings.Contains(err.Error(), "SUPER-SECRET-NOT-A-TYPE") {
		t.Fatalf("test premise broken: loader error = %v", err)
	}
	r := s.run()
	var out bytes.Buffer
	writeUIShort(&out, r)
	writeUIDetail(&out, r)
	if strings.Contains(out.String(), "SUPER-SECRET-NOT-A-TYPE") {
		t.Fatalf("an unrelated config value leaked: %s", out.String())
	}
}

// ---- read-only behaviour --------------------------------------------------------

func TestUI_OnlyReadsState_NoServiceChangeNoPostNoBind(t *testing.T) {
	s := base(t)
	s.run()
	s2 := base(t)
	s2.runner.state = "stopped"
	s2.net.listening = false
	s2.run()
	for _, sc := range []*scenario{s, s2} {
		for _, c := range sc.runner.calls {
			if c[0] != "systemctl" || c[1] != "show" {
				t.Fatalf("the UI commands may only run `systemctl show`; ran %v", c)
			}
			for _, a := range c[2:] {
				if a == "start" || a == "stop" || a == "restart" || a == "enable" || a == "disable" || a == "reload" {
					t.Fatalf("service-changing argument %q", a)
				}
			}
		}
	}
	if len(s.net.gets) == 0 || len(s.net.gets) > 3 {
		t.Fatalf("expected only the three public GET probes, got %v", s.net.gets)
	}
	for _, g := range s.net.gets {
		if !strings.HasSuffix(g, "/health") && !strings.HasSuffix(g, "/readyz") && !strings.HasSuffix(g, "/login") {
			t.Fatalf("unexpected probe %s", g)
		}
	}
}

// ---- command level ----------------------------------------------------------------

func execUI(t *testing.T, s *scenario, args ...string) (string, int) {
	t.Helper()
	old := newUIEnv
	newUIEnv = func(addr string) uiEnv { e := s.env; e.addrFlag = addr; return e }
	t.Cleanup(func() { newUIEnv = old })
	cmd := NewUICmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err == nil {
		return out.String(), 0
	}
	return out.String(), exitCodeFor(err)
}

func TestUICmd_ShortOutput_AndExitCodes(t *testing.T) {
	out, code := execUI(t, base(t))
	if code != 0 || !strings.Contains(out, "Status:") || !strings.Contains(out, "Serving") || !strings.Contains(out, "http://127.0.0.1:8471/") ||
		!strings.Contains(out, "Authentication:  Configured") || !strings.Contains(out, "docker dso ui status") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// Bare `docker dso ui` is informational: exit 0 even when not serving.
	s := base(t)
	s.files["/etc/dso/dso.yaml"] = webuiYAML(false, "", "")
	s.net.listening = false
	out, code = execUI(t, s)
	if code != 0 || !strings.Contains(out, "Not enabled") || !strings.Contains(out, "URL:             Not available") || !strings.Contains(out, "Next step:") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestUICmd_Status_ExitCodes(t *testing.T) {
	if _, code := execUI(t, base(t), "status"); code != 0 {
		t.Fatalf("serving => %d", code)
	}
	s := base(t)
	s.runner.state = "stopped"
	s.net.listening = false
	if _, code := execUI(t, s, "status"); code != exitUINotServing {
		t.Fatalf("stopped => %d", code)
	}
	s2 := base(t)
	s2.env.inContainer = func() bool { return true }
	s2.runner.noSystemctl = true
	s2.net.listening = false
	if _, code := execUI(t, s2, "status"); code != exitUIUnsupported {
		t.Fatalf("container => %d", code)
	}
	if exitUINotServing == exitDeliveryFailed || exitUINotServing == exitDeliveryNotVerified || exitUIUnsupported == exitRecoveryBlocked {
		t.Fatal("exit codes collide with existing ones")
	}
}

func TestUICmd_Status_DetailAndJSON(t *testing.T) {
	out, _ := execUI(t, base(t), "status")
	for _, want := range []string{"Environment", "Agent service (dso-agent)", "Configuration", "Listening address", "Reachability", "Embedded dashboard assets", "the dashboard sign-in page was returned there"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail output lacks %q:\n%s", want, out)
		}
	}
	jout, code := execUI(t, base(t), "status", "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(jout), &doc) != nil {
		t.Fatalf("json: exit %d\n%s", code, jout)
	}
	if doc["state"] != "serving" || doc["url"] != "http://127.0.0.1:8471/" || doc["schema_version"] != float64(1) {
		t.Fatalf("doc: %v", doc)
	}
}

func TestUICmd_DoesNotModifyConfigOrAnyFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "dso.yaml")
	orig := webuiYAML(true, testUser, hashOf(t, "pw-for-test"))
	if err := os.WriteFile(cfgPath, orig, 0o640); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(cfgPath)
	sum := sha256.Sum256(orig)

	s := base(t)
	s.env.configSrc = func() ConfigSource { return ConfigSource{Path: cfgPath, Kind: ConfigFromFlag} }
	s.env.readFile = os.ReadFile // really read the file
	s.net.login = uiHTTPResult{Status: 401}
	for _, args := range [][]string{{}, {"status"}, {"status", "--json"}} {
		execUI(t, s, args...)
	}
	after, _ := os.Stat(cfgPath)
	got, _ := os.ReadFile(cfgPath)
	if sha256.Sum256(got) != sum || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		t.Fatal("the configuration file was modified")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("files appeared next to the configuration: %v", ents)
	}
}

func TestUICmd_RejectsUnexpectedArguments_AndAddrFlagIsUsed(t *testing.T) {
	if _, code := execUI(t, base(t), "bogus"); code == 0 {
		t.Fatal("unexpected argument should fail")
	}
	s := base(t)
	execUI(t, s, "status", "--api-addr", "127.0.0.1:9555")
	found := false
	for _, g := range s.net.gets {
		if strings.HasPrefix(g, "http://127.0.0.1:9555/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("--api-addr not used: %v", s.net.gets)
	}
}

// The real probe helpers behave: plain GET, no redirects followed, loopback only.
func TestRealProbe_RefusesNothingListening_AndParsesAddresses(t *testing.T) {
	if _, err := realUIGet(context.Background(), "http://127.0.0.1:1/health"); err == nil {
		t.Fatal("expected a connection error")
	}
	if err := realUIDial(context.Background(), "127.0.0.1:1"); err == nil {
		t.Fatal("expected dial to fail")
	}
	if a, p, err := safeProbeTarget(":8471", true); err != nil || a != "127.0.0.1:8471" || p != "8471" {
		t.Fatalf("%s %s %v", a, p, err)
	}
	if a, _, err := safeProbeTarget("[::]:9", true); err != nil || a != "127.0.0.1:9" {
		t.Fatalf("%s %v", a, err)
	}
	if a, _, err := safeProbeTarget("not an address", true); err == nil || a != "" {
		t.Fatalf("%s %v", a, err)
	}
	_ = http.StatusOK
}

// A DSO agent that answers but is not a systemd service (e.g. a manually started
// `dso agent`) is still an agent: never advise installing one, and say how it differs.
func TestUI_AgentAnswersButIsNotASystemdService(t *testing.T) {
	s := base(t)
	s.runner.state = "not-installed"
	s.net.login = uiHTTPResult{Status: 401}
	r := s.run()
	if r.State != uiEnabledNotServing || strings.Contains(joinNext(r), "docker dso setup") || !strings.Contains(joinNext(r), "not a systemd service") {
		t.Fatalf("%+v", r)
	}
	if got := agentLine(r); got != "Responding like a DSO agent (not managed by systemd)" {
		t.Fatalf("agent line = %q", got)
	}
	if !strings.Contains(r.Agent.Summary, "not running under") {
		t.Fatalf("summary = %q", r.Agent.Summary)
	}
	// And when that agent does serve the UI it is simply serving.
	s.net.login = loginPage()
	if r2 := s.run(); r2.State != uiServing {
		t.Fatalf("%+v", r2)
	}
}

func TestUI_PortConflictIsAShortViewNextStepToo(t *testing.T) {
	s := base(t)
	s.runner.state = "not-installed"
	s.net.health = uiHTTPResult{Status: 200, Body: []byte("not dso")}
	r := s.run()
	if r.State != uiAgentNotInstalled || !strings.Contains(joinNext(r), "another program") {
		t.Fatalf("%+v", r)
	}
	var out bytes.Buffer
	writeUIShort(&out, r)
	if !strings.Contains(out.String(), "ss -ltnp") {
		t.Fatalf("short view hides the port conflict:\n%s", out.String())
	}
}

// Phase 2 finalization: detection is a convenience check, never proof of identity.
func TestUI_IdentityWording_HumanJSONAndHelp(t *testing.T) {
	s := base(t)
	var detail bytes.Buffer
	writeUIDetail(&detail, s.run())
	out := detail.String()
	if !strings.Contains(out, "responding like a DSO agent") || !strings.Contains(out, "Detection note") && !strings.Contains(out, "not that the process behind it is DSO") {
		t.Fatalf("detail wording:\n%s", out)
	}
	for _, banned := range []string{"verified: the dashboard", "DSO agent:    yes", "is the DSO agent", "authenticated agent"} {
		if strings.Contains(out, banned) {
			t.Fatalf("output overclaims identity (%q):\n%s", banned, out)
		}
	}
	jout, _ := execUI(t, s, "status", "--json")
	if !strings.Contains(jout, `"responds_like_dso_agent": true`) || strings.Contains(jout, `"dso_agent"`) {
		t.Fatalf("json wording:\n%s", jout)
	}
	help := NewUICmd().Long + newUIStatusCmd().Long
	if !strings.Contains(help, "not proof of the identity") || !strings.Contains(help, "convenience check, not verification of identity") {
		t.Fatal("help text lacks the identity caveat")
	}
}

func TestUI_NonDSOEndpointIsNotCalledDSO(t *testing.T) {
	s := base(t)
	s.net.health = uiHTTPResult{Status: 200, Body: []byte(`{"status":"ok"}`)} // JSON, 200, but not DSO's shape
	s.net.login = uiHTTPResult{Status: 404}
	r := s.run()
	if r.Probe.RespondsLikeDSO || r.State == uiServing || r.URL != "" {
		t.Fatalf("%+v", r.Probe)
	}
	var out bytes.Buffer
	writeUIDetail(&out, r)
	if !strings.Contains(out.String(), "not responding like a DSO agent") {
		t.Fatalf("\n%s", out.String())
	}
}

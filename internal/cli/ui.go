package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"github.com/docker-secret-operator/dso/internal/webui"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

// `docker dso ui` and `docker dso ui status` (Phase 2): read-only discovery of the Web UI.
// (`enable` and `disable`, which do change the configuration, live in ui_enable.go.)
//
// They answer "is the dashboard available, where is it, and what stops it?" from
// direct evidence -- the agent service state, the configuration, and what actually
// answers on the agent's address -- never from the mere existence of a config file.
// They never write configuration or credentials, never start/stop/restart a service,
// never bind a listener (a TCP *dial* and plain GET requests only) and never print a
// username, password hash or token.

// Exit statuses of `docker dso ui status`, in addition to 0 and 1. They do not collide with
// the other commands' (3-4, 10-17, 20-22, 30-31). Bare `docker dso ui` is informational and
// exits 0.
const (
	exitUINotServing  = 40 // the UI is not being served (not enabled, not installed, stopped, ...)
	exitUIUnsupported = 41 // this environment cannot serve the UI (local mode, Docker, no systemd)
)

const uiSchemaVersion = 1

// defaultAPIAddr is the agent's built-in --api-addr (internal/cli/agent.go).
const defaultAPIAddr = "127.0.0.1:8471"

type uiState string

const (
	uiServing           uiState = "serving"
	uiNotEnabled        uiState = "not_enabled"
	uiConfigInvalid     uiState = "config_invalid"
	uiAgentStopped      uiState = "agent_stopped"
	uiAgentNotInstalled uiState = "agent_not_installed"
	uiEnabledNotServing uiState = "enabled_not_serving"
	uiUnsupported       uiState = "unsupported"
	uiUnknown           uiState = "unknown"
)

// uiEnableHint is the single place that says how to turn the UI on. Phase 3 will
// replace it with the guided command; until then it points at the documented steps.
func uiEnableHint(configPath string) string {
	return "Run: docker dso ui enable   (it edits " + configPath + " for you, creates the login, and offers the restart; manual steps: docs/webui.md#enabling-it)"
}

// ---- report model (JSON schema of `docker dso ui status --json`) -------------------

type uiEnvironment struct {
	OS         string `json:"os"`
	Container  bool   `json:"container"`
	Mode       string `json:"mode"`        // agent | local, as reported by the shared detector
	ModeReason string `json:"mode_reason"` // the shared detector's evidence
}

type uiAgent struct {
	State   string `json:"state"` // systemd state: running, stopped, not-installed, systemd-unavailable, ...
	Summary string `json:"summary"`
}

type uiAuth struct {
	// Configured is true only when a username is set AND the stored password hash is a valid bcrypt hash.
	Configured   bool   `json:"configured"`
	UsernameSet  bool   `json:"username_set"`
	PasswordHash string `json:"password_hash"` // "valid", "missing" or "invalid" -- never the value
}

type uiConfig struct {
	Path        string `json:"path"`
	Readable    bool   `json:"readable"`
	Problem     string `json:"problem,omitempty"` // why it could not be read or is invalid (never credential material)
	WebUIEnable *bool  `json:"webui_enabled"`     // nil when unknown
	Auth        uiAuth `json:"authentication"`
}

type uiAddress struct {
	Value  string `json:"value"`
	Source string `json:"source"` // --api-addr flag | systemd unit | built-in default
}

type uiProbe struct {
	Attempted       bool   `json:"attempted"`
	Listening       bool   `json:"listening"`               // something accepted a TCP connection
	RespondsLikeDSO bool   `json:"responds_like_dso_agent"` // /health answered the way the DSO agent does (NOT proof of identity)
	Ready           string `json:"ready"`                   // ready | not_ready | unknown
	UIServing       bool   `json:"ui_serving"`              // /login returned the dashboard
	Detail          string `json:"detail,omitempty"`
}

type uiAssets struct {
	Embedded   bool     `json:"embedded"`
	Pages      int      `json:"pages"`
	Missing    []string `json:"missing,omitempty"`
	HasRecover bool     `json:"has_recovery_page"`
	HasDeliver bool     `json:"has_delivery_page"`
}

type uiReport struct {
	// probeTarget/probePort are the validated loopback target, set before any request is made.
	probeTarget, probePort string

	Schema      int           `json:"schema_version"`
	State       uiState       `json:"state"`
	Headline    string        `json:"headline"`
	Environment uiEnvironment `json:"environment"`
	Agent       uiAgent       `json:"agent"`
	Config      uiConfig      `json:"configuration"`
	Address     uiAddress     `json:"listen_address"`
	Probe       uiProbe       `json:"reachability"`
	Assets      uiAssets      `json:"embedded_assets"`
	// URL is set only when the UI was actually seen answering there.
	URL       string   `json:"url,omitempty"`
	PortNote  string   `json:"port_conflict,omitempty"`
	NextSteps []string `json:"next_steps"`
	Notes     []string `json:"notes,omitempty"`
}

// ---- injectable environment -------------------------------------------------

type uiHTTPResult struct {
	Status      int
	ContentType string
	Body        []byte
}

type uiEnv struct {
	goos        string
	runner      commandRunner
	inContainer func() bool
	detectMode  func() (mode, reason string)
	configSrc   func() ConfigSource
	readFile    func(string) ([]byte, error)
	assets      func() (fs.FS, error)
	httpGet     func(ctx context.Context, url string) (uiHTTPResult, error)
	dial        func(ctx context.Context, addr string) error
	addrFlag    string
}

// newUIEnv builds the environment the commands inspect. A variable so tests can
// substitute fakes and never touch the host's systemd, files or network.
var newUIEnv = defaultUIEnv

func defaultUIEnv(addrFlag string) uiEnv {
	return uiEnv{
		goos:        runtime.GOOS,
		runner:      systemCmdRunner,
		inContainer: runningInContainer,
		detectMode: func() (string, string) {
			return detectMode("", ResolveConfig())
		},
		configSrc: ResolveConfigSource,
		readFile:  os.ReadFile,
		assets:    webui.Assets,
		httpGet:   realUIGet,
		dial:      realUIDial,
		addrFlag:  addrFlag,
	}
}

func runningInContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// realUIGet performs one plain GET with a short timeout, no proxy and no redirects.
func realUIGet(ctx context.Context, url string) (uiHTTPResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return uiHTTPResult{}, err
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return uiHTTPResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return uiHTTPResult{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: body}, nil
}

// realUIDial only connects; it never binds, so it cannot take a port or open a listener.
func realUIDial(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// ---- evidence gathering -----------------------------------------------------

var argvRE = regexp.MustCompile(`argv\[\]=([^;]*);`)

// apiAddrFromExecStart extracts --api-addr from a `systemctl show -p ExecStart` value.
func apiAddrFromExecStart(v string) string {
	m := argvRE.FindStringSubmatch(v)
	if m == nil {
		return ""
	}
	fields := strings.Fields(m[1])
	for i, f := range fields {
		if f == "--api-addr" && i+1 < len(fields) {
			return fields[i+1]
		}
		if strings.HasPrefix(f, "--api-addr=") {
			return strings.TrimPrefix(f, "--api-addr=")
		}
	}
	return ""
}

// safeProbeTarget validates the address discovery will send requests to and returns the
// host:port to use. Discovery talks only to the LOCAL agent, so the host must be a loopback IP
// literal (127.0.0.0/8 or ::1) and the port a plain number in 1-65535. Names (including
// "localhost", which a hosts file can redirect), IPv4-mapped IPv6 forms, zones, partial or
// octal addresses, remote hosts and malformed values are refused BEFORE any network call.
//
// allowWildcard additionally accepts the bind-all spellings ("", 0.0.0.0, ::) that an agent's
// own --api-addr may use; they are probed on 127.0.0.1. A user-supplied --api-addr does not get
// that allowance: it must name a loopback address explicitly.
func safeProbeTarget(addr string, allowWildcard bool) (target, port string, err error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", fmt.Errorf("%q is not a host:port address", addr)
	}
	n := 0
	if port == "" || len(port) > 5 {
		return "", "", fmt.Errorf("%q has an invalid port", addr)
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return "", "", fmt.Errorf("%q has an invalid port", addr)
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 || n > 65535 {
		return "", "", fmt.Errorf("%q has a port outside 1-65535", addr)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		if !allowWildcard {
			return "", "", fmt.Errorf("%q is not a loopback address; use 127.0.0.1 or ::1", addr)
		}
		return net.JoinHostPort("127.0.0.1", port), port, nil
	}
	ip := net.ParseIP(host)
	switch {
	case ip == nil:
		return "", "", fmt.Errorf("%q: the host must be a loopback IP address (127.0.0.1 or ::1), not a name or an unusual form", addr)
	case strings.Contains(host, ":") && ip.To4() != nil:
		return "", "", fmt.Errorf("%q: IPv4-mapped IPv6 addresses are not accepted; use 127.0.0.1", addr)
	case !ip.IsLoopback():
		return "", "", fmt.Errorf("%q is not a loopback address: discovery only talks to the local agent", addr)
	}
	return net.JoinHostPort(ip.String(), port), port, nil
}

// validateAPIAddrFlag checks a user-supplied --api-addr before anything else happens.
func validateAPIAddrFlag(addr string) error {
	if addr == "" {
		return nil
	}
	if _, _, err := safeProbeTarget(addr, false); err != nil {
		return fmt.Errorf("invalid --api-addr: %w", err)
	}
	return nil
}

func gatherUI(ctx context.Context, e uiEnv) uiReport {
	r := uiReport{Schema: uiSchemaVersion, NextSteps: []string{}}

	// Environment.
	mode, reason := e.detectMode()
	if mode == "cloud" {
		mode = "agent"
	}
	r.Environment = uiEnvironment{OS: e.goos, Container: e.inContainer(), Mode: mode, ModeReason: reason}

	// Agent service (reuses the `docker dso system status` helper).
	st := querySystemdUnit(ctx, e.runner, agentUnit)
	r.Agent = uiAgent{State: st.State, Summary: st.Summary}

	// Effective address: explicit flag > the unit's own --api-addr > built-in default.
	r.Address = uiAddress{Value: defaultAPIAddr, Source: "built-in default (the agent's --api-addr default)"}
	if st.State != "not-installed" && st.State != "systemd-unavailable" && st.State != "permission-denied" {
		if out, _, err := e.runner.Run(ctx, "systemctl", "show", agentUnit, "--no-pager", "--property=ExecStart"); err == nil {
			if a := apiAddrFromExecStart(parseSystemctlShow(out)["ExecStart"]); a != "" {
				r.Address = uiAddress{Value: a, Source: "systemd unit (--api-addr)"}
			}
		}
	}
	if e.addrFlag != "" {
		r.Address = uiAddress{Value: e.addrFlag, Source: "--api-addr flag"}
	}

	r.Config = gatherUIConfig(e)
	r.Assets = gatherUIAssets(e)
	// Only a validated loopback target is ever probed; anything else makes ZERO network calls.
	var perr error
	r.probeTarget, r.probePort, perr = safeProbeTarget(r.Address.Value, r.Address.Source != "--api-addr flag")
	if perr != nil {
		r.Probe = uiProbe{Ready: "unknown", Detail: "not probed: " + perr.Error() + " (discovery only probes loopback; pass --api-addr 127.0.0.1:<port> to probe it)"}
	} else {
		r.Probe = probeUI(ctx, e, r.probeTarget)
	}

	deriveUIState(&r, st)
	return r
}

func gatherUIConfig(e uiEnv) uiConfig {
	src := e.configSrc()
	c := uiConfig{Path: src.Path}
	data, err := e.readFile(src.Path)
	switch {
	case err == nil:
		c.Readable = true
	case errors.Is(err, fs.ErrNotExist):
		c.Problem = "the configuration file does not exist"
		return c
	case errors.Is(err, fs.ErrPermission):
		c.Problem = "permission denied reading the configuration (it is readable by root and the dso group); run `sudo docker dso ui status` or join the dso group"
		return c
	default:
		c.Problem = "the configuration could not be read"
		return c
	}

	cfg, perr := dsoConfig.ParseAndValidate(data)
	if cfg == nil {
		// Validation failed: still try to learn the webui section, leniently.
		var lenient struct {
			WebUI dsoConfig.WebUIConfig `yaml:"webui"`
		}
		if yaml.Unmarshal(data, &lenient) == nil {
			cfg = &dsoConfig.Config{WebUI: lenient.WebUI}
		}
		c.Problem = uiConfigProblem(perr)
	}
	if cfg != nil {
		enabled := cfg.WebUI.Enabled
		c.WebUIEnable = &enabled
		c.Auth = uiAuthStatus(cfg.WebUI)
	}
	return c
}

// uiConfigProblem reports only webui-related validation text. Anything else is
// summarised generically so no unrelated configuration value can leak into output.
func uiConfigProblem(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimPrefix(err.Error(), "validation failed: ")
	if strings.HasPrefix(msg, "webui.") {
		return msg
	}
	return "the configuration does not validate (run `docker dso config validate` for details)"
}

func uiAuthStatus(w dsoConfig.WebUIConfig) uiAuth {
	a := uiAuth{UsernameSet: strings.TrimSpace(w.Username) != "", PasswordHash: "missing"}
	if w.PasswordHash != "" {
		a.PasswordHash = "invalid"
		if _, err := bcrypt.Cost([]byte(w.PasswordHash)); err == nil {
			a.PasswordHash = "valid"
		}
	}
	a.Configured = a.UsernameSet && a.PasswordHash == "valid"
	return a
}

func gatherUIAssets(e uiEnv) uiAssets {
	a := uiAssets{}
	fsys, err := e.assets()
	if err != nil {
		a.Missing = []string{"index.html", "login.html"}
		return a
	}
	pages, _ := fs.Glob(fsys, "*.html")
	a.Pages = len(pages)
	for _, need := range []string{"index.html", "login.html"} {
		if _, err := fs.Stat(fsys, need); err != nil {
			a.Missing = append(a.Missing, need)
		}
	}
	_, e1 := fs.Stat(fsys, "recovery.html")
	_, e2 := fs.Stat(fsys, "delivery.html")
	a.HasRecover, a.HasDeliver = e1 == nil, e2 == nil
	a.Embedded = len(a.Missing) == 0
	return a
}

// probeUI makes only plain GETs to public endpoints (/health, /readyz, /login) and one
// TCP dial. It sends no credentials and never binds.
func probeUI(ctx context.Context, e uiEnv, target string) uiProbe {
	p := uiProbe{Ready: "unknown"}
	p.Attempted = true
	if err := e.dial(ctx, target); err != nil {
		p.Detail = "nothing accepts connections at " + target
		return p
	}
	p.Listening = true

	if h, err := e.httpGet(ctx, "http://"+target+"/health"); err == nil && h.Status == http.StatusOK {
		var body struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(h.Body, &body) == nil && body.Status == "up" {
			p.RespondsLikeDSO = true
		}
	}
	if !p.RespondsLikeDSO {
		p.Detail = "something is listening at " + target + " but it does not respond like a DSO agent"
		return p
	}
	if rz, err := e.httpGet(ctx, "http://"+target+"/readyz"); err == nil && (rz.Status == http.StatusOK || rz.Status == http.StatusServiceUnavailable) {
		var body struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(rz.Body, &body) == nil && (body.Status == "ready" || body.Status == "not_ready") {
			p.Ready = body.Status
		}
	}
	if l, err := e.httpGet(ctx, "http://"+target+"/login"); err == nil && l.Status == http.StatusOK &&
		strings.Contains(strings.ToLower(l.ContentType), "text/html") &&
		strings.Contains(strings.ToLower(string(l.Body)), "<html") {
		p.UIServing = true
	}
	return p
}

// ---- state derivation -------------------------------------------------------

func deriveUIState(r *uiReport, st serviceStatus) {
	target, port := r.probeTarget, r.probePort
	add := func(s string) { r.NextSteps = append(r.NextSteps, s) }
	note := func(s string) { r.Notes = append(r.Notes, s) }

	// A DSO agent that answers /health IS an agent, whether or not it is a systemd
	// service (for example a manually started `dso agent`). Evidence beats the unit's
	// absence, so "install the agent" is never advised to someone who is running one.
	agentAnswers := r.Probe.RespondsLikeDSO
	managed := st.State == "running"
	if agentAnswers && !managed && st.State != "stopped" && st.State != "failed" && st.State != "not-running" {
		r.Agent.Summary = "an endpoint at " + target + " responds like a DSO agent, but it is not running under the " + agentUnit + " systemd unit (" + st.Summary + ")"
	}
	defer func() {
		// A port conflict is always worth a next-step line, not only in `status`.
		if r.PortNote != "" && !r.Probe.UIServing {
			r.NextSteps = append(r.NextSteps, r.PortNote)
		}
	}()

	if r.Probe.Listening && !r.Probe.RespondsLikeDSO && port != "" {
		r.PortNote = fmt.Sprintf("port %s answers, but not the way a DSO agent does: another program is probably using it. "+
			"Find it with: ss -ltnp 'sport = :%s' (as root to see process names)", port, port)
	}
	if !r.Assets.Embedded {
		note("This dso binary does not contain the dashboard assets (" + strings.Join(r.Assets.Missing, ", ") +
			" missing). Reinstall or upgrade DSO; an agent built from this binary cannot serve the UI.")
	}
	note("Embedded-asset information describes this dso binary; the running agent may be a different build.")
	note("Agent and dashboard detection use plain requests to /health and /login. They show that an endpoint responds like DSO, not that the process behind it is DSO.")

	// Actual serving evidence wins over every inference.
	if r.Probe.UIServing {
		r.State = uiServing
		r.Headline = "Serving"
		r.URL = "http://" + target + "/"
		if r.Address.Source != "--api-addr flag" && r.Environment.Container {
			note("Running inside a container: this address is the container's own loopback; publish the port to reach it from the host.")
		}
		add("Open " + r.URL + " and sign in with the operator credentials from the webui: configuration.")
		if r.Probe.Ready == "not_ready" {
			add("The agent reports it is not ready (/readyz); the dashboard will load, but check the Host status panel on the Recovery page.")
		}
		return
	}

	// Environments that cannot serve it.
	switch {
	case !agentAnswers && r.Environment.Container:
		r.State, r.Headline = uiUnsupported, "Not supported in a container"
		add("The dashboard is served by the DSO agent service on the host. The Docker image does not provide it today; run the agent on a Linux host with systemd.")
		return
	case !agentAnswers && (r.Environment.OS != "linux" || st.State == "systemd-unavailable"):
		r.State, r.Headline = uiUnsupported, "Not supported here (no systemd agent service)"
		add("The dashboard is served by the dso-agent systemd service, which this host does not run. Run DSO in agent mode on a Linux host with systemd; reach it remotely with: ssh -L 8471:127.0.0.1:8471 <host>")
		return
	case !agentAnswers && r.Environment.Mode == "local" && st.State == "not-installed":
		r.State, r.Headline = uiUnsupported, "Not available in local mode"
		add("Local mode does not run the DSO agent, which is what serves the dashboard. To use the dashboard, switch to agent mode: sudo docker dso setup --mode agent")
		note("Mode evidence: " + r.Environment.ModeReason)
		return
	}

	switch {
	case st.State == "not-installed" && !agentAnswers:
		r.State, r.Headline = uiAgentNotInstalled, "Agent service not installed"
		add("Install and start the agent first: sudo docker dso setup")
		return
	case st.State == "permission-denied" || st.State == "unknown":
		note("The agent service state could not be determined: " + st.Summary)
	}

	if !r.Config.Readable {
		r.State, r.Headline = uiUnknown, "Cannot tell (configuration not readable)"
		add(r.Config.Problem)
		return
	}
	if r.Config.WebUIEnable == nil || (r.Config.Problem != "" && !*r.Config.WebUIEnable) {
		// Unparseable or invalid and not enabled: report the problem, not a guess.
		r.State, r.Headline = uiConfigInvalid, "Configuration is invalid"
		add("Fix the configuration (" + r.Config.Problem + "), then run: docker dso config validate")
		return
	}
	if !*r.Config.WebUIEnable {
		r.State, r.Headline = uiNotEnabled, "Not enabled"
		add(uiEnableHint(r.Config.Path))
		return
	}
	if r.Config.Problem != "" || !r.Config.Auth.Configured {
		r.State, r.Headline = uiConfigInvalid, "Enabled, but the Web UI configuration is invalid"
		p := r.Config.Problem
		if p == "" {
			p = "authentication is not fully configured (username set: " + yesNo(r.Config.Auth.UsernameSet) + ", password hash: " + r.Config.Auth.PasswordHash + ")"
		}
		add("Fix webui: in " + r.Config.Path + " -- " + p + ". The agent refuses to start with this configuration.")
		return
	}

	// Enabled and valid: why is it not being served?
	switch {
	case st.State == "running" || (agentAnswers && st.State != "restarting" && st.State != "starting" && st.State != "stopping"):
	case st.State == "restarting" || st.State == "starting" || st.State == "stopping":
		r.State, r.Headline = uiAgentStopped, "Agent is "+st.State
		add("Wait a moment and run: docker dso ui status. If it keeps restarting: docker dso system logs")
		return
	default:
		r.State, r.Headline = uiAgentStopped, "Enabled, but the agent is not running"
		add("Start the agent: sudo docker dso system enable   (then: docker dso ui status)")
		return
	}

	r.State, r.Headline = uiEnabledNotServing, "Enabled in configuration, but not being served"
	switch {
	case r.PortNote != "":
		add("The agent is running but its address is held by another program (details below). Free the port or change the agent's --api-addr, then: sudo docker dso system restart")
	case !r.Probe.Listening:
		add("The agent service is running but nothing accepts connections at " + target + ". Check: docker dso system logs")
	case !r.Assets.Embedded:
		add("Install a dso build that includes the dashboard assets, then: sudo docker dso system restart")
	default:
		if managed {
			add("The agent reads its configuration only when it starts, so a running agent has not picked this up yet. Apply it with: sudo docker dso system restart")
		} else {
			add("The agent reads its configuration only when it starts, so this running agent has not picked it up yet. It is not a systemd service here: restart the agent process you started.")
		}
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// ---- rendering ---------------------------------------------------------------

func authLine(r uiReport) string {
	switch {
	case r.Config.WebUIEnable == nil:
		return "Unknown"
	case r.Config.Auth.Configured:
		return "Configured"
	default:
		return "Not configured"
	}
}

func agentLine(r uiReport) string {
	if r.Probe.RespondsLikeDSO && r.Agent.State != "running" {
		return "Responding like a DSO agent (not managed by systemd)"
	}
	switch r.Agent.State {
	case "running":
		return "Running"
	case "not-installed":
		return "Not installed"
	case "systemd-unavailable":
		return "No systemd on this host"
	case "stopped", "not-running", "failed":
		return "Not running (" + r.Agent.State + ")"
	default:
		return strings.ToUpper(r.Agent.State[:1]) + r.Agent.State[1:]
	}
}

func writeUIShort(w io.Writer, r uiReport) {
	p := func(f string, a ...any) { _, _ = fmt.Fprintf(w, f+"\n", a...) }
	p("")
	p("DSO Web UI")
	p("")
	p("%-16s %s", "Status:", r.Headline)
	p("%-16s %s", "Agent:", agentLine(r))
	p("%-16s %s", "Authentication:", authLine(r))
	if r.URL != "" {
		p("%-16s %s", "URL:", r.URL)
	} else {
		p("%-16s %s", "URL:", "Not available")
	}
	p("")
	for i, s := range r.NextSteps {
		if i == 0 {
			p("Next step: %s", s)
		} else {
			p("            %s", s)
		}
	}
	p("")
	p("More detail: docker dso ui status")
	p("")
}

func writeUIDetail(w io.Writer, r uiReport) {
	p := func(f string, a ...any) { _, _ = fmt.Fprintf(w, f+"\n", a...) }
	p("")
	p("DSO Web UI -- detailed status")
	p("")
	p("Status:        %s", r.Headline)
	p("")
	p("Environment")
	p("  %-16s%s%s", "OS:", r.Environment.OS, map[bool]string{true: " (container)", false: ""}[r.Environment.Container])
	p("  %-16s%s  [%s]", "Mode:", r.Environment.Mode, r.Environment.ModeReason)
	p("")
	p("Agent service (%s)", agentUnit)
	p("  %-16s%s", "State:", r.Agent.Summary)
	p("")
	p("Configuration")
	p("  %-16s%s", "File:", r.Config.Path)
	if !r.Config.Readable {
		p("  %-16s%s", "Readable:", "no -- "+r.Config.Problem)
	} else {
		en := "unknown"
		if r.Config.WebUIEnable != nil {
			en = yesNo(*r.Config.WebUIEnable)
		}
		p("  %-16s%s", "Web UI enabled:", en)
		p("  %-16s%s (username set: %s, password hash: %s)", "Authentication:", authLine(r), yesNo(r.Config.Auth.UsernameSet), r.Config.Auth.PasswordHash)
		if r.Config.Problem != "" {
			p("  %-16s%s", "Problem:", r.Config.Problem)
		}
	}
	p("")
	p("Listening address")
	p("  %-16s%s   [source: %s]", "Address:", r.Address.Value, r.Address.Source)
	p("")
	p("Reachability (plain GET requests; no credentials sent)")
	switch {
	case !r.Probe.Attempted:
		p("  %s", r.Probe.Detail)
	case !r.Probe.Listening:
		p("  %-16s%s", "Listening:", "no -- "+r.Probe.Detail)
	default:
		p("  %-16s%s", "Listening:", "yes")
		p("  %-16s%s", "Agent endpoint:", map[bool]string{true: "responding like a DSO agent", false: "not responding like a DSO agent"}[r.Probe.RespondsLikeDSO])
		p("  %-16s%s", "Readiness:", r.Probe.Ready)
		p("  %-16s%s", "Dashboard:", map[bool]string{true: "serving (the sign-in page was returned)", false: "not serving"}[r.Probe.UIServing])
	}
	if r.PortNote != "" {
		p("  %-16s%s", "Port conflict:", r.PortNote)
	}
	p("")
	p("Embedded dashboard assets (this dso binary)")
	if r.Assets.Embedded {
		p("  %d pages embedded; Recovery: %s, Delivery: %s", r.Assets.Pages, yesNo(r.Assets.HasRecover), yesNo(r.Assets.HasDeliver))
	} else {
		p("  missing: %s", strings.Join(r.Assets.Missing, ", "))
	}
	if r.URL != "" {
		p("")
		p("URL:           %s   (the dashboard sign-in page was returned there)", r.URL)
	}
	p("")
	for i, s := range r.NextSteps {
		if i == 0 {
			p("Next step: %s", s)
		} else {
			p("           %s", s)
		}
	}
	for _, n := range r.Notes {
		p("Note: %s", n)
	}
	p("")
}

// ---- commands ----------------------------------------------------------------

// NewUICmd creates the read-only `docker dso ui` group.
func NewUICmd() *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Show whether the Web UI is available, where, and what to do next (read-only)",
		Long: `Show the state of DSO's browser dashboard: whether it is enabled, whether the
agent is running, the URL (only once the dashboard is actually seen answering) and the
next useful action.

This command is read-only. It never changes configuration or credentials, never
starts or restarts a service, and never prints a username, password hash or token. It
distinguishes what is configured from what is actually being served: a dashboard that is
enabled in the configuration is not necessarily reachable.

Detection note: the agent and the dashboard are recognised by plain requests to /health
and /login. That shows an endpoint responds like DSO; it is not proof of the identity of
the process behind it.

Use 'docker dso ui status' for the evidence behind each answer.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateAPIAddrFlag(addr); err != nil {
				return err
			}
			r := gatherUI(cmd.Context(), newUIEnv(addr))
			writeUIShort(cmd.OutOrStdout(), r)
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "api-addr", "", "Loopback address of the agent REST API to inspect (default: from the agent's systemd unit, else "+defaultAPIAddr+")")
	cmd.AddCommand(newUIStatusCmd(), newUIEnableCmd(), newUIDisableCmd())
	return cmd
}

func newUIStatusCmd() *cobra.Command {
	var addr string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Detailed, read-only Web UI diagnostics",
		Long: `Detailed diagnostics behind 'docker dso ui': environment and mode evidence, agent service
state, whether the Web UI is enabled in the configuration, whether authentication is
configured (never its values), the effective listening address and where it came from,
what actually answers there, port conflicts, and whether this binary embeds the
dashboard. "Responding like a DSO agent" means the endpoint answered /health the way
the agent does; it is a convenience check, not verification of identity.

Exit status:
  0   the dashboard is being served
  1   usage error or other failure
  40  the dashboard is not being served (not enabled, not installed, stopped, ...)
  41  this environment cannot serve it (local mode, a container, no systemd)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateAPIAddrFlag(addr); err != nil {
				return err
			}
			r := gatherUI(cmd.Context(), newUIEnv(addr))
			if jsonOut {
				if err := writeRecoveryJSON(cmd.OutOrStdout(), r); err != nil {
					return err
				}
			} else {
				writeUIDetail(cmd.OutOrStdout(), r)
			}
			switch r.State {
			case uiServing:
				return nil
			case uiUnsupported:
				return &exitCodeError{exitUIUnsupported, errors.New("the Web UI is not supported in this environment")}
			}
			return &exitCodeError{exitUINotServing, errors.New("the Web UI is not being served: " + r.Headline)}
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	cmd.Flags().StringVar(&addr, "api-addr", "", "Loopback address of the agent REST API to inspect (default: from the agent's systemd unit, else "+defaultAPIAddr+")")
	return cmd
}

package cli

import (
	"bufio"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/docker-secret-operator/dso/internal/uiconfig"
)

// ===================== M2: the CLI reports the writer's explicit state =====================

// Regression for the reported defect: the rename succeeded, then the directory fsync failed.
// The CLI used to say "the configuration was not updated" and return before showing the
// generated password, leaving a stored hash nobody knew the password for.
func TestM2_Enable_DirSyncFailureAfterRename_ConfigUpdated_CredentialsShown_MessageAccurate(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.answers = []string{"n"}
	h.env.fileOps.SyncDir = func(string) error { return errors.New("EIO: simulated directory fsync failure") }
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatalf("a verified replacement must not be reported as a failure: %v\n%s", err, h.out.String())
	}
	// actual on-disk state
	st := h.state()
	if !st.Enabled || !st.HashSet {
		t.Fatalf("the new configuration must be in place: %+v", st)
	}
	h.mustBeValid()
	// credentials are NOT withheld
	pw := h.passwordFromTTY()
	if len(pw) < 24 || bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte(pw)) != nil {
		t.Fatalf("the generated password must be shown and match the stored hash:\n%s", h.tty.String())
	}
	h.mustNotLeak(pw, st.Hash)
	// message: replaced + durability uncertain, never "not updated", never "durable"
	o := h.out.String()
	if !strings.Contains(o, "Configuration updated.") || !strings.Contains(o, "WARNING: the new configuration is in place and verified, but the directory sync") {
		t.Fatalf("\n%s", o)
	}
	if strings.Contains(o, "not updated") || strings.Contains(o, "was durably") || strings.Contains(o, "is durable") {
		t.Fatalf("the output must not claim the file is unchanged or durable:\n%s", o)
	}
	if !strings.Contains(o, "EIO: simulated directory fsync failure") || !strings.Contains(o, "docker dso ui status") {
		t.Fatalf("the uncertainty must be explained with its cause and a way to re-check:\n%s", o)
	}
	if len(h.backups()) != 1 {
		t.Fatalf("backups: %v", h.backups())
	}
	if len(h.asked) == 0 {
		t.Fatal("the flow must continue to the restart question")
	}
}

func TestM2_Disable_DirSyncFailureAfterRename_ReportsReplaced(t *testing.T) {
	orig := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	h := newHarness(t, orig)
	h.env.fileOps.SyncDir = func(string) error { return errors.New("EIO") }
	if err := h.disable(uiDisableOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	if h.state().Enabled || !strings.Contains(h.out.String(), "WARNING") || strings.Contains(h.out.String(), "not updated") {
		t.Fatalf("\n%s", h.out.String())
	}
}

func TestM2_VerifyFailureWithRestore_IsReportedAsNotUpdatedWithTheOriginalRestored(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	n := 0
	inner := h.env.fileOps.Rename
	h.env.fileOps.Rename = func(o, nw string) error {
		n++
		if err := inner(o, nw); err != nil {
			return err
		}
		if n == 1 {
			return os.WriteFile(nw, []byte("garbage"), 0o640)
		}
		return nil
	}
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "was not updated") || !strings.Contains(err.Error(), "original was restored") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != cfgNoWebUI || h.tty.Len() != 0 || h.restarts != 0 {
		t.Fatal("the original must be back, no password shown, no restart")
	}
}

func TestM2_VerifyFailureAndFailedRestore_IsUncertain_NotUnchanged_NoPassword(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	n := 0
	inner := h.env.fileOps.Rename
	h.env.fileOps.Rename = func(o, nw string) error {
		n++
		if n == 1 {
			if err := inner(o, nw); err != nil {
				return err
			}
			return os.WriteFile(nw, []byte("garbage"), 0o640)
		}
		return errors.New("the restore rename fails too")
	}
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "UNCERTAIN") || strings.Contains(err.Error(), "was not updated") {
		t.Fatalf("err = %v", err)
	}
	bk := h.backups()
	if len(bk) != 1 || !strings.Contains(err.Error(), bk[0]) {
		t.Fatalf("the error must name the backup %v: %v", bk, err)
	}
	if b, _ := os.ReadFile(bk[0]); string(b) != cfgNoWebUI {
		t.Fatal("the backup must hold the original")
	}
	if h.tty.Len() != 0 || h.restarts != 0 {
		t.Fatal("an uncertain configuration must show no password and restart nothing")
	}
}

// ===================== M3: merge keys and aliases are refused =====================

const cfgMergeKey = `defaults: &d
  webui:
    enabled: false
    allowed_hosts:
      - dso.example.com
    cookie_secure: always
<<: *d
providers:
  p:
    type: env
`

func TestM3_Enable_TopLevelMergeKey_RefusedByteIdentical_NoSuccessOutput(t *testing.T) {
	h := newHarness(t, cfgMergeKey)
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "merge key (<<)") || !strings.Contains(err.Error(), "cannot be updated safely") && !strings.Contains(err.Error(), "cannot be safely edited") {
		t.Fatalf("err = %v", err)
	}
	if h.file() != cfgMergeKey {
		t.Fatal("the configuration must be byte-identical after a refusal")
	}
	if len(h.backups()) != 0 || h.tty.Len() != 0 || h.restarts != 0 {
		t.Fatal("no backup, no password, no restart on refusal")
	}
	for _, bad := range []string{"Configuration updated", "Credentials:", "is available"} {
		if strings.Contains(h.out.String(), bad) {
			t.Fatalf("misleading success output %q:\n%s", bad, h.out.String())
		}
	}
	// disable is refused for the same reason
	if err := h.disable(uiDisableOptions{}); err == nil || h.file() != cfgMergeKey {
		t.Fatalf("disable: %v", err)
	}
}

func TestM3_Enable_TopLevelAlias_Refused(t *testing.T) {
	orig := `section: &sec
  cache: true
agent: *sec
providers:
  p:
    type: env
`
	h := newHarness(t, orig)
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "alias") || h.file() != orig || h.tty.Len() != 0 || len(h.backups()) != 0 {
		t.Fatalf("err = %v", err)
	}
}

// Ordinary YAML keeps working: an alias NESTED inside providers is not a top-level construct.
func TestM3_Enable_NestedAliasInProviders_StillWorks(t *testing.T) {
	orig := `providers:
  base: &common
    type: env
  second: *common
agent:
  cache: true
`
	h := newHarness(t, orig)
	h.answers = []string{"n"}
	if err := h.enable(uiEnableOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	if !strings.HasPrefix(h.file(), orig) || !h.state().Enabled {
		t.Fatalf("\n%s", h.file())
	}
	h.mustBeValid()
}

// ===================== M4: no echoing path for a terminal =====================

type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Fatal("standard input was read with an echoing path although it is a terminal")
	return 0, errors.New("unreachable")
}

func TestM4_PasswordStdin_OnATerminal_UsesHiddenInputTwice_NeverTheEchoingReader(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.stdinTTY = func() bool { return true }
	h.env.stdin = failReader{t}
	h.secrets = [][]byte{[]byte("typed-on-terminal-1"), []byte("typed-on-terminal-1")}
	if err := h.enable(uiEnableOptions{passwordStdin: true, restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	if len(h.hidden) != 2 || !strings.Contains(h.hidden[0], "hidden") || !strings.Contains(h.hidden[1], "Repeat") {
		t.Fatalf("hidden prompts: %v", h.hidden)
	}
	st := h.state()
	if bcrypt.CompareHashAndPassword([]byte(st.Hash), []byte("typed-on-terminal-1")) != nil {
		t.Fatal("hash does not match the typed password")
	}
	h.mustNotLeak("typed-on-terminal-1", st.Hash)
	if h.tty.Len() != 0 {
		t.Fatal("a typed password must not be re-displayed")
	}
}

func TestM4_TerminalPassword_MismatchTooShortAndReadErrors_ChangeNothing(t *testing.T) {
	cases := map[string][][]byte{
		"mismatch":        {[]byte("first-password-123"), []byte("other-password-123")},
		"too short":       {[]byte("short"), []byte("short")},
		"read error":      {},
		"second read err": {[]byte("only-one-password-1")},
	}
	for name, sec := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, cfgNoWebUI)
			h.env.stdin = failReader{t}
			h.secrets = sec
			err := h.enable(uiEnableOptions{passwordStdin: true, restartFlags: restartFlags{no: true}})
			if err == nil || h.file() != cfgNoWebUI || len(h.backups()) != 0 {
				t.Fatalf("err = %v", err)
			}
			for _, p := range sec {
				if strings.Contains(err.Error()+h.out.String(), string(p)) {
					t.Fatalf("the typed password appeared in output or the error")
				}
			}
		})
	}
}

func TestM4_PasswordStdin_FromAPipe_StillWorks_WithoutHiddenInput(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.stdinTTY = func() bool { return false }
	h.env.stdin = strings.NewReader("piped-password-1234\n")
	if err := h.enable(uiEnableOptions{passwordStdin: true, restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	if len(h.hidden) != 0 {
		t.Fatalf("a pipe must not trigger a terminal prompt: %v", h.hidden)
	}
	if bcrypt.CompareHashAndPassword([]byte(h.state().Hash), []byte("piped-password-1234")) != nil {
		t.Fatal("hash mismatch")
	}
}

// ===================== L5: discovery probes only loopback =====================

func TestL5_RejectedAddresses_MakeZeroDialOrHTTPCalls(t *testing.T) {
	rejected := []string{
		"evil.example.com:8471", "10.0.0.5:8471", "192.168.1.1:80", "8.8.8.8:53", "localhost:8471",
		"127.1:8471", "0177.0.0.1:8471", "2130706433:80", "[::ffff:127.0.0.1]:8471", "[fe80::1%eth0]:8471",
		"127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:80a", "127.0.0.1:+80", "127.0.0.1:-1",
		"127.0.0.1:123456", "user@127.0.0.1:80", "http://127.0.0.1:80", "[::1]", "::1:8471", "",
		"0.0.0.0:8471", ":8471", "[::]:8471", // wildcards are not accepted from a user-supplied flag
	}
	for _, addr := range rejected {
		if addr == "" {
			continue // empty means "use the default", covered elsewhere
		}
		t.Run(addr, func(t *testing.T) {
			if err := validateAPIAddrFlag(addr); err == nil {
				t.Fatalf("%q must be rejected", addr)
			}
			s := base(t)
			s.env.addrFlag = addr
			r := s.run()
			if s.net.dials != 0 || len(s.net.gets) != 0 {
				t.Fatalf("a rejected address caused network calls: dials=%d gets=%v", s.net.dials, s.net.gets)
			}
			if r.Probe.Attempted || r.State == uiServing || r.URL != "" {
				t.Fatalf("%+v", r.Probe)
			}
			// and at the command level the error is returned before anything else happens
			s2 := base(t)
			out, code := execUI(t, s2, "status", "--api-addr", addr)
			if code == 0 || s2.net.dials != 0 || len(s2.net.gets) != 0 || len(s2.runner.calls) != 0 {
				t.Fatalf("command: code %d dials %d gets %v systemd %v\n%s", code, s2.net.dials, s2.net.gets, s2.runner.calls, out)
			}
		})
	}
}

func TestL5_LoopbackAddressesRetainTheirBehaviour(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:8471": "http://127.0.0.1:8471/",
		"127.0.0.2:9000": "http://127.0.0.2:9000/",
		"[::1]:8471":     "http://[::1]:8471/",
	} {
		s := base(t)
		s.env.addrFlag = addr
		r := s.run()
		if r.State != uiServing || r.URL != want || s.net.dials != 1 {
			t.Fatalf("%s: state %s url %s dials %d", addr, r.State, r.URL, s.net.dials)
		}
		for _, g := range s.net.gets {
			if !strings.HasPrefix(g, "http://"+strings.TrimSuffix(strings.TrimPrefix(want, "http://"), "/")+"/") {
				t.Fatalf("request to %s", g)
			}
		}
	}
}

func TestL5_AUnitDerivedNonLoopbackAddress_IsNotProbed_AndSaysSo(t *testing.T) {
	s := base(t)
	s.runner.execStart = "{ path=/usr/local/bin/dso ; argv[]=/usr/local/bin/dso agent --api-addr 10.0.0.5:8471 ; }"
	r := s.run()
	if s.net.dials != 0 || len(s.net.gets) != 0 {
		t.Fatalf("a non-loopback unit address must not be probed: dials=%d gets=%v", s.net.dials, s.net.gets)
	}
	if r.Probe.Attempted || r.State == uiServing || !strings.Contains(r.Probe.Detail, "not probed") || !strings.Contains(r.Probe.Detail, "loopback") {
		t.Fatalf("%+v", r.Probe)
	}
}

// Real network on loopback: the actual request carries no credentials or cookies and is a GET.
func TestL5_RealProbeSendsPlainGETWithNoCredentials(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(200)
	}))
	defer srv.Close()
	if _, err := realUIGet(t.Context(), srv.URL+"/health"); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Method != http.MethodGet {
		t.Fatal("expected one GET")
	}
	for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key"} {
		if got.Header.Get(h) != "" {
			t.Fatalf("header %s must never be sent", h)
		}
	}
}

// ===================== L7: purge confirmation and restart consent are independent =====================

func restartCase(t *testing.T, content string, serving bool) *harness {
	h := newHarness(t, content)
	if serving {
		h.sc.net.login = loginPage()
		h.onRest = func() { h.sc.net.login = uiHTTPResult{Status: 401} }
	}
	return h
}

func TestL7_Enable_RestartDecisionMatrix(t *testing.T) {
	cases := []struct {
		name        string
		rf          restartFlags
		interactive bool
		answers     []string
		restarts    int
		asked       int
		err         bool
	}{
		{"default, interactive, no", restartFlags{}, true, []string{"n"}, 0, 1, false},
		{"default, interactive, yes", restartFlags{}, true, []string{"y"}, 1, 1, false},
		{"default, interactive, EOF", restartFlags{}, true, nil, 0, 1, false},
		{"default, non-interactive", restartFlags{}, false, nil, 0, 0, false},
		{"--restart, interactive", restartFlags{restart: true}, true, nil, 1, 0, false},
		{"--restart, non-interactive", restartFlags{restart: true}, false, nil, 1, 0, false},
		{"--no-restart, interactive", restartFlags{no: true}, true, []string{"y"}, 0, 0, false},
		{"--no-restart, non-interactive", restartFlags{no: true}, false, nil, 0, 0, false},
		{"--restart and --no-restart", restartFlags{restart: true, no: true}, true, nil, 0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, cfgNoWebUI)
			h.env.stdinTTY = func() bool { return c.interactive }
			h.answers = c.answers
			err := h.enable(uiEnableOptions{restartFlags: c.rf})
			if (err != nil) != c.err {
				t.Fatalf("err = %v", err)
			}
			if h.restarts != c.restarts || len(h.asked) != c.asked {
				t.Fatalf("restarts %d (want %d), questions %v (want %d)", h.restarts, c.restarts, h.asked, c.asked)
			}
			if c.err && (h.file() != cfgNoWebUI || len(h.backups()) != 0) {
				t.Fatal("a conflicting-flags error must change nothing")
			}
		})
	}
}

func TestL7_Disable_YesNeverAuthorisesARestart(t *testing.T) {
	orig := func() string { return cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1")) }
	cases := []struct {
		name        string
		o           uiDisableOptions
		interactive bool
		answers     []string
		restarts    int
		asked       []string // substrings of the questions, in order
		purged      bool
		err         bool
	}{
		{"--yes alone, non-interactive: no restart", uiDisableOptions{yes: true}, false, nil, 0, nil, false, false},
		{"--yes alone, interactive: still asks about the restart (no)", uiDisableOptions{yes: true}, true, []string{"n"}, 0, []string{"Restart the DSO agent"}, false, false},
		{"--yes alone, interactive: restart only on the explicit y", uiDisableOptions{yes: true}, true, []string{"y"}, 1, []string{"Restart the DSO agent"}, false, false},
		{"--yes --no-restart is allowed", uiDisableOptions{yes: true, restartFlags: restartFlags{no: true}}, false, nil, 0, nil, false, false},
		{"--restart alone, non-interactive", uiDisableOptions{restartFlags: restartFlags{restart: true}}, false, nil, 1, nil, false, false},
		{"purge needs --yes when non-interactive", uiDisableOptions{purge: true}, false, nil, 0, nil, false, true},
		{"purge --yes --no-restart: purged, not restarted (non-interactive)", uiDisableOptions{purge: true, yes: true, restartFlags: restartFlags{no: true}}, false, nil, 0, nil, true, false},
		{"purge --yes alone, non-interactive: purged, NOT restarted", uiDisableOptions{purge: true, yes: true}, false, nil, 0, nil, true, false},
		{"purge --yes --restart: both, explicitly", uiDisableOptions{purge: true, yes: true, restartFlags: restartFlags{restart: true}}, false, nil, 1, nil, true, false},
		{"purge interactive: two separate questions", uiDisableOptions{purge: true}, true, []string{"y", "n"}, 0, []string{"removes the stored", "Restart the DSO agent"}, true, false},
		{"purge interactive: confirm purge AND restart separately", uiDisableOptions{purge: true}, true, []string{"y", "y"}, 1, []string{"removes the stored", "Restart the DSO agent"}, true, false},
		{"purge interactive: declined purge changes nothing", uiDisableOptions{purge: true}, true, []string{"n"}, 0, []string{"removes the stored"}, false, true},
		{"purge --yes interactive: no purge question, restart question remains", uiDisableOptions{purge: true, yes: true}, true, []string{"n"}, 0, []string{"Restart the DSO agent"}, true, false},
		{"--restart --no-restart conflict", uiDisableOptions{restartFlags: restartFlags{restart: true, no: true}}, true, nil, 0, nil, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := orig()
			h := restartCase(t, o, true)
			h.env.stdinTTY = func() bool { return c.interactive }
			h.answers = c.answers
			err := h.disable(c.o)
			if (err != nil) != c.err {
				t.Fatalf("err = %v\n%s", err, h.out.String())
			}
			if h.restarts != c.restarts {
				t.Fatalf("restarts = %d, want %d", h.restarts, c.restarts)
			}
			if len(h.asked) != len(c.asked) {
				t.Fatalf("questions %v, want %v", h.asked, c.asked)
			}
			for i, want := range c.asked {
				if !strings.Contains(h.asked[i], want) {
					t.Fatalf("question %d = %q, want it to contain %q", i, h.asked[i], want)
				}
			}
			st := h.state()
			if c.purged && (st.UsernameSet || st.HashSet) {
				t.Fatal("credentials should have been purged")
			}
			if !c.purged && !c.err && (!st.UsernameSet || !st.HashSet) {
				t.Fatal("credentials must be kept unless purged")
			}
			if c.err && h.file() != o {
				t.Fatal("an error must change nothing")
			}
		})
	}
}

func TestL7_AStoppedAgentIsNeverStarted_EvenWithRestart(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.sc.runner.state = "stopped"
	h.sc.net.listening = false
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}}); err != nil {
		t.Fatal(err)
	}
	if h.restarts != 0 || !strings.Contains(h.out.String(), "It was not started") {
		t.Fatalf("restarts=%d\n%s", h.restarts, h.out.String())
	}
}

// ===================== L8: one shared reader =====================

func TestL8_SeveralAnswersInOneInputBuffer_AreAllDelivered(t *testing.T) {
	var out bytes.Buffer
	p := newPrompter(strings.NewReader("y\nN\n  Yes \nmaybe\n"), &out)
	for i, want := range []string{"y", "n", "yes", "maybe"} {
		got, err := p("q? ")
		if err != nil || got != want {
			t.Fatalf("answer %d = %q (%v), want %q", i, got, err, want)
		}
	}
	if _, err := p("q? "); err == nil {
		t.Fatal("exhausted input must be an error (so the default answer, no, applies)")
	}
	if strings.Count(out.String(), "q? ") != 5 {
		t.Fatalf("each prompt must be printed: %q", out.String())
	}
	// The old behaviour, shown for contrast: a new bufio.Reader per prompt loses buffered input.
	// (documenting why the shared reader matters; this must NOT be how prompts are built)
	old := func(in *strings.Reader) func() string {
		return func() string {
			b := make([]byte, 0, 1)
			_ = b
			line, _ := bufio.NewReader(in).ReadString('\n')
			return strings.TrimSpace(line)
		}
	}(strings.NewReader("y\nn\n"))
	if a, b := old(), old(); a != "y" || b != "" {
		t.Fatalf("expected the per-prompt reader to lose the second answer, got %q %q", a, b)
	}
}

func TestL8_Disable_PurgeAndRestartAnswersFromOneBuffer(t *testing.T) {
	o := cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1"))
	h := restartCase(t, o, true)
	// The REAL prompter over ONE buffer holding both answers. Both are "y" on purpose: a
	// prompter that loses buffered input hands the restart prompt end-of-input, which means
	// "no", so only a correct shared reader restarts the service. (With "y","n" both
	// behaviours give the same visible outcome and the test proves nothing.)
	h.env.prompt = newPrompter(strings.NewReader("y\ny\n"), &h.out)
	if err := h.disable(uiDisableOptions{purge: true}); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	st := h.state()
	if st.HashSet || st.UsernameSet {
		t.Fatal("the first answer (y) confirmed the purge")
	}
	if h.restarts != 1 {
		t.Fatalf("the second answer (y) consented to the restart and must not have been lost; restarts=%d\n%s", h.restarts, h.out.String())
	}
}

func TestL8_NoPromptHelperCreatesAReaderPerCall(t *testing.T) {
	src, err := os.ReadFile("ui_enable.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if strings.Count(body, "bufio.NewReader(") != 1 {
		t.Fatalf("exactly one bufio.NewReader is allowed (inside newPrompter); found %d", strings.Count(body, "bufio.NewReader("))
	}
	_ = uiconfig.BcryptCost
}

package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- a fake filesystem so ownership/permission cases are testable without root ---------------

type fnode struct {
	mode os.FileMode // include os.ModeSymlink / os.ModeDir as needed
	uid  uint32
	link string // symlink target
}

type ftree struct {
	nodes map[string]fnode
	mine  map[string]bool // paths the invoking user can write (ACLs, group grants)
}

func (f *ftree) add(p string, n fnode) *ftree { f.nodes[p] = n; return f }

// rootDirs registers each directory as a plain root-owned 0755 directory.
func (f *ftree) rootDirs(ps ...string) *ftree {
	for _, p := range ps {
		f.add(p, fnode{mode: os.ModeDir | 0o755})
	}
	return f
}

func newTree() *ftree {
	return (&ftree{nodes: map[string]fnode{}, mine: map[string]bool{}}).rootDirs("/", "/usr", "/usr/bin", "/usr/local", "/usr/local/bin", "/usr/local/lib", "/etc")
}

func (f *ftree) resolve(p string) (string, error) {
	for hops := 0; hops < 20; hops++ {
		parts := strings.Split(strings.Trim(filepath.Clean(p), "/"), "/")
		cur, changed := "/", false
		for i, part := range parts {
			if part == "" {
				continue
			}
			next := filepath.Join(cur, part)
			n, ok := f.nodes[next]
			if !ok {
				return "", fs.ErrNotExist
			}
			if n.mode&os.ModeSymlink != 0 {
				t := n.link
				if !filepath.IsAbs(t) {
					t = filepath.Join(cur, t)
				}
				p = filepath.Join(append([]string{t}, parts[i+1:]...)...)
				changed = true
				break
			}
			cur = next
		}
		if !changed {
			return cur, nil
		}
	}
	return "", errors.New("too many symlinks")
}

func (f *ftree) fs() trustFS {
	return trustFS{
		evalSymlinks: f.resolve,
		lstat: func(p string) (os.FileMode, uint32, error) {
			n, ok := f.nodes[filepath.Clean(p)]
			if !ok {
				return 0, 0, fs.ErrNotExist
			}
			return n.mode, n.uid, nil
		},
		writableByMe: func(p string) bool { return f.mine[filepath.Clean(p)] },
	}
}

const exe = "/usr/local/lib/docker-dso"

func trusted() *ftree { return newTree().add(exe, fnode{mode: 0o755}) }

// ---- M1: which executables may be run as root -----------------------------------------------------

func TestTrust_RootOwnedChainIsAccepted(t *testing.T) {
	got, err := checkRootTrusted(trusted().fs(), exe)
	if err != nil || got != exe {
		t.Fatalf("%q %v", got, err)
	}
}

func TestTrust_UntrustedExecutablesAreRefused(t *testing.T) {
	cases := map[string]func(*ftree){
		"file owned by the invoking user":          func(f *ftree) { f.add(exe, fnode{mode: 0o755, uid: 1000}) },
		"file owned by another non-root user":      func(f *ftree) { f.add(exe, fnode{mode: 0o755, uid: 4242}) },
		"file group-writable":                      func(f *ftree) { f.add(exe, fnode{mode: 0o775}) },
		"file world-writable":                      func(f *ftree) { f.add(exe, fnode{mode: 0o757}) },
		"file writable by the user through an ACL": func(f *ftree) { f.mine[exe] = true },
		"file is a directory":                      func(f *ftree) { f.add(exe, fnode{mode: os.ModeDir | 0o755}) },
		"file is a device":                         func(f *ftree) { f.add(exe, fnode{mode: os.ModeDevice | 0o755}) },
		"parent directory owned by the user":       func(f *ftree) { f.add("/usr/local/lib", fnode{mode: os.ModeDir | 0o755, uid: 1000}) },
		"parent directory group-writable (e.g. /usr/local mode 2775 root:staff)": func(f *ftree) {
			f.add("/usr/local", fnode{mode: os.ModeDir | os.ModeSetgid | 0o775})
		},
		"parent directory world-writable and sticky (like /tmp)": func(f *ftree) {
			f.add("/usr/local/lib", fnode{mode: os.ModeDir | os.ModeSticky | 0o777})
		},
		"a directory far up the chain is group-writable":  func(f *ftree) { f.add("/usr", fnode{mode: os.ModeDir | 0o775}) },
		"a parent directory writable by the user via ACL": func(f *ftree) { f.mine["/usr/local/bin"] = true; f.add("/usr/local/bin/x", fnode{mode: 0o755}) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := trusted()
			mutate(f)
			target := exe
			if strings.HasPrefix(name, "a parent directory writable") {
				target = "/usr/local/bin/x"
			}
			if got, err := checkRootTrusted(f.fs(), target); err == nil {
				t.Fatalf("must be refused, resolved to %q", got)
			} else if !strings.Contains(err.Error(), "not trusted to run as root") {
				t.Fatalf("error should explain: %v", err)
			}
		})
	}
}

func TestTrust_SymlinkCases(t *testing.T) {
	// A symlink in a root-owned directory pointing at a trusted file: allowed, and the
	// RESOLVED path is what is returned (and so what would be executed).
	f := trusted().add("/usr/local/bin/dso", fnode{mode: os.ModeSymlink | 0o777, link: exe})
	got, err := checkRootTrusted(f.fs(), "/usr/local/bin/dso")
	if err != nil || got != exe {
		t.Fatalf("trusted symlink: %q %v", got, err)
	}

	// The link itself looks fine, but it points at a file in a user-owned tree: refused.
	f = trusted().rootDirs("/home").add("/home/u", fnode{mode: os.ModeDir | 0o755, uid: 1000}).
		add("/home/u/dso", fnode{mode: 0o755, uid: 1000}).
		add("/usr/local/bin/dso", fnode{mode: os.ModeSymlink | 0o777, link: "/home/u/dso"})
	if _, err := checkRootTrusted(f.fs(), "/usr/local/bin/dso"); err == nil {
		t.Fatal("a symlink to a user-owned binary must be refused")
	}

	// A symlinked DIRECTORY component that leaves the trusted tree.
	f = trusted().rootDirs("/home").add("/home/u", fnode{mode: os.ModeDir | 0o755, uid: 1000}).
		add("/home/u/lib", fnode{mode: os.ModeDir | 0o755, uid: 1000}).
		add("/home/u/lib/docker-dso", fnode{mode: 0o755}).
		add("/usr/local/lib/evil", fnode{mode: os.ModeSymlink | 0o777, link: "/home/u/lib"})
	if _, err := checkRootTrusted(f.fs(), "/usr/local/lib/evil/docker-dso"); err == nil {
		t.Fatal("a symlinked directory leading into a user-owned tree must be refused")
	}

	// Chains of symlinks (the real host shape: /usr/bin/sudo -> /etc/alternatives/sudo -> ...).
	f = newTree().rootDirs("/usr/lib", "/usr/lib/cargo", "/usr/lib/cargo/bin", "/etc/alternatives").
		add("/usr/lib/cargo/bin/sudo", fnode{mode: os.ModeSetuid | 0o755}).
		add("/etc/alternatives/sudo", fnode{mode: os.ModeSymlink | 0o777, link: "/usr/lib/cargo/bin/sudo"}).
		add("/usr/bin/sudo", fnode{mode: os.ModeSymlink | 0o777, link: "/etc/alternatives/sudo"})
	if got, err := checkRootTrusted(f.fs(), "/usr/bin/sudo"); err != nil || got != "/usr/lib/cargo/bin/sudo" {
		t.Fatalf("symlink chain: %q %v", got, err)
	}

	// A dangling or looping link cannot be trusted.
	f = trusted().add("/usr/local/bin/gone", fnode{mode: os.ModeSymlink | 0o777, link: "/nowhere"}).
		add("/usr/local/bin/loop", fnode{mode: os.ModeSymlink | 0o777, link: "/usr/local/bin/loop"})
	for _, p := range []string{"/usr/local/bin/gone", "/usr/local/bin/loop"} {
		if _, err := checkRootTrusted(f.fs(), p); err == nil {
			t.Fatalf("%s must be refused", p)
		}
	}
}

func TestTrust_RelativeAndUnresolvablePathsAreRefused(t *testing.T) {
	f := trusted().fs()
	for _, p := range []string{"docker-dso", "./docker-dso", "usr/local/lib/docker-dso", "", "/usr/local/lib/missing"} {
		if _, err := checkRootTrusted(f, p); err == nil {
			t.Fatalf("%q must be refused", p)
		}
	}
	// a directory that cannot be inspected
	g := trusted()
	delete(g.nodes, "/usr/local/lib")
	if _, err := checkRootTrusted(g.fs(), exe); err == nil {
		t.Fatal("an unresolvable parent must be refused")
	}
}

// ---- sudo is resolved from fixed absolute paths, never PATH ----------------------------------------

func TestTrust_SudoIsResolvedFromFixedPathsOnly(t *testing.T) {
	t.Setenv("PATH", "/home/attacker/bin:"+os.Getenv("PATH"))
	// sudo exists ONLY at a PATH-style location outside the fixed list: not found.
	f := newTree().rootDirs("/opt", "/opt/bin").add("/opt/bin/sudo", fnode{mode: os.ModeSetuid | 0o755})
	if got, err := trustedSudo(f.fs()); err == nil {
		t.Fatalf("a sudo outside the fixed list must not be found, got %q", got)
	} else if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("%v", err)
	}

	// a candidate that is not root-owned is refused, with the reason
	f = newTree().add("/usr/bin/sudo", fnode{mode: os.ModeSetuid | 0o755, uid: 1000})
	if got, err := trustedSudo(f.fs()); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("%q %v", got, err)
	}

	// the first TRUSTED candidate wins, even when an earlier one is untrusted
	f = newTree().add("/usr/bin/sudo", fnode{mode: os.ModeSetuid | 0o755, uid: 1000}).
		add("/usr/local/bin/sudo", fnode{mode: os.ModeSetuid | 0o755})
	if got, err := trustedSudo(f.fs()); err != nil || got != "/usr/local/bin/sudo" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestTrust_PlanNeedsBothTheExecutableAndSudo(t *testing.T) {
	good := trusted().add("/usr/bin/sudo", fnode{mode: os.ModeSetuid | 0o755})
	plan, err := planElevation(good.fs(), func() (string, error) { return exe, nil })
	if err != nil || plan.sudo != "/usr/bin/sudo" || plan.exe != exe {
		t.Fatalf("%+v %v", plan, err)
	}
	// untrusted executable (installed per-user): refused before sudo is even considered
	bad := good.add(exe, fnode{mode: 0o755, uid: 1000})
	if _, err := planElevation(bad.fs(), func() (string, error) { return exe, nil }); err == nil {
		t.Fatal("a user-owned executable must never be elevated")
	}
	// untrusted sudo
	noSudo := trusted()
	if _, err := planElevation(noSudo.fs(), func() (string, error) { return exe, nil }); err == nil {
		t.Fatal("no sudo => no plan")
	}
	if _, err := planElevation(good.fs(), func() (string, error) { return "", errors.New("x") }); err == nil {
		t.Fatal("an unknown executable path => no plan")
	}
}

// Real filesystem: a binary under /tmp (this test binary) can never be trusted, and the
// host's real sudo, reached through its real symlink chain, resolves to an absolute path.
func TestTrust_RealFilesystem(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := checkRootTrusted(realTrustFS(), self); err == nil {
		t.Fatalf("a test binary in %s must not be trusted to run as root (resolved %q)", filepath.Dir(self), got)
	}
	if _, err := os.Lstat("/usr/bin/sudo"); err != nil {
		t.Skip("no /usr/bin/sudo on this host")
	}
	got, err := trustedSudo(realTrustFS())
	if err != nil {
		t.Logf("this host's sudo is not trusted by the rule (%v); the refusal path is what a user would see", err)
		return
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("resolved sudo %q is not absolute", got)
	}
	t.Logf("real sudo resolved to %s", got)
}

// ---- the elevated argv and the manual command ------------------------------------------------------

func TestElevatedArgv_ConfigPathIsAlwaysExplicit_AndFlagsAreVerbatim(t *testing.T) {
	flags := uiEnableOptions{resetPassword: true, passwordFile: "/root/my pw; rm -rf x", restartFlags: restartFlags{no: true}}.flags("127.0.0.1:9000")
	got := elevatedArgv("/etc/dso/dso.yaml", "enable", flags)
	want := []string{"--config", "/etc/dso/dso.yaml", "ui", "enable", "--reset-password", "--password-file", "/root/my pw; rm -rf x", "--no-restart", "--api-addr", "127.0.0.1:9000"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	for _, a := range got {
		if strings.Contains(a, "password-value") {
			t.Fatal("no secret may appear")
		}
	}
	// disable keeps --yes and --restart distinct
	dflags := uiDisableOptions{purge: true, yes: true, restartFlags: restartFlags{restart: true}}.flags("")
	if strings.Join(dflags, " ") != "--purge-credentials --yes --restart" {
		t.Fatalf("%q", dflags)
	}
}

func TestManualCommand_IsDockerDSOForm_QuotedForDisplay(t *testing.T) {
	if got := manualCommand("/etc/dso/dso.yaml", "enable", nil); got != "sudo docker dso ui enable" {
		t.Fatalf("default config path is implicit: %q", got)
	}
	got := manualCommand("/srv/my dso/it's.yaml", "enable", []string{"--password-file", "/p w"})
	want := `sudo docker dso --config '/srv/my dso/it'\''s.yaml' ui enable --password-file '/p w'`
	if got != want {
		t.Fatalf("\ngot  %s\nwant %s", got, want)
	}
}

// ---- real exec of the elevated child with a fake "sudo": argv, environment, exit status -----------

func TestRunElevated_ArgvVerbatim_NoShell_ScrubbedEnv_ExitStatus(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	fake := filepath.Join(dir, "fake-sudo")
	script := "#!/bin/sh\n{ for a in \"$@\"; do printf 'ARG<%s>\\n' \"$a\"; done; env | sort | sed 's/^/ENV:/'; } > " + log + "\ncase \"$*\" in *EXIT-SEVEN*) exit 7;; esac\nexit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DSO_TEST_SECRET", "must-not-reach-the-child")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("SUDO_ASKPASS", "/tmp/steal")
	t.Setenv("TERM", "xterm")

	argv := []string{"--config", "/etc/dso/dso.yaml", "ui", "enable", "--password-file", "/p w;$(touch /tmp/pwned)`id`\n'\"x"}
	code, err := runElevated(context.Background(), fake, "/usr/local/bin/dso", argv, strings.NewReader(""), os.Stdout, os.Stderr)
	if err != nil || code != 0 {
		t.Fatalf("%d %v", code, err)
	}
	b, _ := os.ReadFile(log)
	out := string(b)
	if !strings.HasPrefix(out, "ARG<-->\nARG</usr/local/bin/dso>\nARG<--config>\n") {
		t.Fatalf("the child must be `sudo -- <exe> <args>`:\n%s", out)
	}
	if !strings.Contains(out, "ARG</p w;$(touch /tmp/pwned)`id`\n'\"x>") {
		t.Fatalf("an argument was altered or interpreted:\n%s", out)
	}
	if _, err := os.Stat("/tmp/pwned"); err == nil {
		t.Fatal("shell interpolation happened")
	}
	for _, banned := range []string{"DSO_TEST_SECRET", "LD_PRELOAD", "SUDO_ASKPASS"} {
		if strings.Contains(out, banned) {
			t.Fatalf("%s leaked into the elevated child's environment:\n%s", banned, out)
		}
	}
	for _, l := range strings.Split(out, "\n") {
		if !strings.HasPrefix(l, "ENV:") {
			continue
		}
		k := strings.SplitN(strings.TrimPrefix(l, "ENV:"), "=", 2)[0]
		switch k {
		case "PATH", "TERM", "LANG", "LC_ALL", "PWD", "SHLVL", "_", "OLDPWD":
		default:
			t.Fatalf("unexpected variable in the child environment: %s", k)
		}
	}

	// exit status is propagated
	if code, err := runElevated(context.Background(), fake, "/x", []string{"EXIT-SEVEN"}, strings.NewReader(""), os.Stdout, os.Stderr); err != nil || code != 7 {
		t.Fatalf("exit %d err %v", code, err)
	}
	// a sudo that cannot be started is an error, not a silent success
	if _, err := runElevated(context.Background(), filepath.Join(dir, "missing"), "/x", nil, strings.NewReader(""), os.Stdout, os.Stderr); err == nil {
		t.Fatal("expected an error")
	}
}

func TestSudoRerun_RefusesIfThePlanChangedAfterTheCheck(t *testing.T) {
	// The real re-verification (this test binary is not root-trusted) disagrees with the plan.
	code, err := sudoRerun(context.Background(), elevationPlan{sudo: "/nonexistent/sudo", exe: "/nonexistent/dso"}, nil)
	if err == nil || code == 0 || !strings.Contains(err.Error(), "not elevating") {
		t.Fatalf("code %d err %v", code, err)
	}
}

// The plan is checked once when the user is asked, and AGAIN immediately before sudo is run.
// This test makes the second check the only thing standing between the plan and execution:
// the plan names a fake "sudo" that records that it ran, and the real re-verification (the
// test binary is not root-trusted, and the fake paths are not the real plan) must refuse it.
func TestSudoRerun_ReVerificationIsTheLastGate_NothingRunsAndNoSecretIsPassed(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	fake := filepath.Join(dir, "sudo")
	script := "#!/bin/sh\necho \"$@\" > " + marker + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil { // #nosec G306 -- test fixture
		t.Fatal(err)
	}
	const secret = "hunter2-secret-argument"
	argv := []string{"--config", "/etc/dso/dso.yaml", "ui", "enable", "--password-file", secret}
	plan := elevationPlan{sudo: fake, exe: "/nonexistent/dso"}

	// Positive control: if nothing re-verified, this exact plan WOULD execute the fake sudo.
	if code, err := runElevated(context.Background(), plan.sudo, plan.exe, argv, strings.NewReader(""), io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("control: %d %v", code, err)
	}
	if b, err := os.ReadFile(marker); err != nil || !strings.Contains(string(b), secret) {
		t.Fatalf("control failed: the fake sudo did not record its arguments (%q, %v)", b, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	code, err := sudoRerun(context.Background(), plan, argv)
	if err == nil || code == 0 || !strings.Contains(err.Error(), "not elevating") {
		t.Fatalf("sudoRerun must refuse: code %d err %v", code, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("the elevated command was EXECUTED although re-verification should have refused it")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the error leaks an argument: %v", err)
	}
}

// ---- M1 through the command flow -----------------------------------------------------------------

func rootOwned(h *harness) {
	h.env.euid = func() int { return 1000 }
	h.env.needsRoot = func(string) bool { return true }
}

func TestElevation_UntrustedExecutable_NothingIsOfferedOrRun(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	rootOwned(h)
	h.planErr = errors.New("/home/u/.local/bin/dso is not trusted to run as root: it is owned by uid 1000, not root")
	h.answers = []string{"y"} // would consent, if it were ever asked
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "run it as root yourself: sudo docker dso") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), h.cfg) || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("the manual command must name the exact config: %v", err)
	}
	if len(h.asked) != 0 || len(h.elevated) != 0 {
		t.Fatalf("no sudo prompt may be shown and nothing may run (asked %v)", h.asked)
	}
	if !strings.Contains(h.out.String(), "Automatic elevation is not available") || !strings.Contains(h.out.String(), "owned by uid 1000") {
		t.Fatalf("the reason must be shown:\n%s", h.out.String())
	}
	if h.file() != cfgNoWebUI || h.tty.Len() != 0 {
		t.Fatal("nothing may change")
	}
}

func TestElevation_TrustedPlan_ConsentIsAlwaysAsked_AndArgvIsExplicit(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	rootOwned(h)
	h.answers = []string{"n"}
	err := h.enable(uiEnableOptions{restartFlags: restartFlags{no: true}})
	if err == nil || len(h.elevated) != 0 {
		t.Fatalf("declined consent must not elevate: %v", err)
	}
	if len(h.asked) != 1 || !strings.Contains(h.asked[0], "sudo") {
		t.Fatalf("asked %v", h.asked)
	}

	h.answers = []string{"y"}
	h.asked = nil
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	if len(h.elevated) != 1 || len(h.plans) != 1 {
		t.Fatalf("elevated %v", h.elevated)
	}
	want := []string{"--config", h.cfg, "ui", "enable", "--no-restart"}
	if strings.Join(h.elevated[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv %q want %q", h.elevated[0], want)
	}
	if h.plans[0].sudo != "/usr/bin/sudo" || h.plans[0].exe != "/usr/local/bin/dso" {
		t.Fatalf("plan %+v", h.plans[0])
	}
	if h.file() != cfgNoWebUI || h.tty.Len() != 0 {
		t.Fatal("the unprivileged parent must write nothing and show nothing")
	}
}

func TestElevation_YesAndRestartFlagsNeverAuthoriseEscalation(t *testing.T) {
	// --yes (purge confirmation) and --restart (restart authorisation) are about OTHER decisions.
	for name, run := range map[string]func(*harness) error{
		"disable --yes": func(h *harness) error { return h.disable(uiDisableOptions{yes: true}) },
		"disable --yes --restart": func(h *harness) error {
			return h.disable(uiDisableOptions{yes: true, restartFlags: restartFlags{restart: true}})
		},
		"enable --restart":                  func(h *harness) error { return h.enable(uiEnableOptions{restartFlags: restartFlags{restart: true}}) },
		"disable --purge-credentials --yes": func(h *harness) error { return h.disable(uiDisableOptions{purge: true, yes: true}) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, cfgWithWebUI(true, "bob", hashOf(t, "existing-password-1")))
			rootOwned(h)
			h.answers = []string{"n"} // the sudo question is still asked, and declined
			err := run(h)
			if err == nil || len(h.elevated) != 0 {
				t.Fatalf("elevation must need its own consent: err=%v elevated=%v", err, h.elevated)
			}
			if len(h.asked) != 1 || !strings.Contains(h.asked[0], "sudo") {
				t.Fatalf("the sudo consent question must be asked even with these flags: %v", h.asked)
			}
		})
	}
}

func TestElevation_NonInteractive_NeverElevates_AndPrintsTheManualCommand(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	rootOwned(h)
	h.env.stdinTTY = func() bool { return false }
	err := h.enable(uiEnableOptions{passwordStdin: true, restartFlags: restartFlags{restart: true}})
	if err == nil || len(h.elevated) != 0 || len(h.asked) != 0 {
		t.Fatalf("err=%v elevated=%v asked=%v", err, h.elevated, h.asked)
	}
	for _, want := range []string{"sudo docker dso --config", "ui enable", "--password-stdin", "--restart"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("manual command lacks %q: %v", want, err)
		}
	}
}

func TestElevation_RelativeConfigPathBecomesAbsolute(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	rootOwned(h)
	rel := "relative-dso.yaml"
	if err := os.WriteFile(filepath.Join(h.dir, rel), []byte(cfgNoWebUI), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Chdir(h.dir)
	h.sc.env.configSrc = func() ConfigSource { return ConfigSource{Path: rel, Kind: ConfigFromLocal} }
	h.answers = []string{"y"}
	if err := h.enable(uiEnableOptions{restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	// the child must get the absolute path: it must not depend on its own working directory or HOME
	if len(h.elevated) != 1 || !filepath.IsAbs(h.elevated[0][1]) || filepath.Base(h.elevated[0][1]) != rel {
		t.Fatalf("argv %q", h.elevated)
	}
}

func TestElevation_PasswordFileAndApiAddrAreCarriedAsExplicitAbsolutePaths(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	rootOwned(h)
	h.answers = []string{"y"}
	t.Chdir(h.dir)
	_ = os.WriteFile(filepath.Join(h.dir, "pw"), []byte("a-file-password-1\n"), 0o600)
	h.sc.env.addrFlag = "127.0.0.1:9000"
	if err := h.enable(uiEnableOptions{passwordFile: "pw", restartFlags: restartFlags{no: true}}); err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(h.elevated[0], " ")
	if !strings.Contains(argv, "--password-file "+filepath.Join(h.dir, "pw")) || !strings.Contains(argv, "--api-addr 127.0.0.1:9000") {
		t.Fatalf("argv %q", argv)
	}
}

func TestElevation_UnreadableConfig_NeedsElevation_NotAGuess(t *testing.T) {
	h := newHarness(t, cfgNoWebUI)
	h.env.euid = func() int { return 1000 }
	h.env.stdinTTY = func() bool { return false }
	h.sc.env.readFile = func(string) ([]byte, error) { return nil, fs.ErrPermission }
	if err := os.Chmod(h.cfg, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(h.cfg, 0o600) }()
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	err := h.enable(uiEnableOptions{})
	if err == nil || !strings.Contains(err.Error(), "sudo docker dso") {
		t.Fatalf("err = %v", err)
	}
}

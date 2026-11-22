package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeSystemRunner is a commandRunner that never touches the host.
type fakeSystemRunner struct {
	noSystemctl bool
	showOut     string
	showErrOut  string
	showErr     error
	journalOut  string
	calls       []string
}

func (f *fakeSystemRunner) LookPath(name string) (string, error) {
	if name == "systemctl" && f.noSystemctl {
		return "", errors.New(`exec: "systemctl": executable file not found in $PATH`)
	}
	return "/usr/bin/" + name, nil
}

func (f *fakeSystemRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "systemctl":
		return f.showOut, f.showErrOut, f.showErr
	case "journalctl":
		return f.journalOut, "", nil
	}
	return "", "", errors.New("unexpected command " + name)
}

func showOutput(load, active, sub, unitFile, result string) string {
	return "LoadState=" + load + "\nActiveState=" + active + "\nSubState=" + sub +
		"\nUnitFileState=" + unitFile + "\nResult=" + result + "\n"
}

func TestRunSystemStatusStates(t *testing.T) {
	exitErr := errors.New("exit status 1")
	tests := []struct {
		name      string
		runner    *fakeSystemRunner
		wantCode  int
		wantState string
		wantText  []string
	}{
		{"active running", &fakeSystemRunner{showOut: showOutput("loaded", "active", "running", "enabled", "success")}, 0, "running", []string{"State:    running", "Enabled:  enabled"}},
		{"active exited oneshot", &fakeSystemRunner{showOut: showOutput("loaded", "active", "exited", "enabled", "success")}, exitServiceNotRunning, "exited", []string{"active (exited)", "no agent process is running"}},
		{"active other substate", &fakeSystemRunner{showOut: showOutput("loaded", "active", "listening", "enabled", "success")}, exitServiceNotRunning, "active", []string{"active (listening)"}},
		{"legacy bug: show succeeds but inactive", &fakeSystemRunner{showOut: showOutput("loaded", "inactive", "dead", "disabled", "success")}, exitServiceNotRunning, "stopped", []string{"stopped (inactive/dead)", "Enabled:  disabled"}},
		{"failed", &fakeSystemRunner{showOut: showOutput("loaded", "failed", "failed", "enabled", "exit-code"), journalOut: "agent: fatal config error\n"}, exitServiceNotRunning, "failed", []string{"failed (failed, result=exit-code)", "Last log: agent: fatal config error"}},
		{"activating start", &fakeSystemRunner{showOut: showOutput("loaded", "activating", "start", "enabled", "success")}, exitServiceNotRunning, "starting", []string{"starting (activating/start)"}},
		{"activating auto-restart", &fakeSystemRunner{showOut: showOutput("loaded", "activating", "auto-restart", "enabled", "exit-code")}, exitServiceNotRunning, "restarting", []string{"restarting", "auto-restart"}},
		{"deactivating", &fakeSystemRunner{showOut: showOutput("loaded", "deactivating", "stop-sigterm", "enabled", "success")}, exitServiceNotRunning, "stopping", []string{"stopping (deactivating/stop-sigterm)"}},
		{"reloading", &fakeSystemRunner{showOut: showOutput("loaded", "reloading", "reload", "enabled", "success")}, exitServiceNotRunning, "reloading", []string{"reloading"}},
		{"unrecognised active state", &fakeSystemRunner{showOut: showOutput("loaded", "maintenance", "cleaning", "enabled", "success")}, exitServiceNotRunning, "not-running", []string{"ActiveState=maintenance"}},
		{"unit not found via LoadState", &fakeSystemRunner{showOut: showOutput("not-found", "inactive", "dead", "", "success")}, exitServiceNotInstalled, "not-installed", []string{"not installed", "LoadState=not-found"}},
		{"unit not found via error", &fakeSystemRunner{showErrOut: "Unit dso-agent.service could not be found.\n", showErr: exitErr}, exitServiceNotInstalled, "not-installed", []string{"not installed", "could not be found"}},
		{"no systemctl binary", &fakeSystemRunner{noSystemctl: true}, 1, "systemd-unavailable", []string{"systemctl was not found", "not managed by systemd"}},
		{"not booted with systemd", &fakeSystemRunner{showErrOut: "System has not been booted with systemd as init system (PID 1). Can't operate.\nFailed to connect to bus: Host is down\n", showErr: exitErr}, 1, "systemd-unavailable", []string{"systemd is not running on this host"}},
		{"permission denied", &fakeSystemRunner{showErrOut: "Failed to get properties: Access denied\n", showErr: exitErr}, 1, "permission-denied", []string{"permission denied", "Access denied"}},
		{"unknown systemctl error", &fakeSystemRunner{showErrOut: "something unexpected\n", showErr: exitErr}, 1, "unknown", []string{"could not be determined", "something unexpected"}},
		{"empty show output", &fakeSystemRunner{showOut: "\n"}, 1, "unknown", []string{"no ActiveState"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := querySystemdUnit(context.Background(), tc.runner, agentUnit)
			if st.State != tc.wantState {
				t.Fatalf("state = %q, want %q (summary %q)", st.State, tc.wantState, st.Summary)
			}

			var buf bytes.Buffer
			err := runSystemStatus(context.Background(), &buf, tc.runner)
			if got := exitCodeFromStatusErr(err); got != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (err %v)", got, tc.wantCode, err)
			}
			out := buf.String()
			for _, want := range tc.wantText {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q:\n%s", want, out)
				}
			}
			if tc.wantState != "running" && strings.Contains(out, "State:    running") {
				t.Errorf("non-running state %q reported as running:\n%s", tc.wantState, out)
			}
		})
	}
}

func exitCodeFromStatusErr(err error) int {
	if err == nil {
		return 0
	}
	return exitCodeFor(err)
}

func TestRunSystemStatusQueriesExplicitProperties(t *testing.T) {
	r := &fakeSystemRunner{showOut: showOutput("loaded", "active", "running", "enabled", "success")}
	if err := runSystemStatus(context.Background(), &bytes.Buffer{}, r); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(r.calls) == 0 || !strings.HasPrefix(r.calls[0], "systemctl show dso-agent") ||
		!strings.Contains(r.calls[0], "--property=LoadState,ActiveState,SubState") {
		t.Fatalf("unexpected systemctl invocation: %v", r.calls)
	}
}

func TestSystemStatusCmdUsesInjectedRunner(t *testing.T) {
	orig := systemCmdRunner
	t.Cleanup(func() { systemCmdRunner = orig })
	systemCmdRunner = &fakeSystemRunner{showOut: showOutput("loaded", "inactive", "dead", "disabled", "success")}

	cmd := newSystemStatusCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(nil)
	err := cmd.Execute()
	if exitCodeFor(err) != exitServiceNotRunning {
		t.Fatalf("want exit %d, got err %v", exitServiceNotRunning, err)
	}
	if strings.Contains(buf.String(), "State:    running") {
		t.Fatalf("inactive unit reported as running:\n%s", buf.String())
	}
}

package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/pkg/api"
)

type multilineAgent struct{ value string }

func (a *multilineAgent) GetSecret(_ *api.AgentRequest, out *api.AgentResponse) error {
	out.Data = map[string]string{"PASSWORD": a.value}
	return nil
}

const reviewConfig = `providers:
  p:
    type: vault
secrets:
  - name: s
    provider: p
    inject:
      type: env
    mappings:
      PASSWORD: DB_PASSWORD
`

// reviewDir is a temp working directory holding dso.yaml.
func reviewDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, "dso.yaml", reviewConfig, 0o600)
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(dir, "absent.sock"))
	return dir
}

func writeFile(t *testing.T, name, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// fakeBin puts a script first in PATH that records its arguments and COMPOSE_PROFILES.
func fakeBin(t *testing.T, name string) (record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	writeFile(t, filepath.Join(dir, name), "#!/bin/sh\nfor a in \"$@\"; do echo \"arg:$a\"; done > "+record+
		"\necho \"profiles:$COMPOSE_PROFILES\" >> "+record+"\ncat >/dev/null 2>&1 </dev/null\n", 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func runReview(args ...string) (int, string) {
	var out, errOut bytes.Buffer
	code := Run(args, &out, &errOut)
	return code, out.String() + errOut.String()
}

func TestExport_RefusesMultilineValues(t *testing.T) {
	for _, value := range []string{"a\nINJECTED=1", "a\rb", "a\x00b"} {
		dir := reviewDir(t)
		sock := filepath.Join(dir, "a.sock")
		srv := rpc.NewServer()
		if err := srv.RegisterName("Agent", &multilineAgent{value}); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go srv.Accept(ln)
		t.Setenv("DSO_SOCKET_PATH", sock)

		code, out := runReview("export", "-o", "out.env")
		if code == 0 || !strings.Contains(out, "DB_PASSWORD") || strings.Contains(out, "INJECTED") {
			t.Errorf("%q: code=%d out=%s", value, code, out)
		}
		if _, err := os.Stat("out.env"); err == nil {
			t.Errorf("%q: output file was written", value)
		}
	}
}

func TestCompose_GlobalFlagsBeforeUp(t *testing.T) {
	reviewDir(t)
	t.Setenv("COMPOSE_PROFILES", "")
	writeFile(t, "x.yml", "services:\n  web:\n    image: nginx\n", 0o600)
	record := fakeBin(t, "docker")

	code, out := runReview("compose", "-f", "x.yml", "--profile=a", "--profile", "b", "up", "-d")
	got, _ := os.ReadFile(record)
	if code != 0 || !strings.Contains(string(got), "profiles:a,b") || !strings.Contains(string(got), "arg:-d") {
		t.Fatalf("code=%d out=%s docker=%s", code, out, got)
	}

	if code, out := runReview("compose", "-c", "dso.yaml", "-f", "x.yml", "up"); code != 0 {
		t.Errorf("-c before the subcommand: code=%d out=%s", code, out)
	}

	for _, args := range [][]string{{"-p", "prod", "up"}, {"--project-name=prod", "up"}} {
		_ = os.Remove(record)
		code, out := runReview(append([]string{"compose", "-f", "x.yml"}, args...)...)
		got, _ := os.ReadFile(record)
		if code != 0 || !strings.Contains(string(got), "arg:-p\narg:prod\n") {
			t.Errorf("%v: project name lost: code=%d out=%s docker=%s", args, code, out, got)
		}
	}

	_ = os.Remove(record)
	code, out = runReview("compose", "--dry-run", "up")
	if _, err := os.Stat(record); err == nil || code == 0 || !strings.Contains(out, "not supported") {
		t.Errorf("an unknown global flag must be refused before docker runs: code=%d out=%s", code, out)
	}
	if err := validateDockerArgs([]string{"-p", "prod", "down"}); err != nil {
		t.Errorf("-p before down: %v", err)
	}
}

func TestCompose_RepeatedFilesAreAllMerged(t *testing.T) {
	reviewDir(t)
	writeFile(t, "a.yml", "services: {}\n", 0o600)
	writeFile(t, "b.yml", "services: {}\n", 0o600)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	writeFile(t, filepath.Join(dir, "docker"), "#!/bin/sh\necho \"$*\" >> "+log+"\necho 'services: {}'\n", 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	code, out := runReview("compose", "-f", "a.yml", "--file=b.yml", "up")
	got, _ := os.ReadFile(log)
	if code != 0 || !strings.Contains(string(got), "-f a.yml -f b.yml") {
		t.Fatalf("code=%d out=%s docker=%s", code, out, got)
	}
}

func TestLogs_SinceStaysOneArgument(t *testing.T) {
	record := fakeBin(t, "journalctl")
	if err := runJournaldLogs(context.Background(), io.Discard, io.Discard, false, "10 minutes ago", 7, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(record)
	for _, want := range []string{"arg:--since\narg:10 minutes ago\n", "arg:-n\narg:7\n"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestExplicitAgentSocketBeatsEnvironment(t *testing.T) {
	old := syncOpts
	t.Cleanup(func() { syncOpts = old })
	for _, args := range [][]string{{"sync", "--timeout", time.Second.String()}, {"recovery", "interrupt", "rot-1"}} {
		dir := t.TempDir()
		t.Setenv("DSO_SOCKET_PATH", filepath.Join(dir, "env.sock"))
		out := captureStdout(t, func() {
			_, errText := runReview(append(args, "--agent-socket", filepath.Join(dir, "flag.sock"))...)
			_, _ = os.Stdout.WriteString(errText)
		})
		if !strings.Contains(out, "flag.sock") || strings.Contains(out, "env.sock") {
			t.Errorf("%v: %s", args, out)
		}
	}
}

func TestRecoveryInterruptHelpMatchesExitCodes(t *testing.T) {
	long := newRecoveryInterruptCmd().Long
	for _, want := range []string{"20  found, but unresolved", "22  no record"} {
		if !strings.Contains(long, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestConfigEdit_ValidationFailureIsAnError(t *testing.T) {
	dir := reviewDir(t)
	editor := filepath.Join(dir, "ed.sh")
	writeFile(t, editor, "#!/bin/sh\necho 'providers: [' > \"$1\"\ntouch -d '2001-01-01' \"$1\"\n", 0o700)
	t.Setenv("EDITOR", editor)
	var err error
	_ = captureStdout(t, func() { err = editConfig(filepath.Join(dir, "dso.yaml")) })
	if err == nil {
		t.Fatal("expected a non-nil error after failed validation")
	}
}

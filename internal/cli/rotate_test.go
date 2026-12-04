package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/pkg/api"
)

// rotateFakeAgent is a synthetic Agent RPC endpoint serving only
// TriggerReconciliation, the call `docker dso sync --secret` and `dso rotate` share.
type rotateFakeAgent struct {
	mu    sync.Mutex
	got   []string
	resp  api.ReconcileResponse
	err   error
	delay time.Duration
}

func (f *rotateFakeAgent) TriggerReconciliation(req *api.ReconcileRequest, out *api.ReconcileResponse) error {
	f.mu.Lock()
	f.got = append(f.got, req.Secret)
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.err != nil {
		return f.err
	}
	*out = f.resp
	return nil
}

func startRotateFakeAgent(t *testing.T, f *rotateFakeAgent) string {
	t.Helper()
	// A short directory: macOS limits unix socket paths to 104 bytes.
	dir, err := os.MkdirTemp("", "dsorot")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	srv := rpc.NewServer()
	if err := srv.RegisterName("Agent", f); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.ServeConn(c)
		}
	}()
	return sock
}

func runRotateCLI(t *testing.T, args ...string) (RotateResult, int, string, string) {
	t.Helper()
	t.Setenv("DSO_SOCKET_PATH", "")
	var out, errOut bytes.Buffer
	code := Run(append([]string{"rotate"}, args...), &out, &errOut)
	var res RotateResult
	if strings.Contains(strings.Join(args, " "), "--json") && out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("rotate --json is not valid JSON: %v\n%s", err, out.String())
		}
	}
	return res, code, out.String(), errOut.String()
}

func TestRotate_Outcomes(t *testing.T) {
	cases := []struct {
		name     string
		agent    func() *rotateFakeAgent
		wantCode int
		outcome  string
		rotated  bool
	}{
		{"dispatched", func() *rotateFakeAgent {
			return &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1, SecretsRotated: 1,
				Results: []api.ReconcileResult{{Secret: "db_password", Rotated: true}}}}
		}, 0, "rotation_dispatched", true},
		{"unchanged", func() *rotateFakeAgent {
			return &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1,
				Results: []api.ReconcileResult{{Secret: "db_password"}}}}
		}, 0, "no_rotation", false},
		{"unknown secret", func() *rotateFakeAgent { return &rotateFakeAgent{resp: api.ReconcileResponse{}} }, exitRotateUnknownSecret, "unknown_secret", false},
		{"provider fetch failed", func() *rotateFakeAgent {
			return &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1,
				Results: []api.ReconcileResult{{Secret: "db_password", Error: "fetch failed: provider down"}}}}
		}, exitRotateFailed, "failed", false},
		{"provider missing from config", func() *rotateFakeAgent {
			return &rotateFakeAgent{resp: api.ReconcileResponse{
				Results: []api.ReconcileResult{{Secret: "db_password", Error: `provider "x" not found in config`}}}}
		}, exitRotateFailed, "failed", false},
		{"ipc refused", func() *rotateFakeAgent {
			return &rotateFakeAgent{err: errors.New("permission denied: TriggerReconciliation requires restricted access")}
		}, exitRotateRefused, "refused", false},
		{"agent error", func() *rotateFakeAgent {
			return &rotateFakeAgent{err: errors.New("trigger engine not available on this agent")}
		}, exitRotateFailed, "failed", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.agent()
			sock := startRotateFakeAgent(t, f)
			res, code, _, stderr := runRotateCLI(t, "db_password", "--json", "--agent-socket", sock)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tc.wantCode, stderr)
			}
			if res.Outcome != tc.outcome || res.Rotated != tc.rotated || res.ExitCode != tc.wantCode || res.Secret != "db_password" {
				t.Fatalf("unexpected result %+v", res)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.got) != 1 || f.got[0] != "db_password" {
				t.Fatalf("agent received %v, want exactly one TriggerReconciliation for db_password", f.got)
			}
		})
	}
}

func TestRotate_AgentUnreachable(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "missing.sock")
	res, code, _, _ := runRotateCLI(t, "db_password", "--json", "--agent-socket", sock)
	if code != exitRotateAgentUnreachable || res.Outcome != "agent_unreachable" || res.Hint == "" {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestRotate_Timeout(t *testing.T) {
	f := &rotateFakeAgent{delay: 2 * time.Second, resp: api.ReconcileResponse{SecretsChecked: 1}}
	sock := startRotateFakeAgent(t, f)
	res, code, _, _ := runRotateCLI(t, "db_password", "--json", "--agent-socket", sock, "--timeout", "100ms")
	if code != exitRotateFailed || res.Outcome != "timeout" {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestRotate_EnvSocketUsedWhenFlagAbsent(t *testing.T) {
	f := &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1}}
	sock := startRotateFakeAgent(t, f)
	t.Setenv("DSO_SOCKET_PATH", sock)
	var out, errOut bytes.Buffer
	if code := Run([]string{"rotate", "db_password"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "no_rotation") {
		t.Fatalf("text output missing outcome: %s", out.String())
	}
}

func TestRotate_ValidationNeverEchoesInputAndNeverCallsAgent(t *testing.T) {
	f := &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1}}
	sock := startRotateFakeAgent(t, f)
	const pasted = "s3cr3t VALUE=hunter2!"
	_, code, out, stderr := runRotateCLI(t, pasted, "--agent-socket", sock)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if strings.Contains(out+stderr, "hunter2") {
		t.Fatalf("rejected argument echoed: %q %q", out, stderr)
	}
	for _, args := range [][]string{{}, {"a", "b"}, {strings.Repeat("a", 256)}, {"db_password", "--timeout", "0s"}} {
		if _, code, _, _ := runRotateCLI(t, append(args, "--agent-socket", sock)...); code != 1 {
			t.Fatalf("args %v: exit %d, want 1", args, code)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) != 0 {
		t.Fatalf("agent was called for invalid input: %v", f.got)
	}
}

func TestRotate_JSONSchemaStable(t *testing.T) {
	f := &rotateFakeAgent{resp: api.ReconcileResponse{SecretsChecked: 1, SecretsRotated: 1}}
	sock := startRotateFakeAgent(t, f)
	t.Setenv("DSO_SOCKET_PATH", "")
	var out, errOut bytes.Buffer
	Run([]string{"rotate", "db_password", "--json", "--agent-socket", sock}, &out, &errOut)
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"secret", "outcome", "rotated", "secrets_checked", "duration_ms", "exit_code", "agent_socket"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing JSON key %q in %v", k, m)
		}
	}
}

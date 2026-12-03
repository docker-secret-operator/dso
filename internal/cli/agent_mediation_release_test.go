package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/resolver"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"github.com/docker/docker/client"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// execDocker is a fake Docker endpoint with one running container "c1" that has a tmpfs at the DSO mount. It
// records what is written through exec; execExit sets the exit status of every exec.
type execDocker struct {
	mu       sync.Mutex
	written  strings.Builder
	execs    int
	execExit int
	running  int // exec sessions still consuming input; like Docker, such an exec reports Running
}

func (d *execDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/containers/c1/json") || strings.HasSuffix(p, "/containers/full-c1/json"):
		_, _ = io.WriteString(w, `{"Id":"full-c1","State":{"Running":true,"Status":"running"},"HostConfig":{"Tmpfs":{"/run/secrets/dso":""}},"Config":{}}`)
	case strings.HasSuffix(p, "/containers/full-c1/exec"):
		d.mu.Lock()
		d.execs++
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"Id":"e1"}`)
	case strings.HasSuffix(p, "/exec/e1/start"):
		_, _ = io.Copy(io.Discard, r.Body)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		d.mu.Lock()
		d.running++
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			d.running--
			d.mu.Unlock()
		}()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		in, _ := io.ReadAll(buf)
		d.mu.Lock()
		d.written.Write(in)
		d.mu.Unlock()
	case strings.HasSuffix(p, "/exec/e1/json"):
		d.mu.Lock()
		defer d.mu.Unlock()
		running := "false"
		if d.running > 0 {
			running = "true"
		}
		_, _ = io.WriteString(w, `{"ID":"e1","Running":`+running+`,"ExitCode":`+string(rune('0'+d.execExit))+`}`)
	case strings.HasSuffix(p, "/_ping"):
		_, _ = io.WriteString(w, "OK")
	default:
		http.Error(w, `{"message":"no such object"}`, http.StatusNotFound)
	}
}

// runningTestAgent is a release-build agent boundary: disposable v2 state, the agent's own audit foundation
// and IPC server, and a fake Docker endpoint.
func runningTestAgent(t *testing.T, d *execDocker) (ledger string, stop func()) {
	t.Helper()
	return runningTestAgentWith(t, d, nil)
}

func runningTestAgentWith(t *testing.T, d *execDocker, configure func(*agent.AgentServer)) (ledger string, stop func()) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED without root: run in a root-mapped user namespace")
	}
	secretEnforced(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DSO_MASTER_KEY", "synthetic-test-master-key-not-real")
	t.Setenv("DOCKER_HOST", "")
	if err := vault.InitDefault(); err != nil {
		t.Fatal(err)
	}
	_, ledger = stateDir(t)
	if out, code := stateCmd(t, defaultAuditStateDeps(), "init", "--ledger", ledger, "--confirm-new-installation", "--schema-v2"); code != 0 {
		t.Fatal(code, out)
	}
	gate, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.43"))
	if err != nil {
		t.Fatal(err)
	}
	short, err := os.MkdirTemp("", "dsomed")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(short, "a.sock")
	ctx, cancel := context.WithCancel(context.Background())
	server, shutdown, err := agent.StartSocketServer(ctx, sock, nil, nil, zap.NewNop(), nil, gate.Mode)
	if err != nil {
		t.Fatal(err)
	}
	server.Docker = cli
	if configure != nil {
		configure(server)
	}
	t.Setenv("DSO_SOCKET_PATH", sock)
	var once sync.Once
	stop = func() {
		once.Do(func() {
			shutdown()
			cancel()
			srv.Close()
			teardown()
			audit.SetDurable(nil)
			_ = os.RemoveAll(short)
		})
	}
	t.Cleanup(stop)
	return ledger, stop
}

func ledgerLines(t *testing.T, p string) string {
	t.Helper()
	recs, err := audit.ReadVerified(p)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range recs {
		b.WriteString(r.Event + " " + r.Status + " " + r.Secret + " " + r.Container + "\n")
	}
	return b.String()
}

func TestSecretEnforced_ReleaseMediatedInject(t *testing.T) {
	for name, exit := range map[string]int{"delivered": 0, "failed write is uncertain": 1} {
		t.Run(name, func(t *testing.T) {
			d := &execDocker{execExit: exit}
			ledger, stop := runningTestAgent(t, d)
			agentClient, err := runningAgent()
			if err != nil || agentClient == nil {
				t.Fatal(err)
			}
			id, err := agentInject(agentClient, &api.InjectRequest{Container: "c1", Mount: "/run/secrets/dso", Name: "k", Value: "synthetic-injected"})
			_ = agentClient.Close()
			stop()
			got := ledgerLines(t, ledger)
			if id != "full-c1" || d.execs == 0 || !strings.Contains(got, "delivery_authorization authorized /run/secrets/dso/k full-c1") {
				t.Fatal(id, err, d.execs, got)
			}
			outcome := "delivery_outcome committed"
			if exit != 0 {
				outcome = "delivery_outcome unknown"
			}
			if (exit == 0) != (err == nil) || !strings.Contains(got, outcome) || strings.Contains(got, "synthetic-injected") {
				t.Fatal(err, got)
			}
			if exit != 0 && !strings.Contains(err.Error(), "may have partly happened") {
				t.Fatal(err)
			}
		})
	}
}

func TestSecretEnforced_ReleaseMediatedInjectRefusals(t *testing.T) {
	d := &execDocker{}
	_, _ = runningTestAgent(t, d)
	agentClient, err := runningAgent()
	if err != nil || agentClient == nil {
		t.Fatal(err)
	}
	defer func() { _ = agentClient.Close() }()
	for name, req := range map[string]api.InjectRequest{
		"unknown container": {Container: "other", Mount: "/run/secrets/dso", Name: "k", Value: "v"},
		"not a tmpfs":       {Container: "c1", Mount: "/etc", Name: "k", Value: "v"},
		"traversal":         {Container: "c1", Mount: "/run/secrets/dso", Name: "../k", Value: "v"},
		"empty value":       {Container: "c1", Mount: "/run/secrets/dso", Name: "k"},
	} {
		if _, err := agentInject(agentClient, &req); err == nil {
			t.Error(name, "accepted")
		}
	}
	if d.execs != 0 {
		t.Fatal("something was written")
	}
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	if requireAgentDocker() == nil {
		t.Fatal("another Docker endpoint was accepted")
	}
}

func TestSecretEnforced_ReleaseMediatedMigrate(t *testing.T) {
	ledger, stop := runningTestAgent(t, &execDocker{})
	dir := t.TempDir()
	copyFixture(t, "basic", dir)
	t.Chdir(dir)
	testDurableAuditPath = func() string { t.Fatal("standalone ownership was attempted"); return "" }
	t.Cleanup(func() { testDurableAuditPath = nil })
	var err error
	captureStdout(t, func() { err = runMigrate(migrateOptions{confirm: true, envFileFlag: ".env"}) })
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if got := ledgerLines(t, ledger); !strings.Contains(got, "vault:set") || !strings.Contains(got, "secret_outcome delivered") {
		t.Fatal(got)
	}
}

// Once an agent socket exists nothing falls back to standalone execution: not a stale socket, and not a
// refusing agent. Runs without root.
func TestSecretEnforced_NoStandaloneFallback(t *testing.T) {
	secretEnforced(t)
	t.Setenv("HOME", t.TempDir())
	short, err := os.MkdirTemp("", "dsonf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	dir := t.TempDir()
	copyFixture(t, "basic", dir)
	t.Chdir(dir)
	testDurableAuditPath = func() string { t.Fatal("standalone ownership was attempted"); return "" }
	t.Cleanup(func() { testDurableAuditPath = nil })

	t.Setenv("DSO_SOCKET_PATH", filepath.Join(short, "absent.sock"))
	if c, err := runningAgent(); c != nil || err != nil {
		t.Fatal("absent socket:", err)
	}
	stale := filepath.Join(short, "stale.sock")
	l, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	t.Setenv("DSO_SOCKET_PATH", stale)
	var merr error
	captureStdout(t, func() { merr = runMigrate(migrateOptions{confirm: true, envFileFlag: ".env"}) })
	if merr == nil || !strings.Contains(merr.Error(), "no standalone fallback") {
		t.Fatal(merr)
	}

	restricted := filepath.Join(short, "r.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, shutdown, err := agent.StartSocketServer(ctx, restricted, nil, nil, zap.NewNop(), nil,
		func() auditgate.Mode { return auditgate.ModeRestricted })
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	t.Setenv("DSO_SOCKET_PATH", restricted)
	captureStdout(t, func() { merr = runMigrate(migrateOptions{confirm: true, envFileFlag: ".env"}) })
	if merr == nil || !strings.Contains(merr.Error(), "restricted") {
		t.Fatal(merr)
	}
	c, err := runningAgent()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := agentInject(c, &api.InjectRequest{Container: "c1", Mount: "/run/secrets/dso", Name: "k", Value: "v"}); err == nil || !strings.Contains(err.Error(), "restricted") {
		t.Fatal(err)
	}
	for _, p := range []string{migratedComposeFilename, filepath.Join(os.Getenv("HOME"), ".dso", "vault.enc")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Error("created despite the refusal:", p)
		}
	}
}

// The two halves of a mediated local 'up': environment references are resolved through the agent with their
// destination recorded, and file secrets are delivered by the agent.
func TestSecretEnforced_ReleaseMediatedUpResolutionAndDelivery(t *testing.T) {
	d := &execDocker{}
	ledger, stop := runningTestAgent(t, d)
	c, err := runningAgent()
	if err != nil || c == nil {
		t.Fatal(err)
	}
	if resp, err := c.VaultSet("app", "db", "synthetic-up-value"); err != nil || resp.Error != "" {
		t.Fatal(err, resp)
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte("services:\n  web:\n    image: x\n    environment:\n      PW: dso://app/db\n"), &root); err != nil {
		t.Fatal(err)
	}
	_, seed, err := resolver.ResolveComposeFrom(context.Background(), nil, &root, agentSecrets(c), "app")
	if err != nil || len(seed.Services["web"].EnvSecrets) != 1 {
		t.Fatal(err)
	}
	if _, err := agentSecrets(c)("app", "absent", "compose:app/web/X"); err == nil {
		t.Fatal("an absent secret resolved")
	}
	ss := resolver.ServiceSecrets{FileSecrets: map[string]string{"/run/secrets/dso/f": "h"}}
	if err := agentDeliverer(c)(context.Background(), "app", "c1", ss, func(string) (string, bool) { return "synthetic-up-file", true }); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	stop()
	got := ledgerLines(t, ledger)
	for _, want := range []string{"db vault:get compose:app/web/PW", "delivery_outcome committed /run/secrets/dso/f full-c1"} {
		if !strings.Contains(got, want) {
			t.Fatal("missing", want, "in\n", got)
		}
	}
}

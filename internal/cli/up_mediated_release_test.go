package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/core"
	"github.com/docker/docker/client"
	"go.uber.org/zap"
)

const (
	upEnvValue  = "synthetic-up-env-value-51aa"
	upFileValue = "synthetic-up-file-value-77bc"
	upCompose   = "services:\n  web:\n    image: x\n    entrypoint: [\"/bin/app\"]\n    command: [\"serve\"]\n    environment:\n      PW: dso://app/db\n      CERT: dsofile://app/cert\n"
)

// composeDocker adds the event stream 'up' listens on: after started is closed it reports one container start.
type composeDocker struct {
	execDocker
	project string
	started chan struct{}
}

func (d *composeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/events"):
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-d.started:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Type": "container", "Action": "start", "Actor": map[string]any{
			"ID": "full-c1", "Attributes": map[string]string{"com.docker.compose.project": d.project, "com.docker.compose.service": "web"}}})
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		if strings.Contains(r.URL.Query().Get("filters"), "com.docker.compose.service") {
			_, _ = io.WriteString(w, `[{"Id":"full-c1"}]`)
			return
		}
		_, _ = io.WriteString(w, "[]")
	default:
		d.execDocker.ServeHTTP(w, r)
	}
}

type composeRun struct {
	mu    sync.Mutex
	runs  int
	stdin string
	args  []string
}

// mediatedUp is the whole local-mode command against a running agent: real CLI parsing, agent detection, IPC,
// authorization, resolution and delivery; only Docker and the Compose process are fakes.
func mediatedUp(t *testing.T, d *composeDocker, composeErr error, secrets map[string]string) (ledger string, run *composeRun, output string, stop func(), err error) {
	t.Helper()
	ledger, stop = runningTestAgentWith(t, &d.execDocker, nil)
	c, cerr := runningAgent()
	if cerr != nil || c == nil {
		t.Fatal(cerr)
	}
	for k, v := range secrets {
		if resp, serr := c.VaultSet("app", k, v); serr != nil || resp.Error != "" {
			t.Fatal(serr, resp)
		}
	}
	_ = c.Close()
	// the agent and 'up' share one fake endpoint that also serves events
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	dir := filepath.Join(t.TempDir(), "upproj")
	if merr := os.Mkdir(dir, 0o700); merr != nil {
		t.Fatal(merr)
	}
	t.Chdir(dir)
	if werr := os.WriteFile("docker-compose.yml", []byte(upCompose), 0o600); werr != nil {
		t.Fatal(werr)
	}
	d.project, d.started = "upproj", make(chan struct{})
	run = &composeRun{}
	oldClient, oldRun, oldWait := newLocalDockerClient, runComposeStdin, deliveryWait
	t.Cleanup(func() { newLocalDockerClient, runComposeStdin, deliveryWait = oldClient, oldRun, oldWait })
	deliveryWait = 10 * time.Second
	newLocalDockerClient = func() (*client.Client, error) {
		return client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.43"))
	}
	runComposeStdin = func(_ context.Context, stdin []byte, opts core.ComposeStdinOptions) error {
		run.mu.Lock()
		defer run.mu.Unlock()
		run.runs++
		run.stdin, run.args = string(stdin), opts.Args
		if composeErr != nil {
			return composeErr
		}
		close(d.started)
		return nil
	}
	output = captureStdout(t, func() {
		cmd := NewUpCmd()
		cmd.SetArgs([]string{"--mode=local", "-d"})
		cmd.SetOut(os.Stdout)
		cmd.SetErr(os.Stdout)
		err = cmd.Execute()
	})
	return ledger, run, output, stop, err
}

func assertNoSecretOnDisk(t *testing.T, roots ...string) {
	t.Helper()
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			b, _ := os.ReadFile(p) // #nosec G304 -- test directories
			if strings.Contains(string(b), upEnvValue) || strings.Contains(string(b), upFileValue) {
				t.Error("plaintext secret on disk:", p)
			}
			return nil
		})
	}
}

var bothSecrets = map[string]string{"db": upEnvValue, "cert": upFileValue}

func TestSecretEnforced_ReleaseMediatedUpEndToEnd(t *testing.T) {
	d := &composeDocker{}
	ledger, run, output, stop, err := mediatedUp(t, d, nil, bothSecrets)
	if err != nil || run.runs != 1 {
		t.Fatal(err, run.runs, output)
	}
	cwd, _ := os.Getwd()
	stop()
	// Compose receives the resolved environment on stdin only; the file value never goes through it.
	if !strings.Contains(run.stdin, upEnvValue) || strings.Contains(run.stdin, upFileValue) {
		t.Fatal("unexpected compose input")
	}
	d.mu.Lock()
	written := d.written.String()
	d.mu.Unlock()
	if written == "" {
		t.Fatal("no file was delivered")
	}
	got := ledgerLines(t, ledger)
	for _, want := range []string{"db vault:get compose:upproj/web/PW", "cert vault:get compose:upproj/web/CERT", "delivery_outcome committed"} {
		if !strings.Contains(got, want) {
			t.Fatal("missing", want, "in\n", got)
		}
	}
	for _, leak := range []string{upEnvValue, upFileValue} {
		if strings.Contains(output, leak) || strings.Contains(got, leak) || strings.Contains(strings.Join(run.args, " "), leak) {
			t.Fatal("secret leaked into output, ledger or arguments")
		}
	}
	assertNoSecretOnDisk(t, cwd, os.Getenv("HOME")+"/nonexistent", filepath.Dir(ledger))
}

func TestSecretEnforced_ReleaseMediatedUpFailures(t *testing.T) {
	t.Run("missing required secret", func(t *testing.T) {
		_, run, out, _, err := mediatedUp(t, &composeDocker{}, nil, map[string]string{"db": upEnvValue})
		if err == nil || run.runs != 0 || strings.Contains(out+err.Error(), upEnvValue) {
			t.Fatal(err, run.runs)
		}
	})
	t.Run("compose fails", func(t *testing.T) {
		d := &composeDocker{}
		ledger, _, _, stop, err := mediatedUp(t, d, errors.New("synthetic compose failure"), bothSecrets)
		stop()
		if err == nil || !strings.Contains(err.Error(), "docker compose failed") || d.execs != 0 ||
			strings.Contains(ledgerLines(t, ledger), "delivery_authorization") {
			t.Fatal(err, d.execs)
		}
	})
	t.Run("failed file delivery is an unknown outcome and fails up", func(t *testing.T) {
		d := &composeDocker{}
		d.execExit = 1
		ledger, run, out, stop, err := mediatedUp(t, d, nil, bothSecrets)
		stop()
		if err == nil || run.runs != 1 || !strings.Contains(err.Error(), "were not delivered") ||
			!strings.Contains(ledgerLines(t, ledger), "delivery_outcome unknown") || strings.Contains(out+err.Error(), upFileValue) {
			t.Fatal(err, run.runs)
		}
	})
}

func TestSecretEnforced_ReleaseMediatedUpRestrictedAgent(t *testing.T) {
	secretEnforced(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOCKER_HOST", "")
	short, err := os.MkdirTemp("", "dsoup")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	sock := filepath.Join(short, "r.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, shutdown, err := agent.StartSocketServer(ctx, sock, nil, nil, zap.NewNop(), nil, func() auditgate.Mode { return auditgate.ModeRestricted })
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	t.Setenv("DSO_SOCKET_PATH", sock)
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("docker-compose.yml", []byte(upCompose), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRun, oldClient := runComposeStdin, newLocalDockerClient
	t.Cleanup(func() { runComposeStdin, newLocalDockerClient = oldRun, oldClient })
	runComposeStdin = func(context.Context, []byte, core.ComposeStdinOptions) error {
		t.Fatal("compose ran for a refused command")
		return nil
	}
	testDurableAuditPath = func() string { t.Fatal("standalone ownership was attempted"); return "" }
	t.Cleanup(func() { testDurableAuditPath = nil })
	cmd := NewUpCmd()
	cmd.SetArgs([]string{"--mode=local", "-d"})
	var uerr error
	captureStdout(t, func() { uerr = cmd.Execute() })
	if uerr == nil || !strings.Contains(uerr.Error(), "restricted") {
		t.Fatal(uerr)
	}
}

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"go.uber.org/zap"
)

// Release-build acceptance (OD-D38). No build tag, no test bypass, no synthetic activation, nothing
// injected: the operator command creates the v2 state, the agent's own audit foundation opens it and the
// vault operations run over the real IPC socket. Initialization with activation is root-only, so run it as
// root on a disposable host or in a user namespace that maps the caller to root.
func TestSecretEnforced_ReleaseActivationAndAuthorizedVaultCommands(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED without root: run in a root-mapped user namespace")
	}
	secretEnforced(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DSO_MASTER_KEY", "synthetic-test-master-key-not-real")
	dir, ledgerPath := stateDir(t)
	if out, code := stateCmd(t, defaultAuditStateDeps(), "init", "--ledger", ledgerPath, "--confirm-new-installation", "--schema-v2"); code != 0 {
		t.Fatal(code, out)
	}
	if err := vault.InitDefault(); err != nil {
		t.Fatal(err)
	}
	gate, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: ledgerPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { audit.SetDurable(nil) }()
	if gate.Mode() != auditgate.ModeReadyFoundation {
		t.Fatal(gate.Mode())
	}
	short, err := os.MkdirTemp("", "dsorel")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(short) }()
	sock := filepath.Join(short, "a.sock")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, shutdown, err := agent.StartSocketServer(ctx, sock, nil, nil, zap.NewNop(), nil, gate.Mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DSO_SOCKET_PATH", sock)
	run := func(stdin string, args ...string) (string, error) {
		cmd := NewSecretCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := run("synthetic-release-value", "set", "app/db"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("", "get", "app/db", "--reveal"); err != nil || out != "synthetic-release-value" {
		t.Fatal(out, err)
	}
	if _, err := run("", "delete", "app/db", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("", "get", "app/db", "--reveal"); err == nil {
		t.Fatal("deleted secret still readable")
	}
	shutdown()
	teardown()
	recs, err := audit.ReadVerified(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	authorized := 0
	for _, r := range recs {
		if r.Event == audit.SecretAuthorizationEvent {
			authorized++
		}
	}
	info, err := audit.InspectState(ledgerPath)
	if err != nil || authorized != 4 || info.LifecycleState != "clean" || info.IncidentOpen {
		t.Fatal(authorized, info, err, dir)
	}
	if raw, _ := os.ReadFile(ledgerPath); bytes.Contains(raw, []byte("synthetic-release-value")) {
		t.Fatal("value in the ledger")
	}
}

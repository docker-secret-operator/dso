package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
)

const centralReleaseValue = "synthetic-central-release-value"

// syntheticCentral creates a disposable central store with two versions through the real commands.
func syntheticCentral(t *testing.T) config.CentralInstance {
	t.Helper()
	// Central mutations need a durable authorization (OD-D49): seeding uses a disposable activated ledger, and
	// activation needs (namespace-local) root.
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED without root: run in a root-mapped user namespace")
	}
	_, seedLedger := stateDir(t)
	if out, code := stateCmd(t, defaultAuditStateDeps(), "init", "--ledger", seedLedger, "--confirm-new-installation", "--schema-v2"); code != 0 {
		t.Fatal(code, out)
	}
	previous, previousPath := centralAuthority, testDurableAuditPath
	centralAuthority, testDurableAuditPath = realCentralAuthority, func() string { return seedLedger }
	defer func() { centralAuthority, testDurableAuditPath = previous, previousPath; audit.SetDurable(nil) }()
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	dir := securefstest.TempDir(t)
	db, key := filepath.Join(dir, "data", "c.db"), filepath.Join(dir, "keys", "root.key")
	run := func(stdin string, args ...string) {
		t.Helper()
		cmd := NewCentralCmd()
		cmd.SetIn(strings.NewReader(stdin))
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append(args, "--db", db, "--key-provider", "file", "--key-file", key))
		if err := cmd.Execute(); err != nil {
			t.Fatal(args, err, out.String())
		}
	}
	run("", "init")
	run("", "project", "create", "alpha")
	run("", "environment", "create", "alpha", "prod")
	run(centralReleaseValue, "secret", "create", "alpha", "prod", "db", "--value-stdin")
	run("second", "secret", "add-version", "alpha", "prod", "db", "--value-stdin")
	return config.CentralInstance{Database: db, KeyProvider: "file", KeyFile: key}
}

func centralCommand(args ...string) (string, error) {
	cmd := NewCentralCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&strings.Builder{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func mediatedCentralAgent(t *testing.T) (ledger string, server *agent.AgentServer, in config.CentralInstance, stop func()) {
	t.Helper()
	in = syntheticCentral(t)
	ledger, stop = runningTestAgentWith(t, &execDocker{}, func(s *agent.AgentServer) {
		s.Config = &config.Config{Central: config.CentralConfig{Instances: map[string]config.CentralInstance{"main": in}}}
		server = s
	})
	real := centralAuthority
	centralAuthority = func() (func(), error) { t.Fatal("standalone ownership was attempted"); return nil, nil }
	t.Cleanup(func() { centralAuthority = real })
	return ledger, server, in, stop
}

func TestSecretEnforced_ReleaseCentralThroughTheAgent(t *testing.T) {
	ledger, _, _, stop := mediatedCentralAgent(t)
	out, err := centralCommand("secret", "get", "alpha", "prod", "db", "--version", "1", "--reveal", "--instance", "main")
	if err != nil || strings.TrimRight(out, "\n") != centralReleaseValue {
		t.Fatal(err, out)
	}
	out, err = centralCommand("secret", "rollback", "alpha", "prod", "db", "1", "--instance", "main")
	if err != nil || !strings.Contains(out, "created version 3") {
		t.Fatal(err, out)
	}
	stop()
	got := ledgerLines(t, ledger)
	for _, want := range []string{"secret_outcome acquired db central:get v1", "secret_outcome delivered db central:rollback from v1"} {
		if !strings.Contains(got, want) {
			t.Fatal("missing", want, "in\n", got)
		}
	}
	if strings.Contains(got, centralReleaseValue) {
		t.Fatal("value in the ledger")
	}
}

func TestSecretEnforced_ReleaseCentralMediationRefusals(t *testing.T) {
	_, server, in, _ := mediatedCentralAgent(t)
	for name, args := range map[string][]string{
		"arbitrary database": {"secret", "get", "alpha", "prod", "db", "--reveal", "--instance", "main", "--db", in.Database},
		"arbitrary key":      {"secret", "get", "alpha", "prod", "db", "--reveal", "--instance", "main", "--key-file", in.KeyFile},
		"standalone flags":   {"secret", "rollback", "alpha", "prod", "db", "1", "--db", in.Database, "--key-provider", "file", "--key-file", in.KeyFile},
		"no instance":        {"secret", "get", "alpha", "prod", "db", "--reveal"},
		"unknown instance":   {"secret", "get", "alpha", "prod", "db", "--reveal", "--instance", "other"},
		"wrong project":      {"secret", "get", "beta", "prod", "db", "--reveal", "--instance", "main"},
		"wrong environment":  {"secret", "get", "alpha", "dev", "db", "--reveal", "--instance", "main"},
		"wrong secret":       {"secret", "get", "alpha", "prod", "none", "--reveal", "--instance", "main"},
		"wrong version":      {"secret", "rollback", "alpha", "prod", "db", "9", "--instance", "main"},
	} {
		out, err := centralCommand(args...)
		if err == nil || strings.Contains(out, centralReleaseValue) {
			t.Error(name, err, out)
		} else if strings.Contains(err.Error(), "outcome is unknown") {
			t.Error(name, "a certain refusal reported as unknown:", err)
		}
	}
	client, err := runningAgent()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	// a missing database is never created
	cfg := server.Config.Central.Instances["main"]
	missing := cfg
	missing.Database = cfg.Database + ".absent"
	server.Config.Central.Instances["main"] = missing
	resp, err := client.CentralGet(&api.CentralGetRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db"})
	if err != nil || !strings.Contains(resp.Error, "never created") {
		t.Fatal(err, resp)
	}
	if _, err := os.Stat(missing.Database); err == nil {
		t.Fatal("created")
	}
	server.Config.Central.Instances["main"] = cfg
	server.CentralRefusal = "untrusted"
	if resp, _ := client.CentralGet(&api.CentralGetRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db"}); resp.Value != nil || resp.Error == "" {
		t.Fatal(resp)
	}
	server.CentralRefusal = ""
	server.Config = &config.Config{}
	if resp, _ := client.CentralGet(&api.CentralGetRequest{Instance: "main"}); !strings.Contains(resp.Error, "no central store configured") {
		t.Fatal(resp)
	}
}

// Supported standalone use: no agent, exclusive ownership, the same authorization.
func TestSecretEnforced_ReleaseCentralStandalone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("UNVERIFIED without root: run in a root-mapped user namespace")
	}
	secretEnforced(t)
	in := syntheticCentral(t)
	_, ledger := stateDir(t)
	if out, code := stateCmd(t, defaultAuditStateDeps(), "init", "--ledger", ledger, "--confirm-new-installation", "--schema-v2"); code != 0 {
		t.Fatal(code, out)
	}
	testDurableAuditPath = func() string { return ledger }
	real := centralAuthority
	centralAuthority = realCentralAuthority
	t.Cleanup(func() { testDurableAuditPath = nil; centralAuthority = real; audit.SetDurable(nil) })
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	flags := []string{"--db", in.Database, "--key-provider", "file", "--key-file", in.KeyFile}
	out, err := centralCommand(append([]string{"secret", "get", "alpha", "prod", "db", "--version", "1", "--reveal"}, flags...)...)
	if err != nil || strings.TrimRight(out, "\n") != centralReleaseValue {
		t.Fatal(err, out)
	}
	audit.SetDurable(nil)
	if out, err = centralCommand(append([]string{"secret", "rollback", "alpha", "prod", "db", "1"}, flags...)...); err != nil {
		t.Fatal(err, out)
	}
	audit.SetDurable(nil)
	if got := ledgerLines(t, ledger); !strings.Contains(got, "central:rollback from v1") {
		t.Fatal(got)
	}
}

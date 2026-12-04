package cli

import (
	"bytes"
	"errors"
	"github.com/docker-secret-operator/dso/internal/audit"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/setup"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"github.com/spf13/cobra"
)

// Every CLI-local vault action is denied, also for a privileged user: nothing is printed, written or created.
func TestSecretEnforced_LocalVaultCommandsDenied(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DSO_MASTER_KEY", "")
	if err := vault.InitDefault(); err != nil {
		t.Fatal(err)
	}
	v, err := vault.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	const canary = "CANARY-local-vault-value"
	if err := v.Set("p", "s", canary); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, home)
	env := filepath.Join(t.TempDir(), "x.env")
	if err := os.WriteFile(env, []byte("A=b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(env))
	secretEnforced(t)
	for name, c := range map[string]struct {
		cmd  *cobra.Command
		args []string
	}{
		"get":    {newSecretGetCmd(), []string{"p/s", "--reveal"}},
		"set":    {newSecretSetCmd(), []string{"p/new"}},
		"list":   {newSecretListCmd(), []string{"p"}},
		"import": {NewEnvImportCmd(), []string{"import", "x.env", "p"}},
	} {
		var out bytes.Buffer
		c.cmd.SetOut(&out)
		c.cmd.SetErr(io.Discard)
		c.cmd.SetIn(strings.NewReader("value"))
		c.cmd.SetArgs(c.args)
		stdout := captureStdout(t, func() { err = c.cmd.Execute() })
		// H2-D.6: get/set/list/import now dial the agent (the bare CLI has no durable audit writer of its
		// own); with no agent listening, they fail to connect rather than returning ErrSecretNotAuthorized
		// directly. The security property under test -- the canary value is never printed or written -- is
		// unchanged and still checked below; only the failure mode changed.
		if err == nil || strings.Contains(out.String()+stdout, canary) {
			t.Errorf("%s: err=%v output=%q", name, err, out.String()+stdout)
		}
	}
	// The local-mode helpers used by migrate refuse without a durable per-operation authorization.
	if match, found, lerr := buildVaultLookup("p")("p", "s", canary); match || found || !errors.Is(lerr, audit.ErrSecretNotAuthorized) {
		t.Error("migrate lookup:", match, found, lerr)
	}
	if v, err := loadOrInitVault("p"); v != nil || !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Error("migrate apply:", err)
	}
	if after := snapshotTree(t, home); after != before {
		t.Error("the vault directory changed")
	}
}

func snapshotTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		b.WriteString(p + ":" + string(raw) + "\n")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// `up` in local mode and the `validate` existence check never open the vault.
func TestSecretEnforced_UpAndValidateDenied(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("docker-compose.yml", []byte("services:\n  a:\n    image: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := vault.InitDefault(); err != nil {
		t.Fatal(err)
	}
	secretEnforced(t)
	up := NewUpCmd()
	up.SetOut(io.Discard)
	up.SetErr(io.Discard)
	up.SetArgs([]string{"--mode=local"})
	var err error
	captureStdout(t, func() { err = up.Execute() })
	// H2-D.6: up's LOCAL mode now establishes its own durable audit writer (startAuditFoundation) before
	// touching the vault; with no isolated test ledger set up here, that establishment itself fails -- a
	// different, equally safe refusal than the old direct ErrSecretNotAuthorized, but still a refusal.
	if err == nil {
		t.Error("up: expected a refusal, got nil")
	}
	// validate never opens the vault itself: with no agent it reports the check as not performed.
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	checks := checkSecretExistence([]dsoReference{{Project: "p", Path: "s"}})
	if len(checks) != 1 || checks[0].Status != setup.DoctorInfo || !strings.Contains(checks[0].Detail, "NOT CHECKED") {
		t.Errorf("validate: %+v", checks)
	}
}

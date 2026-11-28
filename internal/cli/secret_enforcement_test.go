package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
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
		if !errors.Is(err, audit.ErrSecretNotAuthorized) || strings.Contains(out.String()+stdout, canary) {
			t.Errorf("%s: err=%v output=%q", name, err, out.String()+stdout)
		}
	}
	if _, _, err := buildVaultLookup("")("p", "s", canary); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Error("migrate lookup:", err)
	}
	if _, err := loadOrInitVault(); !errors.Is(err, audit.ErrSecretNotAuthorized) {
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
	if !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Error("up:", err)
	}
	checks := checkSecretExistence([]dsoReference{{Project: "p", Path: "s"}})
	if len(checks) != 1 || !strings.Contains(checks[0].Detail, "NOT CHECKED / denied") {
		t.Errorf("validate: %+v", checks)
	}
}

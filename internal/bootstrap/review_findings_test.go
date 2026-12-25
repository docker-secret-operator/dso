package bootstrap

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTool puts an executable shell script called name first on PATH and
// returns the file it logs its arguments to.
func fakeTool(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> '" + log + "'\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// A hostile working directory must never be compiled into the plugin directory.
func TestPluginInstallNeverBuildsFromWorkingDirectory(t *testing.T) {
	calls := fakeTool(t, "go", "exit 0")
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "cmd", "plugins", "dso-provider-vault"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	err := NewProviderPluginInstaller(nopLogger{}, false).buildAndInstallPlugin(context.Background(), "vault", t.TempDir())
	if err == nil {
		t.Error("missing plugin must be reported")
	}
	if got, _ := os.ReadFile(calls); len(got) != 0 {
		t.Errorf("go was run from the working directory: %s", got)
	}
}

// A manifest that disagrees with the installed binary must not be re-recorded.
func TestPluginInstallKeepsDisagreeingManifest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("would use the system plugin directory")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".dso", "plugins")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := "dso-provider-vault=" + strings.Repeat("0", 64) + "\n"
	for name, content := range map[string]string{"dso-provider-vault": "tampered", "hashes.txt": manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	err := NewProviderPluginInstaller(nopLogger{}, false).InstallProviderPlugins(context.Background(), []string{"vault"})
	if err == nil {
		t.Error("expected a manifest mismatch error")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "hashes.txt")); string(got) != manifest {
		t.Errorf("manifest was rewritten:\n%s", got)
	}
}

// DSO does not expand ${VAR}, so bootstrap must not generate one.
func TestGeneratedVaultConfigHasNoUnexpandedToken(t *testing.T) {
	t.Setenv("VAULT_TOKEN", "hvs.must-not-be-written")
	opts := &BootstrapOptions{Provider: ProviderVault, VaultAddress: "https://vault.example:8200"}
	logger := nopLogger{}
	agentYAML, err := NewAgentBootstrapper(logger, opts).GetBootstrapYAML(context.Background(),
		&BootstrapOptions{Provider: ProviderVault, VaultAddress: opts.VaultAddress, CloudInfo: &CloudProviderInfo{}})
	if err != nil {
		t.Fatal(err)
	}
	localYAML, err := NewLocalBootstrapper(logger, opts).GetBootstrapYAML(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for mode, y := range map[string]string{"agent": agentYAML, "local": localYAML} {
		if strings.Contains(y, "${") || strings.Contains(y, "hvs.must-not-be-written") {
			t.Errorf("%s config:\n%s", mode, y)
		}
		if strings.Contains(y, "token:") {
			t.Errorf("%s config carries a token; the plugin reads VAULT_TOKEN:\n%s", mode, y)
		}
	}
}

// Rollback must put the service back the way it was, not always off.
func TestServiceRollbackRestoresPriorState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		prior bool // enabled and active before bootstrap
	}{{"was running", true}, {"was off", false}} {
		t.Run(tc.name, func(t *testing.T) {
			exit := "1"
			if tc.prior {
				exit = "0"
			}
			calls := fakeTool(t, "systemctl", "case $1 in is-enabled|is-active) exit "+exit+";; esac")
			logger := nopLogger{}
			ops := NewBootstrapOperations(logger, nil, NewSystemdManager(logger, false), nil)

			ctx := context.Background()
			tx := NewTransactionExecutor(logger)
			tx.AddOperation(ops.EnableServiceOp())
			tx.AddOperation(ops.StartServiceOp())
			tx.AddOperation(NewSimpleOperation("fail", func(context.Context) error { return os.ErrInvalid }),
				func(context.Context) error { return nil })
			if err := tx.Execute(ctx); err == nil {
				t.Fatal("expected failure")
			}

			got, _ := os.ReadFile(calls)
			for _, verb := range []string{"stop ", "disable "} {
				if undone := strings.Contains(string(got), verb); undone == tc.prior {
					t.Errorf("%q called=%v, calls:\n%s", verb, undone, got)
				}
			}
		})
	}
}

// Under sudo the process user is root; --enable-nonroot means SUDO_USER.
func TestNonRootAccessUsesSudoUser(t *testing.T) {
	me, err := user.Current()
	if err != nil || me.Uid == "0" {
		t.Skip("needs a non-root account")
	}
	orig := lookupUserByName
	lookupUserByName = func(string) (*user.User, error) { return me, nil }
	t.Cleanup(func() { lookupUserByName = orig })
	calls := fakeTool(t, "usermod", "exit 0")
	ab := NewAgentBootstrapper(nopLogger{}, &BootstrapOptions{})

	ab.nonRootAccess(true, 0, me.Username)
	if got, _ := os.ReadFile(calls); !strings.Contains(string(got), "-aG dso "+me.Username) {
		t.Errorf("sudo user not added to dso group, calls: %q", got)
	}

	for _, sudoUser := range []string{"", "root"} {
		lookupUserByName = func(string) (*user.User, error) { return &user.User{Uid: "0", Username: "root"}, nil }
		if got := ab.nonRootAccess(true, 0, sudoUser); len(got) != 1 || !strings.Contains(got[0], "did nothing") {
			t.Errorf("SUDO_USER=%q: expected an explicit notice, got %q", sudoUser, got)
		}
	}
}

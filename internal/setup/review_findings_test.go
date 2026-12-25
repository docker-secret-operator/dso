package setup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

// Groups must be created before anything is chowned to them.
func TestApply_GroupsRunBeforeDirectories(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "etc-dso")
	_, err := newApplier(&Emitter{}).Apply(context.Background(), &InstallPlan{
		Directories: []DirectoryChange{{ID: "DIR-001", Path: dir, Mode: 0o700, Operation: "create"}},
		// An unknown operation fails without running groupadd.
		Groups: []GroupChange{{ID: "GROUP-001", Name: "dso-test-absent", Operation: "bogus"}},
	})
	if err == nil {
		t.Fatal("want group failure")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory was created before the group step: %v", err)
	}
}

func TestPlanner_GeneratedConfigIsAcceptedByLoader(t *testing.T) {
	for _, mode := range []SetupMode{ModeLocal, ModeAgent} {
		for _, provider := range []string{"", "local", "aws", "vault", "azure"} {
			env := healthyLocalEnv()
			plan, err := newPlanner().Plan(context.Background(), env, nil, SetupOptions{Mode: mode, Provider: provider})
			if err != nil {
				t.Fatalf("%s/%q: %v", mode, provider, err)
			}
			if _, err := dsoConfig.ParseAndValidate([]byte(plan.ConfigYAML)); err != nil {
				t.Errorf("%s/%q: loader rejects generated config: %v\n%s", mode, provider, err, plan.ConfigYAML)
			}
		}
	}
	env := healthyLocalEnv()
	if _, err := newPlanner().Plan(context.Background(), env, nil, SetupOptions{Mode: ModeLocal, Provider: "nope"}); err == nil {
		t.Error("want error for a provider the loader rejects")
	}
}

func TestSetup_UserConfigDetectedAlongsideSystemConfig(t *testing.T) {
	home := t.TempDir()
	userConfig := filepath.Join(home, ".dso", "dso.yaml")
	cfg := noopDetectorConfig()
	cfg.Getenv = func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	cfg.Stat = func(p string) (os.FileInfo, error) {
		if p == dsoSystemConfig || p == userConfig {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	env := healthyLocalEnv()
	env.User = UserInfo{Username: "u", HomeDir: home}
	env.ExistingDSO, _ = detectExistingDSO(cfg)
	opts := SetupOptions{Mode: ModeLocal}
	vr := &ValidationResult{Issues: validateExisting(*env, opts)}
	if _, err := newPlanner().Plan(context.Background(), env, vr, opts); err == nil {
		t.Fatal("planned to overwrite the user config without --replace-config")
	}
}

func TestServiceCheck_014_UsesInstalledBinaryName(t *testing.T) {
	sc := newServiceChecks()
	sc.lookupBinary = func(name string) (string, error) {
		if name == "dso" { // what scripts/install.sh links
			return "/usr/local/bin/dso", nil
		}
		return "", exec.ErrNotFound
	}
	assertPass(t, sc.checkAgentBinary())
}

func TestPlanner_ExistingServiceUnit_NeedsConsentAndBackup(t *testing.T) {
	env := healthyLocalEnv()
	env.ExistingDSO = ExistingDSOInfo{Installed: true, ServiceInstalled: true}
	if _, err := newPlanner().Plan(context.Background(), env, nil, SetupOptions{Mode: ModeAgent}); err == nil {
		t.Fatal("planned to overwrite the existing unit without consent")
	}
	plan, err := newPlanner().Plan(context.Background(), env, nil, SetupOptions{Mode: ModeAgent, ReplaceExistingConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		if f.Path == dsoServicePath && !f.BackupExisting {
			t.Error("unit replaced without backup")
		}
	}
}

func TestRuntimeCheck_012_UnsafeDirectoryFails(t *testing.T) {
	base := t.TempDir()
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{open, link} {
		assertFail(t, newRuntimeChecks(dir).checkRuntimeDir())
	}
}

type ownedFileInfo struct {
	fakeFileInfo
	uid uint32
}

func (f *ownedFileInfo) Sys() any { return &syscall.Stat_t{Uid: f.uid} }

func TestConfigCheck_009_ForeignOwnerFails(t *testing.T) {
	cc := newConfigurationChecks("/etc/dso/dso.yaml")
	cc.stat = func(string) (os.FileInfo, error) {
		return &ownedFileInfo{fakeFileInfo{mode: 0o640}, 54321}, nil
	}
	assertFail(t, cc.checkConfigMode())
}

func TestSetup_EnableNonRootWithoutInvokingUserIsRefused(t *testing.T) {
	env := healthyLocalEnv()
	env.User = UserInfo{Username: "root", IsRoot: true}
	if _, err := newPlanner().Plan(context.Background(), env, nil, SetupOptions{Mode: ModeAgent, NonRoot: true}); err == nil {
		t.Fatal("--enable-nonroot silently added nobody")
	}
}

func TestProviderCheck_010_LoaderTypesRecognised(t *testing.T) {
	for _, typ := range dsoConfig.ValidProviderTypes() {
		assertPass(t, newProviderChecks(typ).checkProviderKnown())
	}
}

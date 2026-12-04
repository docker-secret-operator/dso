package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePlugin(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func sumOf(content string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
}

func setupOpts(dir string, providers ...string) pluginSetupOptions {
	return pluginSetupOptions{Providers: providers, PluginDir: dir, ManifestPath: filepath.Join(dir, "hashes.txt")}
}

func TestRunSystemSetupWritesManifestForInstalledPlugins(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "aws-binary", 0755)
	writePlugin(t, dir, "dso-provider-vault", "vault-binary", 0755)
	writePlugin(t, dir, "README", "not a plugin", 0644)

	var out bytes.Buffer
	if err := runSystemSetup(&out, setupOpts(dir, "aws")); err != nil {
		t.Fatalf("unexpected error: %v\n%s", err, out.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "hashes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	m := string(data)
	// Every installed plugin is covered, so other providers keep loading.
	for _, want := range []string{"dso-provider-aws=" + sumOf("aws-binary"), "dso-provider-vault=" + sumOf("vault-binary")} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest missing %q:\n%s", want, m)
		}
	}
	if strings.Contains(m, "README") {
		t.Errorf("manifest includes a non-plugin file:\n%s", m)
	}
	// The manifest must parse with the loader's format.
	entries, err := readPluginManifest(filepath.Join(dir, "hashes.txt"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("readPluginManifest = %v, %v", entries, err)
	}
	if !strings.Contains(out.String(), "does not verify where they came from") {
		t.Errorf("output does not state the trust limitation:\n%s", out.String())
	}
}

func TestRunSystemSetupMissingPluginChangesNothingAndNeverBuilds(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "aws-binary", 0755)
	// Run from a directory that looks like a source checkout: the old code
	// would have invoked `go build` here.
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "cmd", "plugins", "dso-provider-azure"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(src)
	t.Setenv("PATH", "") // no go toolchain reachable

	var out bytes.Buffer
	err := runSystemSetup(&out, setupOpts(dir, "aws", "azure"))
	if err == nil {
		t.Fatal("expected an error for a missing plugin")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "hashes.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("manifest written despite a missing plugin: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "dso-provider-azure")); !os.IsNotExist(statErr) {
		t.Fatal("a plugin binary was created; setup must not build plugins")
	}
	s := out.String()
	for _, want := range []string{"dso-provider-azure: not installed", "scripts/install.sh", "Nothing was changed"} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
}

func TestRunSystemSetupRejectsInvalidPluginFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"not executable": func(t *testing.T, dir string) { writePlugin(t, dir, "dso-provider-aws", "x", 0644) },
		"symlink": func(t *testing.T, dir string) {
			target := writePlugin(t, t.TempDir(), "real", "x", 0755)
			if err := os.Symlink(target, filepath.Join(dir, "dso-provider-aws")); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "dso-provider-aws"), 0755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, prep := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			prep(t, dir)
			if err := runSystemSetup(&bytes.Buffer{}, setupOpts(dir, "aws")); err == nil {
				t.Fatal("expected refusal")
			}
			if _, err := os.Stat(filepath.Join(dir, "hashes.txt")); !os.IsNotExist(err) {
				t.Fatal("manifest written for an invalid plugin")
			}
		})
	}
}

func TestRunSystemSetupRefusesHashMismatchUnlessReplace(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "new-binary", 0755)
	manifest := filepath.Join(dir, "hashes.txt")
	old := "dso-provider-aws=" + sumOf("old-binary") + "\n"
	if err := os.WriteFile(manifest, []byte(old), 0644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runSystemSetup(&out, setupOpts(dir, "aws"))
	if err == nil || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("expected mismatch refusal, got %v", err)
	}
	if data, _ := os.ReadFile(manifest); string(data) != old {
		t.Fatalf("manifest changed despite refusal:\n%s", data)
	}
	if !strings.Contains(out.String(), "--replace-manifest") {
		t.Errorf("output does not explain the override:\n%s", out.String())
	}

	opts := setupOpts(dir, "aws")
	opts.ReplaceManifest = true
	if err := runSystemSetup(&bytes.Buffer{}, opts); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if data, _ := os.ReadFile(manifest); !strings.Contains(string(data), sumOf("new-binary")) {
		t.Fatalf("manifest not replaced:\n%s", data)
	}
}

func TestRunSystemSetupMatchingManifestIsAccepted(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "bin", 0755)
	if err := os.WriteFile(filepath.Join(dir, "hashes.txt"), []byte("# c\ndso-provider-aws="+sumOf("bin")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runSystemSetup(&bytes.Buffer{}, setupOpts(dir, "aws")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunSystemSetupDuplicateManifestEntryRefused(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "bin", 0755)
	dup := "dso-provider-aws=" + sumOf("bin") + "\ndso-provider-aws=" + sumOf("bin") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "hashes.txt"), []byte(dup), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runSystemSetup(&bytes.Buffer{}, setupOpts(dir, "aws")); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate refusal, got %v", err)
	}
}

func TestRunSystemSetupDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-aws", "bin", 0755)
	opts := setupOpts(dir, "aws")
	opts.DryRun = true
	var out bytes.Buffer
	if err := runSystemSetup(&out, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hashes.txt")); !os.IsNotExist(err) {
		t.Fatal("dry run wrote the manifest")
	}
	if !strings.Contains(out.String(), "dso-provider-aws="+sumOf("bin")) {
		t.Errorf("dry run output missing the entry:\n%s", out.String())
	}
}

func TestRunSystemSetupProviderValidation(t *testing.T) {
	dir := t.TempDir()
	if err := runSystemSetup(&bytes.Buffer{}, setupOpts(dir)); err == nil || !strings.Contains(err.Error(), "no providers") {
		t.Fatalf("want no-providers error, got %v", err)
	}
	if err := runSystemSetup(&bytes.Buffer{}, setupOpts(dir, "aws", "../../etc")); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("want unknown-provider error, got %v", err)
	}
	got, err := normalizeSetupProviders([]string{" AWS ", "aws", "vault"})
	if err != nil || strings.Join(got, ",") != "aws,vault" {
		t.Fatalf("normalize = %v, %v", got, err)
	}
}

func TestSystemSetupPathResolutionMatchesLoader(t *testing.T) {
	t.Setenv("DSO_PLUGIN_DIR", "")
	t.Setenv("DSO_PLUGIN_HASH_MANIFEST", "")
	if got := resolveProviderPluginDir(); got != "/usr/local/lib/dso/plugins" {
		t.Fatalf("default plugin dir = %q", got)
	}
	if got := resolvePluginManifestPath("/x"); got != filepath.Join("/x", "hashes.txt") {
		t.Fatalf("default manifest = %q", got)
	}
	t.Setenv("DSO_PLUGIN_DIR", "/var/lib/dso/plugins/")
	t.Setenv("DSO_PLUGIN_HASH_MANIFEST", "/etc/dso/hashes.txt")
	if got := resolveProviderPluginDir(); got != "/var/lib/dso/plugins" {
		t.Fatalf("env plugin dir = %q", got)
	}
	if got := resolvePluginManifestPath("/x"); got != "/etc/dso/hashes.txt" {
		t.Fatalf("env manifest = %q", got)
	}
}

func TestSystemSetupCmdEndToEndWithTempPluginDir(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "dso-provider-vault", "vault", 0755)
	t.Setenv("DSO_PLUGIN_DIR", dir)
	t.Setenv("DSO_PLUGIN_HASH_MANIFEST", "")

	cmd := newSystemSetupCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--provider", "vault"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "hashes.txt")); err != nil {
		t.Fatalf("manifest not written: %v", err)
	}
}

func TestSystemDoctorIsDeprecatedAliasOfDoctor(t *testing.T) {
	sys := newSystemDoctorCmd()
	top := NewDoctorCmd()
	if sys.Use != top.Use {
		t.Fatalf("use = %q, want %q", sys.Use, top.Use)
	}
	for _, f := range []string{"json", "level", "central-db", "central-key-file", "central-key-provider"} {
		if sys.Flags().Lookup(f) == nil {
			t.Errorf("alias lost flag --%s", f)
		}
	}
	if !strings.Contains(strings.ToLower(sys.Short), "deprecated") || sys.PreRun == nil {
		t.Fatalf("alias not marked deprecated: %q", sys.Short)
	}
	var stdout, stderr bytes.Buffer
	sys.SetOut(&stdout)
	sys.SetErr(&stderr)
	sys.PreRun(sys, nil)
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "use 'dso doctor'") {
		t.Fatalf("notice must go to stderr only: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

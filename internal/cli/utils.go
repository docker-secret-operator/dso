package cli

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

// sortedKeys returns the keys of a map sorted alphabetically
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// checkPath checks if a path exists and returns a status symbol and error
func checkPath(path string) (string, string) {
	if _, err := os.Stat(path); err == nil {
		return "✓", "exists"
	}
	return "❌ ", "not found"
}

// validateChecksum checks if a file matches the expected hash
func validateChecksum(filepath, expectedHash string) error {
	// #nosec G304 -- local CLI installer helper operating on a locally-resolved
	// build/install path, run with the invoking operator's own OS permissions
	file, err := os.Open(filepath)
	if err != nil {
		return fmt.Errorf("cannot open file: %w", err)
	}
	defer func() { _ = file.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return fmt.Errorf("cannot read file: %w", err)
	}

	actualHash := fmt.Sprintf("%x", h.Sum(nil))
	if actualHash != expectedHash {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expectedHash, actualHash)
	}

	return nil
}

// copyFile copies a file from src to dst
func copyFile(src, dst string) error {
	// #nosec G304 -- local CLI installer helper operating on locally-resolved
	// build/install paths, run with the invoking operator's own OS permissions
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()

	destination, err := os.Create(dst) // #nosec G304 -- see comment above
	if err != nil {
		return err
	}
	defer func() { _ = destination.Close() }()

	if _, err := io.Copy(destination, source); err != nil {
		return err
	}

	return nil
}

// isTerminal checks if stdout is a terminal
func isTerminal() bool {
	// Simple check - can be made more sophisticated
	return os.Getenv("TERM") != ""
}

// validateProviders validates a comma-separated list of providers
func validateProviders(providers string) ([]string, error) {
	if providers == "" {
		return []string{"local"}, nil
	}

	validProviders := map[string]bool{
		"local": true,
		"vault": true,
		"aws":   true,
		"azure": true,
	}

	providerList := strings.Split(providers, ",")
	for _, p := range providerList {
		p = strings.TrimSpace(p)
		if !validProviders[p] {
			return nil, fmt.Errorf("invalid provider: %s", p)
		}
	}

	return providerList, nil
}

// resolveProviders resolves the providers to use, with defaults
func resolveProviders(providers string) ([]string, error) {
	if providers == "" {
		return []string{"local"}, nil
	}
	return validateProviders(providers)
}

// releaseInstallerCommand is the supported way to install DSO and its
// provider plugins from a signed release (see README.md). The installer
// authenticates the release checksum manifest and verifies the archive before
// installing anything, which `system setup` cannot do itself.
const releaseInstallerCommand = "curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | sudo bash"

// defaultProviderPluginDir is where pkg/provider.LoadProvider looks for
// plugins when DSO_PLUGIN_DIR is unset (and one of the only directories its
// path allowlist accepts).
const defaultProviderPluginDir = "/usr/local/lib/dso/plugins"

// knownSetupProviders are the external provider plugins DSO releases ship.
var knownSetupProviders = map[string]bool{"aws": true, "azure": true, "vault": true, "huawei": true}

func newSystemSetupCmd() *cobra.Command {
	var (
		providers       []string
		dryRun          bool
		replaceManifest bool
	)

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Verify installed provider plugins and record their hash manifest",
		Long: `Verify that the requested provider plugins are installed where the agent
loads them from, and record their SHA-256 hashes in the plugin hash manifest
that the agent requires before it launches a plugin.

This command does NOT download or build plugins and needs no Go toolchain or
source checkout. Provider plugins ship in the signed DSO release archive and
are installed by the release installer, which verifies the signed checksum
manifest before installing:

  ` + releaseInstallerCommand + `

Plugin directory: $DSO_PLUGIN_DIR, or ` + defaultProviderPluginDir + `.
Manifest:         $DSO_PLUGIN_HASH_MANIFEST, or <plugin directory>/hashes.txt.

The manifest records the binaries currently on disk; it pins them, it does not
prove where they came from. If the manifest already lists a plugin with a
different hash (for example after reinstalling a newer release), the command
refuses unless --replace-manifest is given.

Exit status: 0 when every requested plugin is installed and the manifest is
written (or, with --dry-run, would be); 1 otherwise. Nothing is written when a
requested plugin is missing or invalid.

Examples:
  sudo docker dso system setup --provider aws
  sudo docker dso system setup --provider aws --provider vault --dry-run
  sudo docker dso system setup --provider aws --replace-manifest`,
		RunE: func(cmd *cobra.Command, args []string) error {
			pluginDir := resolveProviderPluginDir()
			return runSystemSetup(cmd.OutOrStdout(), pluginSetupOptions{
				Providers:       providers,
				PluginDir:       pluginDir,
				ManifestPath:    resolvePluginManifestPath(pluginDir),
				DryRun:          dryRun,
				ReplaceManifest: replaceManifest,
			})
		},
	}

	cmd.Flags().StringSliceVar(&providers, "provider", []string{},
		"Provider plugin(s) to verify: aws, azure, vault, huawei (repeatable or comma-separated)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be recorded without writing the manifest")
	cmd.Flags().BoolVar(&replaceManifest, "replace-manifest", false,
		"Overwrite manifest entries whose recorded hash differs from the installed binary")

	return cmd
}

func newSystemDoctorCmd() *cobra.Command {
	// Kept as an alias so existing scripts keep working: behaviour, flags and
	// output are exactly those of the top-level `doctor` command. The notice
	// goes to stderr so --json output on stdout stays parseable.
	cmd := NewDoctorCmd()
	cmd.Short = "Deprecated alias of 'dso doctor'"
	cmd.Long = "Deprecated: use 'docker dso doctor'. This alias runs exactly the same checks.\n\n" + cmd.Long
	cmd.PreRun = func(c *cobra.Command, _ []string) {
		_, _ = fmt.Fprintln(c.ErrOrStderr(), "Note: 'docker dso system doctor' is deprecated; use 'dso doctor' (identical checks).")
	}
	return cmd
}

// resolveProviderPluginDir mirrors pkg/provider.LoadProvider's lookup.
func resolveProviderPluginDir() string {
	if d := strings.TrimSpace(os.Getenv("DSO_PLUGIN_DIR")); d != "" {
		return filepath.Clean(d)
	}
	return defaultProviderPluginDir
}

// resolvePluginManifestPath mirrors pkg/provider's manifest lookup.
func resolvePluginManifestPath(pluginDir string) string {
	if p := strings.TrimSpace(os.Getenv("DSO_PLUGIN_HASH_MANIFEST")); p != "" {
		return p
	}
	return filepath.Join(pluginDir, "hashes.txt")
}

type pluginSetupOptions struct {
	Providers       []string
	PluginDir       string
	ManifestPath    string
	DryRun          bool
	ReplaceManifest bool
}

// runSystemSetup verifies the requested plugins are installed and writes the
// hash manifest covering every dso-provider-* binary in the plugin directory.
func runSystemSetup(w io.Writer, opts pluginSetupOptions) error {
	requested, err := normalizeSetupProviders(opts.Providers)
	if err != nil {
		return err
	}

	var problems []string
	for _, p := range requested {
		name := "dso-provider-" + p
		if perr := checkInstalledPlugin(filepath.Join(opts.PluginDir, name)); perr != nil {
			problems = append(problems, fmt.Sprintf("  ✗ %s: %v", name, perr))
			continue
		}
		_, _ = fmt.Fprintf(w, "  ✓ %s installed in %s\n", name, opts.PluginDir)
	}
	if len(problems) > 0 {
		_, _ = fmt.Fprintln(w, strings.Join(problems, "\n"))
		_, _ = fmt.Fprintf(w, "\nNothing was changed. Provider plugins ship in the signed DSO release archive.\n"+
			"Install or repair them with the release installer (it verifies the signed checksum first):\n"+
			"  %s\n"+
			"Developers working from a source checkout can build one instead, for example:\n"+
			"  go build -o %s/dso-provider-<name> ./cmd/plugins/dso-provider-<name>\n"+
			"Then re-run this command.\n", releaseInstallerCommand, opts.PluginDir)
		return fmt.Errorf("%d requested provider plugin(s) missing or invalid in %s", len(problems), opts.PluginDir)
	}

	current, err := hashInstalledPlugins(opts.PluginDir)
	if err != nil {
		return err
	}
	existing, err := readPluginManifest(opts.ManifestPath)
	if err != nil {
		return err
	}
	var mismatched []string
	for _, name := range sortedKeys(current) {
		if old, ok := existing[name]; ok && old != current[name] {
			mismatched = append(mismatched, fmt.Sprintf("  %s: manifest=%s installed=%s", name, old, current[name]))
		}
	}
	if len(mismatched) > 0 && !opts.ReplaceManifest {
		_, _ = fmt.Fprintf(w, "\nThe manifest %s records different hashes for installed plugins:\n%s\n"+
			"Nothing was changed. If you reinstalled these plugins from a verified release, re-run with\n"+
			"--replace-manifest. Otherwise treat the binaries as untrusted and reinstall them with:\n  %s\n",
			opts.ManifestPath, strings.Join(mismatched, "\n"), releaseInstallerCommand)
		return fmt.Errorf("plugin hash manifest %s disagrees with %d installed plugin(s)", opts.ManifestPath, len(mismatched))
	}

	content := renderPluginManifest(current)
	if opts.DryRun {
		_, _ = fmt.Fprintf(w, "\nDry run: would write %s with %d entries:\n%s", opts.ManifestPath, len(current), content)
		return nil
	}
	if err := writeFileAtomic(opts.ManifestPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write plugin hash manifest %s: %w", opts.ManifestPath, err)
	}
	_, _ = fmt.Fprintf(w, "\n✓ Recorded %d plugin hash(es) in %s\n"+
		"  This pins the binaries currently installed; it does not verify where they came from.\n",
		len(current), opts.ManifestPath)
	return nil
}

// normalizeSetupProviders trims, de-duplicates and validates provider names,
// failing before anything is touched.
func normalizeSetupProviders(providers []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, p := range providers {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		if !knownSetupProviders[p] {
			return nil, fmt.Errorf("unknown provider %q: must be one of aws, azure, vault, huawei", p)
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no providers specified: use --provider (for example: docker dso system setup --provider aws)")
	}
	return out, nil
}

// checkInstalledPlugin applies the same file checks the plugin loader does.
func checkInstalledPlugin(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("not installed")
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("is a symlink (the agent refuses symlinked plugins)")
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("is not a regular file")
	}
	if info.Mode()&0111 == 0 {
		return fmt.Errorf("is not executable")
	}
	return nil
}

// hashInstalledPlugins hashes every regular dso-provider-* file in dir.
func hashInstalledPlugins(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin directory %s: %w", dir, err)
	}
	hashes := map[string]string{}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "dso-provider-") {
			continue
		}
		sum, err := sha256File(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("failed to hash %s: %w", e.Name(), err)
		}
		hashes[e.Name()] = sum
	}
	return hashes, nil
}

func sha256File(path string) (string, error) {
	// #nosec G304 -- path is a dso-provider-* entry of the plugin directory listing
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// readPluginManifest parses "name=sha256hex" lines ('#' comments). A missing
// manifest is empty; a duplicate entry is an error (the loader rejects it too).
func readPluginManifest(path string) (map[string]string, error) {
	// #nosec G304 -- operator-controlled manifest path (DSO_PLUGIN_HASH_MANIFEST or the default)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin hash manifest %s: %w", path, err)
	}
	entries := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, sum, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if _, dup := entries[name]; dup {
			return nil, fmt.Errorf("plugin hash manifest %s has duplicate entries for %s; fix it by hand", path, name)
		}
		entries[name] = strings.TrimSpace(sum)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to parse plugin hash manifest %s: %w", path, err)
	}
	return entries, nil
}

// renderPluginManifest uses the format internal/bootstrap writes and
// pkg/provider reads.
func renderPluginManifest(hashes map[string]string) string {
	lines := []string{
		"# Plugin Hash Manifest (auto-generated by docker dso system setup)",
		"# Format: plugin_name=sha256_hash",
		"",
	}
	for _, name := range sortedKeys(hashes) {
		lines = append(lines, name+"="+hashes[name])
	}
	return strings.Join(lines, "\n") + "\n"
}

// writeFileAtomic writes data to a temporary file next to path and renames it
// into place, so a reader never sees a partial manifest.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// 0644: the manifest holds only plugin names and public hashes and must be
	// readable by an unprivileged agent (same rationale as internal/bootstrap).
	if err := os.Chmod(tmpName, perm); err != nil { // #nosec G302 -- see comment above
		return err
	}
	return os.Rename(tmpName, path)
}

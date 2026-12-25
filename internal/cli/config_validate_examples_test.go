package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	dsoconfig "github.com/docker-secret-operator/dso/pkg/config"
	"gopkg.in/yaml.v3"
)

// minShippedDSOExamples guards against the discovery below silently finding
// nothing (e.g. after a directory move) and passing vacuously.
const minShippedDSOExamples = 9

// isComposeFile is the explicit rule for skipping non-DSO YAML under
// examples/: a Docker Compose file is identified by a top-level `services:`
// key (the Compose specification's required section). dso.yaml has no such
// key. Anything else under examples/ with a .yaml/.yml extension is treated
// as a DSO config and must validate.
func isComposeFile(t *testing.T, path string, data []byte) bool {
	t.Helper()
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		t.Fatalf("%s: not parseable YAML: %v", path, err)
	}
	_, ok := top["services"]
	return ok
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root not found from internal/cli: %v", err)
	}
	return root
}

// discoverDSOExamples returns every DSO config under examples/ (recursively),
// relative to the repo root, sorted.
func discoverDSOExamples(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(filepath.Join(root, "examples"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := strings.ToLower(filepath.Ext(p))
		if d.IsDir() || (ext != ".yaml" && ext != ".yml") {
			return nil
		}
		data, err := os.ReadFile(p) // #nosec G304 -- test reads repo examples
		if err != nil {
			return err
		}
		if isComposeFile(t, p, data) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		found = append(found, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walking examples/: %v", err)
	}
	sort.Strings(found)
	return found
}

// TestShippedExamples_ValidateWithConfigValidateCommand runs every shipped
// DSO example through validateConfig, the RunE body of
// `docker dso config validate`, and through the agent's config.LoadConfig,
// and requires both to accept it.
func TestShippedExamples_ValidateWithConfigValidateCommand(t *testing.T) {
	// unix:// DOCKER_HOST values are not stat'ed by config.Validate, so this
	// test does not depend on a local Docker daemon socket.
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
	root := repoRoot(t)
	examples := discoverDSOExamples(t, root)
	if len(examples) < minShippedDSOExamples {
		t.Fatalf("found %d DSO example configs under examples/, want at least %d: %v", len(examples), minShippedDSOExamples, examples)
	}
	t.Chdir(root) // LoadConfig accepts repo-relative paths only

	for _, rel := range examples {
		t.Run(rel, func(t *testing.T) {
			if err := validateConfig(rel); err != nil {
				t.Errorf("shipped example %s fails `dso config validate`: %v", rel, err)
			}
			if _, err := dsoconfig.LoadConfig(rel); err != nil {
				t.Errorf("shipped example %s fails the agent config loader: %v", rel, err)
			}
		})
	}
}

// TestConfigValidate_AgreesWithAgentLoader feeds identical files to the
// `config validate` path and the agent loader and requires identical results.
func TestConfigValidate_AgreesWithAgentLoader(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
	cases := map[string]string{
		"valid file provider":       "providers:\n  p:\n    type: file\n    config:\n      path: /etc/dso/secrets\nsecrets:\n  - name: a\n    inject:\n      type: env\n",
		"valid env provider":        "providers:\n  p:\n    type: env\n",
		"bootstrap version+runtime": "version: v1.0.0\nruntime:\n  mode: agent\n  log_level: info\nproviders:\n  p:\n    type: aws\n    region: us-east-1\n",
		"unknown provider type":     "providers:\n  p:\n    type: gcp\n",
		"file provider bad key":     "providers:\n  p:\n    type: file\n    config:\n      dir: /x\n",
		"env provider with auth":    "providers:\n  p:\n    type: env\n    auth:\n      method: token\n",
		"missing provider type":     "providers:\n  p: {}\n",
		"invalid runtime mode":      "runtime:\n  mode: cloud\nproviders:\n  p:\n    type: env\n",
		"no providers":              "version: v1.0.0\nruntime:\n  mode: local\n",
		"missing injection type":    "providers:\n  p:\n    type: env\nsecrets:\n  - name: a\n",
		"stale agent.cache map":     "providers:\n  p:\n    type: env\nagent:\n  cache:\n    max_size: 100Mi\n",
		"malformed yaml":            "providers: [\n",
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.WriteFile(filepath.Join(dir, "dso.yaml"), []byte(cases[name]), 0o600); err != nil {
				t.Fatal(err)
			}
			cliErr := validateConfigFile("dso.yaml")
			_, loadErr := dsoconfig.LoadConfig("dso.yaml")
			if (cliErr == nil) != (loadErr == nil) {
				t.Fatalf("paths disagree: config validate=%v, agent loader=%v", cliErr, loadErr)
			}
			if cliErr != nil && cliErr.Error() != loadErr.Error() {
				t.Fatalf("paths report different errors:\n  config validate: %v\n  agent loader:    %v", cliErr, loadErr)
			}
		})
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noDockerSocket points DOCKER_HOST at a unix:// address. Validate only stats
// filesystem-path DOCKER_HOST values, so this makes these schema tests
// independent of a local Docker daemon without touching the socket check
// itself (TestValidate_DockerSocketCheckStillEnforced pins that).
func noDockerSocket(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
}

// TestParseAndValidate_ProviderForms covers every provider type the loader
// (pkg/provider.LoadProvider) supports, in valid and malformed forms.
func TestParseAndValidate_ProviderForms(t *testing.T) {
	const envSecret = `
secrets:
  - name: s1
    provider: p
    inject:
      type: env
    mappings:
      value: S1
`
	tests := []struct {
		name    string
		yaml    string
		wantErr string // "" means valid
	}{
		{"file provider without config uses backend default", "providers:\n  p:\n    type: file\n" + envSecret, ""},
		{"file provider with path", "providers:\n  p:\n    type: file\n    config:\n      path: /etc/dso/secrets\n" + envSecret, ""},
		{"file provider with relative path", "providers:\n  p:\n    type: file\n    config:\n      path: ./.secrets\n" + envSecret, ""},
		{"file provider with retry", "providers:\n  p:\n    type: file\n    retry:\n      attempts: 2\n" + envSecret, ""},
		{"env provider", "providers:\n  p:\n    type: env\n" + envSecret, ""},
		{"plugin provider", "providers:\n  p:\n    type: vault\n    config:\n      address: https://v:8200\n" + envSecret, ""},

		{"file provider empty path", "providers:\n  p:\n    type: file\n    config:\n      path: \"\"\n" + envSecret, "empty config.path"},
		{"file provider whitespace path", "providers:\n  p:\n    type: file\n    config:\n      path: \"  \"\n" + envSecret, "empty config.path"},
		{"file provider unknown key", "providers:\n  p:\n    type: file\n    config:\n      dir: /x\n" + envSecret, "unsupported config key 'dir' (supported: path)"},
		{"file provider region", "providers:\n  p:\n    type: file\n    region: us-east-1\n" + envSecret, "does not support 'region'"},
		{"file provider auth", "providers:\n  p:\n    type: file\n    auth:\n      method: token\n" + envSecret, "does not support 'auth'"},
		{"env provider config key", "providers:\n  p:\n    type: env\n    config:\n      prefix: APP_\n" + envSecret, "unsupported config key 'prefix' (supported: none)"},
		{"env provider auth params", "providers:\n  p:\n    type: env\n    auth:\n      params:\n        k: v\n" + envSecret, "does not support 'auth'"},
		{"unknown provider type", "providers:\n  p:\n    type: gcp\n" + envSecret, "invalid type 'gcp' (supported: aws, azure, env, file, huawei, vault)"},
		{"local is not a provider type", "providers:\n  p:\n    type: local\n" + envSecret, "invalid type 'local'"},
		{"missing provider type", "providers:\n  p:\n    region: x\n" + envSecret, "missing 'type'"},
		{"no providers", "secrets: []\n", "at least one provider must be configured"},
		{"secret missing injection type", "providers:\n  p:\n    type: env\nsecrets:\n  - name: s1\n    mappings:\n      value: S1\n", "missing injection type"},
		{"file injection missing path", "providers:\n  p:\n    type: env\nsecrets:\n  - name: s1\n    inject:\n      type: file\n      uid: 1000\n      gid: 1000\n", "must have a 'path'"},
		{"file injection as root", "providers:\n  p:\n    type: env\nsecrets:\n  - name: s1\n    inject:\n      type: file\n      path: /run/secrets/s1\n", "non-root UID/GID"},
		{"secret references unknown provider", "providers:\n  p:\n    type: env\nsecrets:\n  - name: s1\n    provider: nope\n    inject:\n      type: env\n", "non-existent provider 'nope'"},
		{"malformed yaml", "providers: [\n", "failed to parse yaml config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noDockerSocket(t)
			_, err := ParseAndValidate([]byte(tt.yaml))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

// TestParseAndValidate_VersionAndRuntime: version is informational and
// optional (bootstrap writes "v1.0.0", setup's planner writes "1"); a present
// runtime.mode must be local or agent.
func TestParseAndValidate_VersionAndRuntime(t *testing.T) {
	const base = "providers:\n  p:\n    type: env\n"
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"no version, no runtime", base, ""},
		{"bootstrap style", "version: v1.0.0\nruntime:\n  mode: agent\n  log_level: info\n" + base, ""},
		{"non-v version accepted", "version: \"1\"\n" + base, ""},
		{"local mode", "runtime:\n  mode: local\n" + base, ""},
		{"invalid mode", "runtime:\n  mode: cloud\n" + base, "invalid runtime.mode: cloud"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noDockerSocket(t)
			_, err := ParseAndValidate([]byte(tt.yaml))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

// TestValidate_DockerSocketCheckStillEnforced pins that the docker socket
// check is part of shared validation and is not bypassed by the new paths.
func TestValidate_DockerSocketCheckStillEnforced(t *testing.T) {
	t.Setenv("DOCKER_HOST", filepath.Join(t.TempDir(), "missing.sock"))
	_, err := ParseAndValidate([]byte("providers:\n  p:\n    type: env\n"))
	if err == nil || !strings.Contains(err.Error(), "docker socket not accessible") {
		t.Fatalf("expected docker socket error, got: %v", err)
	}
}

// TestLoadConfig_AgreesWithParseAndValidate feeds identical bytes to the
// agent loader (LoadConfig) and to ParseAndValidate and requires the same
// verdict and the same error text.
func TestLoadConfig_AgreesWithParseAndValidate(t *testing.T) {
	inputs := []string{
		"providers:\n  p:\n    type: file\n    config:\n      path: /etc/dso/secrets\n",
		"providers:\n  p:\n    type: env\n",
		"providers:\n  p:\n    type: file\n    config:\n      bogus: x\n",
		"providers:\n  p:\n    type: gcp\n",
		"version: v1.0.0\nruntime:\n  mode: nope\nproviders:\n  p:\n    type: env\n",
		"secrets: []\n",
	}
	for i, in := range inputs {
		noDockerSocket(t)
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile(filepath.Join(dir, "dso.yaml"), []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		_, loadErr := LoadConfig("dso.yaml")
		_, parseErr := ParseAndValidate([]byte(in))
		if (loadErr == nil) != (parseErr == nil) || (loadErr != nil && loadErr.Error() != parseErr.Error()) {
			t.Fatalf("input %d: LoadConfig=%v, ParseAndValidate=%v", i, loadErr, parseErr)
		}
	}
}

package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewConfigCmd(t *testing.T) {
	cmd := NewConfigCmd()
	if cmd == nil {
		t.Fatal("expected command, got nil")
	}
	if cmd.Use != "config" {
		t.Fatalf("expected 'config', got '%s'", cmd.Use)
	}
}

func TestConfigCmd_Subcommands(t *testing.T) {
	cmd := NewConfigCmd()

	// Should have show, edit, validate subcommands
	subcommands := map[string]bool{
		"show":     false,
		"edit":     false,
		"validate": false,
	}

	for _, subcmd := range cmd.Commands() {
		if _, ok := subcommands[subcmd.Name()]; ok {
			subcommands[subcmd.Name()] = true
		}
	}

	for name, found := range subcommands {
		if !found {
			t.Fatalf("expected '%s' subcommand", name)
		}
	}
}

func TestValidateConfigFile_ValidConfig(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// Valid under the agent's schema (config validate now shares it). The
	// previous fixture used `agent.cache` as a map and provider-level
	// `path`/`enabled`, which the agent loader cannot decode.
	validConfig := `version: v1alpha1

runtime:
  mode: local
  log_level: info

providers:
  local:
    type: file
    config:
      path: /etc/dso/secrets

agent:
  cache: true
`

	err := os.WriteFile(configPath, []byte(validConfig), 0644)
	if err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	err = validateConfigFile(configPath)
	if err != nil {
		t.Fatalf("expected valid config, got error: %v", err)
	}
}

func TestValidateConfigFile_InvalidMode(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	invalidConfig := `version: v1alpha1

runtime:
  mode: invalid
  log_level: info
`

	err := os.WriteFile(configPath, []byte(invalidConfig), 0644)
	if err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	err = validateConfigFile(configPath)
	if err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if !contains(err.Error(), "invalid") {
		t.Fatalf("expected error about invalid mode, got: %v", err)
	}
}

// version is optional: the agent never required it and every shipped example
// omits it, so `config validate` no longer demands it (P0-3). A config that is
// otherwise incomplete must still fail, for the real reason.
func TestValidateConfigFile_MissingVersion(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	missingVersion := `runtime:
  mode: local
`

	err := os.WriteFile(configPath, []byte(missingVersion), 0644)
	if err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	err = validateConfigFile(configPath)
	if err == nil {
		t.Fatal("expected error for config without providers")
	}
	if contains(err.Error(), "version") || !contains(err.Error(), "at least one provider") {
		t.Fatalf("expected the missing-provider error (not a version error), got: %v", err)
	}

	withProvider := missingVersion + "providers:\n  p:\n    type: env\n"
	if err := os.WriteFile(configPath, []byte(withProvider), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	if err := validateConfigFile(configPath); err != nil {
		t.Fatalf("config without version should be valid, got: %v", err)
	}
}

func TestIsValidSize(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"100Mi", true},
		{"1Gi", true},
		{"500MB", true},
		{"100", false},
		{"invalid", false},
		{"100XYZ", false},
	}

	for _, tt := range tests {
		result := isValidSize(tt.input)
		if result != tt.expected {
			t.Fatalf("isValidSize(%q) = %v, want %v", tt.input, result, tt.expected)
		}
	}
}

func TestGetConfigPath(t *testing.T) {
	path := getConfigPath()
	if path == "" {
		t.Fatal("expected config path")
	}
	// Should be ~/.dso/config.yaml or similar
	if !contains(path, ".dso") && !contains(path, "/etc/dso") {
		t.Fatalf("unexpected config path: %s", path)
	}
}

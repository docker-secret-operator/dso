package cli

import (
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/pkg/config"
)

// An apply that reached no agent applied nothing and must say so.
func TestExecuteApplyPlan_NoAgentIsAnError(t *testing.T) {
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	result, err := executeApplyPlan(&config.Config{}, &ApplyPlan{})
	if err == nil {
		t.Fatalf("no agent, yet no error: %+v", result)
	}
}

func TestApplyOutcome_FailedSecretsFailTheCommand(t *testing.T) {
	if applyOutcome(&ApplyResult{Succeeded: false, FailedSecrets: []string{"db"}}) == nil {
		t.Fatal("failed secrets must give a non-zero exit")
	}
	if err := applyOutcome(&ApplyResult{Succeeded: true}); err != nil {
		t.Fatal(err)
	}
}

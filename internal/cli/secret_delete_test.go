package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretDeleteRequiresExplicitIdentityAndConfirmation(t *testing.T) {
	t.Setenv("DSO_SOCKET_PATH", filepath.Join(t.TempDir(), "absent.sock"))
	for args, want := range map[string]string{
		"delete db --yes":        "explicit <project>/<path>",
		"delete app/db":          "without --yes",
		"delete app/ --yes":      "cannot be empty",
		"delete app/db --yes":    "agent not available", // no direct vault fallback
		"delete app/../x --yes":  "directory traversal",
		"delete app/db extra -y": "unknown shorthand",
	} {
		cmd := NewSecretCmd()
		cmd.SetArgs(strings.Fields(args))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", args, err, want)
		}
	}
}

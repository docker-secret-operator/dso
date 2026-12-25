package resolver

import (
	"context"
	"errors"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"gopkg.in/yaml.v3"
)

// Compose resolution never reads a vault value without an authorization (a nil vault would panic).
func TestSecretEnforced_ComposeResolutionDenied(t *testing.T) {
	secretEnforced(t)
	for _, uri := range []string{"dso://p/s", "dsofile://p/s"} {
		var root yaml.Node
		if err := yaml.Unmarshal([]byte("services:\n  a:\n    image: x\n    environment:\n      - K="+uri+"\n"), &root); err != nil {
			t.Fatal(err)
		}
		out, seed, err := ResolveCompose(context.Background(), nil, &root, nil, "p")
		if !errors.Is(err, audit.ErrSecretNotAuthorized) || out != nil || seed != nil {
			t.Fatal(uri, err)
		}
	}
}

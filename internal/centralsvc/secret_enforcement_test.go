package centralsvc

import (
	"context"
	"errors"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// Stored values are never decrypted without an authorization (the zero service would panic on any store access).
func TestSecretEnforced_ValueReadsDenied(t *testing.T) {
	secretEnforced(t)
	s := &Service{}
	if _, err := s.RollbackSecret(context.Background(), "p", "e", "n", 1, "a", "c"); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal(err)
	}
	if v, err := s.GetValue(context.Background(), "p", "e", "n", 0); !errors.Is(err, audit.ErrSecretNotAuthorized) || len(v.Plaintext) != 0 {
		t.Fatal(err)
	}
}

//go:build dsotest

package centralsvc

import (
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// Tests of other behaviour pass the secret check; enforcement tests switch it off with secretEnforced.
func init() { audit.AllowSecretsForTest(true) }

func secretEnforced(t testing.TB) {
	t.Helper()
	audit.AllowSecretsForTest(false)
	t.Cleanup(func() { audit.AllowSecretsForTest(true) })
}

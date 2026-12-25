//go:build dockerint && dsotest

package docker

import "github.com/docker-secret-operator/dso/internal/audit"

// The scenarios that call rotation and inject in this process have no durable audit writer, so they use the
// same test-only seam as the unit tests. The crash suite runs a real agent without it, on an initialized ledger.
func init() { audit.AllowSecretsForTest(true) }

//go:build dsotest

package server

import "github.com/docker-secret-operator/dso/internal/audit"

// Tests of other behaviour pass the secret check.
func init() { audit.AllowSecretsForTest(true) }

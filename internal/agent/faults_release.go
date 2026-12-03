//go:build !dsotest

package agent

import "github.com/docker-secret-operator/dso/internal/store"

// testFaults has no fields and no effect in release builds: nothing can replace the central store.
type testFaults struct{}

func (testFaults) wrapCentral(s store.Store) store.Store { return s }

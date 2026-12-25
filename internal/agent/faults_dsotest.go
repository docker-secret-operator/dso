//go:build dsotest

package agent

import "github.com/docker-secret-operator/dso/internal/store"

// testFaults lets tests inject store faults. Compiled only with the dsotest tag.
type testFaults struct {
	centralStore func(store.Store) store.Store
}

func (f testFaults) wrapCentral(s store.Store) store.Store {
	if f.centralStore != nil {
		return f.centralStore(s)
	}
	return s
}

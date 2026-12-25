//go:build dsotest

package agent

import "sync/atomic"

// testProbe counts reads of plaintext values for file delivery. Compiled only with the dsotest tag.
type testProbe struct{ reads atomic.Int64 }

// cachedValue is the only read of a plaintext value for file delivery.
func (a *Agent) cachedValue(hash string) (string, bool) {
	a.probe.reads.Add(1)
	return a.cache.Get(hash)
}

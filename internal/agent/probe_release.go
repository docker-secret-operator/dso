//go:build !dsotest

package agent

// testProbe has no fields in release builds.
type testProbe struct{}

// cachedValue is the only read of a plaintext value for file delivery.
func (a *Agent) cachedValue(hash string) (string, bool) {
	_ = a.probe // the test-only counter; nothing in release builds
	return a.cache.Get(hash)
}

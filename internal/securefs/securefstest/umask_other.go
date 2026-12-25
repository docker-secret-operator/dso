//go:build !unix

package securefstest

// FixtureUmask does nothing where there is no umask.
func FixtureUmask() {}

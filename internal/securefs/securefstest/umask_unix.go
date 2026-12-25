//go:build unix

package securefstest

import "syscall"

// FixtureUmask makes the directories a test binary creates (including those of
// t.TempDir) carry no group or other write, whatever umask the developer or CI
// runner uses. It only ever adds restrictions. Production behaviour under
// umask 0002 is tested separately, by tests that set it themselves.
func FixtureUmask() {
	old := syscall.Umask(0o022)
	syscall.Umask(old | 0o022)
}

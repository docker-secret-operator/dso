//go:build unix && !dsotest

package audit

// testBypass: release builds contain no way to switch the secret check off.
func testBypass() bool { return false }

//go:build unix && dsotest

package audit

import "sync/atomic"

var testSecrets atomic.Bool

// AllowSecretsForTest lets tests of other behaviour pass the secret check. It exists only in builds with the
// dsotest tag, which release builds must never use.
func AllowSecretsForTest(allow bool) { testSecrets.Store(allow) }

func testBypass() bool { return testSecrets.Load() }

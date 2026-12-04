//go:build !dsotest

package injector

import "testing"

// Without the dsotest tag there is no bypass: the check is always enforced.
func secretEnforced(testing.TB) {}

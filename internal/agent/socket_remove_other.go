//go:build !unix

package agent

import "errors"

// RemoveOwnedSocket cannot establish ownership on this platform.
func RemoveOwnedSocket(string) error {
	return errors.New("socket removal is not supported on this platform")
}

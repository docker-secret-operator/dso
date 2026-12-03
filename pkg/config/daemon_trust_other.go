//go:build !unix

package config

// CheckDaemonTrust has no ownership information to check on this platform.
func CheckDaemonTrust(string) error { return nil }

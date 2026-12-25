//go:build unix

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckDaemonTrust(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "dso.yaml")
	if err := CheckDaemonTrust(p); err != nil {
		t.Fatalf("missing: %v", err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for mode, ok := range map[os.FileMode]bool{0o600: true, 0o640: true, 0o664: true, 0o666: false, 0o602: false} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := CheckDaemonTrust(p); (err == nil) != ok {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if real := os.Geteuid(); real != 0 {
		orig := daemonUID
		daemonUID = func() int { return real + 1 }
		t.Cleanup(func() { daemonUID = orig })
		if CheckDaemonTrust(p) == nil {
			t.Error("accepted another account's configuration")
		}
		daemonUID = orig
	}
	if CheckDaemonTrust(dir) == nil {
		t.Error("accepted a directory")
	}
}

//go:build unix

package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Open itself must apply the companion and lock checks, not only the helpers.
func TestOpenRefusesUnsafeCompanionAndLock(t *testing.T) {
	ctx := context.Background()
	for name, sfx := range map[string]string{"companion": "-journal", "central lock": ""} {
		path := filepath.Join(privateDir(t), "c.db")
		s, err := Open(ctx, path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		bad := path + sfx
		if sfx == "" {
			bad = centralLockPath(path)
		} else if err := os.WriteFile(bad, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bad, 0o666); err != nil {
			t.Fatal(err)
		}
		s2, err := Open(ctx, path, Options{LockTimeout: time.Second})
		if err == nil {
			_ = s2.Close()
			t.Fatalf("%s: opened", name)
		}
		if !strings.Contains(err.Error(), "not safe") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

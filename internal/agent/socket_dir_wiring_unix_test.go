//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSocketDirectoryMustBeSafe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	for _, err := range []error{os.Mkdir(dir, 0o700), os.Chmod(dir, 0o770)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareSocketPath(filepath.Join(dir, "a.sock"), 0o750); err == nil || !strings.Contains(err.Error(), "not safe") {
		t.Fatalf("%v", err)
	}
}

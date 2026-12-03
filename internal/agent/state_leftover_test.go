package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveLeftover_UnlinksLinksButKeepsDirectories(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	tmp := filepath.Join(dir, "state.tmp")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, tmp); err != nil {
		t.Skip(err)
	}
	if err := removeLeftover(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("link remains: %v", err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("victim: %q %v", b, err)
	}
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := removeLeftover(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatal("removed a directory")
	}
}

//go:build unix

package agent

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveOwnedSocket_OnlyRemovesSockets(t *testing.T) {
	dir, err := os.MkdirTemp("", "s") // short: socket paths are length limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	file, link, sock := filepath.Join(dir, "f"), filepath.Join(dir, "l"), filepath.Join(dir, "s")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, link} {
		if RemoveOwnedSocket(p) == nil {
			t.Errorf("removed %s", p)
		}
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s is gone", p)
		}
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	if err := RemoveOwnedSocket(sock); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatal("stale socket remains")
	}
	if err := RemoveOwnedSocket(sock); err != nil {
		t.Fatalf("absent: %v", err)
	}
}

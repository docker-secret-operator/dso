//go:build unix

package sqlite

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCreationUnderUmask0002_CentralStore(t *testing.T) {
	base := privateDir(t)
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	path := filepath.Join(base, "new", "data", "c.db")
	for i := 0; i < 2; i++ { // create, then reopen what was created
		s, err := Open(context.Background(), path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Backup(context.Background(), filepath.Join(base, "new", "backups", []string{"a", "b"}[i])); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

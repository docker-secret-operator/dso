//go:build unix

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestFileLock_ContendersShareOneInodeAndExcludeEachOther(t *testing.T) {
	for round := 0; round < 50; round++ {
		path := filepath.Join(t.TempDir(), "v.lock")
		var wg sync.WaitGroup
		var mu sync.Mutex
		holders, max := 0, 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release, err := acquireFileLock(path, 10*time.Second)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				holders++
				if holders > max {
					max = holders
				}
				mu.Unlock()
				mu.Lock()
				holders--
				mu.Unlock()
				if err := release(); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if max != 1 {
			t.Fatal("holders:", max)
		}
	}
}

func TestFileLock_VanishingFileAndSymlinkAreRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.lock")
	lockStep = func(step string) {
		if step == "create" {
			_ = os.WriteFile(path, nil, 0o600)
		} else {
			_ = os.Remove(path)
		}
	}
	_, err := acquireFileLock(path, time.Second)
	lockStep = nil
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the vanished lock was recreated")
	}
	target := path + ".target"
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireFileLock(path, time.Second); err == nil {
		t.Fatal("a symbolic link was followed")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the link target was created")
	}
	// a link to an existing file must not be locked through either
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if release, err := acquireFileLock(path, time.Second); err == nil {
		_ = release()
		t.Fatal("a symbolic link to an existing file was followed")
	}
}

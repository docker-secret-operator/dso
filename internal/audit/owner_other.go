//go:build !unix

package audit

import (
	"fmt"
	"os"
)

type fileID struct{ dev, ino uint64 }

func checkStateDir(string) error {
	return fmt.Errorf("%w: platform has no advisory file locking", ErrAuditUnsafePath)
}

func acquireOwnership(string) (*os.File, error) {
	return nil, fmt.Errorf("%w: platform has no advisory file locking", ErrAuditUnsafePath)
}

func releaseOwnership(*os.File) {}

func openLedger(string) (*os.File, fileID, error) {
	return nil, fileID{}, fmt.Errorf("%w: platform has no advisory file locking", ErrAuditUnsafePath)
}

func descriptorIs(interface{ Stat() (os.FileInfo, error) }, fileID) bool { return false }

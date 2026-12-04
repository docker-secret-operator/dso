//go:build !unix

package audit

import (
	"fmt"
	"os"
)

type fileID struct{ dev, ino uint64 }

type dirHandle struct{}

type ownerGuard struct{}

type statter interface{ Stat() (os.FileInfo, error) }

func unsupported() error {
	return fmt.Errorf("%w: platform has no advisory file locking", ErrAuditUnsafePath)
}

func checkStateDir(string) error { return unsupported() }

func openDirHandle(string) (*dirHandle, error) { return nil, unsupported() }

func acquireOwnershipAt(*dirHandle) (*os.File, fileID, error) { return nil, fileID{}, unsupported() }

func acquireOwnership(string) (*os.File, error) { return nil, unsupported() }

func releaseOwnership(*os.File) {}

func openLedgerAt(*dirHandle, string) (*os.File, fileID, error) { return nil, fileID{}, unsupported() }

func (h *dirHandle) close() {}

func newOwnerGuard(*dirHandle, string, fileID) *ownerGuard { return nil }

func (g *ownerGuard) close() {}

func (g *ownerGuard) verify(statter, fileID, statter, int64) error { return unsupported() }

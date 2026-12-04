//go:build dsosynthetic && unix

package audit

// SYNTHETIC TEST SUPPORT ONLY. This file is compiled only with -tags dsosynthetic and is never part of a release
// build. It is the only way, outside this package, to activate schema v2 or to inject storage faults.

import (
	"os"
	"sync"
)

// ActivateSyntheticV2 explicitly activates schema v2 on a disposable test ledger.
func ActivateSyntheticV2(d *DurableSink) error {
	_, err := d.activateSchemaV2()
	return err
}

// SyntheticControl injects ledger and marker faults into a writer opened with OpenSynthetic.
type SyntheticControl struct {
	mu                           sync.Mutex
	writeErr, syncErr, markerErr error
	block                        chan struct{}
}

func (c *SyntheticControl) FailWrite(err error)  { c.mu.Lock(); c.writeErr = err; c.mu.Unlock() }
func (c *SyntheticControl) FailSync(err error)   { c.mu.Lock(); c.syncErr = err; c.mu.Unlock() }
func (c *SyntheticControl) FailMarker(err error) { c.mu.Lock(); c.markerErr = err; c.mu.Unlock() }

// FailSyncAfterConsume makes every later ledger sync fail.
func (c *SyntheticControl) FailSyncAfterConsume() { c.FailSync(os.ErrInvalid) }

// BlockSync makes later ledger syncs wait until Free.
func (c *SyntheticControl) BlockSync() { c.mu.Lock(); c.block = make(chan struct{}); c.mu.Unlock() }

// Free releases blocked syncs (safe to call repeatedly).
func (c *SyntheticControl) Free() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.block != nil {
		close(c.block)
		c.block = nil
	}
}

type syntheticFile struct {
	*os.File
	c *SyntheticControl
}

func (f *syntheticFile) Write(b []byte) (int, error) {
	f.c.mu.Lock()
	err := f.c.writeErr
	f.c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return f.File.Write(b)
}

func (f *syntheticFile) Sync() error {
	f.c.mu.Lock()
	err, block := f.c.syncErr, f.c.block
	f.c.mu.Unlock()
	if block != nil {
		<-block
	}
	if err != nil {
		return err
	}
	return f.File.Sync()
}

// OpenSynthetic opens an initialized disposable test state, optionally with fault injection.
func OpenSynthetic(path string, c *SyntheticControl) (*DurableSink, error) {
	if c == nil {
		return openDurable(path, openOptions{})
	}
	return openDurable(path, openOptions{
		wrapFile: func(f auditFile) auditFile { return &syntheticFile{File: f.(*os.File), c: c} },
		fsFault: func(string) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.markerErr
		},
	})
}

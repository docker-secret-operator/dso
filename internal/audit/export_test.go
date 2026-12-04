//go:build unix

package audit

import (
	"os"
	"sync"
)

// Test-only hooks for the external controller tests (package audit_test).

// GateSyncForTest wraps the ledger so that the next Sync calls block until free is called.
func GateSyncForTest(d *DurableSink) (entered <-chan struct{}, free func()) {
	g := &gatedSync{File: d.f.(*os.File), entered: make(chan struct{}, 4096), release: make(chan struct{})}
	d.mu.Lock()
	d.f = g
	d.mu.Unlock()
	g.blocking.Store(true)
	return g.entered, g.free
}

// MarkerControl blocks or fails state-file publications once armed.
type MarkerControl struct {
	mu      sync.Mutex
	block   chan struct{}
	fail    error
	Entered chan struct{}
}

// Block makes the next publications wait until the returned function is called.
func (m *MarkerControl) Block() (free func()) {
	ch := make(chan struct{})
	m.mu.Lock()
	m.block = ch
	m.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// Fail makes later publications fail with err.
func (m *MarkerControl) Fail(err error) { m.mu.Lock(); m.fail = err; m.mu.Unlock() }

// OpenControlledForTest opens an initialized state with a controllable marker publication.
func OpenControlledForTest(path string, m *MarkerControl) (*DurableSink, error) {
	m.Entered = make(chan struct{}, 4096)
	return openDurable(path, openOptions{fsFault: func(step string) error {
		m.mu.Lock()
		block, fail := m.block, m.fail
		m.mu.Unlock()
		if step != "rename" {
			return nil
		}
		if block != nil {
			m.Entered <- struct{}{}
			<-block
		}
		return fail
	}})
}

// DropForTest raises a mandatory-loss incident.
func DropForTest(d *DurableSink) { d.noteDropped(ClassProtective, ReasonQueueOverflow) }

// LifecycleStateForTest returns the on-disk lifecycle state ("" when unreadable).
func LifecycleStateForTest(markerBytes []byte) string {
	m, err := decodeMarker(markerBytes)
	if err != nil {
		return ""
	}
	return m.Lifecycle.State
}

// StateFileForTest is the marker file name.
const StateFileForTest = stateFileName

// StaleForTest makes the last ownership verification look old; RefreshForTest undoes it, as a later
// successful verification would.
func StaleForTest(d *DurableSink) {
	d.publishRaw(func(s *healthSnap) { s.lastVerified = -int64(1 << 62) })
}

// RefreshForTest marks the writer freshly verified.
func RefreshForTest(d *DurableSink) { d.markVerified() }

// ActivateV2ForTest explicitly activates schema v2 on a disposable synthetic state.
func ActivateV2ForTest(path string) error {
	d, err := openDurable(path, openOptions{})
	if err != nil {
		return err
	}
	if _, err := d.activateSchemaV2(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}

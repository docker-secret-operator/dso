package audit

// Producer quiescence (H2-D.1-R1, F01). A "producer" is any code path that may still report an audit event: a
// request handler, an RPC, a rotation goroutine, a background loop. A writer records a CLEAN lifecycle only if,
// before finalization begins, no tracked producer is active, none registered after the writer was declared
// quiescent, and no mandatory event was lost or left uncertain once shutdown had begun. Everything else leaves the
// lifecycle ACTIVE, so the next start requires recovery.
//
// Contract (H2-D.1-R2): every code path that calls Log must hold a live registration in the context it passes
// (Producing). A report without one is still appended, but it is counted and the writer can never again record a
// clean lifecycle: an unregistered producer is a defect that shutdown could not have waited for. Residual limit: a
// path whose ONLY report happens after the clean publication cannot change what was already recorded.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrProducersActive: audit producers were still active when the caller gave up waiting.
var ErrProducersActive = errors.New("audit: producers are still active")

type producerSet struct {
	mu       sync.Mutex
	n        int
	quiesced bool
	idle     chan struct{} // non-nil while someone waits for n == 0
}

type producerKey struct{}

type registration struct {
	sink  *DurableSink
	ended atomic.Bool
}

// Producing registers a producer of the process-wide durable sink and returns a context that proves it, plus the
// function that ends the registration (call it only after the last event was reported). Register BEFORE starting a
// goroutine, while the parent is still registered, and use the returned context inside it.
func Producing(ctx context.Context) (context.Context, func()) {
	d := durable.Load()
	if d == nil {
		return ctx, func() {}
	}
	r := &registration{sink: d}
	end := d.trackProducer()
	return context.WithValue(ctx, producerKey{}, r), func() { r.ended.Store(true); end() }
}

// registered reports whether ctx carries a live registration with d.
func (d *DurableSink) registered(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	r, _ := ctx.Value(producerKey{}).(*registration)
	return r != nil && r.sink == d && !r.ended.Load()
}

// noteUnregistered applies the failure policy for a report without a live registration.
func (d *DurableSink) noteUnregistered() {
	d.publish(func(s *healthSnap) {
		sat(&s.unregistered)
		s.noClean = true
	})
}

// TrackProducer registers one producer of the process-wide durable sink and returns the function that ends it
// (safe to call more than once). Without an installed sink it does nothing. Register BEFORE starting the
// goroutine or action, while the parent is still registered.
func TrackProducer() func() {
	d := durable.Load()
	if d == nil {
		return func() {}
	}
	return d.trackProducer()
}

func (d *DurableSink) trackProducer() func() {
	d.prod.mu.Lock()
	late := d.prod.quiesced
	d.prod.n++
	d.prod.mu.Unlock()
	if late {
		d.ForbidClean() // the quiescence declaration was wrong: never claim a clean lifecycle
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			d.prod.mu.Lock()
			defer d.prod.mu.Unlock()
			d.prod.n--
			if d.prod.n == 0 && d.prod.idle != nil {
				close(d.prod.idle)
				d.prod.idle = nil
			}
		})
	}
}

func (d *DurableSink) activeProducers() int {
	d.prod.mu.Lock()
	defer d.prod.mu.Unlock()
	return d.prod.n
}

// BeginShutdown marks the start of shutdown: from here on any lost or uncertain mandatory event forbids a clean
// lifecycle. Appends keep working so that already started operations can still record their outcomes.
func (d *DurableSink) BeginShutdown() { d.publish(func(s *healthSnap) { s.shuttingDown = true }) }

// Quiesce begins shutdown and waits until no tracked producer is active. If ctx ends first the lifecycle can
// never be recorded clean and ErrProducersActive is returned; the caller must keep the writer open.
func (d *DurableSink) Quiesce(ctx context.Context) error {
	d.BeginShutdown()
	for {
		d.prod.mu.Lock()
		if d.prod.n == 0 {
			d.prod.quiesced = true
			d.prod.mu.Unlock()
			return nil
		}
		if d.prod.idle == nil {
			d.prod.idle = make(chan struct{})
		}
		idle := d.prod.idle
		d.prod.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			d.ForbidClean()
			return ErrProducersActive
		}
	}
}

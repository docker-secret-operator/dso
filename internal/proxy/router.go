package proxy

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
)

// Router selects the next backend using a lock-free per-registry atomic
// round-robin counter. Draining backends are skipped automatically.
//
// The hot path (Next) acquires no mutex — it only fetches a snapshot from the
// registry (one RLock) and does an atomic add on the counter.
type Router struct {
	registry *Registry
	counter  atomic.Uint64 // all accesses go through atomic.Uint64 methods; used by port 0
	counters sync.Map      // listen port -> *atomic.Uint64, so ports do not skew each other
}

// NewRouter creates a Router backed by the given registry.
func NewRouter(registry *Registry) *Router {
	return &Router{registry: registry}
}

// Next returns the next non-draining backend using round-robin selection.
//
// Errors:
//   - Returns an error if no active (non-draining) backends are available.
//     Callers must not silently drop the connection — log and close it.
func (r *Router) Next() (*Backend, error) { return r.NextFor(0) }

// NextFor is Next restricted to the backends serving listenPort, with Addr set
// to that port's container port. Port 0 considers every backend.
func (r *Router) NextFor(listenPort int) (*Backend, error) {
	active := r.registry.Active()
	if listenPort != 0 {
		active = slices.DeleteFunc(active, func(b Backend) bool {
			_, ok := b.Ports[listenPort]
			return len(b.Ports) > 0 && !ok
		})
	}
	if len(active) == 0 {
		return nil, fmt.Errorf("router: no active backends available")
	}

	counter := &r.counter
	if listenPort != 0 {
		c, _ := r.counters.LoadOrStore(listenPort, new(atomic.Uint64))
		counter = c.(*atomic.Uint64)
	}
	n := counter.Add(1) - 1
	// Compute the modulo in uint64 space before narrowing to int for the
	// slice index -- converting the (unbounded, ever-growing) counter value
	// itself to int first could overflow into a negative number on a 64-bit
	// platform, and active[negative] panics. The modulo result is always
	// < len(active), which safely fits in an int.
	idx := int(n % uint64(len(active))) // #nosec G115 -- result is always < len(active), which fits in an int; see comment above
	b := &active[idx]

	// Increment the per-backend request counter in the registry.
	r.registry.incrRequests(b.ID)

	if port, ok := b.Ports[listenPort]; ok {
		host, _, err := net.SplitHostPort(b.Addr)
		if err != nil {
			return nil, fmt.Errorf("router: backend %q: %w", b.ID, err)
		}
		b.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	}

	return b, nil
}

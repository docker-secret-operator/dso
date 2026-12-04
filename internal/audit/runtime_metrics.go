//go:build unix

package audit

// Read-only runtime signals for operator metrics (H2-E). Nothing here takes the writer's persistence path,
// performs file I/O or influences an authorization: every label value comes from a fixed set.

import (
	"sync"
	"sync/atomic"
)

var (
	authorizationRefusals atomic.Uint64
	outcomeMu             sync.Mutex
	outcomeCounts         = map[OutcomeKey]uint64{}
)

// OutcomeKey identifies one bounded outcome counter: the operation kind (secret, rotation, delivery) and its
// terminal state.
type OutcomeKey struct{ Kind, State string }

func countOutcome(kind, state string) {
	outcomeMu.Lock()
	defer outcomeMu.Unlock()
	outcomeCounts[OutcomeKey{kind, state}]++
}

// QueueStat is the depth and capacity of one recorder queue.
type QueueStat struct {
	Name            string
	Depth, Capacity int
}

// RuntimeStats is a point-in-time view of the installed writer.
type RuntimeStats struct {
	Installed              bool
	State                  AuditState
	IncidentOpen, Draining bool
	VerifiedAgeSeconds     float64
	WriteInProgressSeconds float64 // age of the append the recorder worker is blocked in; 0 when idle
	ActiveProducers        int
	Queues                 []QueueStat
	AuthorizationRefusals  uint64
	Outcomes               map[OutcomeKey]uint64
}

// CurrentRuntimeStats collects RuntimeStats; the counters are reported even with no writer installed.
func CurrentRuntimeStats() RuntimeStats {
	s := RuntimeStats{AuthorizationRefusals: authorizationRefusals.Load(), Outcomes: map[OutcomeKey]uint64{}}
	outcomeMu.Lock()
	for k, v := range outcomeCounts {
		s.Outcomes[k] = v
	}
	outcomeMu.Unlock()
	d := durable.Load()
	if d == nil {
		return s
	}
	st, snap := d.status(), d.snap.Load()
	s.Installed, s.State, s.IncidentOpen = true, st.State, st.IncidentID != ""
	s.Draining = snap.shuttingDown || snap.closing || snap.sealed
	s.VerifiedAgeSeconds = st.VerifiedAge.Seconds()
	d.prod.mu.Lock()
	s.ActiveProducers = d.prod.n
	d.prod.mu.Unlock()
	if r := d.rec.Load(); r != nil {
		s.Queues = []QueueStat{
			{"critical", int(r.dCrit.Load()), r.opts.CriticalCap},
			{"protective", int(r.dProt.Load()), r.opts.ProtectiveCap},
			{"background", int(r.dBg.Load()), r.opts.BackgroundCap},
		}
		r.mu.Lock() // never held across an append
		if !r.busySince.IsZero() {
			s.WriteInProgressSeconds = r.clock().Sub(r.busySince).Seconds()
		}
		r.mu.Unlock()
	}
	return s
}

//go:build unix

package audit

// Incident persistence worker (H2-C-R1, H2C-F01).
//
// Publishing an incident (Degraded/Broken) is an immediate, lock-free snapshot update. Writing it to the
// durable marker is blocking filesystem work and is done by ONE worker goroutine per sink:
//   - callers only increment a sequence number under pmu (never held during I/O) and send on a 1-slot channel,
//     so a caller-facing path (recorder timeout, protective rejection, recorder shutdown) never waits for the
//     ledger, the marker, the marker mutex or identity generation;
//   - requests coalesce: the worker always persists the LATEST snapshot, and severity only rises, so a late
//     publication can never overwrite newer state; the queue is bounded (a single pending signal);
//   - IncidentPending is true from publication until the marker write is verified; IncidentDurable only after;
//   - synchronous writer paths (Append) call waitPersist after releasing the writer mutex, so a compatibility
//     append still returns only after its incident is durable (it already blocks on fsync);
//   - Close stops the worker and waits for it before any descriptor is closed; a blocked filesystem call is
//     never cancelled and no replacement worker is started.
//
// CRASH WINDOW: between publication and the verified write, a process crash loses the incident for paths that
// do not wait (recorder-originated ones). The restart-safety policy for this window is H2C-F02 and is NOT
// implemented (design only).

func (d *DurableSink) startPersister() {
	d.pStop = make(chan struct{})
	d.pDone = make(chan struct{})
	d.pWake = make(chan struct{}, 1)
	go d.persistLoop()
}

func (d *DurableSink) persistLoop() {
	defer close(d.pDone)
	for {
		select {
		case <-d.pWake:
			d.persistOnce()
		case <-d.pStop:
			d.persistOnce() // drain the latest state before exiting
			d.pmu.Lock()
			d.pStopped = true
			d.pcond.Broadcast()
			d.pmu.Unlock()
			return
		}
	}
}

func (d *DurableSink) persistOnce() {
	d.pmu.Lock()
	target := d.pReq
	d.pmu.Unlock()
	d.persistIncident(d.snap.Load())
	d.pmu.Lock()
	if target > d.pAck {
		d.pAck = target
	}
	d.pcond.Broadcast()
	d.pmu.Unlock()
}

// requestPersist asks for the latest incident state to be persisted. It never blocks on I/O.
func (d *DurableSink) requestPersist() {
	d.pmu.Lock()
	d.pReq++
	d.pmu.Unlock()
	select {
	case d.pWake <- struct{}{}:
	default:
	}
}

// waitPersist blocks until every request made so far has been handled (successfully or by failing closed), or
// the worker has stopped. Only synchronous writer paths call it, never while holding mu or mkMu.
func (d *DurableSink) waitPersist() {
	d.pmu.Lock()
	defer d.pmu.Unlock()
	want := d.pReq
	for d.pAck < want && !d.pStopped {
		d.pcond.Wait()
	}
}

// stopPersister stops the worker after it handled the latest state, and waits for it. Safe to call twice.
func (d *DurableSink) stopPersister() {
	if d.pStop == nil {
		return
	}
	d.pStopOnce.Do(func() { close(d.pStop) })
	<-d.pDone
}

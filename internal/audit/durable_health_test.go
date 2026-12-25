package audit

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// truncFailFile fails writes and/or truncation to model a rollback that cannot complete.
type truncFailFile struct {
	*os.File
	failWrite error
	failTrunc bool
}

func (f *truncFailFile) Write(b []byte) (int, error) {
	if f.failWrite != nil {
		n, _ := f.File.Write(b[:len(b)/2])
		return n, f.failWrite
	}
	return f.File.Write(b)
}

func (f *truncFailFile) Truncate(n int64) error {
	if f.failTrunc {
		return syscall.EIO
	}
	return f.File.Truncate(n)
}

func installSink(t *testing.T) (*DurableSink, string) {
	t.Helper()
	p := filepath.Join(ownedDir(t), "audit.jsonl")
	d, err := testOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	SetDurable(d)
	t.Cleanup(func() { SetDurable(nil); _ = d.Close() })
	return d, p
}

func TestHealth_HealthySinkIsEnabledOwnedAndHealthy(t *testing.T) {
	d, _ := installSink(t)
	_ = d.Append("auth_login", "u", "", "", "", "success")
	st := CurrentDurableStatus()
	if !st.Enabled || !st.Owned || !st.Healthy || st.BrokenReason != "" {
		t.Fatalf("%+v", st)
	}
}

func TestHealth_NoSinkIsNotEnabledOrHealthy(t *testing.T) {
	SetDurable(nil)
	if st := CurrentDurableStatus(); st.Enabled || st.Healthy || st.Owned {
		t.Fatalf("%+v", st)
	}
}

// H2-A: a rolled-back failure of a mandatory event is NOT a permanent writer failure (appends continue and the
// chain stays valid) but it IS an audit incident: the sink is Degraded and stays Degraded.
func TestHealth_AppendFailureWithSuccessfulRollbackIsDegradedNotBroken(t *testing.T) {
	d, p := installSink(t)
	_ = d.Append("auth_login", "one", "", "", "", "success")
	ff := &truncFailFile{File: d.f.(*os.File), failWrite: syscall.ENOSPC}
	d.f = ff
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("%v", err)
	}
	st := CurrentDurableStatus()
	if st.State != StateDegraded || st.Healthy || st.BrokenReason != "" || st.LostEvents != 1 || st.ReasonCode != ReasonWriteFailed {
		t.Fatalf("a rolled-back mandatory loss must be Degraded (not Broken): %+v", st)
	}
	ff.failWrite = nil
	if err := d.Append("auth_login", "three", "", "", "", "success"); err != nil {
		t.Fatalf("append after a clean rollback: %v", err)
	}
	if st := CurrentDurableStatus(); st.State != StateDegraded || st.Healthy {
		t.Fatalf("Degraded must stay sticky after a successful write: %+v", st)
	}
	if recs := verifyContinuous(t, p, 2); len(recs) != 2 {
		t.Fatalf("%d records", len(recs))
	}
}

func TestHealth_RollbackFailureIsPermanentAndVisibleAndAppendsStayRefused(t *testing.T) {
	d, p := installSink(t)
	_ = d.Append("auth_login", "one", "", "", "", "success")
	d.f = &truncFailFile{File: d.f.(*os.File), failWrite: syscall.EIO, failTrunc: true}
	if err := d.Append("auth_login", "two", "", "", "", "success"); err == nil {
		t.Fatal("expected failure")
	}
	st := CurrentDurableStatus()
	if !st.Enabled || !st.Owned || st.Healthy || st.BrokenReason == "" {
		t.Fatalf("a permanently broken sink must be owned but not healthy: %+v", st)
	}
	d.f.(*truncFailFile).failWrite, d.f.(*truncFailFile).failTrunc = nil, false // the disk "recovers": still refused
	for i := 0; i < 3; i++ {
		if err := d.Append("auth_login", "later", "", "", "", "success"); !errors.Is(err, ErrAuditBroken) {
			t.Fatalf("append %d after permanent failure: %v", i, err)
		}
	}
	if st := CurrentDurableStatus(); st.Healthy {
		t.Fatal("health must not recover by itself")
	}
	// the only recovery: release, then reopen under exclusive ownership with a ledger that verifies
	_ = d.Close()
	if st := CurrentDurableStatus(); st.Owned || st.Healthy {
		t.Fatalf("after Close: %+v", st)
	}
	d2, err := testOpen(p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	SetDurable(d2)
	t.Cleanup(func() { SetDurable(nil); _ = d2.Close() })
	// H2-C: a restart NEVER clears the incident: the reopened writer is Degraded (restored from the durable
	// marker), usable for appends, and not Healthy until a root acknowledgment (see the H2-C tests).
	if st := CurrentDurableStatus(); st.Healthy || st.State != StateDegraded || !st.IncidentRestored || st.BrokenReason != "" {
		t.Fatalf("a restart must not silently restore Healthy: %+v", st)
	}
	if err := d2.Append("auth_login", "after", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	if recs := verifyContinuous(t, p, 2); recs[len(recs)-1].User != "after" {
		t.Fatal("sequence did not continue after recovery")
	}
}

func TestHealth_StatusReadsAreSafeWhileAppendsFailAndBreakTheSink(t *testing.T) {
	d, _ := installSink(t)
	d.f = &truncFailFile{File: d.f.(*os.File), failWrite: syscall.EIO, failTrunc: true}
	var wg sync.WaitGroup
	var reads atomic.Int64
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = CurrentDurableStatus()
					reads.Add(1)
				}
			}
		}()
	}
	// Make sure the readers are actually running before the appends start; otherwise the test depends on
	// goroutine scheduling and can finish its appends before any read happened (observed flake).
	for deadline := time.Now().Add(5 * time.Second); reads.Load() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("status readers never started")
		}
		runtime.Gosched()
	}
	for i := 0; i < 50; i++ {
		_ = d.Append("auth_login", "x", "", "", "", "success")
	}
	close(stop)
	wg.Wait()
	if st := CurrentDurableStatus(); st.Healthy || st.BrokenReason == "" || reads.Load() == 0 {
		t.Fatalf("%+v reads=%d", st, reads.Load())
	}
}

func TestHealth_ASinkThatNoLongerOwnsTheLedgerIsNotHealthyEvenIfItNeverBroke(t *testing.T) {
	d, _ := installSink(t)
	_ = d.Close() // still installed, but the lock is gone
	if st := CurrentDurableStatus(); !st.Enabled || st.Owned || st.Healthy || st.BrokenReason != "" {
		t.Fatalf("%+v", st)
	}
}

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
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
	d, err := OpenDurable(p)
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

func TestHealth_AppendFailureWithSuccessfulRollbackStaysHealthy(t *testing.T) {
	d, p := installSink(t)
	_ = d.Append("auth_login", "one", "", "", "", "success")
	ff := &truncFailFile{File: d.f.(*os.File), failWrite: syscall.ENOSPC}
	d.f = ff
	if err := d.Append("auth_login", "two", "", "", "", "success"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("%v", err)
	}
	if st := CurrentDurableStatus(); !st.Healthy || st.BrokenReason != "" {
		t.Fatalf("a rolled-back failure is not a permanent failure: %+v", st)
	}
	ff.failWrite = nil
	if err := d.Append("auth_login", "three", "", "", "", "success"); err != nil {
		t.Fatalf("append after a clean rollback: %v", err)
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
	d2, err := OpenDurable(p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	SetDurable(d2)
	t.Cleanup(func() { SetDurable(nil); _ = d2.Close() })
	if st := CurrentDurableStatus(); !st.Healthy || st.BrokenReason != "" {
		t.Fatalf("a freshly reopened sink must be healthy: %+v", st)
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

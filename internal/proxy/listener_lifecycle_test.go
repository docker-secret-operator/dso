package proxy

import (
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// ---- deterministic fakes ----------------------------------------------------

type acceptResult struct {
	conn net.Conn
	err  error
}

// fakeListener is a scripted net.Listener: Accept returns whatever the test
// queues, or net.ErrClosed once closed (like a real closed listener).
type fakeListener struct {
	addr     *net.TCPAddr
	queue    chan acceptResult
	closedCh chan struct{}
	once     sync.Once
	accepted atomic.Int32
	closes   atomic.Int32
}

func newFake(port int) *fakeListener {
	return &fakeListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, queue: make(chan acceptResult, 32), closedCh: make(chan struct{})}
}
func (f *fakeListener) Accept() (net.Conn, error) {
	select {
	case r := <-f.queue:
		if r.conn != nil {
			f.accepted.Add(1)
		}
		return r.conn, r.err
	case <-f.closedCh:
		return nil, net.ErrClosed
	}
}
func (f *fakeListener) Close() error {
	f.closes.Add(1)
	f.once.Do(func() { close(f.closedCh) })
	return nil
}
func (f *fakeListener) Addr() net.Addr { return f.addr }
func (f *fakeListener) isClosed() bool {
	select {
	case <-f.closedCh:
		return true
	default:
		return false
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// listenScript hands out queued listeners/errors and records every call.
type listenScript struct {
	mu    sync.Mutex
	steps []func() (net.Listener, error)
	calls []string
	gate  chan struct{} // when set, listen blocks until closed
}

func (l *listenScript) push(f func() (net.Listener, error)) {
	l.mu.Lock()
	l.steps = append(l.steps, f)
	l.mu.Unlock()
}
func (l *listenScript) pushFake(f *fakeListener) {
	l.push(func() (net.Listener, error) { return f, nil })
}
func (l *listenScript) pushErr(err error) { l.push(func() (net.Listener, error) { return nil, err }) }
func (l *listenScript) count() int        { l.mu.Lock(); defer l.mu.Unlock(); return len(l.calls) }
func (l *listenScript) fn(network, addr string) (net.Listener, error) {
	l.mu.Lock()
	l.calls = append(l.calls, network+" "+addr)
	gate := l.gate
	var step func() (net.Listener, error)
	if len(l.steps) > 0 {
		step, l.steps = l.steps[0], l.steps[1:]
	}
	l.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if step == nil {
		return nil, errors.New("no scripted listener")
	}
	return step()
}

type transitions struct {
	mu  sync.Mutex
	seq []ListenerState
}

func (t *transitions) add(_ int, _, to ListenerState) {
	t.mu.Lock()
	t.seq = append(t.seq, to)
	t.mu.Unlock()
}
func (t *transitions) get() []ListenerState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]ListenerState(nil), t.seq...)
}

func newScriptedServer(t *testing.T, ls *listenScript) (*Server, *transitions) {
	t.Helper()
	s := NewServer(NewRouter(NewRegistry()), zap.NewNop())
	s.listen = ls.fn
	s.rebindBase = time.Millisecond
	s.rebindMax = 3
	s.acceptBase = time.Microsecond
	tr := &transitions{}
	s.transitionHook = tr.add
	t.Cleanup(s.Close)
	return s, tr
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func stateOf(s *Server, port int) (ListenerStatus, bool) {
	for _, st := range s.ListenerStates() {
		if st.Port == port {
			return st, true
		}
	}
	return ListenerStatus{}, false
}

const tport = 40101

func bindFake(t *testing.T, s *Server, ls *listenScript) *fakeListener {
	t.Helper()
	f := newFake(tport)
	ls.pushFake(f)
	if err := s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport, TargetPort: 80}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	return f
}

func hasSeq(got []ListenerState, want ...ListenerState) bool {
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

// ---- tests ------------------------------------------------------------------

func TestLifecycle_NormalStartup(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	f := bindFake(t, s, ls)
	st, ok := stateOf(s, tport)
	if !ok || st.State != ListenerRunning || st.Failure != "" || st.Bind != "127.0.0.1" {
		t.Fatalf("status = %+v", st)
	}
	if ls.count() != 1 || f.isClosed() {
		t.Fatalf("listen calls=%d closed=%v", ls.count(), f.isClosed())
	}
}

func TestLifecycle_TransientAcceptErrorDoesNotCloseListener(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	f := bindFake(t, s, ls)
	for i := 0; i < 12; i++ { // more than twice the persistence threshold: transient never counts
		f.queue <- acceptResult{err: timeoutErr{}}
	}
	f.queue <- acceptResult{err: &net.OpError{Op: "accept", Err: errnoEMFILE()}} // FD exhaustion is transient
	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()
	f.queue <- acceptResult{conn: c1}
	eventually(t, "listener keeps accepting after transient errors", func() bool { return f.accepted.Load() == 1 })
	if f.isClosed() || ls.count() != 1 {
		t.Fatalf("transient errors must not close or rebind the listener (closed=%v, listens=%d)", f.isClosed(), ls.count())
	}
	if st, _ := stateOf(s, tport); st.State != ListenerRunning {
		t.Fatalf("state = %+v", st)
	}
	if hasSeq(tr.get(), ListenerRestarting) {
		t.Fatalf("transient errors caused a restart: %v", tr.get())
	}
}

func TestLifecycle_FewerThanThresholdOtherErrorsThenSuccessResetsCount(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	f := bindFake(t, s, ls)
	for i := 0; i < persistentAcceptThreshold-1; i++ {
		f.queue <- acceptResult{err: errors.New("weird accept error")}
	}
	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()
	f.queue <- acceptResult{conn: c1} // success resets the consecutive counter
	for i := 0; i < persistentAcceptThreshold-1; i++ {
		f.queue <- acceptResult{err: errors.New("weird accept error")}
	}
	c3, c4 := net.Pipe()
	defer func() { _ = c4.Close() }()
	f.queue <- acceptResult{conn: c3}
	eventually(t, "both connections accepted", func() bool { return f.accepted.Load() == 2 })
	if ls.count() != 1 || f.isClosed() {
		t.Fatalf("non-persistent errors must not rebind (listens=%d)", ls.count())
	}
}

func TestLifecycle_UnexpectedClosureRecoversOnSameAddress(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	f1 := bindFake(t, s, ls)
	f2 := newFake(tport)
	ls.pushFake(f2)
	_ = f1.Close() // closed by something other than DSO
	eventually(t, "listener running on a new socket", func() bool {
		st, ok := stateOf(s, tport)
		return ok && st.State == ListenerRunning && ls.count() == 2
	})
	if ls.calls[0] != ls.calls[1] {
		t.Fatalf("rebind must use the same address: %v", ls.calls)
	}
	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()
	f2.queue <- acceptResult{conn: c1}
	eventually(t, "new listener accepts", func() bool { return f2.accepted.Load() == 1 })
	if !hasSeq(tr.get(), ListenerRestarting, ListenerRunning) {
		t.Fatalf("transitions = %v", tr.get())
	}
	if len(s.ListenerStates()) != 1 {
		t.Fatalf("duplicate listener entries: %+v", s.ListenerStates())
	}
}

func TestLifecycle_PersistentAcceptFailureRebinds(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	f1 := bindFake(t, s, ls)
	f2 := newFake(tport)
	ls.pushFake(f2)
	for i := 0; i < persistentAcceptThreshold; i++ {
		f1.queue <- acceptResult{err: errors.New("listener is broken")}
	}
	eventually(t, "rebound after persistent failures", func() bool {
		st, _ := stateOf(s, tport)
		return st.State == ListenerRunning && ls.count() == 2 && st.Retries == 1
	})
	if !f1.isClosed() {
		t.Fatal("the broken listener must be closed before rebinding (releases the port)")
	}
}

func TestLifecycle_RetryExhaustionIsTerminalAndBounded(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	f1 := bindFake(t, s, ls)
	for i := 0; i < 10; i++ {
		ls.pushErr(errors.New("address in use"))
	}
	_ = f1.Close()
	eventually(t, "terminal failed state", func() bool {
		st, ok := stateOf(s, tport)
		return ok && st.State == ListenerFailed
	})
	st, _ := stateOf(s, tport)
	if st.Failure != FailureRebindExhausted || st.Retries != s.rebindMax {
		t.Fatalf("status = %+v", st)
	}
	if got := ls.count(); got != 1+s.rebindMax {
		t.Fatalf("listen calls = %d, want exactly %d (1 bind + %d bounded retries)", got, 1+s.rebindMax, s.rebindMax)
	}
	time.Sleep(30 * time.Millisecond)
	if ls.count() != 1+s.rebindMax {
		t.Fatal("recovery kept retrying after exhaustion (unbounded loop)")
	}
	if !hasSeq(tr.get(), ListenerRestarting, ListenerFailed) {
		t.Fatalf("transitions = %v", tr.get())
	}
}

func TestLifecycle_BindAfterFailedReestablishes_NoFalseSuccessWhileRestartingOrFailed(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	s.rebindBase = time.Hour // park the loop in "restarting"
	f1 := bindFake(t, s, ls)
	_ = f1.Close()
	eventually(t, "restarting", func() bool { st, _ := stateOf(s, tport); return st.State == ListenerRestarting })
	if err := s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}); err == nil {
		t.Fatal("Bind must not report success while the listener is restarting")
	}
	if ls.count() != 1 {
		t.Fatal("Bind during restart created a second listener")
	}
	s.Close()

	// A failed listener is re-established by an explicit Bind, never duplicated.
	ls2 := &listenScript{}
	s2, _ := newScriptedServer(t, ls2)
	g1 := bindFake(t, s2, ls2)
	for i := 0; i < s2.rebindMax; i++ { // exactly the bounded attempts, so the explicit Bind below gets the next step
		ls2.pushErr(errors.New("address in use"))
	}
	_ = g1.Close()
	eventually(t, "failed", func() bool { st, _ := stateOf(s2, tport); return st.State == ListenerFailed })
	g2 := newFake(tport)
	ls2.pushFake(g2)
	if err := s2.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}); err != nil {
		t.Fatalf("re-Bind after failure: %v", err)
	}
	if st, _ := stateOf(s2, tport); st.State != ListenerRunning || len(s2.ListenerStates()) != 1 {
		t.Fatalf("after re-Bind: %+v", s2.ListenerStates())
	}
}

func TestLifecycle_ShutdownDuringRetryCancelsRecovery(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	s.rebindBase = time.Hour // would never retry on its own
	f1 := bindFake(t, s, ls)
	_ = f1.Close()
	eventually(t, "restarting", func() bool { st, _ := stateOf(s, tport); return st.State == ListenerRestarting })
	pl := s.listeners[tport]
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a recovery waiting in backoff")
	}
	<-pl.exited
	if ls.count() != 1 {
		t.Fatalf("a rebind ran after shutdown began (%d listens)", ls.count())
	}
	if st := pl.status(); st.State != ListenerStopped {
		t.Fatalf("final state = %+v", st)
	}
	if !hasSeq(tr.get(), ListenerRestarting, ListenerStopping, ListenerStopped) {
		t.Fatalf("transitions = %v", tr.get())
	}
}

func TestLifecycle_NoRestartAfterShutdown(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	f := bindFake(t, s, ls)
	s.Close()
	if !f.isClosed() {
		t.Fatal("Close must close the listener")
	}
	time.Sleep(20 * time.Millisecond)
	if ls.count() != 1 {
		t.Fatalf("listener restarted after Close (%d listens)", ls.count())
	}
	if len(s.ListenerStates()) != 0 || len(s.Bindings()) != 0 {
		t.Fatal("ownership remains after Close")
	}
	if hasSeq(tr.get(), ListenerRestarting) || !hasSeq(tr.get(), ListenerStopping, ListenerStopped) {
		t.Fatalf("transitions = %v", tr.get())
	}
}

// Shutdown that begins while a rebind's listen call is in flight must not install
// (or leak) the listener that call returns.
func TestLifecycle_ShutdownRacingRebindNeverInstallsListener(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	f1 := bindFake(t, s, ls)
	late := newFake(tport)
	ls.pushFake(late)
	ls.gate = make(chan struct{})
	_ = f1.Close()
	eventually(t, "rebind listen call in flight", func() bool { return ls.count() == 2 })
	pl := s.listeners[tport]
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	eventually(t, "shutdown requested", func() bool { return pl.status().State == ListenerStopping })
	close(ls.gate) // the in-flight listen now returns a live listener
	<-closed
	<-pl.exited
	if !late.isClosed() {
		t.Fatal("a listener returned after shutdown began was leaked instead of closed")
	}
	if len(s.listeners) != 0 {
		t.Fatalf("listener installed after shutdown: %d", len(s.listeners))
	}
}

func TestLifecycle_ConcurrentBindsCreateOneListener(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	ls.pushFake(newFake(tport))
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}); err == nil {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if ls.count() != 1 || len(s.ListenerStates()) != 1 || okCount.Load() != 32 {
		t.Fatalf("listens=%d listeners=%d ok=%d", ls.count(), len(s.ListenerStates()), okCount.Load())
	}
	// A different bind address for the same port is still refused, never silently reused.
	if err := s.Bind(PortBinding{ListenIP: "", ListenPort: tport}); err == nil {
		t.Fatal("different bind address on an owned port must be an error")
	}
}

func TestLifecycle_ConcurrentCloseAndRecoveryNoDuplicateListener(t *testing.T) {
	for i := 0; i < 50; i++ {
		ls := &listenScript{}
		s, _ := newScriptedServer(t, ls)
		f1 := bindFake(t, s, ls)
		var extras []*fakeListener
		for j := 0; j < 4; j++ {
			e := newFake(tport)
			extras = append(extras, e)
			ls.pushFake(e)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _ = f1.Close() }()
		go func() { defer wg.Done(); s.Close() }()
		go func() { defer wg.Done(); _ = s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}) }()
		wg.Wait()
		s.Close()
		if len(s.ListenerStates()) != 0 || len(s.Bindings()) != 0 {
			t.Fatalf("iteration %d: ownership remained after Close", i)
		}
		// Every extra listener the rebind (or the racing Bind) obtained must be closed.
		for k := 0; k < ls.count()-1 && k < len(extras); k++ {
			if !extras[k].isClosed() {
				t.Fatalf("iteration %d: listener #%d leaked open after Close", i, k+2)
			}
		}
	}
}

func TestLifecycle_RepeatedCloseAndStopAreSafe(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	bindFake(t, s, ls)
	s.Close()
	s.Close()
	if err := s.CloseGraceful(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}

	m := NewManager(zap.NewNop())
	for i := 0; i < 3; i++ {
		if err := m.Stop(50 * time.Millisecond); err != nil {
			t.Fatalf("Stop #%d: %v", i, err)
		}
	}
	if len(m.ListenerStatus()) != 0 {
		t.Fatal("manager reports listeners after Stop")
	}
}

func TestLifecycle_ManagerStopPreventsRestartAndReportsStatus(t *testing.T) {
	ls := &listenScript{}
	m := NewManager(zap.NewNop())
	m.server.listen = ls.fn
	m.server.rebindBase = time.Hour
	f1 := bindFake(t, m.server, ls)
	if st := m.ListenerStatus(); len(st) != 1 || st[0].State != ListenerRunning {
		t.Fatalf("status = %+v", st)
	}
	_ = f1.Close()
	eventually(t, "manager shows restarting", func() bool {
		st := m.ListenerStatus()
		return len(st) == 1 && st[0].State == ListenerRestarting && st[0].Failure == FailureUnexpectedClose
	})
	if err := m.Stop(time.Second); err != nil {
		t.Fatal(err)
	}
	if ls.count() != 1 || len(m.ListenerStatus()) != 0 {
		t.Fatalf("Stop must prevent restart and release ownership (listens=%d)", ls.count())
	}
}

func TestLifecycle_RepeatedCrashRestartCycles(t *testing.T) {
	ls := &listenScript{}
	s, tr := newScriptedServer(t, ls)
	cur := bindFake(t, s, ls)
	const cycles = 25
	for i := 0; i < cycles; i++ {
		next := newFake(tport)
		ls.pushFake(next)
		_ = cur.Close()
		want := i + 2
		eventually(t, "recovered", func() bool {
			st, _ := stateOf(s, tport)
			return st.State == ListenerRunning && ls.count() == want
		})
		cur = next
	}
	restarts := 0
	for _, to := range tr.get() {
		if to == ListenerRestarting {
			restarts++
		}
	}
	if restarts < cycles || len(s.ListenerStates()) != 1 {
		t.Fatalf("restarts=%d listeners=%d", restarts, len(s.ListenerStates()))
	}
}

func TestLifecycle_NoGoroutineLeaks(t *testing.T) {
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		ls := &listenScript{}
		s := NewServer(NewRouter(NewRegistry()), zap.NewNop())
		s.listen, s.rebindBase, s.rebindMax = ls.fn, time.Millisecond, 2
		f := newFake(tport)
		ls.pushFake(f)
		if err := s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}); err != nil {
			t.Fatal(err)
		}
		switch i % 3 {
		case 0: // clean close
		case 1: // closed mid-recovery
			_ = f.Close()
			time.Sleep(2 * time.Millisecond)
		case 2: // exhausted
			ls.pushErr(errors.New("in use"))
			ls.pushErr(errors.New("in use"))
			_ = f.Close()
			time.Sleep(10 * time.Millisecond)
		}
		s.Close()
		select {
		case <-func() chan struct{} { c := make(chan struct{}); go func() { s.loops.Wait(); close(c) }(); return c }():
		case <-time.After(2 * time.Second):
			t.Fatal("accept loops did not terminate")
		}
	}
	eventually(t, "goroutine count returns to baseline", func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= before+1
	})
}

func TestClassifyAcceptError(t *testing.T) {
	cases := map[string]struct {
		err  error
		want acceptClass
	}{
		"closed":         {net.ErrClosed, acceptClosed},
		"wrapped closed": {&net.OpError{Op: "accept", Err: net.ErrClosed}, acceptClosed},
		"timeout":        {timeoutErr{}, acceptTransient},
		"emfile":         {&net.OpError{Op: "accept", Err: errnoEMFILE()}, acceptTransient},
		"other":          {errors.New("boom"), acceptOther},
	}
	for n, c := range cases {
		if got := classifyAcceptError(c.err); got != c.want {
			t.Errorf("%s: got %v want %v", n, got, c.want)
		}
	}
}

func errnoEMFILE() error { return syscallEMFILE }

// After shutdown begins a Bind must be refused: it would create a listener no
// Close will ever see (found by the race run: Close blocked behind such a listener).
func TestLifecycle_BindAfterCloseIsRefused(t *testing.T) {
	ls := &listenScript{}
	s, _ := newScriptedServer(t, ls)
	bindFake(t, s, ls)
	s.Close()
	extra := newFake(tport)
	ls.pushFake(extra)
	if err := s.Bind(PortBinding{ListenIP: "127.0.0.1", ListenPort: tport}); !errors.Is(err, errServerClosed) {
		t.Fatalf("Bind after Close = %v, want errServerClosed", err)
	}
	if ls.count() != 1 || len(s.ListenerStates()) != 0 {
		t.Fatalf("a listener was created after shutdown (listens=%d)", ls.count())
	}
}

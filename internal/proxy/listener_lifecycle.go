package proxy

import (
	"errors"
	"net"
	"sort"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// Per-listener lifecycle (interim in-process hardening; NOT the ADR-006 separate
// proxy process, which remains unapproved and unstarted).
//
//	running ──unexpected close / persistent accept failure──▶ restarting
//	restarting ──rebind ok──▶ running
//	restarting ──attempts exhausted / ownership lost──▶ failed   (terminal)
//	running|restarting|failed ──Unbind/Close/CloseGraceful──▶ stopping ──▶ stopped
//
// A failed listener is never silently "fixed": it stays visible in
// ListenerStates until Unbind/Close, and a later explicit Bind of the same port
// re-establishes it. Nothing restarts after shutdown has begun.

// ListenerState is the lifecycle state of one listener.
type ListenerState string

const (
	ListenerRunning    ListenerState = "running"
	ListenerRestarting ListenerState = "restarting"
	ListenerFailed     ListenerState = "failed"
	ListenerStopping   ListenerState = "stopping"
	ListenerStopped    ListenerState = "stopped"
)

// Failure categories reported with a lifecycle transition.
const (
	FailureNone            = ""
	FailureUnexpectedClose = "unexpected_close"  // listener closed while no shutdown was requested
	FailurePersistent      = "persistent_accept" // repeated non-transient Accept errors
	FailureRebindExhausted = "rebind_exhausted"  // bounded rebind attempts all failed (terminal)
	FailureOwnershipLost   = "ownership_lost"    // the server no longer owns this listener (terminal)
)

const (
	// acceptRetryBase is the first backoff after a transient Accept error.
	acceptRetryBase = 10 * time.Millisecond
	// persistentAcceptThreshold is how many CONSECUTIVE non-transient, non-closed
	// Accept errors mark a listener as broken. Transient errors (timeouts, FD
	// exhaustion, aborted connections) never count and never close a listener:
	// a working listener is not taken down because an error repeated.
	persistentAcceptThreshold = 5
	// defaultRebindMax bounds rebind attempts for one failure episode.
	defaultRebindMax = 5
	// defaultRebindBase is the first rebind backoff; it doubles up to maxAcceptRetryDelay.
	defaultRebindBase = 100 * time.Millisecond
)

// ListenerStatus is a snapshot of one listener, safe to expose: it carries no
// secret, credential or filesystem detail.
type ListenerStatus struct {
	Bind    string        `json:"bind"`
	Port    int           `json:"port"`
	State   ListenerState `json:"state"`
	Failure string        `json:"failure,omitempty"`
	// Retries is the rebind attempts made in the current/last failure episode.
	Retries int `json:"retries"`
}

type acceptClass int

const (
	acceptTransient acceptClass = iota // retry with backoff; never close the listener
	acceptClosed                       // the listener itself is closed
	acceptOther                        // not known to be transient; counts toward persistence
)

var transientErrnos = []error{
	syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM,
	syscall.ECONNABORTED, syscall.ECONNRESET, syscall.EINTR, syscall.EAGAIN, syscall.EPROTO,
}

// classifyAcceptError maps an Accept error to how the loop must react.
func classifyAcceptError(err error) acceptClass {
	if errors.Is(err, net.ErrClosed) {
		return acceptClosed
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return acceptTransient
	}
	for _, e := range transientErrnos {
		if errors.Is(err, e) {
			return acceptTransient
		}
	}
	return acceptOther
}

// lifecycle holds one listener's observable state.
type lifecycle struct {
	mu      sync.Mutex
	state   ListenerState
	failure string
	retries int
}

func (pl *portListener) status() ListenerStatus {
	pl.lc.mu.Lock()
	defer pl.lc.mu.Unlock()
	return ListenerStatus{
		Bind: bindLabel(pl.binding.ListenIP), Port: pl.binding.ListenPort,
		State: pl.lc.state, Failure: pl.lc.failure, Retries: pl.lc.retries,
	}
}

// setState records a transition and logs it with listener identity, category and
// retry count. A listener already stopped stays stopped.
func (s *Server) setState(pl *portListener, to ListenerState, failure string, retries int) {
	pl.lc.mu.Lock()
	from := pl.lc.state
	if from == ListenerStopped || from == to && failure == pl.lc.failure && retries == pl.lc.retries {
		pl.lc.mu.Unlock()
		return
	}
	pl.lc.state, pl.lc.failure, pl.lc.retries = to, failure, retries
	pl.lc.mu.Unlock()

	fields := []zap.Field{
		zap.Int("port", pl.binding.ListenPort), zap.String("bind", bindLabel(pl.binding.ListenIP)),
		zap.String("from", string(from)), zap.String("to", string(to)),
		zap.String("failure", failure), zap.Int("retries", retries),
	}
	switch to {
	case ListenerFailed:
		s.log.Error("proxy: listener lifecycle transition (terminal)", fields...)
	case ListenerRestarting:
		s.log.Warn("proxy: listener lifecycle transition", fields...)
	default:
		s.log.Info("proxy: listener lifecycle transition", fields...)
	}
	if h := s.transitionHook; h != nil {
		h(pl.binding.ListenPort, from, to)
	}
}

// ListenerStates returns a snapshot of every listener the server currently owns
// (running, restarting or failed), ordered by port.
func (s *Server) ListenerStates() []ListenerStatus {
	s.mu.RLock()
	out := make([]ListenerStatus, 0, len(s.listeners))
	for _, pl := range s.listeners {
		out = append(out, pl.status())
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

func (s *Server) currentListener(pl *portListener) net.Listener {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return pl.listener
}

// shutdownListener begins an intentional stop. Caller holds s.mu. It is the only
// place done is closed, so no path can both stop and restart a listener.
func (s *Server) shutdownListener(pl *portListener) {
	s.setState(pl, ListenerStopping, FailureNone, 0)
	close(pl.done)
	_ = pl.listener.Close()
	select {
	case <-pl.exited: // loop already gone (failed listener): nothing will mark it stopped
		s.setState(pl, ListenerStopped, FailureNone, 0)
	default:
	}
}

// wait sleeps for d, returning false if the listener was told to stop first.
func (s *Server) wait(pl *portListener, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-pl.done:
		return false
	case <-t.C:
		return true
	}
}

// recoverListener re-establishes pl on the SAME address, with bounded retries.
// It runs only from pl's own accept loop, so at most one recovery exists per
// listener, and Bind refuses a second listener for the port. It returns true when
// the listener is running again; false when the loop must exit (shutdown or a
// terminal failure).
func (s *Server) recoverListener(pl *portListener, failure string) bool {
	s.setState(pl, ListenerRestarting, failure, 0)
	_ = s.currentListener(pl).Close() // release the port before rebinding

	network, addr, err := listenSpec(pl.binding.ListenIP, pl.binding.ListenPort)
	if err != nil { // cannot happen for a binding that was bound once; fail closed
		s.setState(pl, ListenerFailed, FailureRebindExhausted, 0)
		return false
	}
	backoff := s.rebindBase
	for attempt := 1; attempt <= s.rebindMax; attempt++ {
		if !s.wait(pl, backoff) {
			s.setState(pl, ListenerStopped, FailureNone, 0)
			return false
		}
		s.setState(pl, ListenerRestarting, failure, attempt)
		ln, lerr := s.listen(network, addr)
		if lerr == nil {
			s.mu.Lock()
			select {
			case <-pl.done: // shutdown began while we were binding: never install
				s.mu.Unlock()
				_ = ln.Close()
				s.setState(pl, ListenerStopped, FailureNone, 0)
				return false
			default:
			}
			if s.listeners[pl.binding.ListenPort] != pl { // ownership moved: never duplicate
				s.mu.Unlock()
				_ = ln.Close()
				s.setState(pl, ListenerFailed, FailureOwnershipLost, attempt)
				return false
			}
			pl.listener = ln
			s.mu.Unlock()
			s.setState(pl, ListenerRunning, FailureNone, attempt)
			return true
		}
		s.log.Warn("proxy: listener rebind attempt failed",
			zap.Int("port", pl.binding.ListenPort), zap.Int("attempt", attempt),
			zap.Int("max", s.rebindMax), zap.Error(lerr))
		if backoff *= 2; backoff > maxAcceptRetryDelay {
			backoff = maxAcceptRetryDelay
		}
	}
	s.setState(pl, ListenerFailed, FailureRebindExhausted, s.rebindMax)
	return false
}

func (s *Server) acceptLoop(pl *portListener) {
	defer s.loops.Done()
	defer close(pl.exited)
	delay := s.acceptBase
	otherErrs := 0
	for {
		conn, err := s.currentListener(pl).Accept()
		if err != nil {
			select {
			case <-pl.done: // intentional shutdown
				s.setState(pl, ListenerStopped, FailureNone, 0)
				return
			default:
			}
			switch classifyAcceptError(err) {
			case acceptClosed:
				s.log.Warn("proxy: listener closed unexpectedly", zap.Int("port", pl.binding.ListenPort))
				if !s.recoverListener(pl, FailureUnexpectedClose) {
					return
				}
				delay, otherErrs = s.acceptBase, 0
			case acceptOther:
				otherErrs++
				if otherErrs >= persistentAcceptThreshold {
					s.log.Error("proxy: persistent accept failure",
						zap.Int("port", pl.binding.ListenPort), zap.Int("consecutive", otherErrs), zap.Error(err))
					if !s.recoverListener(pl, FailurePersistent) {
						return
					}
					delay, otherErrs = s.acceptBase, 0
					continue
				}
				fallthrough
			default: // transient (or a non-persistent other error): back off, keep the listener
				s.log.Warn("proxy: accept error",
					zap.Int("port", pl.binding.ListenPort), zap.Int("consecutive_unclassified", otherErrs), zap.Error(err))
				if !s.wait(pl, delay) {
					s.setState(pl, ListenerStopped, FailureNone, 0)
					return
				}
				if delay *= 2; delay > maxAcceptRetryDelay {
					delay = maxAcceptRetryDelay
				}
			}
			continue
		}
		delay, otherErrs = s.acceptBase, 0
		s.dispatch(pl, conn)
	}
}

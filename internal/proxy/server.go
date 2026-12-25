package proxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	dialTimeout = 5 * time.Second

	// idleTimeout bounds how long a proxied connection may go without any
	// data in either direction. It resets on every read, so long-lived but
	// active connections (e.g. a held-open database connection) are never
	// cut — only truly idle ones are, which also bounds how long a
	// connection that never sends data can pin a goroutine/FD pair.
	idleTimeout = 10 * time.Minute

	// maxConcurrentConns caps in-flight proxied connections across all
	// listeners so a client that opens connections without sending data
	// can't exhaust file descriptors/goroutines. Connections beyond the
	// cap are closed immediately after accept rather than queued.
	maxConcurrentConns = 4096

	// maxAcceptRetryDelay caps the backoff applied after a transient Accept
	// error so a sustained failure (e.g. FD exhaustion) degrades into a
	// slow retry loop instead of a tight, log-flooding busy loop.
	maxAcceptRetryDelay = 1 * time.Second
)

// errServerClosed is returned by Bind once shutdown has begun.
var errServerClosed = errors.New("proxy: server is shut down; refusing to bind a new listener")

var dialer = &net.Dialer{
	Timeout:   dialTimeout,
	KeepAlive: 30 * time.Second,
}

// idleTimeoutConn resets a read deadline on every Read call, so the
// underlying connection is only closed by the deadline when it goes
// idle for the full duration — not merely because it has been open a while.
type idleTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleTimeoutConn) Read(p []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

// CloseWrite forwards to the wrapped connection's half-close if it supports
// one. net.Conn does not declare CloseWrite, so embedding alone would not
// promote it — without this, closeWrite's halfCloser type assertion would
// always miss and every direction would take a full Close instead of a
// graceful half-close, changing behavior for protocols relying on it
// (e.g. HTTP/1.1 request bodies that half-close before reading the response).
func (c *idleTimeoutConn) CloseWrite() error {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := c.Conn.(halfCloser); ok {
		return hc.CloseWrite()
	}
	return c.Close()
}

// PortBinding describes one host port the proxy should own.
type PortBinding struct {
	// ListenIP is the host address to bind. "" keeps the historical wildcard
	// (all interfaces, dual stack), which is the correct translation of a
	// Compose mapping WITHOUT a host IP. A mapping that names an address
	// ("127.0.0.1:5432:5432", "[::1]:8443:443") MUST carry it here: the
	// listener may never be broader than the operator asked for.
	ListenIP   string
	ListenPort int // host-side port
	TargetPort int // container-side port (used when backend Addr has no explicit port)
}

type portListener struct {
	binding  PortBinding
	listener net.Listener  // guarded by Server.mu (swapped by recoverListener)
	done     chan struct{} // closed only by shutdownListener
	exited   chan struct{} // closed when the accept loop has returned
	lc       lifecycle
}

// Server owns one TCP listener per PortBinding and routes accepted connections
// to backends chosen by the Router. All public methods are safe for concurrent use.
type Server struct {
	router *Router
	log    *zap.Logger

	mu          sync.RWMutex
	listeners   map[int]*portListener
	activeConns sync.WaitGroup

	connsMu sync.Mutex
	conns   map[net.Conn]*connLegs
	connSem chan struct{}

	// closed is set (under mu) the moment shutdown begins and never cleared: Bind
	// then refuses, so no listener can appear after Close has taken its snapshot.
	closed bool

	// Listener lifecycle (see listener_lifecycle.go).
	loops      sync.WaitGroup // one per running accept loop
	listen     func(network, addr string) (net.Listener, error)
	rebindMax  int
	rebindBase time.Duration
	acceptBase time.Duration // first backoff after a transient Accept error
	// transitionHook, when non-nil, observes every lifecycle transition (tests).
	transitionHook func(port int, from, to ListenerState)
}

// connLegs tracks both sides of one proxied connection (client and, once
// dialed, upstream) so a forced shutdown can close whichever leg the pipe
// goroutines are currently blocked reading from. Closing only the client
// leg is not sufficient: if the upstream is the stalled side, the goroutine
// copying upstream->client stays blocked in Read on the upstream socket
// and never notices the client closed.
type connLegs struct {
	mu   sync.Mutex
	legs []net.Conn
}

func (c *connLegs) add(conn net.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.legs = append(c.legs, conn)
}

func (c *connLegs) closeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.legs {
		_ = conn.Close()
	}
}

func NewServer(router *Router, log *zap.Logger) *Server {
	return NewServerWithMaxConns(router, log, maxConcurrentConns)
}

// NewServerWithMaxConns is like NewServer but with an explicit connection
// cap, primarily so tests can exercise the cap without opening thousands of
// connections.
func NewServerWithMaxConns(router *Router, log *zap.Logger, maxConns int) *Server {
	return &Server{
		router:    router,
		log:       log,
		listeners: make(map[int]*portListener),
		conns:     make(map[net.Conn]*connLegs),
		connSem:   make(chan struct{}, maxConns),

		listen:     net.Listen,
		rebindMax:  defaultRebindMax,
		rebindBase: defaultRebindBase,
		acceptBase: acceptRetryBase,
	}
}

// Bind opens a TCP listener for the given PortBinding.
// Idempotent: if the port is already managed by this server, returns nil immediately
// so callers may safely call Bind (via EnsurePort) multiple times for the same port.
func (s *Server) Bind(b PortBinding) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errServerClosed
	}

	// Check before net.Listen — the OS would reject a second Listen on the same
	// port and we'd incorrectly skip RegisterContainer in the caller. A listener
	// that already owns the port with a DIFFERENT bind address is an error, never
	// a silent success: returning nil would leave a broader (or different)
	// exposure than the caller requested.
	if existing, exists := s.listeners[b.ListenPort]; exists {
		switch st := existing.status(); st.State {
		case ListenerFailed:
			// The listener's recovery was exhausted and its loop has exited, so an
			// explicit Bind is the caller-driven way to re-establish it. Drop the dead
			// entry (nothing else owns the port) and fall through to a fresh listener.
			s.shutdownListener(existing)
			delete(s.listeners, b.ListenPort)
		case ListenerRestarting:
			// Never report success while the listener is not serving traffic.
			return fmt.Errorf("proxy: listener on port %d is restarting after %s", b.ListenPort, st.Failure)
		default:
			if existing.binding.ListenIP != b.ListenIP {
				return fmt.Errorf("proxy: port %d is already bound on %q, refusing to reuse it for %q",
					b.ListenPort, bindLabel(existing.binding.ListenIP), bindLabel(b.ListenIP))
			}
			return nil
		}
	}

	network, addr, err := listenSpec(b.ListenIP, b.ListenPort)
	if err != nil {
		return err
	}
	ln, err := s.listen(network, addr)
	if err != nil {
		return fmt.Errorf("proxy: listen %s: %w", addr, err)
	}

	realPort := ln.Addr().(*net.TCPAddr).Port
	b.ListenPort = realPort

	pl := &portListener{binding: b, listener: ln, done: make(chan struct{}), exited: make(chan struct{})}
	pl.lc.state = ListenerRunning
	s.listeners[realPort] = pl
	s.loops.Add(1)
	go s.acceptLoop(pl)

	s.log.Info("proxy: port bound", zap.Int("port", realPort), zap.String("bind", bindLabel(b.ListenIP)))
	return nil
}

// Unbind stops the listener on listenPort. In-flight connections run to completion.
func (s *Server) Unbind(listenPort int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	pl, exists := s.listeners[listenPort]
	if !exists {
		return fmt.Errorf("proxy: port %d not bound", listenPort)
	}
	s.shutdownListener(pl)
	delete(s.listeners, listenPort)
	s.log.Info("proxy: port unbound", zap.Int("port", listenPort))
	return nil
}

// Close shuts down all active listeners immediately.
// Safe to call repeatedly. It returns only after every accept loop has exited, so
// no listener goroutine or restart attempt outlives it.
func (s *Server) Close() {
	s.closeListeners()
	s.log.Info("proxy: all ports closed")
}

// closeListeners stops every listener (marking each stopping so no recovery can
// start or install a listener afterwards) and waits for the accept loops to exit.
func (s *Server) closeListeners() {
	s.mu.Lock()
	s.closed = true
	for port, pl := range s.listeners {
		s.shutdownListener(pl)
		delete(s.listeners, port)
	}
	s.mu.Unlock()
	s.loops.Wait() // outside the lock: a recovering loop needs s.mu to observe done
}

// CloseGraceful stops accepting new connections then waits up to timeout for
// all in-flight connections to complete.
func (s *Server) CloseGraceful(timeout time.Duration) error {
	s.closeListeners()

	s.log.Info("proxy: listeners closed — draining in-flight connections",
		zap.Duration("timeout", timeout))

	done := make(chan struct{})
	go func() {
		s.activeConns.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.log.Info("proxy: all connections drained")
		return nil
	case <-time.After(timeout):
		// Drain window expired — force-close whatever is left rather than
		// leaving those goroutines/FDs to leak past this call's return.
		s.connsMu.Lock()
		remaining := len(s.conns)
		for _, legs := range s.conns {
			legs.closeAll()
		}
		s.connsMu.Unlock()
		return fmt.Errorf("proxy: drain timeout (%s), force-closed %d remaining connection(s)", timeout, remaining)
	}
}

// Bindings returns a snapshot of currently active PortBindings.
func (s *Server) Bindings() []PortBinding {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]PortBinding, 0, len(s.listeners))
	for _, pl := range s.listeners {
		out = append(out, pl.binding)
	}
	return out
}

// dispatch applies the connection cap and hands an accepted connection to handleConn.
func (s *Server) dispatch(pl *portListener, conn net.Conn) {
	select {
	case s.connSem <- struct{}{}:
	default:
		s.log.Warn("proxy: connection limit reached — rejecting",
			zap.Int("port", pl.binding.ListenPort),
			zap.Int("limit", maxConcurrentConns))
		_ = conn.Close()
		return
	}

	legs := &connLegs{}
	legs.add(conn)

	s.activeConns.Add(1)
	s.connsMu.Lock()
	s.conns[conn] = legs
	s.connsMu.Unlock()
	go s.handleConn(conn, legs, pl.binding.ListenPort)
}

func (s *Server) handleConn(client net.Conn, legs *connLegs, listenPort int) {
	defer func() {
		s.connsMu.Lock()
		delete(s.conns, client)
		s.connsMu.Unlock()
		<-s.connSem
		s.activeConns.Done()
		_ = client.Close()
	}()

	backend, err := s.router.NextFor(listenPort)
	if err != nil {
		s.log.Warn("proxy: no backend — dropping connection",
			zap.String("client", client.RemoteAddr().String()),
			zap.Error(err))
		return
	}

	upstream, err := dialer.Dial("tcp", backend.Addr)
	if err != nil {
		s.log.Warn("proxy: dial backend failed",
			zap.String("addr", backend.Addr),
			zap.Error(err))
		return
	}
	defer func() { _ = upstream.Close() }()
	legs.add(upstream)

	s.log.Debug("proxy: connection established",
		zap.String("client", client.RemoteAddr().String()),
		zap.String("upstream", backend.Addr),
		zap.String("backend_id", backend.ID))

	pipe(&idleTimeoutConn{Conn: client, timeout: idleTimeout}, &idleTimeoutConn{Conn: upstream, timeout: idleTimeout})
}

func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	wg.Wait()
}

func closeWrite(conn net.Conn) {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := conn.(halfCloser); ok {
		_ = hc.CloseWrite()
	} else {
		_ = conn.Close()
	}
}

func bindLabel(ip string) string {
	if ip == "" {
		return "all interfaces"
	}
	return ip
}

// listenSpec maps a bind IP to a net.Listen network and address. "" is the
// historical dual-stack wildcard; "0.0.0.0" is IPv4-any only; "::" is IPv6-any
// only; anything else must be a literal IP address (no hostnames, no zones).
func listenSpec(ip string, port int) (network, addr string, err error) {
	if ip == "" {
		return "tcp", fmt.Sprintf(":%d", port), nil
	}
	a, perr := netip.ParseAddr(ip)
	if perr != nil || a.Zone() != "" {
		return "", "", fmt.Errorf("proxy: invalid bind address %q", ip)
	}
	if a.Is4() || a.Is4In6() {
		return "tcp4", net.JoinHostPort(a.Unmap().String(), strconv.Itoa(port)), nil
	}
	return "tcp6", net.JoinHostPort(a.String(), strconv.Itoa(port)), nil
}

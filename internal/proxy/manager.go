package proxy

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/docker-secret-operator/dso/internal/util"
)

// DrainWindow is how long a backend stays in the registry as "draining"
// after SwapBackend hands traffic to its replacement. It bounds two things
// that must both hold for a rotation to be genuinely zero-downtime:
//
//   - a connection that selected the old backend just before the swap still
//     has time to dial it and complete, and
//   - the caller must not stop or remove the old CONTAINER until this has
//     elapsed, or those in-flight connections are killed anyway and the
//     drain is only nominal.
//
// Exported so the rotation path can honour the second requirement without
// duplicating the constant.
const DrainWindow = 5 * time.Second

// PortMap is a single host-port → container-port mapping parsed from the
// dso.host_ports label, e.g. "3306:3306".
type PortMap struct {
	// HostIP is the literal address the host port must be bound to; "" means all
	// interfaces (a mapping that named no address). It is part of the exposure
	// contract and must be carried through to Bind.
	HostIP        string
	HostPort      int
	ContainerPort int
}

// Manager owns all DSO-managed TCP proxies. One proxy server is shared across
// all port bindings; each port gets its own listener. The registry/router are
// shared so the zero-downtime swap (drain old → add new) is atomic.
//
// Zero-downtime swap sequence (called by TriggerReload after new container is healthy):
//  1. Add new backend → router immediately routes new connections there
//  2. SetDraining(old) → router stops routing new connections to old
//  3. Remove(old)      → deregistered (in-flight connections already finished)
type Manager struct {
	mu       sync.Mutex
	registry *Registry
	router   *Router
	server   *Server
	log      *zap.Logger

	// containerToBackendID maps containerID → backendID (same value here) so we
	// can look up a backend when we know only the container being replaced.
	containerToBackendID sync.Map

	// reverted records candidates whose SwapBackend was undone by RevertSwap. The deferred
	// removal goroutine of that swap consults it, so it does not take the restored original
	// back out of the registry after DrainWindow.
	reverted sync.Map
	// swapMu makes "was this swap reverted? then remove the old backend" (the deferred
	// removal) and RevertSwap mutually exclusive: otherwise the goroutine could pass its
	// check just before a revert restores the original and then remove it.
	swapMu sync.Mutex

	// ctx/cancel bound the lifetime of background goroutines spawned by
	// SwapBackend (the deferred-removal drain wait) to the Manager's own
	// lifetime, so Stop can guarantee none of them outlive it.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// allowedHostPorts is an optional operator-supplied allow-list (SEC-7
	// full fix). nil means "no restriction beyond the privileged-port floor
	// ParseHostPorts already enforces" — the default, so existing
	// deployments are unaffected until an operator opts in via
	// SetAllowedHostPorts.
	allowedHostPorts *portAllowList

	// ownerID is this agent's dso.owner identity. When set, discovery paths
	// that read container labels (ScanAndRegister) skip a container whose
	// dso.owner names a DIFFERENT agent. "" disables the check.
	ownerID string

	// Startup reconstruction bookkeeping (see routing.go and eligibility.go).
	// Guarded by rmu, never by mu, so the scan path can still call OwnerAllowed.
	rmu         sync.Mutex
	reconstruct reconstructionState
	heldByScan  map[string]string // container ID -> why it is not eligible for traffic
}

// SetOwnerID sets this agent's dso.owner identity for ScanAndRegister's
// ownership gate. Call before ScanAndRegister.
func (m *Manager) SetOwnerID(id string) {
	m.mu.Lock()
	m.ownerID = id
	m.mu.Unlock()
}

// OwnerAllowed reports whether labels may be registered by this agent: true
// when no owner identity is configured, when the container carries no
// dso.owner (unowned, kept for backward compatibility), or when it carries
// this agent's own. A container owned by a different agent is never allowed.
func (m *Manager) OwnerAllowed(labels map[string]string) bool {
	m.mu.Lock()
	self := m.ownerID
	m.mu.Unlock()
	if self == "" {
		return true
	}
	owner := labels["dso.owner"]
	return owner == "" || owner == self
}

// NewManager creates a Manager and starts the underlying TCP proxy server.
func NewManager(log *zap.Logger) *Manager {
	reg := NewRegistry()
	router := NewRouter(reg)
	srv := NewServer(router, log)
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		registry: reg,
		router:   router,
		server:   srv,
		log:      log,
		ctx:      ctx,
		cancel:   cancel,
	}
}

// EnsurePort opens a host-port listener if one is not already open. Rejects
// hostPort if it falls outside an operator-configured allow-list (SEC-7).
func (m *Manager) EnsurePort(hostPort, targetPort int) error {
	return m.EnsurePortOn("", hostPort, targetPort)
}

// EnsurePortOn is EnsurePort bound to a specific host address ("" = all
// interfaces). Callers holding a PortMap must use this with pm.HostIP so a
// loopback-only mapping is never widened to a wildcard listener.
func (m *Manager) EnsurePortOn(hostIP string, hostPort, targetPort int) error {
	m.mu.Lock()
	al := m.allowedHostPorts
	m.mu.Unlock()

	if !al.allows(hostPort) {
		return fmt.Errorf("proxy: host port %d is not permitted by the proxy.allowed_host_ports allow-list", hostPort)
	}
	return m.server.Bind(PortBinding{ListenIP: hostIP, ListenPort: hostPort, TargetPort: targetPort})
}

// SetAllowedHostPorts configures an optional allow-list of host ports the
// proxy is permitted to bind (SEC-7 full fix, following up on the
// privileged-port floor in ParseHostPorts). Entries may be an exact port
// ("8080") or an inclusive range ("3000-4000"). Passing nil or an empty
// slice clears the allow-list, restoring the default "allow any port >=
// 1024" behavior. Must be called before EnsurePort for the ports it should
// govern — typically once at startup, before ScanAndRegister.
func (m *Manager) SetAllowedHostPorts(entries []string) error {
	al, err := newPortAllowList(entries)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.allowedHostPorts = al
	m.mu.Unlock()
	return nil
}

// RegisterContainer adds a container as a backend for the given host port.
// containerIP is the container's Docker-network IP address.
func (m *Manager) RegisterContainer(containerID, containerIP string, hostPort, containerPort int) error {
	backendID := containerID
	addr := fmt.Sprintf("%s:%d", containerIP, containerPort)

	err := m.registry.Add(Backend{ID: backendID, Addr: addr, Ports: map[int]int{hostPort: containerPort}})
	if err != nil {
		// A container with several mappings registers once per host port.
		err = m.registry.AddPort(backendID, hostPort, containerPort)
	}
	if err != nil {
		return fmt.Errorf("proxy: register container %s: %w", util.ShortID(containerID), err)
	}
	m.containerToBackendID.Store(containerID, backendID)
	m.log.Info("proxy: container registered as backend",
		zap.String("container", util.ShortID(containerID)),
		zap.String("addr", addr),
		zap.Int("host_port", hostPort))
	return nil
}

// SwapBackend performs the zero-downtime backend swap:
//  1. Register newContainerID as an active backend (new connections go here immediately)
//  2. Drain oldContainerID (no new connections; in-flight complete naturally)
//  3. After drainWait, remove oldContainerID from registry
//
// drainWait should be long enough for the longest expected in-flight request to complete.
func (m *Manager) SwapBackend(oldContainerID, newContainerID, newContainerIP string, containerPort, hostPort int) error {
	newAddr := fmt.Sprintf("%s:%d", newContainerIP, containerPort)

	// The replacement takes over every port the original served.
	ports := map[int]int{}
	if old, ok := m.registry.Get(oldContainerID); ok {
		maps.Copy(ports, old.Ports)
	}
	ports[hostPort] = containerPort

	// Step 1: add new backend — router starts sending new connections immediately
	if err := m.registry.Add(Backend{ID: newContainerID, Addr: newAddr, Ports: ports}); err != nil {
		return fmt.Errorf("proxy: add new backend: %w", err)
	}
	m.containerToBackendID.Store(newContainerID, newContainerID)

	m.log.Info("proxy: new backend active, draining old",
		zap.String("old", util.ShortID(oldContainerID)),
		zap.String("new", util.ShortID(newContainerID)),
		zap.String("new_addr", newAddr))

	// Step 2: mark old backend draining — router stops routing new connections to it
	if err := m.registry.SetDraining(oldContainerID); err != nil {
		m.log.Warn("proxy: could not drain old backend (may already be removed)",
			zap.String("old", util.ShortID(oldContainerID)),
			zap.Error(err))
	}

	// Step 3: wait for in-flight connections on old backend to complete, then remove.
	// We do this in a goroutine so TriggerReload is not blocked. The wait races
	// against m.ctx so Stop can cancel it rather than leaving it to run past
	// Manager shutdown.
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// A short fixed drain window covers the vast majority of in-flight requests.
		// The active-connections WaitGroup in Server guarantees actual in-flight
		// connections are not dropped; this just ensures we don't remove the backend
		// entry while something is still dialing it.
		select {
		case <-time.After(DrainWindow):
		case <-m.ctx.Done():
			// Manager is shutting down; the whole registry is being torn down
			// with it, so there is nothing useful left to remove.
			return
		}
		m.swapMu.Lock()
		if _, undone := m.reverted.LoadAndDelete(newContainerID); undone {
			m.swapMu.Unlock()
			m.log.Info("proxy: swap was reverted; keeping the restored original backend",
				zap.String("old", util.ShortID(oldContainerID)))
			return
		}
		if err := m.registry.Remove(oldContainerID); err != nil {
			m.log.Debug("proxy: remove old backend (already gone)",
				zap.String("old", util.ShortID(oldContainerID)))
		}
		m.containerToBackendID.Delete(oldContainerID)
		m.swapMu.Unlock()
		m.log.Info("proxy: old backend removed",
			zap.String("old", util.ShortID(oldContainerID)))
	}()

	return nil
}

// RevertSwap undoes a SwapBackend(oldContainerID, newContainerID, ...) whose caller then
// failed before its own commit point: the original becomes the active backend again and
// the candidate's backend is removed.
//
// The original is restored FIRST. If it cannot be (no usable address and it is no longer
// registered), the candidate is left routed and an error is returned: dropping the only
// remaining backend would turn a failed rotation into an outage. The pending deferred
// removal of the original is cancelled, so it cannot undo the restore after DrainWindow.
// oldContainerIP/containerPort are used only when the original was already removed from
// the registry.
func (m *Manager) RevertSwap(oldContainerID, newContainerID, oldContainerIP string, containerPort int) error {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if _, ok := m.registry.Get(oldContainerID); ok {
		if err := m.registry.SetActive(oldContainerID); err != nil {
			return fmt.Errorf("proxy: revert swap: re-activate original: %w", err)
		}
	} else {
		if oldContainerIP == "" || containerPort <= 0 {
			return fmt.Errorf("proxy: revert swap: original %s is no longer registered and has no usable address",
				util.ShortID(oldContainerID))
		}
		addr := fmt.Sprintf("%s:%d", oldContainerIP, containerPort)
		candidate, _ := m.registry.Get(newContainerID)
		if err := m.registry.Add(Backend{ID: oldContainerID, Addr: addr, Ports: candidate.Ports}); err != nil {
			return fmt.Errorf("proxy: revert swap: re-register original: %w", err)
		}
	}
	m.containerToBackendID.Store(oldContainerID, oldContainerID)
	// Cancel the deferred removal of the original.
	m.reverted.Store(newContainerID, struct{}{})

	// Retire the candidate's backend now that the original serves again.
	_ = m.registry.SetDraining(newContainerID)
	_ = m.registry.Remove(newContainerID)
	m.containerToBackendID.Delete(newContainerID)
	m.log.Info("proxy: swap reverted, original backend serving again",
		zap.String("old", util.ShortID(oldContainerID)),
		zap.String("new", util.ShortID(newContainerID)))
	return nil
}

// DeregisterContainer removes a container's backend immediately (e.g. on container stop).
func (m *Manager) DeregisterContainer(containerID string) {
	_ = m.registry.SetDraining(containerID)
	_ = m.registry.Remove(containerID)
	m.containerToBackendID.Delete(containerID)
}

// Stop gracefully shuts down all proxy listeners. It also cancels and waits
// for any in-flight SwapBackend deferred-removal goroutines, so no
// background goroutine outlives Stop returning.
func (m *Manager) Stop(drainTimeout time.Duration) error {
	m.cancel()
	m.wg.Wait()
	return m.server.CloseGraceful(drainTimeout)
}

// ListenerStatus reports the lifecycle state of every host-port listener this
// manager owns (running, restarting or failed). Read-only and secret-free.
func (m *Manager) ListenerStatus() []ListenerStatus {
	return m.server.ListenerStates()
}

// minUnprivilegedHostPort is the lowest host port ParseHostPorts will bind.
// dso.host_ports is attacker-influenceable (any container can set its own
// labels), so this is the single choke point all three callers (manager.go's
// ScanAndRegister, controller.go's event handlers) go through — without a
// floor here, a container could ask DSO's daemon (typically root in its
// container, per SEC-3) to bind well-known/privileged host ports such as 22
// or 53 (SEC-7). DSO's own compose.go, which generates this label for
// legitimate use, only ever writes back the port pairs already present in the
// operator's own compose file — those are virtually always >= 1024 for
// application services, so this floor does not restrict the intended use.
const minUnprivilegedHostPort = 1024

// ParseHostPorts parses a "dso.host_ports" label value into PortMaps. Each
// comma-separated entry is one of
//
//	hostPort:containerPort                 (all interfaces; the historical form)
//	ip:hostPort:containerPort              (e.g. 127.0.0.1:5432:5432)
//	[ipv6]:hostPort:containerPort          (e.g. [::1]:8443:443)
//
// ip must be a literal IP address (no hostnames, no zones). Entries with a
// malformed pair or address, an out-of-range port, or a host port below
// minUnprivilegedHostPort are skipped (SEC-7), as is a repeated host port with
// a different address (one listener per host port: ambiguity is dropped, never
// widened). Only TCP is represented: the proxy does not carry UDP.
func ParseHostPorts(label string) []PortMap {
	if label == "" {
		return nil
	}
	var out []PortMap
	seen := map[int]string{}
	for _, part := range strings.Split(label, ",") {
		pm, ok := parseHostPortEntry(strings.TrimSpace(part))
		if !ok {
			continue
		}
		if _, dup := seen[pm.HostPort]; dup {
			// Repeated host port: the first entry wins. A later entry with a
			// different address is dropped, never merged into a wider one.
			continue
		}
		seen[pm.HostPort] = pm.HostIP
		out = append(out, pm)
	}
	return out
}

func parseHostPortEntry(part string) (PortMap, bool) {
	var ip, rest string
	switch {
	case strings.HasPrefix(part, "["):
		end := strings.Index(part, "]")
		if end < 0 || len(part) <= end+2 || part[end+1] != ':' {
			return PortMap{}, false
		}
		ip, rest = part[1:end], part[end+2:]
		a, err := netip.ParseAddr(ip)
		if err != nil || a.Zone() != "" || !a.Is6() || a.Is4In6() {
			return PortMap{}, false
		}
		ip = a.String()
	default:
		fields := strings.Split(part, ":")
		switch len(fields) {
		case 2:
			rest = part
		case 3:
			ip, rest = fields[0], fields[1]+":"+fields[2]
			a, err := netip.ParseAddr(ip)
			if err != nil || a.Zone() != "" || !a.Is4() {
				return PortMap{}, false
			}
			ip = a.String()
		default:
			return PortMap{}, false
		}
	}
	sides := strings.SplitN(rest, ":", 2)
	if len(sides) != 2 {
		return PortMap{}, false
	}
	hp, e1 := strconv.Atoi(sides[0])
	cp, e2 := strconv.Atoi(sides[1])
	if e1 != nil || e2 != nil || hp < minUnprivilegedHostPort || hp > 65535 || cp < 1 || cp > 65535 {
		return PortMap{}, false
	}
	return PortMap{HostIP: ip, HostPort: hp, ContainerPort: cp}, true
}

// portAllowList is an optional operator-supplied allow-list of host ports
// (SEC-7 full fix). A nil *portAllowList always allows (checked via the
// nil-safe allows method), which is the zero-value/default behavior.
type portAllowList struct {
	ports  map[int]bool
	ranges []portRange
}

type portRange struct {
	lo, hi int
}

// newPortAllowList parses allow-list entries like "8080" or "3000-4000".
// An empty slice returns a nil *portAllowList (no restriction).
func newPortAllowList(entries []string) (*portAllowList, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	al := &portAllowList{ports: make(map[int]bool)}
	for _, raw := range entries {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		if lo, hi, isRange := strings.Cut(e, "-"); isRange {
			loN, err1 := strconv.Atoi(strings.TrimSpace(lo))
			hiN, err2 := strconv.Atoi(strings.TrimSpace(hi))
			if err1 != nil || err2 != nil || loN < 1 || hiN > 65535 || loN > hiN {
				return nil, fmt.Errorf("proxy: invalid allowed_host_ports range %q", raw)
			}
			al.ranges = append(al.ranges, portRange{lo: loN, hi: hiN})
			continue
		}
		p, err := strconv.Atoi(e)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("proxy: invalid allowed_host_ports entry %q", raw)
		}
		al.ports[p] = true
	}
	return al, nil
}

// allows reports whether port is permitted. A nil receiver (no allow-list
// configured) always allows, preserving the pre-SEC-7-full-fix default.
func (al *portAllowList) allows(port int) bool {
	if al == nil {
		return true
	}
	if al.ports[port] {
		return true
	}
	for _, r := range al.ranges {
		if port >= r.lo && port <= r.hi {
			return true
		}
	}
	return false
}

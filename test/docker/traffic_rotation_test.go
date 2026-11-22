//go:build dockerint

package docker

// Traffic-across-rotation scenarios (M0-11 migration of
// test/integration/proxy_rotation_downtime_test.go).
//
// What these tests can and cannot show:
//   - Each test generates TCP/HTTP traffic BEFORE, DURING and AFTER the
//     transition through the in-process DSO proxy, and records request count,
//     failure kinds, HTTP status distribution, latency percentiles, the backend
//     identity every response came from, and time spent in each phase.
//   - Clients here open a NEW connection per request. They measure availability
//     of new connections. They do NOT measure preservation of existing
//     long-lived connections; nothing in this file claims that they survive.
//   - A passing run is evidence about this image, this daemon and this load. It
//     is not a general zero-downtime guarantee.
//
// The workload is a tiny static Go HTTP server (trafficBackendSource, built at
// test time and delivered on a run-labelled volume into the busybox container)
// serving a random per-start identity string, so a response proves WHICH
// container instance answered. The synthetic rotated value is only ever the
// literal "rotated-value".
//
// Why not busybox httpd: it forks one process per connection and listens with a
// tiny accept backlog, so ~20 new-connection clients overflow the queue and the
// kernel's SYN/ACK retransmits surface as ~1s/2s stalls even with NO rotation
// (hosted run 44868890833 failed its baseline that way). That measured the
// workload, not the proxy handoff.
//
// Failure attribution: every sample keeps its start/end time, and the rig records
// the REAL rotation events (TriggerReload start/outcome, and the proxy/rolling
// strategy log entries for "new backend active", "handoff complete", "old backend
// removed", "rotation finished") through a logger hook. classifyAt maps a time
// onto baseline / pre-swap / swap / drain / post-rotation from those recorded
// timestamps only. Attribution is reporting: the pass/fail rules (collect,
// requireBaselineClean, assertNoFailures) are unchanged and count every sample.
//
// Status: compiled with -tags dockerint; NOT executed (no isolated daemon yet).

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"

	dsoProxy "github.com/docker-secret-operator/dso/internal/proxy"
	"github.com/docker-secret-operator/dso/internal/watcher"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker-secret-operator/dso/test/dockerguard"
)

const (
	trafficSecret   = "traffic_secret"
	trafficProvider = "trafficprovider"
	// rotatedValue is what the shadow's environment will hold after rotation.
	rotatedValue = "rotated-value"

	// The identity file is regenerated on every container start. When the
	// shadow receives APP_PASSWORD=rotated-value AND FAIL_READINESS is set, it
	// marks itself unhealthy so the readiness gate must refuse it. The server
	// binary lives on the read-only backend volume, which the rolling/restart
	// strategies carry into the replacement with the rest of HostConfig.
	trafficBackendScript = `mkdir -p /www; head -c8 /dev/urandom | od -An -tx1 | tr -d ' \n' > /www/index.html; ` +
		`if [ -n "${FAIL_READINESS:-}" ] && [ "${APP_PASSWORD:-}" = rotated-value ]; then touch /tmp/bad; fi; ` +
		`exec ` + backendMountDir + `/` + backendBinaryName + ` -listen :80 -body /www/index.html`

	// trafficScript is the original busybox httpd workload, unchanged. It needs no
	// backend volume, so legacy tests that start a plain container with it (for
	// example TestShadowClone_DoesNotDuplicateNetworkIdentity) keep working. The
	// traffic rig itself uses trafficBackendScript.
	trafficScript = `mkdir -p /www; head -c8 /dev/urandom | od -An -tx1 | tr -d ' \n' > /www/index.html; ` +
		`if [ -n "${FAIL_READINESS:-}" ] && [ "${APP_PASSWORD:-}" = rotated-value ]; then touch /tmp/bad; fi; ` +
		`exec httpd -f -p 80 -h /www`

	backendMountDir   = "/opt/dso-it"
	backendBinaryName = "dso-it-backend"
)

type phase string

const (
	phasePre    phase = "pre"
	phaseDuring phase = "during"
	phasePost   phase = "post"
)

type sample struct {
	start, end time.Time
	ok         bool
	failKind   string // connection_refused, dial_timeout, dial_error, write_error, read_timeout, closed_no_response, http_5xx, http_other
	status     int
	backend    string
	latency    time.Duration
	errText    string // the client-side error, if any (never contains secret values)
	localAddr  string // client ip:port of the proxy-facing connection, for correlation
}

// generator runs concurrent short-connection HTTP/1.0 clients until stopped.
type generator struct {
	addr    string
	workers int
	mu      sync.Mutex
	samples []sample
	stop    chan struct{}
	wg      sync.WaitGroup
}

func startTraffic(addr string, workers int) *generator {
	g := &generator{addr: addr, workers: workers, stop: make(chan struct{})}
	for i := 0; i < workers; i++ {
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			for {
				select {
				case <-g.stop:
					return
				default:
				}
				s := oneRequest(g.addr)
				g.mu.Lock()
				g.samples = append(g.samples, s)
				g.mu.Unlock()
				time.Sleep(3 * time.Millisecond)
			}
		}()
	}
	return g
}

func (g *generator) finish() []sample {
	close(g.stop)
	g.wg.Wait()
	return g.samples
}

func oneRequest(addr string) sample {
	s := sample{start: time.Now()}
	done := func() sample { s.end = time.Now(); s.latency = s.end.Sub(s.start); return s }

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		s.errText = err.Error()
		switch ne, isNet := err.(net.Error); {
		case strings.Contains(err.Error(), "refused"):
			s.failKind = "connection_refused"
		case isNet && ne.Timeout():
			s.failKind = "dial_timeout"
		default:
			s.failKind = "dial_error"
		}
		return done()
	}
	defer func() { _ = conn.Close() }()
	s.localAddr = conn.LocalAddr().String()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("GET / HTTP/1.0\r\nHost: dso-it\r\n\r\n")); err != nil {
		s.failKind = "write_error"
		s.errText = err.Error()
		return done()
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		s.errText = err.Error()
	}
	if len(raw) == 0 {
		if ne, isNet := err.(net.Error); isNet && ne.Timeout() {
			s.failKind = "read_timeout"
		} else {
			s.failKind = "closed_no_response"
		}
		return done()
	}
	text := string(raw)
	head, body, _ := strings.Cut(text, "\r\n\r\n")
	if fields := strings.SplitN(head, " ", 3); len(fields) > 1 {
		_, _ = fmt.Sscanf(fields[1], "%d", &s.status)
	}
	s.backend = strings.TrimSpace(body)
	switch {
	case s.status >= 500:
		s.failKind = "http_5xx"
	case s.status != http.StatusOK:
		s.failKind = "http_other"
	default:
		s.ok = true
	}
	return done()
}

// window classifies a sample by when it STARTED relative to the transition.
func window(s sample, rotStart, rotEnd time.Time) phase {
	switch {
	case s.start.Before(rotStart):
		return phasePre
	case !s.start.After(rotEnd):
		return phaseDuring
	default:
		return phasePost
	}
}

type phaseStats struct {
	total, ok    int
	failKinds    map[string]int
	statuses     map[int]int
	backends     map[string]int
	lat          []time.Duration
	connFailures int
	timeouts     int
}

func collect(samples []sample, rotStart, rotEnd time.Time) map[phase]*phaseStats {
	out := map[phase]*phaseStats{}
	for _, p := range []phase{phasePre, phaseDuring, phasePost} {
		out[p] = &phaseStats{failKinds: map[string]int{}, statuses: map[int]int{}, backends: map[string]int{}}
	}
	for _, s := range samples {
		ps := out[window(s, rotStart, rotEnd)]
		ps.total++
		ps.lat = append(ps.lat, s.latency)
		if s.status != 0 {
			ps.statuses[s.status]++
		}
		if s.backend != "" {
			ps.backends[s.backend]++
		}
		if s.ok {
			ps.ok++
			continue
		}
		ps.failKinds[s.failKind]++
		switch s.failKind {
		case "connection_refused", "dial_error", "closed_no_response":
			ps.connFailures++
		case "dial_timeout", "read_timeout":
			ps.timeouts++
		}
	}
	return out
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), d...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[int(float64(len(c)-1)*p)]
}

func report(t *testing.T, name string, stats map[phase]*phaseStats, rotStart, rotEnd time.Time, extra string) {
	t.Helper()
	t.Logf("=== TRAFFIC REPORT: %s ===", name)
	t.Logf("rotation phase duration: %v (%s)", rotEnd.Sub(rotStart), extra)
	for _, p := range []phase{phasePre, phaseDuring, phasePost} {
		s := stats[p]
		t.Logf("[%s] requests=%d ok=%d failed=%d connection_failures=%d timeouts=%d", p, s.total, s.ok, s.total-s.ok, s.connFailures, s.timeouts)
		t.Logf("[%s] failure kinds=%v http_status=%v", p, s.failKinds, s.statuses)
		t.Logf("[%s] backends observed=%d %v", p, len(s.backends), s.backends)
		t.Logf("[%s] latency p50=%v p95=%v p99=%v max=%v", p, pct(s.lat, .50), pct(s.lat, .95), pct(s.lat, .99), pct(s.lat, 1))
	}
}

// trafficRig is a real workload fronted by a real proxy.Manager and driven by
// the real ReloaderController. Everything it creates carries the guard labels.
type trafficRig struct {
	cli      *client.Client
	rc       *watcher.ReloaderController
	pm       *dsoProxy.Manager
	appID    string
	appName  string
	hostPort int
	events   *eventRecorder
}

type rigOpts struct {
	strategy      string
	failReadiness bool // shadow becomes unhealthy after rotation
	directPublish bool // publish the port with Docker instead of the DSO proxy
	healthTimeout string
}

func newTrafficRig(t *testing.T, o rigOpts) *trafficRig {
	t.Helper()
	cli := dockerClient(t)
	if o.strategy == "" {
		o.strategy = "rolling"
	}
	if o.healthTimeout == "" {
		o.healthTimeout = "60s"
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	hostPort := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	// Registered before cleanupByLabel below, so (LIFO) it runs after every
	// container using the volume is gone.
	backendVol := prepareBackendVolume(t, cli)

	name := uniqueName(t, "dso-it-traffic-"+o.strategy)
	args := []string{"run", "-d", "--name", name}
	args = append(args, dockerguard.Current(t).LabelArgs()...)
	args = append(args,
		"-v", backendVol+":"+backendMountDir+":ro",
		"--label", "dso.reloader=true",
		"--label", "dso.owner="+ownerID,
		"--label", "dso.secrets="+trafficSecret,
		"--label", "dso.update.strategy="+o.strategy,
		"--health-cmd", "test ! -f /tmp/bad",
		"--health-interval", "1s", "--health-retries", "1",
	)
	if o.failReadiness {
		args = append(args, "-e", "FAIL_READINESS=1")
	}
	if o.directPublish {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:80", hostPort))
	} else {
		// Exactly what the compose transformation does in production: the host
		// binding is stripped into a label so the DSO proxy owns it.
		args = append(args, "--label", fmt.Sprintf("dso.host_ports=%d:80", hostPort))
	}
	args = append(args, testImage, "sh", "-c", trafficBackendScript)
	id := dockerCmd(t, args...)
	cleanupByLabel(t, cli, dockerguard.LabelRun, dockerguard.Current(t).Config.RunID)

	in, err := cli.ContainerInspect(context.Background(), id)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	ip := ""
	for _, ep := range in.NetworkSettings.Networks {
		if ep.IPAddress != "" {
			ip = ep.IPAddress
			break
		}
	}
	if ip == "" {
		t.Fatal("workload has no IP")
	}

	// The proxy manager and the rotation strategies log through this logger; the
	// hook timestamps the routing events the attribution is derived from.
	events := &eventRecorder{}
	logger := zaptest.NewLogger(t, zaptest.WrapOptions(zap.Hooks(events.hook)))
	pm := dsoProxy.NewManager(logger)
	if !o.directPublish {
		if err := pm.EnsurePort(hostPort, 80); err != nil {
			t.Fatalf("bind proxy port: %v", err)
		}
		if err := pm.RegisterContainer(id, ip, hostPort, 80); err != nil {
			t.Fatalf("register original backend: %v", err)
		}
		t.Cleanup(func() { _ = pm.Stop(2 * time.Second) })
	}

	rc, err := watcher.NewReloaderController(logger)
	if err != nil {
		t.Fatalf("new controller: %v", err)
	}
	rc.ProxyManager = pm
	cfg := &dsoConfig.Config{
		Providers: map[string]dsoConfig.ProviderConfig{trafficProvider: {Type: "vault"}},
		Secrets: []dsoConfig.SecretMapping{{
			Name:     trafficSecret,
			Provider: trafficProvider,
			Inject:   dsoConfig.InjectionConfig{Type: "env"},
			Mappings: map[string]string{"password": "APP_PASSWORD"},
		}},
	}
	cfg.Agent.OwnerID = ownerID
	cfg.Agent.Rotation.HealthCheckTimeout = o.healthTimeout
	rc.Config = cfg
	rc.Cache = &fakeCache{data: map[string]map[string]string{
		trafficProvider + ":" + trafficSecret: {"password": rotatedValue},
	}}
	rc.Targets.Store(id, &watcher.TargetContainer{ID: id, Strategy: o.strategy, Secrets: []string{trafficSecret}})

	evCtx, evCancel := context.WithCancel(context.Background())
	t.Cleanup(evCancel)
	go rc.StartEventLoop(evCtx)
	time.Sleep(750 * time.Millisecond) // attach to the event stream

	return &trafficRig{cli: cli, rc: rc, pm: pm, appID: id, appName: name, hostPort: hostPort, events: events}
}

func (r *trafficRig) addr() string { return fmt.Sprintf("127.0.0.1:%d", r.hostPort) }

// rotate runs a real TriggerReload; the returned times bound the transition.
func (r *trafficRig) rotate() (start, end time.Time, err error) {
	done := make(chan error, 1)
	start = time.Now()
	if err = r.rc.TriggerReload(context.Background(), trafficSecret, func(e error) { done <- e }); err != nil {
		return start, time.Now(), err
	}
	select {
	case err = <-done:
	case <-time.After(90 * time.Second):
		err = fmt.Errorf("rotation did not complete within 90s")
	}
	return start, time.Now(), err
}

// settle is how long traffic continues before and after the transition.
const (
	settlePre  = 3 * time.Second
	settlePost = 8 * time.Second
)

// runWithTraffic wraps one rotation in continuous traffic and returns the
// per-phase statistics plus the rotation outcome.
func (r *trafficRig) runWithTraffic(t *testing.T, workers int) (map[phase]*phaseStats, []sample, time.Time, time.Time, error) {
	t.Helper()
	g := startTraffic(r.addr(), workers)
	time.Sleep(settlePre)
	rs, re, err := r.rotate()
	time.Sleep(settlePost)
	samples := g.finish()
	return collect(samples, rs, re), samples, rs, re, err
}

func requireBaselineClean(t testing.TB, st map[phase]*phaseStats) {
	t.Helper()
	if st[phasePre].total < 50 {
		t.Fatalf("pre-rotation traffic too small to be meaningful (%d requests)", st[phasePre].total)
	}
	if f := st[phasePre].total - st[phasePre].ok; f > 0 {
		t.Fatalf("baseline traffic was already failing (%d): environment problem, results not attributable: %v", f, st[phasePre].failKinds)
	}
}

// TestTraffic_SteadyStateControl runs the same traffic with NO rotation, so
// failures in the rotation tests are attributable to the rotation.
func TestTraffic_SteadyStateControl(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{})
	g := startTraffic(rig.addr(), 8)
	time.Sleep(12 * time.Second)
	samples := g.finish()
	now := time.Now()
	st := collect(samples, now, now) // everything is "pre"
	report(t, "control (no rotation)", st, now, now, "no rotation performed")
	if st[phasePre].total < 100 {
		t.Fatalf("too few requests (%d)", st[phasePre].total)
	}
	if st[phasePre].ok != st[phasePre].total {
		t.Errorf("control saw failures with no rotation: %v", st[phasePre].failKinds)
	}
	if n := len(st[phasePre].backends); n != 1 {
		t.Errorf("control observed %d backend identities, want exactly 1", n)
	}
}

// Load of the 20-worker control: the same client count as
// TestTraffic_RollingRotation and a duration of the same order as its
// settlePre + rotation + settlePost window.
const (
	control20Workers     = 20
	control20Duration    = 25 * time.Second
	control20MinRequests = 1000
)

// TestTraffic_SteadyStateControl20 drives the rolling test's exact rig (same
// backend, same proxy, same client) with 20 workers and NO rotation. It is held
// to the same strict rules: a single failed request fails it. It answers whether
// the backend and proxy sustain this load independently of any routing change.
func TestTraffic_SteadyStateControl20(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{strategy: "rolling"})
	g := startTraffic(rig.addr(), control20Workers)
	began := time.Now()
	time.Sleep(control20Duration)
	samples := g.finish()
	elapsed := time.Since(began)
	now := time.Now()
	st := collect(samples, now, now) // everything is "pre": no rotation happens
	report(t, "control (no rotation, 20 concurrent new-connection clients)", st, now, now, "no rotation performed")
	reportLoad(t, "control-20", samples, elapsed)
	reportAttribution(t, "control-20", samples, rotationTimeline{})
	if st[phasePre].total < control20MinRequests {
		t.Fatalf("control load too small to compare with the rotation test (%d requests)", st[phasePre].total)
	}
	requireBaselineClean(t, st)
	assertNoFailures(t, "control-20", st)
	if n := len(st[phasePre].backends); n != 1 {
		t.Errorf("control observed %d backend identities, want exactly 1", n)
	}
}

func assertRotatedAndServed(t *testing.T, st map[phase]*phaseStats) {
	t.Helper()
	pre, post := st[phasePre].backends, st[phasePost].backends
	if len(pre) != 1 {
		t.Errorf("expected exactly one backend identity before rotation, saw %v", pre)
	}
	if st[phasePost].total == 0 {
		t.Fatal("no post-rotation traffic")
	}
	for id := range post {
		if _, was := pre[id]; was {
			t.Errorf("post-rotation traffic is still served by the pre-rotation instance %s", id)
		}
	}
	if len(post) == 0 {
		t.Error("post-rotation traffic reached no identifiable backend")
	}
}

func assertNoFailures(t testing.TB, label string, st map[phase]*phaseStats) {
	t.Helper()
	for _, p := range []phase{phasePre, phaseDuring, phasePost} {
		if f := st[p].total - st[p].ok; f > 0 {
			t.Errorf("%s: %d/%d new-connection requests failed in %s phase: %v", label, f, st[p].total, p, st[p].failKinds)
		}
	}
}

// TestTraffic_RollingRotation: normal rolling rotation under concurrent load.
func TestTraffic_RollingRotation(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{strategy: "rolling"})
	st, samples, rs, re, err := rig.runWithTraffic(t, 20)
	report(t, "rolling rotation (20 concurrent new-connection clients)", st, rs, re, "rolling")
	tl := rig.timeline(rs, re)
	reportAttribution(t, "rolling", samples, tl)
	if err != nil {
		t.Fatalf("rolling rotation failed: %v", err)
	}
	// A successful proxy-owned rolling rotation must have produced the swap
	// events; without them the attribution above would silently be wrong.
	if tl.swapStart.IsZero() || tl.swapEnd.IsZero() {
		t.Errorf("rolling rotation succeeded but the proxy swap events were not observed: phase attribution is incomplete")
	}
	requireBaselineClean(t, st)
	assertRotatedAndServed(t, st)
	assertNoFailures(t, "rolling", st)
}

// TestTraffic_RestartRotation: the restart strategy. It is NOT presented as
// zero-downtime by design; the assertion is the observed result, and a failure
// here documents the actual downtime rather than contradicting a promise.
func TestTraffic_RestartRotation(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{strategy: "restart"})
	st, samples, rs, re, err := rig.runWithTraffic(t, 8)
	report(t, "restart rotation (8 concurrent new-connection clients)", st, rs, re, "restart")
	reportAttribution(t, "restart", samples, rig.timeline(rs, re))
	if err != nil {
		t.Fatalf("restart rotation failed: %v", err)
	}
	requireBaselineClean(t, st)
	assertRotatedAndServed(t, st)
	assertNoFailures(t, "restart", st)
}

// TestTraffic_CandidateReadinessFailure: the shadow never becomes healthy. It
// must never receive traffic and the original must keep serving.
func TestTraffic_CandidateReadinessFailure(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{strategy: "rolling", failReadiness: true, healthTimeout: "20s"})
	st, samples, rs, re, err := rig.runWithTraffic(t, 8)
	report(t, "candidate readiness failure", st, rs, re, fmt.Sprintf("rotation error=%v", err))
	reportAttribution(t, "readiness-failure", samples, rig.timeline(rs, re))
	if err == nil {
		t.Error("rotation succeeded although the candidate marks itself unhealthy")
	}
	requireBaselineClean(t, st)
	assertNoFailures(t, "readiness-failure", st)
	// Only the original instance may ever have answered.
	all := map[string]int{}
	for _, p := range []phase{phasePre, phaseDuring, phasePost} {
		for b, n := range st[p].backends {
			all[b] += n
		}
	}
	if len(all) != 1 {
		t.Errorf("traffic reached %d backend identities during a failed rotation, want exactly the original: %v", len(all), all)
	}
	in, ierr := rig.cli.ContainerInspect(context.Background(), rig.appName)
	if ierr != nil || in.ID != rig.appID || !in.State.Running {
		t.Errorf("original is not the running holder of %s after a failed rotation (err=%v)", rig.appName, ierr)
	}
	assertOnlyOwnedByRun(t, rig)
}

// TestTraffic_UnsupportedDirectPublishing: a rolling strategy on a service whose
// ports Docker publishes directly must be rejected BEFORE any mutation: the
// original keeps its ID, keeps running and keeps answering. No candidate may be
// created. The strategy is not silently switched to restart.
func TestTraffic_UnsupportedDirectPublishing(t *testing.T) {
	rig := newTrafficRig(t, rigOpts{strategy: "rolling", directPublish: true})
	before := containersWithLabel(t, rig, "dso.owner", ownerID)
	st, samples, rs, re, err := rig.runWithTraffic(t, 4)
	report(t, "rolling rejected for directly published port", st, rs, re, fmt.Sprintf("rotation error=%v", err))
	reportAttribution(t, "rejected-rolling", samples, rig.timeline(rs, re))
	if err == nil {
		t.Fatal("rolling rotation of a directly published service must be rejected before mutation")
	}
	requireBaselineClean(t, st)
	assertNoFailures(t, "rejected-rolling", st)
	if after := containersWithLabel(t, rig, "dso.owner", ownerID); len(after) != len(before) {
		t.Errorf("container set changed on a rejected rotation: before=%d after=%d", len(before), len(after))
	}
	in, ierr := rig.cli.ContainerInspect(context.Background(), rig.appName)
	if ierr != nil || in.ID != rig.appID || !in.State.Running {
		t.Errorf("original was disturbed by a rejected rotation (err=%v)", ierr)
	}
	if len(st[phasePost].backends) != 1 {
		t.Errorf("a rejected rotation changed the serving instance: %v", st[phasePost].backends)
	}
}

func containersWithLabel(t *testing.T, rig *trafficRig, k, v string) []string {
	t.Helper()
	out := dockerCmd(t, "ps", "-a", "-q", "--filter", "label="+k+"="+v,
		"--filter", "label="+dockerguard.LabelRun+"="+dockerguard.Current(t).Config.RunID)
	return strings.Fields(out)
}

// assertOnlyOwnedByRun checks that nothing carrying this run's labels besides
// the original remains running as a leftover candidate after a failed rotation.
func assertOnlyOwnedByRun(t *testing.T, rig *trafficRig) {
	t.Helper()
	list, err := rig.cli.ContainerList(context.Background(), container.ListOptions{All: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	run := dockerguard.Current(t).Config.RunID
	for _, c := range list {
		if c.Labels[dockerguard.LabelRun] != run || c.ID == rig.appID {
			continue
		}
		if c.State == "running" {
			t.Errorf("leftover running candidate %s after a failed rotation", c.ID[:12])
		}
	}
}

// ---------------------------------------------------------------------------
// Failure attribution: rotation events recorded at the real call sites, and a
// pure classification of sample timestamps against them.
// ---------------------------------------------------------------------------

type attrPhase string

const (
	attrBaseline attrPhase = "baseline"      // before TriggerReload was called
	attrPreSwap  attrPhase = "pre-swap"      // rotation running, routing not yet changed
	attrSwap     attrPhase = "swap"          // new backend added .. old backend marked draining
	attrDrain    attrPhase = "drain"         // old backend draining / old container being retired
	attrPost     attrPhase = "post-rotation" // after the drain and the rotation outcome
)

var attrPhases = []attrPhase{attrBaseline, attrPreSwap, attrSwap, attrDrain, attrPost}

// Exact log messages emitted by the production code at the routing events. If
// one is renamed, the rolling test reports the swap as unobserved (an error).
const (
	// proxy.Manager.SwapBackend, immediately after the new backend is added.
	evSwapStart = "proxy: new backend active, draining old"
	// controller OnReady, after SwapBackend returned (old backend is draining).
	evSwapEnd = "proxy: rotation handoff complete, new backend serving"
	// proxy.Manager, DrainWindow after the swap.
	evBackendRemoved = "proxy: old backend removed"
	evSwapReverted   = "proxy: swap reverted, original backend serving again"
	// rotation.RollingStrategy milestones (context only, not phase boundaries
	// except evFinished, which marks the old container as stopped and removed).
	evShadowCreate = "Creating new container"
	evRenamed      = "Rotation complete, new container is active"
	evCleanup      = "Cleaning up backup container with retry"
	evFinished     = "Rotation finished successfully"
)

var trackedEvents = map[string]bool{
	evSwapStart: true, evSwapEnd: true, evBackendRemoved: true, evSwapReverted: true,
	evShadowCreate: true, evRenamed: true, evCleanup: true, evFinished: true,
}

type rotationEvent struct {
	at  time.Time
	msg string
}

// eventRecorder is a zap hook: Entry.Time is taken when the production code
// logs, i.e. at the event itself, not when the test polls for it.
type eventRecorder struct {
	mu     sync.Mutex
	events []rotationEvent
}

func (e *eventRecorder) hook(ent zapcore.Entry) error {
	if !trackedEvents[ent.Message] {
		return nil
	}
	e.mu.Lock()
	e.events = append(e.events, rotationEvent{at: ent.Time, msg: ent.Message})
	e.mu.Unlock()
	return nil
}

func (e *eventRecorder) snapshot() []rotationEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]rotationEvent(nil), e.events...)
}

// rotationTimeline holds the phase boundaries. A zero rotStart means "no
// rotation" (everything is baseline); a zero swapStart means no SwapBackend
// was observed (routing was never switched by a swap).
type rotationTimeline struct {
	rotStart, rotEnd   time.Time
	swapStart, swapEnd time.Time
	swapEndObserved    bool
	drainEnd           time.Time
	events             []rotationEvent
}

func (r *trafficRig) timeline(rotStart, rotEnd time.Time) rotationTimeline {
	return timelineFrom(rotStart, rotEnd, r.events.snapshot())
}

// earliestEvent returns the earliest recorded msg at or after notBefore.
func earliestEvent(ev []rotationEvent, msg string, notBefore time.Time) time.Time {
	var best time.Time
	for _, e := range ev {
		if e.msg != msg || e.at.Before(notBefore) {
			continue
		}
		if best.IsZero() || e.at.Before(best) {
			best = e.at
		}
	}
	return best
}

// timelineFrom derives the boundaries from recorded timestamps only (pure).
// The drain ends at the LATEST of: the old backend's removal from the proxy,
// the old container's retirement (evFinished) and the rotation outcome.
func timelineFrom(rotStart, rotEnd time.Time, ev []rotationEvent) rotationTimeline {
	tl := rotationTimeline{rotStart: rotStart, rotEnd: rotEnd, drainEnd: rotEnd, events: ev}
	if rotStart.IsZero() {
		return tl
	}
	tl.swapStart = earliestEvent(ev, evSwapStart, rotStart)
	if tl.swapStart.IsZero() {
		return tl
	}
	tl.swapEnd = earliestEvent(ev, evSwapEnd, tl.swapStart)
	tl.swapEndObserved = !tl.swapEnd.IsZero()
	if !tl.swapEndObserved {
		tl.swapEnd = tl.swapStart
	}
	for _, at := range []time.Time{
		earliestEvent(ev, evBackendRemoved, tl.swapStart),
		earliestEvent(ev, evFinished, tl.swapStart),
		tl.swapEnd,
	} {
		if at.After(tl.drainEnd) {
			tl.drainEnd = at
		}
	}
	return tl
}

// classifyAt maps an instant onto a phase. Boundaries: rotStart belongs to
// pre-swap, swapStart and swapEnd to swap, drainEnd to drain.
func classifyAt(tl rotationTimeline, at time.Time) attrPhase {
	switch {
	case tl.rotStart.IsZero() || at.Before(tl.rotStart):
		return attrBaseline
	case tl.swapStart.IsZero():
		if tl.rotEnd.IsZero() || !at.After(tl.rotEnd) {
			return attrPreSwap
		}
		return attrPost
	case at.Before(tl.swapStart):
		return attrPreSwap
	case !at.After(tl.swapEnd):
		return attrSwap
	case !at.After(tl.drainEnd):
		return attrDrain
	default:
		return attrPost
	}
}

// classifySample returns the phase the request STARTED in (when the proxy made
// its routing decision) and the phase it ENDED in; they differ for a sample
// that spans a boundary.
func classifySample(tl rotationTimeline, s sample) (startPhase, endPhase attrPhase) {
	return classifyAt(tl, s.start), classifyAt(tl, s.end)
}

type phaseAttribution struct {
	total, failed int
	spanning      int // samples that ended in a later phase than they started in
	kinds         map[string]int
}

// attribute groups samples by start phase and returns the failed samples.
func attribute(samples []sample, tl rotationTimeline) (map[attrPhase]*phaseAttribution, []sample) {
	out := map[attrPhase]*phaseAttribution{}
	for _, p := range attrPhases {
		out[p] = &phaseAttribution{kinds: map[string]int{}}
	}
	var failed []sample
	for _, s := range samples {
		sp, ep := classifySample(tl, s)
		pa := out[sp]
		pa.total++
		if sp != ep {
			pa.spanning++
		}
		if !s.ok {
			pa.failed++
			pa.kinds[s.failKind]++
			failed = append(failed, s)
		}
	}
	sort.Slice(failed, func(i, j int) bool { return failed[i].start.Before(failed[j].start) })
	return out, failed
}

// maxFailedSampleLines bounds the per-sample log; counts are always complete.
const maxFailedSampleLines = 200

func reportAttribution(t *testing.T, label string, samples []sample, tl rotationTimeline) {
	t.Helper()
	const ts = "15:04:05.000000"
	off := func(at time.Time) string {
		if at.IsZero() {
			return "not observed"
		}
		if tl.rotStart.IsZero() {
			return at.Format(ts)
		}
		return fmt.Sprintf("%s (rot%+v)", at.Format(ts), at.Sub(tl.rotStart).Round(time.Microsecond))
	}
	t.Logf("=== FAILURE ATTRIBUTION: %s ===", label)
	if tl.rotStart.IsZero() {
		t.Logf("no rotation: every sample is baseline")
	} else {
		t.Logf("timeline: rotation_start=%s swap_start=%s swap_end=%s (observed=%v) drain_end=%s rotation_outcome=%s",
			off(tl.rotStart), off(tl.swapStart), off(tl.swapEnd), tl.swapEndObserved, off(tl.drainEnd), off(tl.rotEnd))
		if tl.swapStart.IsZero() {
			t.Logf("no SwapBackend observed: rotation-window samples are pre-swap (routing never switched by a swap)")
		}
		evs := append([]rotationEvent(nil), tl.events...)
		sort.Slice(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
		for _, e := range evs {
			t.Logf("event %s %q", off(e.at), e.msg)
		}
	}
	byPhase, failed := attribute(samples, tl)
	for _, p := range attrPhases {
		pa := byPhase[p]
		t.Logf("[%s] requests=%d failed=%d spanning_into_later_phase=%d failure_kinds=%v", p, pa.total, pa.failed, pa.spanning, pa.kinds)
	}
	for i, s := range failed {
		if i == maxFailedSampleLines {
			t.Logf("... %d further failed samples not listed (counts above are complete)", len(failed)-i)
			break
		}
		sp, ep := classifySample(tl, s)
		backend := s.backend
		if backend == "" {
			backend = "unknown (no response body)"
		}
		t.Logf("FAILED start=%s end=%s elapsed=%v phase=%s->%s kind=%s status=%d backend=%s client=%s err=%q",
			off(s.start), off(s.end), s.latency, sp, ep, s.failKind, s.status, backend, s.localAddr, s.errText)
	}
}

// reportLoad logs request count, throughput, failures and latency.
func reportLoad(t *testing.T, label string, samples []sample, elapsed time.Duration) {
	t.Helper()
	var lat []time.Duration
	var sum time.Duration
	failed := 0
	for _, s := range samples {
		lat = append(lat, s.latency)
		sum += s.latency
		if !s.ok {
			failed++
		}
	}
	mean := time.Duration(0)
	if len(lat) > 0 {
		mean = sum / time.Duration(len(lat))
	}
	t.Logf("=== LOAD: %s === requests=%d duration=%v throughput=%.0f req/s failed=%d latency p50=%v p99=%v max=%v mean=%v",
		label, len(samples), elapsed.Round(time.Millisecond), float64(len(samples))/elapsed.Seconds(), failed,
		pct(lat, .50), pct(lat, .99), pct(lat, 1), mean)
}

// ---------------------------------------------------------------------------
// Test backend: a bounded, non-forking static Go HTTP server.
//
// Request semantics kept from busybox httpd: GET / over a new connection gets
// 200 with the per-start identity file as the body and the connection closed
// after the response (HTTP/1.0 without keep-alive). Concurrency: one goroutine
// per connection, at most -max-conns (64, above the 20 clients) served at once;
// further connections wait in the kernel accept queue (somaxconn) instead of
// overflowing a tiny backlog. It is still bounded and honest: it never retries,
// never answers for another instance, and a connection the proxy cannot
// establish (refused, reset, dead container) still surfaces to the client as a
// failure. On SIGTERM it stops accepting and finishes in-flight requests
// (graceful), so a proxy that kept routing to a retired backend would see
// refusals rather than being masked by a process that ignores SIGTERM.
// ---------------------------------------------------------------------------

const trafficBackendSource = `package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
)

type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &slotConn{Conn: c, release: func() { <-l.slots }}, nil
}

type slotConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *slotConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func main() {
	listen := flag.String("listen", ":80", "listen address")
	bodyPath := flag.String("body", "/www/index.html", "identity file served at /")
	maxConns := flag.Int("max-conns", 64, "maximum concurrently served connections")
	flag.Parse()
	body, err := os.ReadFile(*bodyPath)
	if err != nil {
		log.Fatalf("read body: %v", err)
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	done := make(chan struct{})
	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		close(done)
	}()
	if err := srv.Serve(&limitListener{Listener: ln, slots: make(chan struct{}, *maxConns)}); err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
	<-done
}
`

// daemonGoArch maps the daemon's reported architecture (uname -m style) to a
// GOARCH; "" when unknown.
func daemonGoArch(dockerArch string) string {
	switch strings.ToLower(strings.TrimSpace(dockerArch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "armhf", "arm":
		return "arm"
	case "s390x":
		return "s390x"
	case "ppc64le":
		return "ppc64le"
	case "riscv64":
		return "riscv64"
	}
	return ""
}

// buildTrafficBackend compiles trafficBackendSource (stdlib only, no network,
// no module downloads) as a static binary for goos/goarch.
func buildTrafficBackend(t testing.TB, goos, goarch string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the traffic backend is built at test time and needs the go toolchain on PATH: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(trafficBackendSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module dsoitbackend\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, backendBinaryName)
	cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags=-s -w", "-o", out, ".") // #nosec G204 -- fixed args
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GOOS", "GOARCH", "CGO_ENABLED", "GOFLAGS", "GOWORK", "GOTOOLCHAIN":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=local")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build traffic backend for %s/%s: %v\n%s", goos, goarch, err, b)
	}
	return out
}

// prepareBackendVolume builds the backend for the daemon's architecture and
// puts it on a run-labelled volume through a never-started busybox helper and
// the Docker archive API. Only the already-pulled busybox image is used. The
// volume is removed at test end (and by the guard's run cleanup otherwise).
func prepareBackendVolume(t *testing.T, cli *client.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	goarch := ""
	if info, err := cli.Info(ctx); err == nil {
		goarch = daemonGoArch(info.Architecture)
		if goarch == "" {
			t.Logf("daemon architecture %q not recognised; falling back to %s", info.Architecture, runtime.GOARCH)
		}
	} else {
		t.Logf("daemon info unavailable (%v); falling back to %s", err, runtime.GOARCH)
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	bin, err := os.ReadFile(buildTrafficBackend(t, "linux", goarch))
	if err != nil {
		t.Fatalf("read backend binary: %v", err)
	}

	sess := dockerguard.Current(t)
	vol := uniqueName(t, "dso-it-traffic-backend")
	dockerCmd(t, append(append([]string{"volume", "create"}, sess.LabelArgs()...), vol)...)
	t.Cleanup(func() {
		if out, err := sess.Docker(t, "volume", "rm", "-f", vol); err != nil {
			t.Logf("remove backend volume %s: %v %s", vol, err, out)
		}
	})

	helperArgs := append([]string{"create"}, sess.LabelArgs()...)
	helperArgs = append(helperArgs, "-v", vol+":"+backendMountDir, testImage, "true")
	helper := dockerCmd(t, helperArgs...)
	defer func() { _ = cli.ContainerRemove(context.Background(), helper, container.RemoveOptions{Force: true}) }()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: backendBinaryName, Mode: 0o755, Size: int64(len(bin)), ModTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bin); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cli.CopyToContainer(ctx, helper, backendMountDir, &buf, container.CopyToContainerOptions{}); err != nil {
		t.Fatalf("copy backend onto volume: %v", err)
	}
	t.Logf("traffic backend: static Go server linux/%s (%d bytes) on volume %s", goarch, len(bin), vol)
	return vol
}

// ---------------------------------------------------------------------------
// Docker-free unit tests (they never call dockerguard.Current, so they run
// with or without DSO_INTEGRATION_TESTS).
// ---------------------------------------------------------------------------

// recordingTB captures Errorf/Fatalf so the strict assertions can be exercised
// on synthetic data. Fatalf only records; callers here do not rely on Goexit.
type recordingTB struct {
	testing.TB
	errs, fatals []string
}

func (r *recordingTB) Helper() {}
func (r *recordingTB) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}
func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
}

// synthTimeline: rotation at +3s, swap 5.000s..5.002s, drain until 10.5s, and
// the rotation outcome at 10.4s (the old backend removal lands after it).
func synthTimeline(base time.Time) rotationTimeline {
	at := func(d time.Duration) time.Time { return base.Add(d) }
	return timelineFrom(at(3*time.Second), at(10400*time.Millisecond), []rotationEvent{
		{at(4 * time.Second), evShadowCreate},
		{at(5 * time.Second), evSwapStart},
		{at(5002 * time.Millisecond), evSwapEnd},
		{at(10300 * time.Millisecond), evFinished},
		{at(10500 * time.Millisecond), evBackendRemoved},
	})
}

func TestTrafficAttribution_TimelineFromEvents(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	tl := synthTimeline(base)
	if want := base.Add(5 * time.Second); !tl.swapStart.Equal(want) {
		t.Errorf("swapStart=%v want %v", tl.swapStart, want)
	}
	if want := base.Add(5002 * time.Millisecond); !tl.swapEnd.Equal(want) || !tl.swapEndObserved {
		t.Errorf("swapEnd=%v observed=%v want %v", tl.swapEnd, tl.swapEndObserved, want)
	}
	if want := base.Add(10500 * time.Millisecond); !tl.drainEnd.Equal(want) {
		t.Errorf("drainEnd=%v want the latest of removal/finished/outcome %v", tl.drainEnd, want)
	}

	// Events before the rotation started are not this rotation's.
	stale := timelineFrom(base.Add(3*time.Second), base.Add(9*time.Second), []rotationEvent{{base.Add(time.Second), evSwapStart}})
	if !stale.swapStart.IsZero() || !stale.drainEnd.Equal(base.Add(9*time.Second)) {
		t.Errorf("a swap event before rotation start must be ignored: %+v", stale)
	}
	// Swap start without a handoff-complete event: the swap end is not invented.
	partial := timelineFrom(base, base.Add(9*time.Second), []rotationEvent{{base.Add(2 * time.Second), evSwapStart}})
	if partial.swapEndObserved || !partial.swapEnd.Equal(partial.swapStart) {
		t.Errorf("missing swap end must be reported as unobserved: %+v", partial)
	}
	// Out-of-order recording does not change the result.
	rev := timelineFrom(base, base.Add(9*time.Second), []rotationEvent{
		{base.Add(3 * time.Second), evSwapStart}, {base.Add(2 * time.Second), evSwapStart},
	})
	if !rev.swapStart.Equal(base.Add(2 * time.Second)) {
		t.Errorf("swapStart must be the earliest event, got %v", rev.swapStart)
	}
}

func TestTrafficAttribution_ClassifyBoundaries(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	tl := synthTimeline(base)
	at := func(d time.Duration) time.Time { return base.Add(d) }
	cases := []struct {
		name string
		at   time.Time
		want attrPhase
	}{
		{"before rotation", at(2999 * time.Millisecond), attrBaseline},
		{"rotation start", at(3 * time.Second), attrPreSwap},
		{"just before swap", at(5*time.Second - time.Nanosecond), attrPreSwap},
		{"swap start", at(5 * time.Second), attrSwap},
		{"inside swap", at(5001 * time.Millisecond), attrSwap},
		{"swap end", at(5002 * time.Millisecond), attrSwap},
		{"just after swap end", at(5002*time.Millisecond + time.Nanosecond), attrDrain},
		{"after rotation outcome, before removal", at(10450 * time.Millisecond), attrDrain},
		{"drain end", at(10500 * time.Millisecond), attrDrain},
		{"just after drain", at(10500*time.Millisecond + time.Nanosecond), attrPost},
	}
	for _, c := range cases {
		if got := classifyAt(tl, c.at); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}

	none := timelineFrom(at(3*time.Second), at(8*time.Second), nil) // rotation, no swap observed
	for _, c := range []struct {
		at   time.Time
		want attrPhase
	}{{at(time.Second), attrBaseline}, {at(5 * time.Second), attrPreSwap}, {at(8 * time.Second), attrPreSwap}, {at(9 * time.Second), attrPost}} {
		if got := classifyAt(none, c.at); got != c.want {
			t.Errorf("no-swap timeline at %v: got %s want %s", c.at.Sub(base), got, c.want)
		}
	}
	if got := classifyAt(rotationTimeline{}, at(time.Hour)); got != attrBaseline {
		t.Errorf("no rotation: got %s want baseline", got)
	}
}

func TestTrafficAttribution_SpanningSamples(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	tl := synthTimeline(base)
	at := func(d time.Duration) time.Time { return base.Add(d) }
	cases := []struct {
		s          sample
		start, end attrPhase
	}{
		{sample{start: at(4 * time.Second), end: at(6 * time.Second)}, attrPreSwap, attrDrain},
		{sample{start: at(4999 * time.Millisecond), end: at(5001 * time.Millisecond)}, attrPreSwap, attrSwap},
		{sample{start: at(5001 * time.Millisecond), end: at(7 * time.Second)}, attrSwap, attrDrain},
		{sample{start: at(10 * time.Second), end: at(12 * time.Second)}, attrDrain, attrPost},
		{sample{start: at(2 * time.Second), end: at(4 * time.Second)}, attrBaseline, attrPreSwap},
	}
	for i, c := range cases {
		if sp, ep := classifySample(tl, c.s); sp != c.start || ep != c.end {
			t.Errorf("case %d: got %s->%s want %s->%s", i, sp, ep, c.start, c.end)
		}
	}
	byPhase, _ := attribute([]sample{cases[1].s}, tl)
	if byPhase[attrPreSwap].spanning != 1 {
		t.Errorf("a boundary-spanning sample must be counted as spanning")
	}
}

// synthTraffic returns clean samples every 10ms over [0, 20s) plus extra.
func synthTraffic(base time.Time, extra ...sample) []sample {
	var out []sample
	for d := time.Duration(0); d < 20*time.Second; d += 10 * time.Millisecond {
		out = append(out, sample{start: base.Add(d), end: base.Add(d + time.Millisecond), ok: true, status: 200, backend: "a"})
	}
	return append(out, extra...)
}

// TestTrafficAssertions_StrictInSwapAndDrain proves the attribution did not
// weaken the pass/fail rules: one failure in the swap window, or in the drain
// window (including the part after the rotation outcome), fails the test.
func TestTrafficAssertions_StrictInSwapAndDrain(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	tl := synthTimeline(base)
	timeout := func(d time.Duration) sample {
		return sample{start: base.Add(d), end: base.Add(d + 2*time.Second), failKind: "read_timeout"}
	}
	cases := []struct {
		name      string
		fail      sample
		wantPhase attrPhase
	}{
		{"swap", timeout(5001 * time.Millisecond), attrSwap},
		{"drain", timeout(7 * time.Second), attrDrain},
		{"drain after rotation outcome", timeout(10450 * time.Millisecond), attrDrain},
		{"pre-swap", timeout(4 * time.Second), attrPreSwap},
		{"post-rotation", timeout(15 * time.Second), attrPost},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, _ := classifySample(tl, c.fail); got != c.wantPhase {
				t.Fatalf("synthetic failure classified %s, want %s", got, c.wantPhase)
			}
			st := collect(synthTraffic(base, c.fail), tl.rotStart, tl.rotEnd)
			rec := &recordingTB{TB: t}
			requireBaselineClean(rec, st)
			assertNoFailures(rec, "synthetic", st)
			if len(rec.fatals) != 0 {
				t.Errorf("baseline was clean, requireBaselineClean must not fail: %v", rec.fatals)
			}
			if len(rec.errs) != 1 {
				t.Fatalf("assertNoFailures must report exactly one failed phase, got %v", rec.errs)
			}
			byPhase, failed := attribute(synthTraffic(base, c.fail), tl)
			if byPhase[c.wantPhase].failed != 1 || len(failed) != 1 {
				t.Errorf("attribution lost the failure: %+v", byPhase[c.wantPhase])
			}
		})
	}

	t.Run("clean set passes", func(t *testing.T) {
		st := collect(synthTraffic(base), tl.rotStart, tl.rotEnd)
		rec := &recordingTB{TB: t}
		requireBaselineClean(rec, st)
		assertNoFailures(rec, "synthetic", st)
		if len(rec.errs)+len(rec.fatals) != 0 {
			t.Errorf("a clean sample set must pass: errs=%v fatals=%v", rec.errs, rec.fatals)
		}
	})

	t.Run("baseline failure is fatal", func(t *testing.T) {
		st := collect(synthTraffic(base, timeout(time.Second)), tl.rotStart, tl.rotEnd)
		rec := &recordingTB{TB: t}
		requireBaselineClean(rec, st)
		if len(rec.fatals) != 1 {
			t.Errorf("a baseline failure must fail requireBaselineClean, got %v", rec.fatals)
		}
	})
}

func TestTrafficBackend_DaemonArch(t *testing.T) {
	for in, want := range map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64", "armv7l": "arm", "weird": ""} {
		if got := daemonGoArch(in); got != want {
			t.Errorf("daemonGoArch(%q)=%q want %q", in, got, want)
		}
	}
}

// TestTrafficBackend_LocalSemantics builds the backend for the host and drives
// it directly (no Docker, no proxy) with the traffic client at 20 workers: every
// request must succeed with 200 and the identity body, connections must close
// after the response (a keep-alive would show up as read_timeout), and SIGTERM
// must shut it down gracefully. This validates the server, not the container
// network or the proxy.
func TestTrafficBackend_LocalSemantics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals differ on windows")
	}
	bin := buildTrafficBackend(t, runtime.GOOS, runtime.GOARCH)
	dir := t.TempDir()
	identity := "0123456789abcdef"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cmd := exec.Command(bin, "-listen", addr, "-body", filepath.Join(dir, "index.html")) // #nosec G204 -- test binary
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	deadline := time.Now().Add(10 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backend never started listening")
		}
		time.Sleep(50 * time.Millisecond)
	}

	g := startTraffic(addr, control20Workers)
	began := time.Now()
	time.Sleep(3 * time.Second)
	samples := g.finish()
	reportLoad(t, "backend direct (host, 20 workers)", samples, time.Since(began))
	reportAttribution(t, "backend direct", samples, rotationTimeline{})
	if len(samples) < 500 {
		t.Fatalf("too few requests (%d)", len(samples))
	}
	for _, s := range samples {
		if !s.ok || s.status != http.StatusOK || s.backend != identity {
			t.Fatalf("bad response: ok=%v kind=%s status=%d body=%q err=%q", s.ok, s.failKind, s.status, s.backend, s.errText)
		}
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("backend did not exit cleanly on SIGTERM: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("backend did not exit within 15s of SIGTERM")
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Error("backend still accepts connections after SIGTERM")
	}
}

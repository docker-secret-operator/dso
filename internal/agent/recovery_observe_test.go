package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"go.uber.org/zap/zaptest"
)

// A-06b (S4a): bounded tri-state observation, lazy readiness, safe stand-down, Phase 1
// ordering and the mutation log. The Docker daemon is the existing in-memory fakeDaemon
// (recovery_safety_test.go), reached through the existing recoveryMockTransport; a hook
// can intercept any request to inject an error, apply-then-fail, block, or cancel.

// obsFixture is a recFixture whose transport records every request (and every noted
// mutation) in order and lets a test intercept requests.
type obsFixture struct {
	*recFixture
	mu     sync.Mutex
	events []string // "call <METHOD> <path>" and "note <op> <id>", in order
	hook   func(req *http.Request, call string) (*http.Response, bool)
}

func newObsRec(t *testing.T, d *fakeDaemon, originalIDs string) *obsFixture {
	t.Helper()
	of := &obsFixture{}
	cli, err := client.NewClientWithOpts(client.WithVersion("1.41"), client.WithHost("tcp://127.0.0.1:2375"),
		client.WithHTTPClient(&http.Client{Transport: &recoveryMockTransport{reqFunc: func(req *http.Request) (*http.Response, error) {
			call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.41")
			of.mu.Lock()
			of.events = append(of.events, "call "+call)
			hook := of.hook
			of.mu.Unlock()
			if hook != nil {
				if resp, done := hook(req, call); done {
					if resp == nil {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return resp, nil
				}
			}
			return serveFake(d, req), nil
		}}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	logger := zaptest.NewLogger(t)
	st, err := NewStateTracker(t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	if originalIDs != "-" {
		if err := st.StartRotation("vault", "db", originalIDs, ""); err != nil {
			t.Fatal(err)
		}
	}
	ar := NewAutomaticRecovery(cli, logger, st)
	ar.OwnerID = me
	ar.Timings = &recoveryTimings{healthWait: 0, minStableRunning: 30 * time.Second}
	ar.mutations.onNote = func(e mutationEntry) {
		of.mu.Lock()
		of.events = append(of.events, "note "+e.Op+" "+e.ContainerID)
		of.mu.Unlock()
	}
	of.recFixture = &recFixture{t: t, d: d, ar: ar, st: st}
	return of
}

func serveFake(d *fakeDaemon, req *http.Request) *http.Response {
	rec := &captureWriter{h: http.Header{}}
	d.handler().ServeHTTP(rec, req)
	return rec.response()
}

func dockerError(code int, msg string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: stringBody(`{"message":"` + msg + `"}`)}
}

func (of *obsFixture) setHook(h func(req *http.Request, call string) (*http.Response, bool)) {
	of.mu.Lock()
	of.hook = h
	of.mu.Unlock()
}

func (of *obsFixture) eventLog() []string {
	of.mu.Lock()
	defer of.mu.Unlock()
	return append([]string(nil), of.events...)
}

// count returns how many requests match method and path suffix.
func (of *obsFixture) count(method, suffix string) int {
	n := 0
	for _, e := range of.eventLog() {
		if strings.HasPrefix(e, "call "+method+" ") && strings.HasSuffix(e, suffix) {
			n++
		}
	}
	return n
}

func (of *obsFixture) mutationCalls() []string {
	var out []string
	for _, e := range of.eventLog() {
		if strings.HasPrefix(e, "call POST ") && (strings.HasSuffix(e, "/start") || strings.HasSuffix(e, "/stop") || strings.HasSuffix(e, "/rename")) ||
			strings.HasPrefix(e, "call DELETE ") {
			out = append(out, e)
		}
	}
	return out
}

func indexOf(events []string, want string) int {
	for i, e := range events {
		if e == want {
			return i
		}
	}
	return -1
}

func (of *obsFixture) only() *RotationState {
	of.t.Helper()
	recs := of.st.snapshotRecords()
	if len(recs) != 1 {
		of.t.Fatalf("records: %d", len(recs))
	}
	return recs[0]
}

// ---------------------------------------------------------------- classification

func TestObserve_ClassifyRead(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name   string
		parent context.Context
		err    error
		want   observeOutcome
	}{
		{"live/nil", live, nil, obsObserved},
		{"live/not found is an observation", live, fmt.Errorf("wrapped: %w", cerrdefs.ErrNotFound), obsObserved},
		{"live/other error", live, errors.New("daemon error"), obsUnobservable},
		{"live/own per-call deadline", live, context.DeadlineExceeded, obsUnobservable},
		{"cancelled/nil", done, nil, obsCancelled},
		{"cancelled/not found", done, cerrdefs.ErrNotFound, obsCancelled},
		{"cancelled/deadline", done, context.DeadlineExceeded, obsCancelled},
	}
	for _, c := range cases {
		if got := classifyRead(c.parent, c.err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestObserve_ClassifyMutation(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name   string
		parent context.Context
		err    error
		want   mutationClass
	}{
		{"live/nil", live, nil, mutationOK},
		{"live/ordinary error", live, errors.New("boom"), mutationAmbiguous},
		// A mutation has no per-call deadline: a timeout-like error with a live parent is
		// an ordinary ambiguous error, never unobservable and never cancelled.
		{"live/timeout-like error", live, context.DeadlineExceeded, mutationAmbiguous},
		{"live/not found", live, cerrdefs.ErrNotFound, mutationAmbiguous},
		{"cancelled/nil", done, nil, mutationCancelled},
		{"cancelled/error", done, errors.New("boom"), mutationCancelled},
	}
	for _, c := range cases {
		if got := classifyMutation(c.parent, c.err); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestObserve_ContainerPresentAbsentUnobservable(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"))
	of := newObsRec(t, d, "-")
	ctx := context.Background()

	obs := of.ar.observeContainer(ctx, "o1")
	if insp, present, complete := obs.value(); !complete || !present || insp.ID != "o1" || !obs.running() {
		t.Fatalf("present: %+v", obs)
	}
	obs = of.ar.observeContainer(ctx, "missing")
	if _, present, complete := obs.value(); !complete || present {
		t.Fatalf("absent must be a complete observation: %+v", obs)
	}
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		return dockerError(http.StatusInternalServerError, "daemon error"), strings.HasSuffix(call, "/o1/json")
	})
	obs = of.ar.observeContainer(ctx, "o1")
	if _, _, complete := obs.value(); complete || obs.outcome != obsUnobservable {
		t.Fatalf("a failed read must be unobservable: %+v", obs)
	}
}

// The bounded read's OWN deadline (parent live) is unobservable; a parent that is
// cancelled during or before the read is cancelled.
func TestObserve_PerCallTimeoutVersusParentCancellation(t *testing.T) {
	d := newFakeDaemon(healthy("o1", "app"))
	of := newObsRec(t, d, "-")
	of.ar.Timings.observeTimeout = 50 * time.Millisecond
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		return nil, strings.HasSuffix(call, "/json") // block every inspect until its context ends
	})

	t.Run("per-call deadline, parent live", func(t *testing.T) {
		parent := context.Background()
		start := time.Now()
		obs := of.ar.observeContainer(parent, "o1")
		if obs.outcome != obsUnobservable {
			t.Fatalf("outcome %s, want unobservable", obs.outcome)
		}
		if parent.Err() != nil {
			t.Fatal("the parent must still be live")
		}
		if el := time.Since(start); el > 5*time.Second {
			t.Fatalf("the read was not bounded: %s", el)
		}
	})
	t.Run("parent cancelled during the read", func(t *testing.T) {
		of.ar.Timings.observeTimeout = 10 * time.Second
		parent, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		if obs := of.ar.observeContainer(parent, "o1"); obs.outcome != obsCancelled {
			t.Fatalf("outcome %s, want cancelled", obs.outcome)
		}
	})
	t.Run("parent already cancelled: no request", func(t *testing.T) {
		before := of.count("GET", "/o1/json")
		parent, cancel := context.WithCancel(context.Background())
		cancel()
		if obs := of.ar.observeContainer(parent, "o1"); obs.outcome != obsCancelled {
			t.Fatalf("outcome %s, want cancelled", obs.outcome)
		}
		if of.count("GET", "/o1/json") != before {
			t.Fatal("a request was issued on a cancelled parent")
		}
	})
}

// ValidateStateOnStartup's reachability list is bounded by the per-call deadline.
func TestObserve_ValidateStateOnStartupListIsBounded(t *testing.T) {
	d := newFakeDaemon()
	of := newObsRec(t, d, "o1")
	if err := of.st.MarkRollback("vault", "db", "o1"); err != nil {
		t.Fatal(err)
	}
	of.ar.Timings.observeTimeout = 50 * time.Millisecond
	of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
		return nil, call == "GET /containers/json"
	})
	start := time.Now()
	if !of.ar.ValidateStateOnStartup(context.Background()) {
		t.Fatal("an unreachable daemon is not corruption")
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("not bounded: %s", el)
	}
}

// ---------------------------------------------------------------- lazy readiness

// No pending record: Docker is never contacted (no readiness probe is added).
func TestObserve_LazyReadiness_NoPendingRecordNoDockerCall(t *testing.T) {
	of := newObsRec(t, newFakeDaemon(), "-")
	of.run()
	if ev := of.eventLog(); len(ev) != 0 {
		t.Fatalf("Docker contacted with nothing to recover: %v", ev)
	}
}

// With a pending record the first Docker request is the observation of the original:
// no ping or other eager readiness probe precedes it.
func TestObserve_LazyReadiness_FirstCallIsTheObservation(t *testing.T) {
	of := newObsRec(t, newFakeDaemon(healthy("o1", "app")), "o1")
	of.run()
	ev := of.eventLog()
	if len(ev) == 0 || ev[0] != "call GET /containers/o1/json" {
		t.Fatalf("first request %v", ev)
	}
	for _, e := range ev {
		if strings.Contains(e, "_ping") {
			t.Fatalf("eager readiness probe: %v", ev)
		}
	}
}

// ---------------------------------------------------------------- safe stand-down

// An unreachable daemon (every read fails): nothing is mutated, the record is left
// exactly as it was (not escalated, not resolved), and a later pass with a reachable
// daemon resolves it normally.
func TestObserve_SafeStandDown_UnobservableOriginal_TwoPasses(t *testing.T) {
	d := newFakeDaemon(&fakeCtr{id: "o1", name: "app", owner: me, startHealth: "healthy"}, artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	before := of.only()
	of.setHook(func(*http.Request, string) (*http.Response, bool) {
		return dockerError(http.StatusInternalServerError, "daemon unreachable"), true
	})
	of.run()
	if m := of.mutationCalls(); len(m) != 0 {
		t.Fatalf("mutation issued on an incomplete observation: %v", m)
	}
	after := of.only()
	if after.Status != before.Status || after.ErrorMessage != "" || !after.LastUpdate.Equal(before.LastUpdate) {
		t.Fatalf("record changed on stand-down: %+v", after)
	}

	// Pass 2: the daemon answers; the stopped original is started and the record resolves.
	of.setHook(nil)
	of.run()
	if got := of.only().Status; got != "recovered" {
		t.Fatalf("second pass status %s", got)
	}
	if !d.find("o1").running {
		t.Fatal("the original was not started on the second pass")
	}
}

// Phase 1 ordering: every original is observed before any mutation is issued, so an
// original that cannot be observed prevents the start of another one.
func TestObserve_Phase1_AllOriginalsObservedBeforeAnyMutation(t *testing.T) {
	stopped := func(id, name string) *fakeCtr {
		return &fakeCtr{id: id, name: name, owner: me, startHealth: "healthy"}
	}
	t.Run("ordering", func(t *testing.T) {
		d := newFakeDaemon(stopped("o1", "app1"), stopped("o2", "app2"))
		of := newObsRec(t, d, "o1,o2")
		of.run()
		ev := of.eventLog()
		i1, i2 := indexOf(ev, "call GET /containers/o1/json"), indexOf(ev, "call GET /containers/o2/json")
		first := len(ev)
		for i, e := range ev {
			if strings.HasSuffix(e, "/start") {
				first = i
				break
			}
		}
		if i1 < 0 || i2 < 0 || first == len(ev) || i1 > first || i2 > first {
			t.Fatalf("originals not all observed before the first start: %v", ev)
		}
		if of.only().Status != "recovered" {
			t.Fatalf("status %s", of.only().Status)
		}
	})
	t.Run("second original unobservable: no start at all", func(t *testing.T) {
		d := newFakeDaemon(stopped("o1", "app1"), stopped("o2", "app2"))
		of := newObsRec(t, d, "o1,o2")
		of.setHook(func(_ *http.Request, call string) (*http.Response, bool) {
			return dockerError(http.StatusInternalServerError, "daemon error"), call == "GET /containers/o2/json"
		})
		of.run()
		if m := of.mutationCalls(); len(m) != 0 {
			t.Fatalf("mutation issued before every original was observed: %v", m)
		}
		if s := of.only().Status; s != "in_progress" {
			t.Fatalf("status %s, want unchanged in_progress", s)
		}
	})
}

// ---------------------------------------------------------------- mutation log

// Every mutation is noted BEFORE its request is issued (start of an original, stop and
// remove of an artifact).
func TestObserve_MutationNotedBeforeRequest(t *testing.T) {
	d := newFakeDaemon(&fakeCtr{id: "o1", name: "app", owner: me, startHealth: "healthy"}, artifact("n1", "app_dso_new_1700000000"))
	of := newObsRec(t, d, "o1")
	of.run()
	ev := of.eventLog()
	pairs := [][2]string{
		{"note start o1", "call POST /containers/o1/start"},
		{"note stop n1", "call POST /containers/n1/stop"},
		{"note remove n1", "call DELETE /containers/n1"},
	}
	for _, p := range pairs {
		n, c := indexOf(ev, p[0]), indexOf(ev, p[1])
		if n < 0 || c < 0 || n > c {
			t.Fatalf("%q must precede %q: %v", p[0], p[1], ev)
		}
	}
	if len(of.ar.notedMutations()) != 3 {
		t.Fatalf("noted %+v", of.ar.notedMutations())
	}
	if of.only().Status != "recovered" {
		t.Fatalf("status %s", of.only().Status)
	}
}

// Sanity: the hook-based fixture can drive ContainerList through observeContainerList.
func TestObserve_ContainerListOutcomes(t *testing.T) {
	of := newObsRec(t, newFakeDaemon(healthy("o1", "app")), "-")
	if l, out, err := of.ar.observeContainerList(context.Background(), container.ListOptions{All: true}); out != obsObserved || err != nil || len(l) != 1 {
		t.Fatalf("list: %v %s %v", l, out, err)
	}
	of.setHook(func(*http.Request, string) (*http.Response, bool) {
		return dockerError(http.StatusInternalServerError, "down"), true
	})
	if _, out, _ := of.ar.observeContainerList(context.Background(), container.ListOptions{All: true}); out != obsUnobservable {
		t.Fatalf("outcome %s", out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, out, _ := of.ar.observeContainerList(ctx, container.ListOptions{All: true}); out != obsCancelled {
		t.Fatalf("outcome %s", out)
	}
}

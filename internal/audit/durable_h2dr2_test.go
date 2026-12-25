//go:build unix

package audit

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestH2DR2_UnregisteredReportIsRecordedAndForbidsClean(t *testing.T) {
	for name, c := range map[string]struct {
		report       func(d *DurableSink)
		unregistered uint64
	}{
		"registered": {func(*DurableSink) {
			ctx, done := Producing(context.Background())
			defer done()
			Log(ctx, "auth_logout", "u", "", "", "", "success")
		}, 0},
		"no registration": {func(*DurableSink) { Log(context.Background(), "auth_logout", "u", "", "", "", "success") }, 1},
		"registration already ended": {func(*DurableSink) {
			ctx, done := Producing(context.Background())
			done()
			Log(ctx, "auth_logout", "u", "", "", "", "success")
		}, 1},
		"registration with another writer": {func(d *DurableSink) {
			_, p := freshState(t)
			other := plainOpen(t, p)
			SetDurable(other)
			ctx, done := Producing(context.Background())
			SetDurable(d)
			defer done()
			Log(ctx, "auth_logout", "u", "", "", "", "success")
			must(t, other.Close())
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			_, p := freshState(t)
			d := plainOpen(t, p)
			SetDurable(d)
			t.Cleanup(func() { SetDurable(nil) })
			c.report(d)
			if got := d.status().UnregisteredEvents; got != c.unregistered {
				t.Fatalf("unregistered %d, want %d", got, c.unregistered)
			}
			must(t, d.Close())
			if recs, err := ReadVerified(p); err != nil || len(recs) != 1 {
				t.Fatal("the report must never be discarded", len(recs), err)
			}
			if clean := life(t, p).State == lifeClean; clean != (c.unregistered == 0) {
				t.Fatalf("clean=%v with %d unregistered reports", clean, c.unregistered)
			}
		})
	}
}

// Mandatory events in every phase of a shutdown: recorded or counted, never silently, and clean only if nothing
// was lost before the decision.
func TestH2DR2_LateEventPhases(t *testing.T) {
	_, p := freshState(t)
	d := plainOpen(t, p)
	SetDurable(d)
	t.Cleanup(func() { SetDurable(nil) })
	ctx, done := Producing(context.Background())
	Log(ctx, "auth_logout", "before", "", "", "", "success")
	d.Seal()
	Log(ctx, "auth_logout", "after-admission-closed", "", "", "", "success")
	d.BeginShutdown()
	Log(ctx, "auth_logout", "while-draining", "", "", "", "success")
	done()
	must(t, d.Quiesce(context.Background()))
	must(t, d.Close())
	if recs, err := ReadVerified(p); err != nil || len(recs) != 3 || life(t, p).State != lifeClean {
		t.Fatal(len(recs), err)
	}
	before := readFileT(t, p)
	marker := readFileT(t, filepath.Join(filepath.Dir(p), stateFileName))
	failures := DurableWriteFailures()
	Log(context.Background(), "auth_logout", "after-descriptor-closure", "", "", "", "success")
	s := d.status()
	// the security failure of a post-clean event is visible only in memory and the process log
	if s.LostEvents != 1 || s.UnregisteredEvents != 1 || DurableWriteFailures() != failures+1 {
		t.Fatalf("%+v", s)
	}
	if string(before) != string(readFileT(t, p)) || string(marker) != string(readFileT(t, filepath.Join(filepath.Dir(p), stateFileName))) {
		t.Fatal("a closed writer's files were changed")
	}
}

func TestH2DR2_FreshnessGapNeverRevivesAnAuthorization(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, true)
	base := e.sink.now
	var skew time.Duration
	e.sink.now = func() time.Duration { return base() + skew }
	a, op := grantFor(t, e)
	skew = staleFactor*e.sink.interval + time.Second
	e.sink.markVerified() // nobody looked while it was stale; verification is fresh again
	if st := e.sink.status(); !st.CriticalEligible {
		t.Fatalf("precondition: %+v", st)
	}
	if err := a.Consume(context.Background(), op); !errors.Is(err, ErrWriterNotEligible) {
		t.Fatalf("revived after a freshness gap: %v", err)
	}
	fresh, op2 := grantFor(t, e)
	must(t, fresh.Consume(context.Background(), op2))
}

func TestH2DR2_AuthenticationRecordsNeedSchemaV2(t *testing.T) {
	e := newRecEnv(t, RecorderOptions{}, true) // v1
	if _, err := e.rec.Authorize(context.Background(), testOp(t)); !errors.Is(err, ErrWriterNotEligible) {
		t.Fatalf("v1 authorization: %v", err)
	}
	recs, err := ReadVerified(e.p)
	must(t, err)
	if len(recs) != 0 || e.sink.status().SchemaV2 {
		t.Fatalf("something was written or activated automatically: %+v", recs)
	}
	// a restart does not activate either
	must(t, e.rec.Close(context.Background()))
	must(t, e.sink.Close())
	d := plainOpen(t, e.p)
	defer func() { _ = d.Close() }()
	if d.status().SchemaV2 {
		t.Fatal("activated by startup")
	}
}

func TestH2DR2_ReservedAuthenticationKindsCannotBeForged(t *testing.T) {
	e := newAuthEnv(t, RecorderOptions{}, true)
	id, err := NewOperationID()
	must(t, err)
	for _, ev := range []Event{
		{Kind: AuthorizationEvent, User: "u", Status: authorizedStatus, OperationID: id},
		{Kind: OutcomeEvent, User: "u", Status: OutcomeSessionCommitted, OperationID: id},
		{Kind: LifecycleEvent, User: activationUser, Status: lifecycleStatus, OperationID: id},
	} {
		if res, _ := e.sink.AppendEvent(ev); res.Outcome != OutcomeNotStarted || res.Reason != ReasonReserved {
			t.Errorf("legacy append of %s: %+v", ev.Kind, res)
		}
		if res := e.rec.RecordCritical(context.Background(), ev); res.Outcome == OutcomeDurable {
			t.Errorf("recorder accepted forged %s", ev.Kind)
		}
		e.rec.Enqueue(ev)
	}
	must(t, e.rec.Close(context.Background()))
	recs, err := ReadVerified(e.p)
	must(t, err)
	if len(recs) != 1 {
		t.Fatalf("forged records: %+v", recs)
	}
}

// Every goroutine of the audit-reporting packages is classified: registered with the writer, or listed here as one
// that reports nothing. A new goroutine, or a removed registration, fails this test.
func TestH2DR2_EveryGoroutineIsClassified(t *testing.T) {
	// key: package/file:function. Value: why it needs no registration.
	nonProducers := map[string]string{
		"agent/agent.go:Start":                                  "local `docker dso up` process, no durable writer",
		"agent/cache.go:NewSecretCache":                         "cache expiry",
		"agent/server.go:acquireSecret":                         "provider fetch; the caller reports and is registered",
		"agent/server.go:StartSocketServer":                     "listener lifecycle and connection serving; each RPC registers itself",
		"agent/timeout_controller.go:ExecuteWithTimeout":        "no production caller",
		"agent/timeout_controller.go:ExecuteWithRaceProtection": "no production caller",
		"server/ratelimit.go:newRateLimitMiddleware":            "limiter cleanup",
		"server/rest.go:handleEventWS":                          "websocket pumps report nothing",
		"server/rest.go:StartRESTServerSupervised":              "serving; each request registers itself",
		"server/rest.go:startRESTServer":                        "serving, hub and event ingestion; report nothing",
		"watcher/debounce.go:NewEventDebouncer":                 "debounce cleanup",
		"watcher/event_handler.go:startActionPurge":             "map purge",
		"watcher/workerpool.go:Start":                           "no production caller",
	}
	var unclassified []string
	registered := map[string]int{}
	for _, pkg := range []string{"agent", "watcher", "server"} {
		files, err := filepath.Glob(filepath.Join("..", pkg, "*.go"))
		must(t, err)
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, f, nil, 0)
			must(t, err)
			for _, decl := range af.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				key := pkg + "/" + filepath.Base(f) + ":" + fd.Name.Name
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					var list []ast.Stmt
					switch b := n.(type) {
					case *ast.BlockStmt:
						list = b.List
					case *ast.CaseClause:
						list = b.Body
					case *ast.CommClause:
						list = b.Body
					}
					for i, s := range list {
						g, ok := s.(*ast.GoStmt)
						if !ok {
							continue
						}
						if i > 0 && registeredGoroutine(list[i-1], g) {
							registered[key]++
						} else if nonProducers[key] == "" {
							unclassified = append(unclassified, key+" line "+strconv.Itoa(fset.Position(g.Pos()).Line))
						}
					}
					return true
				})
			}
		}
	}
	sort.Strings(unclassified)
	if len(unclassified) > 0 {
		t.Errorf("goroutines neither registered nor classified:\n%s", strings.Join(unclassified, "\n"))
	}
	want := map[string]int{"agent/trigger.go:ExecuteRotationDecision": 1, "agent/trigger.go:StartPolling": 1,
		"watcher/controller.go:StartEventLoop": 2, "watcher/controller.go:daemonEventLoop": 1,
		// TriggerReload lost its project-wide "docker compose up" goroutine with OD-D34.
		"watcher/controller.go:TriggerReload": 3, "watcher/managed_delivery.go:RequestGateReconcile": 1}
	for k, n := range want {
		if registered[k] != n {
			t.Errorf("%s: %d registered goroutines, want %d", k, registered[k], n)
		}
	}
}

// registeredGoroutine: the statement before `go` takes a registration and the goroutine defers its end.
func registeredGoroutine(prev ast.Stmt, g *ast.GoStmt) bool {
	as, ok := prev.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 {
		return false
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Producing" && sel.Sel.Name != "TrackProducer") {
		return false
	}
	end, ok := as.Lhs[len(as.Lhs)-1].(*ast.Ident)
	fl, isLit := g.Call.Fun.(*ast.FuncLit)
	if !ok || !isLit {
		return false
	}
	for _, s := range fl.Body.List {
		if d, ok := s.(*ast.DeferStmt); ok {
			if id, ok := d.Call.Fun.(*ast.Ident); ok && id.Name == end.Name {
				return true
			}
		}
	}
	return false
}

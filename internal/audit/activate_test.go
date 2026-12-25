//go:build unix

package audit

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func asRootActivation(o openOptions) activateOptions {
	return activateOptions{euid: func() int { return 0 }, open: o}
}

func initialized(t *testing.T) (dir, p string) {
	t.Helper()
	dir = ownedDir(t)
	p = filepath.Join(dir, "audit.jsonl")
	must(t, initializeLedger(p, openOptions{}))
	return dir, p
}

// v1History is a cleanly closed v1 ledger with records.
func v1History(t *testing.T) (dir, p string, before []byte) {
	t.Helper()
	dir, p = initialized(t)
	d, err := OpenDurable(p)
	must(t, err)
	must(t, d.Append("auth_login", "u", "", "", "", "success"))
	must(t, d.Append("auth_logout", "u", "", "", "", "success"))
	must(t, d.Close())
	return dir, p, readFileT(t, p)
}

func TestActivate_KeepsHistoryActivatesOnceAndAuthorizes(t *testing.T) {
	dir, p, before := v1History(t)
	already, err := activateSchema(p, false, asRootActivation(openOptions{}))
	if err != nil || already {
		t.Fatal(already, err)
	}
	after := readFileT(t, p)
	if !bytes.HasPrefix(after, before) || recordsOfEvent(t, p, ActivationEvent) != 1 {
		t.Fatal("history rewritten or activation not recorded once")
	}
	m := readMarkerFile(t, dir)
	if m.Schema != (markerSchema{2, "done"}) || m.Lifecycle.State != lifeClean || m.Incident != nil {
		t.Fatalf("%+v", m)
	}
	snapshot := snapshotFiles(t, dir)
	if already, err = activateSchema(p, false, asRootActivation(openOptions{})); err != nil || !already {
		t.Fatal(already, err)
	}
	requireUnchanged(t, dir, snapshot)
	d, err := OpenDurable(p) // normal startup
	must(t, err)
	r, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	r.Start()
	id, err := NewOperationID()
	must(t, err)
	op, err := NewSecretReleaseOperation(id, "u", "p", "s", "")
	must(t, err)
	grant, err := r.Authorize(t.Context(), op)
	must(t, err)
	must(t, grant.Consume(t.Context(), op))
	must(t, r.Close(t.Context()))
	must(t, d.Close())
	d, err = OpenDurable(p) // and again: v2 stays v2
	must(t, err)
	must(t, d.Close())
	if recordsOfEvent(t, p, ActivationEvent) != 1 {
		t.Fatal("activated again")
	}
}

func TestActivate_RefusalsChangeNothing(t *testing.T) {
	refused := func(t *testing.T, dir, p string, o activateOptions, resume bool, want error) {
		t.Helper()
		before := snapshotFiles(t, dir)
		if _, err := activateSchema(p, resume, o); !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
		requireUnchanged(t, dir, before)
	}
	t.Run("not root", func(t *testing.T) {
		dir, p, _ := v1History(t)
		refused(t, dir, p, activateOptions{euid: func() int { return 1000 }}, false, ErrNotAuthorized)
	})
	t.Run("uninitialized", func(t *testing.T) {
		dir := ownedDir(t)
		refused(t, dir, filepath.Join(dir, "audit.jsonl"), asRootActivation(openOptions{}), false, ErrAuditNotInitialized)
	})
	t.Run("writer owns the ledger", func(t *testing.T) {
		dir, p := initialized(t)
		d, err := OpenDurable(p)
		must(t, err)
		defer func() { _ = d.Close() }()
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrAuditLocked)
	})
	t.Run("unclean writer", func(t *testing.T) {
		dir, p := initialized(t)
		d, err := OpenDurable(p)
		must(t, err)
		abandon(d)
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrActivationRefused)
	})
	t.Run("open incident", func(t *testing.T) {
		dir, p, _ := openIncident(t)
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrActivationRefused)
	})
	t.Run("open incident after a clean stop", func(t *testing.T) {
		dir, p, _ := openIncident(t)
		m := readMarkerFile(t, dir)
		m.Lifecycle.State = lifeClean
		writeMarkerFile(t, dir, m)
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrActivationRefused)
	})
	t.Run("torn tail", func(t *testing.T) {
		dir, p, before := v1History(t)
		must(t, os.WriteFile(p, append(before, []byte(goldenLines[2][:40])...), 0o600))
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrActivationRefused)
	})
	t.Run("corrupt ledger", func(t *testing.T) {
		dir, p, before := v1History(t)
		must(t, os.WriteFile(p, bytes.Replace(before, []byte(`"u"`), []byte(`"x"`), 1), 0o600))
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrChain)
	})
	t.Run("invalid marker", func(t *testing.T) {
		dir, p, _ := v1History(t)
		must(t, os.WriteFile(filepath.Join(dir, stateFileName), []byte("{}"), 0o600))
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrAuditMarker)
	})
	t.Run("unsupported schema", func(t *testing.T) {
		dir, p, _ := v1History(t)
		raw := bytes.Replace(mustMarkerBytes(t, dir), []byte(`"version":1`), []byte(`"version":3`), 1)
		must(t, os.WriteFile(filepath.Join(dir, stateFileName), raw, 0o600))
		refused(t, dir, p, asRootActivation(openOptions{}), false, ErrAuditSchema)
	})
	t.Run("nothing to resume", func(t *testing.T) {
		dir, p, _ := v1History(t)
		refused(t, dir, p, asRootActivation(openOptions{}), true, ErrActivationRefused)
	})
}

// An activated ledger can never be continued with a v1 record, and a marker claiming v1 over it is refused.
func TestActivate_DowngradeIsRefused(t *testing.T) {
	dir, p, _ := v1History(t)
	_, err := activateSchema(p, false, asRootActivation(openOptions{}))
	must(t, err)
	m := readMarkerFile(t, dir)
	m.Schema = markerSchema{1, "none"}
	writeMarkerFile(t, dir, m)
	before := snapshotFiles(t, dir)
	if d, err := OpenDurable(p); !errors.Is(err, ErrAuditSchema) {
		if d != nil {
			_ = d.Close()
		}
		t.Fatal(err)
	}
	if _, err := activateSchema(p, false, asRootActivation(openOptions{})); !errors.Is(err, ErrAuditSchema) {
		t.Fatal("re-activation over a downgraded marker:", err)
	}
	requireUnchanged(t, dir, before)
}

func TestActivate_ConcurrentAttemptsRecordOneActivation(t *testing.T) {
	_, p, _ := v1History(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			already, err := activateSchema(p, false, asRootActivation(openOptions{}))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && !already:
				won++
			case err == nil, errors.Is(err, ErrAuditLocked), errors.Is(err, ErrActivationPending), errors.Is(err, ErrActivationRefused):
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || recordsOfEvent(t, p, ActivationEvent) != 1 {
		t.Fatal(won)
	}
}

// activationFault fails the activation record's write or sync.
type activationFault struct {
	*os.File
	write, sync error
}

func (f *activationFault) Write(b []byte) (int, error) {
	if f.write != nil {
		return 0, f.write
	}
	return f.File.Write(b)
}

func (f *activationFault) Sync() error {
	if f.sync != nil {
		return f.sync
	}
	return f.File.Sync()
}

// Every persistence failure is reported as uncertain, blocks a normal start while pending, never records the
// activation twice and is completed only by the explicit reconciliation.
func TestActivate_PersistenceFailuresNeedExplicitReconciliation(t *testing.T) {
	for name, fail := range map[string]func(*openOptions){
		"record write": func(o *openOptions) {
			o.wrapFile = func(f auditFile) auditFile { return &activationFault{File: f.(*os.File), write: syscall.ENOSPC} }
		},
		"record fsync": func(o *openOptions) {
			o.wrapFile = func(f auditFile) auditFile { return &activationFault{File: f.(*os.File), sync: syscall.EIO} }
		},
		"final marker": func(o *openOptions) {
			renames := 0
			o.fsFault = func(step string) error {
				if step == "rename" {
					// 1: active lifecycle, 2: pending, 3: done
					if renames++; renames >= 3 {
						return syscall.EIO
					}
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, p, before := v1History(t)
			var o openOptions
			fail(&o)
			if _, err := activateSchema(p, false, asRootActivation(o)); !errors.Is(err, ErrActivationUncertain) {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(readFileT(t, p), before) {
				t.Fatal("history changed")
			}
			if s := readMarkerFile(t, dir).Schema; s != (markerSchema{2, "pending"}) {
				t.Fatalf("%+v", s)
			}
			snapshot := snapshotFiles(t, dir)
			if _, err := OpenDurable(p); !errors.Is(err, ErrActivationPending) {
				t.Fatal("normal start:", err)
			}
			if _, err := activateSchema(p, false, asRootActivation(openOptions{})); !errors.Is(err, ErrActivationPending) {
				t.Fatal(err)
			}
			requireUnchanged(t, dir, snapshot)
			if _, err := activateSchema(p, true, asRootActivation(openOptions{})); err != nil {
				t.Fatal("reconciliation:", err)
			}
			if readMarkerFile(t, dir).Schema != (markerSchema{2, "done"}) || recordsOfEvent(t, p, ActivationEvent) != 1 {
				t.Fatal("not reconciled to exactly one activation")
			}
		})
	}
}

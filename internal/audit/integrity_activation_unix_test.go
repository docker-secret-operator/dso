//go:build unix

package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func integrityRecorder(t *testing.T, d *DurableSink) *Recorder {
	t.Helper()
	r, err := NewRecorder(d, RecorderOptions{})
	must(t, err)
	r.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.Close(ctx)
	})
	return r
}

func TestIntegrityMarker_FormatThreeAndRestrictedOnEveryOpen(t *testing.T) {
	sink, _, p := h1aSink(t)
	if sink.IntegrityActivated() {
		t.Fatal("a new ledger is not activated")
	}
	must(t, sink.MarkIntegrityActivated([16]byte{1}, [16]byte{2}))
	must(t, sink.MarkIntegrityActivated([16]byte{1}, [16]byte{2})) // repeatable
	if err := sink.MarkIntegrityActivated([16]byte{9}, [16]byte{2}); !errors.Is(err, ErrIntegrityIdentity) {
		t.Fatalf("%v", err)
	}
	if !sink.IntegrityActivated() {
		t.Fatal("not restricted at once")
	}
	m := readMarkerFile(t, filepath.Dir(p))
	if m.Format != 3 || m.Integrity == nil {
		t.Fatalf("%+v", m)
	}
	must(t, sink.Close())
	d, err := openWith(p, openOptions{})
	must(t, err)
	defer func() { _ = d.Close() }()
	if !d.IntegrityActivated() || d.ineligible(d.snap.Load(), d.snap.Load().lifeID) == "" {
		t.Fatal("an activated ledger opened unrestricted")
	}
	if l, a, ok := d.IntegrityIdentity(); !ok || l[:2] != "01" || a[:2] != "02" {
		t.Fatalf("%q %q", l, a)
	}
}

func TestIntegrityEvidenceFileAloneRestricts(t *testing.T) {
	sink, dir, p := h1aSink(t)
	must(t, sink.Close())
	must(t, os.MkdirAll(filepath.Join(dir, "integrity"), 0o700))
	must(t, os.WriteFile(IntegrityStatePath(p), []byte("anything"), 0o600))
	d, err := openWith(p, openOptions{})
	must(t, err)
	defer func() { _ = d.Close() }()
	if !d.IntegrityActivated() {
		t.Fatal("a marker without integrity beside activation state opened unrestricted")
	}
}

func TestIntegrityMarkerCodecIsStrict(t *testing.T) {
	sink, dir, _ := h1aSink(t)
	must(t, sink.Close())
	base := readMarkerFile(t, dir)
	ok := base
	ok.Format, ok.Integrity = 3, &markerIntegrity{LedgerID: "0123456789abcdef0123456789abcdef", ActivationID: "0123456789abcdef0123456789abcdef"}
	if _, err := decodeMarker(encodeMarker(ok)); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(m *stateMarker){
		"format 3 without integrity": func(m *stateMarker) { m.Format, m.Integrity = 3, nil },
		"format 2 with integrity":    func(m *stateMarker) { m.Format = 2 },
		"bad identity":               func(m *stateMarker) { m.Integrity = &markerIntegrity{"x", "y"} },
		"format 4":                   func(m *stateMarker) { m.Format = 4 },
	} {
		m := ok
		edit(&m)
		if _, err := decodeMarker(encodeMarker(m)); err == nil {
			t.Errorf("%s accepted", name)
		}
		if validateMarker(m) == nil { // what every marker publication checks before writing
			t.Errorf("%s passes validation", name)
		}
	}
}

func TestIntegrityRestrictionCoversLoginButNotProtectiveRecords(t *testing.T) {
	sink, _, _ := h1aSink(t)
	_, err := sink.activateSchemaV2()
	must(t, err)
	integrityRecorder(t, sink)
	prev := durable.Load()
	SetDurable(sink)
	t.Cleanup(func() { durable.Store(prev) })
	login := func() error {
		a, err := AdmitLogin()
		if err != nil {
			return err
		}
		defer a.Release()
		permit, err := a.Authorize(context.Background(), "operator")
		if err != nil {
			return err
		}
		return permit.Consume(context.Background())
	}
	sink.SetIntegrity(IntegrityGate{ValidFor: time.Hour, MaxSeq: 1 << 62})
	must(t, login())
	sink.SetIntegrity(IntegrityGate{Block: "test violation"})
	if login() == nil {
		t.Fatal("login published a session under restriction")
	}
	must(t, sink.Append("auth_logout", "operator", "", "", "", "success"))
	must(t, sink.Append("sessions_revoke_others", "operator", "", "", "", "success"))
}

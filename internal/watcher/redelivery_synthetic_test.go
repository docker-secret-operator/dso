//go:build dsosynthetic

package watcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/rotation"
)

func redeliveryWriter(t *testing.T, v2 bool) func() []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenSynthetic(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v2 {
		if err := audit.ActivateSyntheticV2(d); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = rec.Close(context.Background()); _ = d.Close() })
	return func() []string {
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		recs, err := audit.ReadVerified(p)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range recs {
			if r.Event == audit.DeliveryAuthorizationEvent || r.Event == audit.DeliveryOutcomeEvent {
				got = append(got, r.Status+"/"+r.Secret+"/"+r.Container)
			}
		}
		return got
	}
}

// enforcedRig is the re-delivery rig with the injector's destination check on both writes.
func enforcedRig(t *testing.T) (*ReloaderController, *gateRec) {
	r, gate := redeliveryRig(t)
	inject, release := r.deliveryOps.Inject, r.deliveryOps.Release
	r.deliveryOps.Inject = func(ctx context.Context, id string, spec rotation.FileSecretSpec) error {
		if err := audit.RequireDelivery(ctx, id); err != nil {
			return err
		}
		return inject(ctx, id, spec)
	}
	r.deliveryOps.Release = func(ctx context.Context, id, dir string, uid, gid int) error {
		if err := audit.RequireDelivery(ctx, id); err != nil {
			return err
		}
		return release(ctx, id, dir, uid, gid)
	}
	return r, gate
}

func TestRotationIntent_RedeliveryIsAuthorizedAndRecorded(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(r *ReloaderController, g *gateRec)
		result  gateResult
		records string
	}{
		"delivered":      {func(*ReloaderController, *gateRec) {}, gateDelivered, "authorized/db/app-1,committed/db/app-1"},
		"delivery fails": {func(_ *ReloaderController, g *gateRec) { g.injectErr = errSimulated }, gateFailed, "authorized/db/app-1,failed/db/app-1"},
		"value unavailable": {func(r *ReloaderController, _ *gateRec) {
			r.Cache = &fakeSecretCache{data: map[string]map[string]string{}}
		}, gateWaiting, "authorized/db/app-1,not_executed/db/app-1"},
		"release outcome uncertain": {func(r *ReloaderController, g *gateRec) {
			r.deliveryOps.Release = func(context.Context, string, string, int, int) error {
				g.flagPresent = true // the write happened, its confirmation did not
				return errSimulated
			}
		}, gateFailed, "authorized/db/app-1,unknown/db/app-1"},
		"already released": {func(_ *ReloaderController, g *gateRec) { g.flagPresent = true }, gateReleased, ""},
	} {
		t.Run(name, func(t *testing.T) {
			records := redeliveryWriter(t, true)
			secretEnforced(t)
			r, gate := enforcedRig(t)
			c.prepare(r, gate)
			got := r.redeliverGated(context.Background(), "app-1", "app", gatedStartEvent("app-1", true).Actor.Attributes)
			if got != c.result {
				t.Fatal(got, gate.eventList())
			}
			if c.result != gateDelivered && indexOf(gate.eventList(), "release:/run/secrets/dso") >= 0 {
				t.Fatal("gate released", gate.eventList())
			}
			if s := strings.Join(records(), ","); s != c.records {
				t.Fatal(s)
			}
		})
	}
}

// On a ledger that cannot authorize, nothing is read or written and the gate stays closed.
func TestRotationIntent_RedeliveryRefusedWithoutAuthorization(t *testing.T) {
	redeliveryWriter(t, false)
	secretEnforced(t)
	r, gate := enforcedRig(t)
	r.Cache = panicCache{}
	if got := r.redeliverGated(context.Background(), "app-1", "app", gatedStartEvent("app-1", true).Actor.Attributes); got != gateBlocked {
		t.Fatal(got)
	}
	for _, e := range gate.eventList() {
		if strings.HasPrefix(e, "inject:") || strings.HasPrefix(e, "release:") {
			t.Fatal(gate.eventList())
		}
	}
}

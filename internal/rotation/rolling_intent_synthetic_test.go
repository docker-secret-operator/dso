//go:build dsosynthetic

package rotation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
)

func rollingWriter(t *testing.T) {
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
	if err := audit.ActivateSyntheticV2(d); err != nil {
		t.Fatal(err)
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = rec.Close(context.Background()); _ = d.Close() })
}

// A rolling rotation delivers only into the replacement of an authorized destination; without that authorization the
// replacement is never started and the original is untouched.
func TestRotationIntent_RollingReplacementIsAuthorized(t *testing.T) {
	rollingWriter(t)
	secretEnforced(t)
	for i, c := range []struct {
		name, dest string
		ok         bool
	}{{"authorized", "cid", true}, {"another destination", "other", false}, {"no authorization", "", false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newN19Rig(t, nil)
			inject, release := r.rs.DeliveryOps.Inject, r.rs.DeliveryOps.Release
			var delivered []string
			r.rs.DeliveryOps.Inject = func(ctx context.Context, id string, spec FileSecretSpec) error {
				if err := audit.RequireDelivery(ctx, id); err != nil {
					return err
				}
				delivered = append(delivered, id)
				return inject(ctx, id, spec)
			}
			r.rs.DeliveryOps.Release = func(ctx context.Context, id, dir string, uid, gid int) error {
				if err := audit.RequireDelivery(ctx, id); err != nil {
					return err
				}
				return release(ctx, id, dir, uid, gid)
			}
			ctx := context.Background()
			if c.dest != "" {
				actx, a, err := audit.BeginRotation(ctx, audit.RotationSpec{ID: "rot-000000000000001" + string(rune('0'+i)), Actor: "operator", Secret: "db", Destinations: []string{c.dest}})
				if err != nil {
					t.Fatal(err)
				}
				defer a.Finish(audit.RotationCommitted)
				ctx = actx
			}
			err := r.rs.Execute(ctx, "cid", nil, r.spec, nil, 2*time.Second)
			if c.ok {
				if err != nil || len(delivered) == 0 || delivered[0] != "cand-1" {
					t.Fatal(err, delivered)
				}
				return
			}
			if !errors.Is(err, audit.ErrSecretNotAuthorized) || len(delivered) != 0 || r.d.n("start:cand-1") != 0 {
				t.Fatal(err, delivered, r.d.log)
			}
			r.assertOriginalUntouched(t)
			r.assertCandidateDiscarded(t)
		})
	}
}

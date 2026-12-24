//go:build unix

package audit

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Each restriction must refuse on its own, with the others satisfied.
func TestIntegrityGate_EachRestrictionRefusesAlone(t *testing.T) {
	sink, _, _ := h1aSink(t)
	_, err := sink.activateSchemaV2()
	must(t, err)
	rec, err := NewRecorder(sink, RecorderOptions{})
	must(t, err)
	rec.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rec.Close(ctx)
	})
	try := func() error {
		id, err := NewOperationID()
		must(t, err)
		op, err := NewSecretReleaseOperation(id, "u", "p", "s", "")
		must(t, err)
		a, err := rec.Authorize(context.Background(), op)
		if err != nil {
			return err
		}
		return a.Consume(context.Background(), op)
	}
	open := IntegrityGate{ValidFor: time.Hour, MaxSeq: 1 << 62}
	sink.SetIntegrity(open)
	must(t, try())
	for name, g := range map[string]IntegrityGate{
		"blocked":    {Block: "violation", ValidFor: time.Hour, MaxSeq: 1 << 62},
		"stale":      {ValidFor: 0, MaxSeq: 1 << 62},
		"unanchored": {ValidFor: time.Hour, MaxSeq: 0},
	} {
		sink.SetIntegrity(g)
		if err := try(); !errors.Is(err, ErrWriterNotEligible) {
			t.Errorf("%s: %v", name, err)
		}
		sink.SetIntegrity(open)
		must(t, try())
	}
}

//go:build unix

package integrity

import (
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

// Huge limits overflow time.Duration or wrap the record ceiling, and activation
// cannot be undone: refuse them on the way in and when stored.
func TestLimitsAreBounded(t *testing.T) {
	path := filepath.Join(securefstest.TempDir(t), "integrity", "state.json")
	good := Activation{LedgerID: checkpoint.ID{1}, ActivationID: checkpoint.ID{2}, Key: newKey(1).PublicKey(),
		Policy: checkpoint.PolicyStrict, MaxAgeSeconds: 600, MaxRecords: 5}
	age, rec := good, good
	age.MaxAgeSeconds, rec.MaxRecords = math.MaxUint64, math.MaxUint64
	for name, a := range map[string]Activation{"age": age, "records": rec} {
		if err := Initialize(path, a); err == nil {
			t.Fatalf("%s: unbounded limit accepted", name)
		}
	}
	if err := Initialize(path, good); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	s.MaxUnanch = math.MaxUint64
	if err := writeState(path, s, false); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(path); !errors.Is(err, ErrState) {
		t.Fatalf("stored unbounded limit: %v", err)
	}
}

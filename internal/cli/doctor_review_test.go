package cli

import (
	"context"
	"os"
	"testing"

	"github.com/docker-secret-operator/dso/internal/setup"
)

// Provider checks take the provider type, not the name it has in dso.yaml.
func TestDoctorChecksProviderTypesNotNames(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := "providers:\n  prod-secrets:\n    type: vault\n  cn:\n    type: huawei\n"
	if err := os.WriteFile("dso.yaml", []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := runEnvironmentChecks(context.Background(), setup.ModeLocal, "dso.yaml", configuredProviderNames("dso.yaml"), "", "", "")
	n := 0
	for _, c := range checks {
		if c.ID != "DSO-DOCTOR-010" {
			continue
		}
		n++
		if c.Status != setup.DoctorPass {
			t.Errorf("%s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
	if n != 2 {
		t.Fatalf("want 2 provider checks, got %d", n)
	}
}

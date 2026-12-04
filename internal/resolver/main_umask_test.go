package resolver

import (
	"os"
	"testing"

	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

func TestMain(m *testing.M) {
	securefstest.FixtureUmask()
	os.Exit(m.Run())
}

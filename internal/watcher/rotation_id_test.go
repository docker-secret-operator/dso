package watcher

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"testing/iotest"

	"github.com/docker-secret-operator/dso/internal/rotation"
)

func TestRotationID_JournalStateKeepsExistingIdentityAndFailsClosed(t *testing.T) {
	old := rand.Reader
	rand.Reader = iotest.ErrReader(errors.New("synthetic randomness failure"))
	t.Cleanup(func() { rand.Reader = old })
	r := &ReloaderController{}
	js, err := r.newJState(rotation.WithRotationID(context.Background(), "rot-kept"), "restart")
	if err != nil || js.rid != "rot-kept" {
		t.Fatalf("existing identity: %+v %v", js, err)
	}
	if js, err := r.newJState(context.Background(), "restart"); js != nil || !errors.Is(err, rotation.ErrNoRotationIdentity) {
		t.Fatalf("new identity without randomness: %+v %v", js, err)
	}
}

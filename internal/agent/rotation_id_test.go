package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

// failOnce fails the next read only: later readers (notification event ids use rand.Read, which since Go 1.24
// ends the process on a failing Reader) get real randomness.
type failOnce struct {
	failed bool
	next   io.Reader
}

func (f *failOnce) Read(b []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("synthetic randomness failure")
	}
	return f.next.Read(b)
}

func failEntropy(t *testing.T) {
	t.Helper()
	old := rand.Reader
	rand.Reader = &failOnce{next: old}
	t.Cleanup(func() { rand.Reader = old })
}

func idJournal(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "rotations.json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRotationID_JournalNotWrittenWithoutIdentity(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStateTracker(dir, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartRotationWithID("rot-existing", "p", "s", "c1", ""); err != nil {
		t.Fatal(err)
	}
	before := idJournal(t, dir)
	failEntropy(t)
	if err := st.StartRotation("p", "other", "c2", ""); !errors.Is(err, rotation.ErrNoRotationIdentity) {
		t.Fatalf("err = %v", err)
	}
	if after := idJournal(t, dir); after != before {
		t.Fatalf("journal changed without an identity:\n%s", after)
	}
	// an existing operation keeps its identity and can still be rolled back without any new randomness
	if err := st.MarkRollbackID("rot-existing"); err != nil {
		t.Fatalf("protective rollback of an existing operation: %v", err)
	}
}

func TestRotationID_ManagedOperationNotStartedWithoutIdentity(t *testing.T) {
	dir := t.TempDir()
	te, err := NewTriggerEngineWithDirs(nil, nil, nil, zap.NewNop(), &config.Config{}, nil, dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer te.cancel()
	te.secretHashes.Store("p:s", "h1")
	before := idJournal(t, dir)
	failEntropy(t)
	ctx, out, err := te.startManagedOperation(context.Background(), managedOp{origin: originAutomatic, providerName: "p", secretName: "s", cacheKey: "p:s", newHash: "h1"})
	if !errors.Is(err, errManagedNotStarted) || !errors.Is(err, rotation.ErrNoRotationIdentity) {
		t.Fatalf("err = %v", err)
	}
	if out.rotationID != "" || rotation.RotationIDFrom(ctx) != "" || idJournal(t, dir) != before {
		t.Fatalf("something was started: %+v", out)
	}
	if _, still := te.secretHashes.Load("p:s"); still {
		t.Fatal("the never-started observation must be retried by a later poll")
	}
}

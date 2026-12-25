package rotation

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"regexp"
	"sync"
	"testing"
	"testing/iotest"
)

// withEntropy replaces the process randomness source for one (non-parallel) test.
func withEntropy(t *testing.T, r io.Reader) {
	t.Helper()
	old := rand.Reader
	rand.Reader = r
	t.Cleanup(func() { rand.Reader = old })
}

func TestRotationID_Secure(t *testing.T) {
	re := regexp.MustCompile(`^rot-[0-9a-f]{16}$`)
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := NewRotationID()
			mu.Lock()
			defer mu.Unlock()
			if err != nil || !re.MatchString(id) || seen[id] {
				t.Errorf("id %q err %v duplicate %v", id, err, seen[id])
			}
			seen[id] = true
		}()
	}
	wg.Wait()
}

func TestRotationID_FailsClosedWithoutFallback(t *testing.T) {
	for name, src := range map[string]io.Reader{
		"read error": iotest.ErrReader(errors.New("synthetic failure")),
		"short read": bytes.NewReader([]byte{1, 2, 3}),
		"all zero":   bytes.NewReader(make([]byte, 8)),
		"empty":      bytes.NewReader(nil),
	} {
		t.Run(name, func(t *testing.T) {
			withEntropy(t, src)
			id, err := NewRotationID()
			if id != "" || !errors.Is(err, ErrNoRotationIdentity) {
				t.Fatalf("id %q err %v: want no identity at all", id, err)
			}
		})
	}
}

type failFirstRead struct {
	failed bool
	next   io.Reader
}

func (f *failFirstRead) Read(b []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("synthetic randomness failure")
	}
	return f.next.Read(b)
}

// Manual or direct rotation without a carried identity: no identity means no container change and no journal.
func TestRotationID_RollingDoesNothingWithoutIdentity(t *testing.T) {
	r := newN19Rig(t, nil)
	withEntropy(t, &failFirstRead{next: rand.Reader})
	err := r.run()
	if !errors.Is(err, ErrNoRotationIdentity) {
		t.Fatalf("err = %v", err)
	}
	if len(r.d.log) != 0 || r.d.ctrs["cand-1"] != nil {
		t.Fatalf("the daemon was mutated: %v", r.d.log)
	}
	r.assertOriginalUntouched(t)
}

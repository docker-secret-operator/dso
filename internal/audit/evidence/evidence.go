// Package evidence is the narrow interface to a store of audit checkpoints held
// away from the writer, with an in-memory store for tests. No production
// backend exists yet.
package evidence

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

var (
	// ErrExists: something is already stored at this position. It may be the
	// same checkpoint; the caller must read it back to know.
	ErrExists = errors.New("evidence: position already written")
	// ErrNotFound: nothing is stored at this position.
	ErrNotFound = errors.New("evidence: no checkpoint at this position")
	// ErrUnavailable: the request did not reach the store; nothing was written.
	ErrUnavailable = errors.New("evidence: store unavailable")
	// ErrUnknown: the store may or may not have accepted the write.
	ErrUnknown = errors.New("evidence: publication outcome unknown")
)

// Entry is one stored version at a position.
type Entry struct {
	Number   uint64
	Data     []byte
	StoredAt time.Time // the store's clock
}

// Capabilities states what a store really provides.
type Capabilities struct {
	// Independent: administered apart from the audited host, so that the host's
	// accounts cannot remove or alter what was stored.
	Independent bool
	// ConditionalPut: a second Put at a position is refused.
	ConditionalPut bool
	// RetentionVerified: deletion and overwrite protection was checked, not assumed.
	RetentionVerified bool
}

// Store holds checkpoints addressed by ledger and number.
type Store interface {
	Capabilities() Capabilities
	// Put stores data at (ledger, number) only if the position is free.
	Put(ctx context.Context, ledger [16]byte, number uint64, data []byte) error
	// List returns every stored version with number >= from, ordered by number.
	// It must include all versions at a position, not only the newest.
	List(ctx context.Context, ledger [16]byte, from uint64) ([]Entry, error)
}

// Find returns the single content stored at number. Two different versions are
// reported as a conflict.
func Find(ctx context.Context, s Store, ledger [16]byte, number uint64) ([]byte, error) {
	entries, err := s.List(ctx, ledger, number)
	if err != nil {
		return nil, err
	}
	var found []byte
	seen := false
	for _, e := range entries {
		if e.Number != number {
			continue
		}
		// An empty version (a deletion marker) differs from any content.
		if seen && !bytes.Equal(found, e.Data) {
			return nil, ErrConflict
		}
		found, seen = e.Data, true
	}
	if !seen || len(found) == 0 {
		return nil, ErrNotFound
	}
	return found, nil
}

// ErrConflict: different contents exist at one position.
var ErrConflict = errors.New("evidence: different checkpoints stored at one position")

// Memory is a Store for tests. It is not independent evidence.
type Memory struct {
	mu      sync.Mutex
	entries map[[16]byte][]Entry
	// BeforePut and AfterPut inject failures: a non-nil result from BeforePut
	// prevents the write, from AfterPut loses the response of a done write.
	BeforePut, AfterPut func(number uint64) error
	ListErr             error
}

// Capabilities reports conditional writes only.
func (m *Memory) Capabilities() Capabilities { return Capabilities{ConditionalPut: true} }

// Put stores data if the position is free.
func (m *Memory) Put(ctx context.Context, ledger [16]byte, number uint64, data []byte) error {
	if err := ctx.Err(); err != nil {
		return ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.BeforePut != nil {
		if err := m.BeforePut(number); err != nil {
			return err
		}
	}
	for _, e := range m.entries[ledger] {
		if e.Number == number {
			return ErrExists
		}
	}
	m.add(ledger, number, data)
	if m.AfterPut != nil {
		return m.AfterPut(number)
	}
	return nil
}

func (m *Memory) add(ledger [16]byte, number uint64, data []byte) {
	if m.entries == nil {
		m.entries = map[[16]byte][]Entry{}
	}
	m.entries[ledger] = append(m.entries[ledger], Entry{number, append([]byte(nil), data...), time.Now()})
}

// List returns all versions from the given number.
func (m *Memory) List(ctx context.Context, ledger [16]byte, from uint64) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ListErr != nil {
		return nil, m.ListErr
	}
	var out []Entry
	for _, e := range m.entries[ledger] {
		if e.Number >= from {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

// ForceVersion and Remove simulate a store whose retention does not hold.
func (m *Memory) ForceVersion(ledger [16]byte, number uint64, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(ledger, number, data)
}

// Remove deletes every version at number.
func (m *Memory) Remove(ledger [16]byte, number uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keep []Entry
	for _, e := range m.entries[ledger] {
		if e.Number != number {
			keep = append(keep, e)
		}
	}
	m.entries[ledger] = keep
}

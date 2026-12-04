package centralsvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// ErrAlreadyCurrent: the explicit operation has nothing to do; nothing was changed.
var ErrAlreadyCurrent = errors.New("nothing to do")

// Migrate is the explicit schema migration (OD-D50). A store that carries a key binding must verify against kp
// before any change. The migration keeps its own pre-migration copy beside the database; it adopts nothing.
func Migrate(ctx context.Context, path string, kp crypto.KeyProvider) (from, to int, err error) {
	if err := CheckInitialized(path); err != nil {
		return 0, 0, err
	}
	latest, err := sqlite.LatestSchemaVersion()
	if err != nil {
		return 0, 0, err
	}
	st, err := sqlite.Open(ctx, path, sqlite.Options{KeepSchema: true})
	if err != nil {
		return 0, 0, err
	}
	from, err = st.SchemaVersion(ctx)
	if err == nil && from >= 2 { // store_meta exists from schema 2
		s := New(st, kp, nil)
		var state bindingState
		if state, err = s.readBinding(ctx); err == nil && state.parts != 0 {
			if state.parts != 3 {
				err = ErrBindingCorrupt
			} else {
				err = s.verifyBinding(state)
			}
		}
	}
	_ = st.Close()
	if err != nil {
		return from, from, err
	}
	if from == latest {
		return from, from, fmt.Errorf("%w: the schema is already %d", ErrAlreadyCurrent, latest)
	}
	st, err = sqlite.Open(ctx, path, sqlite.Options{})
	if err != nil {
		return from, from, err
	}
	defer func() { _ = st.Close() }()
	to, err = st.SchemaVersion(ctx)
	return from, to, err
}

// Adopt is the explicit binding adoption (OD-D50) of a current-schema store that has none. The key must unwrap
// every project data key already present; a conflicting or partial binding is refused, never overwritten.
func Adopt(ctx context.Context, path string, kp crypto.KeyProvider) error {
	if err := CheckInitialized(path); err != nil {
		return err
	}
	st, err := sqlite.Open(ctx, path, sqlite.Options{NoMigrate: true})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	s := New(st, kp, nil)
	state, err := s.readBinding(ctx)
	if err != nil {
		return err
	}
	if state.parts == 3 {
		if err := s.verifyBinding(state); err != nil {
			return err
		}
		return fmt.Errorf("%w: the store is already bound to this key", ErrAlreadyCurrent)
	}
	return s.Bind(ctx)
}

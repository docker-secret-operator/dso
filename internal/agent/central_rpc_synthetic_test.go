//go:build dsosynthetic && dsotest

package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/centralsvc"
	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
)

const centralPlain = "synthetic-central-plain-77ae"

type failTxStore struct{ store.Store }

func (f failTxStore) WithTx(ctx context.Context, fn func(context.Context, store.Tx) error) error {
	return f.Store.WithTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		return errors.New("synthetic commit failure (test-injected) ")
	})
}

type centralFx struct {
	srv      *AgentServer
	conn     *agentConn
	db       string
	keyFile  string
	logs     *observer.ObservedLogs
	versions func() int
}

func newCentralFx(t *testing.T, schema1, bind bool, unbound ...bool) *centralFx {
	t.Helper()
	unboundProject := len(unbound) > 0
	dir := securefstest.TempDir(t)
	f := &centralFx{db: filepath.Join(dir, "c.db"), keyFile: filepath.Join(securefstest.TempDir(t), "root.key")}
	if _, err := crypto.InstallKeyFile(f.keyFile); err != nil {
		t.Fatal(err)
	}
	kp, err := crypto.NewFileKeyProvider(f.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	opts := sqlite.Options{}
	if schema1 {
		all, _ := sqlite.EmbeddedMigrations()
		opts.Migrations = all[:1]
	}
	st, err := sqlite.Open(ctx, f.db, opts)
	if err != nil {
		t.Fatal(err)
	}
	if schema1 || unboundProject { // a store with a project and no binding
		dek, _ := crypto.GenerateKey()
		aad, aerr := crypto.DEKAAD("p-old", kp.ID(), 1)
		if aerr != nil {
			t.Fatal(aerr)
		}
		w, err := kp.Wrap(ctx, dek, aad)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateProject(ctx, store.Project{ID: "p-old", Slug: "alpha", WrappedDEK: w, DEKKeyID: kp.ID()}); err != nil {
			t.Fatal(err)
		}
	} else if bind {
		svc := centralsvc.New(st, kp, nil)
		for _, e := range []error{func() error { _, e := svc.CreateProject(ctx, "alpha", "Alpha"); return e }(),
			func() error { _, e := svc.CreateEnvironment(ctx, "alpha", "prod", "Prod"); return e }(),
			svc.CreateSecret(ctx, "alpha", "prod", "db", []byte(centralPlain), "seed", ""),
			func() error {
				_, e := svc.AddVersion(ctx, "alpha", "prod", "db", []byte("second"), "seed", "")
				return e
			}()} {
			if e != nil {
				t.Fatal(e)
			}
		}
		f.versions = func() int {
			st2, err := sqlite.Open(ctx, f.db, sqlite.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st2.Close() }()
			m, err := centralsvc.New(st2, kp, nil).ListSecrets(ctx, "alpha", "prod")
			if err != nil || len(m) != 1 {
				t.Fatal(err, m)
			}
			return m[0].LatestVersion
		}
	}
	if !bind || schema1 {
		f.versions = func() int { return 0 }
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.DebugLevel)
	f.logs = logs
	f.srv = &AgentServer{Logger: zap.New(core), Config: &config.Config{Central: config.CentralConfig{Instances: map[string]config.CentralInstance{
		"main": {Database: f.db, KeyProvider: "file", KeyFile: f.keyFile}}}}}
	f.conn = &agentConn{srv: f.srv, auditUser: "root", tier: tierPrivileged}
	return f
}

func fileHash(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func readVerifiedSecretRecords(t *testing.T, p string) []string {
	t.Helper()
	recs, err := audit.ReadVerified(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), centralPlain) {
		t.Fatal("secret value in the ledger")
	}
	var out []string
	for _, r := range recs {
		if r.Event == audit.SecretAuthorizationEvent || r.Event == audit.SecretOutcomeEvent {
			out = append(out, r.Status+" "+r.Container+" "+r.Provider+" "+r.Secret)
		}
	}
	return out
}

// An uncertain persistence outcome at the authenticated RPC boundary: not a success, classified unknown, not
// retried, not duplicated, no secret in the reply, the log or the ledger, authorized for exactly this scope.
func TestCentralRPC_UncertainRollbackIsUnknownAndNeverRetried(t *testing.T) {
	f := newCentralFx(t, false, true)
	p, finish := rotationWriter(t)
	secretEnforced(t)
	f.srv.faults.centralStore = func(s store.Store) store.Store { return failTxStore{Store: s} }
	var resp api.CentralRollbackResponse
	if err := f.conn.CentralRollback(&api.CentralRollbackRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db", ToVersion: 1}, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.NewVersion != 0 || !resp.Uncertain || resp.Error == "" {
		t.Fatalf("an uncertain outcome was reported as settled: %+v", resp)
	}
	if strings.Contains(resp.Error, centralPlain) || strings.Contains(resp.Error, f.db) || strings.Contains(resp.Error, "synthetic commit") {
		t.Fatal("internal detail in the caller-facing error:", resp.Error)
	}
	for _, e := range f.logs.All() {
		if strings.Contains(e.Message, centralPlain) || strings.Contains(strings.Join(fieldStrings(e), " "), centralPlain) {
			t.Fatal("secret in a log entry")
		}
	}
	f.srv.faults.centralStore = nil
	if v := f.versions(); v != 2 {
		t.Fatalf("a mutation happened or was duplicated: latest version %d", v)
	}
	finish()
	got := strings.Join(readVerifiedSecretRecords(t, p), "\n")
	if strings.Count(got, "authorized central:rollback from v1 central:main/alpha/prod db") != 1 ||
		strings.Count(got, "unknown central:rollback from v1 central:main/alpha/prod db") != 1 ||
		strings.Contains(got, "delivered central:rollback") {
		t.Fatalf("authorization/outcome scope or count wrong:\n%s", got)
	}
}

func fieldStrings(e observer.LoggedEntry) []string {
	var out []string
	for _, c := range e.Context {
		out = append(out, c.String)
		if c.Interface != nil {
			if err, ok := c.Interface.(error); ok {
				out = append(out, err.Error())
			}
		}
	}
	return out
}

// An unauthorized request is refused before the store is opened for acquisition, and acquisition precedes any
// mutation: with a writer that cannot authorize nothing changes.
func TestCentralRPC_RollbackAuthorizedBeforeAcquisitionOrMutation(t *testing.T) {
	f := newCentralFx(t, false, true)
	_, _ = rotationWriter(t)
	secretEnforced(t)
	audit.SetDurable(nil) // no writer at all: nothing can authorize
	var resp api.CentralRollbackResponse
	if err := f.conn.CentralRollback(&api.CentralRollbackRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db", ToVersion: 1}, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.NewVersion != 0 || resp.Uncertain || !strings.Contains(resp.Error, "authorized") {
		t.Fatalf("%+v", resp)
	}
	if v := f.versions(); v != 2 {
		t.Fatal("mutation without authorization:", v)
	}
	var g api.CentralGetResponse
	if err := f.conn.CentralGet(&api.CentralGetRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db", Version: 1}, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Value) > 0 || g.Error == "" {
		t.Fatal("value disclosed without authorization")
	}
}

// A secret read or rollback never migrates, adopts or otherwise modifies a store: an older or unbound store is
// refused and its bytes are unchanged.
func TestCentralRPC_RequestsNeverMigrateOrAdoptStorage(t *testing.T) {
	for name, fx := range map[string]func(t *testing.T) *centralFx{
		"older-schema-with-project":             func(t *testing.T) *centralFx { return newCentralFx(t, true, false) },
		"latest-schema-no-binding":              func(t *testing.T) *centralFx { return newCentralFx(t, false, false) },
		"latest-schema-with-project-no-binding": func(t *testing.T) *centralFx { return newCentralFx(t, false, false, true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := fx(t)
			_, _ = rotationWriter(t)
			secretEnforced(t)
			before := fileHash(t, f.db)
			existed := map[string]bool{}
			for _, side := range []string{"-wal", "-shm", "-journal"} {
				_, err := os.Stat(f.db + side)
				existed[side] = err == nil
			}
			var g api.CentralGetResponse
			_ = f.conn.CentralGet(&api.CentralGetRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db", Version: 1}, &g)
			var r api.CentralRollbackResponse
			_ = f.conn.CentralRollback(&api.CentralRollbackRequest{Instance: "main", Project: "alpha", Environment: "prod", Name: "db", ToVersion: 1}, &r)
			if g.Error == "" || r.Error == "" || len(g.Value) > 0 || r.NewVersion != 0 {
				t.Fatalf("an unusable store was served: %+v %+v", g, r)
			}
			if fileHash(t, f.db) != before {
				t.Fatal("the store file was modified by a request")
			}
			for _, side := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Stat(f.db + side); err == nil && !existed[side] {
					t.Fatal("a sidecar file was created:", side)
				}
			}
		})
	}
}

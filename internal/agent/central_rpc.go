package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/centralsvc"
	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"go.uber.org/zap"
)

// Central stores through the agent (OD-D44). The agent uses only the instances in its own configuration; a
// request names an instance, never a path or key. A store is opened per request, only if it already exists and
// is initialized: nothing is created or adopted. Authorization happens inside the service, before the database
// is read.

const maxCentralComment = 512

// ConfigTrust reports why the file that names central stores and their key locations cannot be trusted: it
// must be a regular file owned by root or this process, not writable by others, in a protected directory.
func ConfigTrust(path string) error {
	f, err := securefs.OpenRegularNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others", path)
	}
	if uid, ok := fileOwner(fi); !ok || (uid != 0 && int(uid) != os.Geteuid()) {
		return fmt.Errorf("%s is not owned by root or the agent user", path)
	}
	return securefs.CheckDirChain(dirOf(path))
}

func (s *AgentServer) openCentral(ctx context.Context, instance string) (*centralsvc.Service, func(), error) {
	if s.CentralRefusal != "" {
		return nil, nil, fmt.Errorf("central stores are disabled: %s", s.CentralRefusal)
	}
	if s.Config == nil || len(s.Config.Central.Instances) == 0 {
		return nil, nil, errors.New("this agent has no central store configured (central.instances)")
	}
	in, ok := s.Config.Central.Instances[instance]
	if !ok || !config.ValidCentralInstanceName(instance) {
		return nil, nil, errors.New("unknown central instance")
	}
	if fi, err := os.Lstat(in.Database); err != nil || !fi.Mode().IsRegular() {
		return nil, nil, errors.New("the configured central database is missing or not a regular file; it is never created")
	}
	if err := centralsvc.CheckInitialized(in.Database); err != nil {
		return nil, nil, errors.New("the configured central database is not an initialized central store")
	}
	// Opening the store applies pending migrations, so a request must never reach it with an older schema.
	if err := centralsvc.CheckSchemaCurrent(in.Database); err != nil {
		return nil, nil, errors.New("the configured central database schema is not current; without the agent, run an administrative command such as dso central project list")
	}
	var kp crypto.KeyProvider
	var err error
	if in.KeyProvider == "file" {
		kp, err = crypto.NewFileKeyProvider(in.KeyFile)
	} else {
		var pass []byte
		if pass, err = securefs.ReadPrivateFile(in.PassphraseFile, 4096); err == nil {
			defer crypto.Zero(pass)
			kp, err = crypto.NewPassphraseKeyProvider(in.KeyFile, bytes.TrimRight(pass, "\r\n"))
		}
	}
	if err != nil {
		s.logCentral("key material unavailable", instance, err)
		return nil, nil, errors.New("the configured central key material is unavailable")
	}
	st, err := sqlite.Open(ctx, in.Database, sqlite.Options{NoMigrate: true})
	if err != nil {
		s.logCentral("database unavailable", instance, err)
		return nil, nil, errors.New("the configured central database cannot be opened")
	}
	svc := centralsvc.New(s.faults.wrapCentral(st), kp, s.Logger)
	svc.Instance, svc.NoAdopt = instance, true
	return svc, func() { _ = st.Close() }, nil
}

func (s *AgentServer) logCentral(what, instance string, err error) {
	if s.Logger != nil {
		s.Logger.Warn("central store "+what, zap.String("instance", instance), zap.Error(err))
	}
}

// centralError is the caller-facing text: refusals and store conditions, never internal paths.
func centralError(err error) string {
	for _, known := range []error{audit.ErrSecretNotAuthorized, store.ErrNotFound, centralsvc.ErrIntegrity, centralsvc.ErrWrongRootKey} {
		if errors.Is(err, known) {
			return err.Error()
		}
	}
	return "the central store operation failed; see the agent log"
}

func (s *AgentServer) centralGet(req *api.CentralGetRequest, resp *api.CentralGetResponse, actor string) error {
	if req.Version < 0 {
		resp.Error = "invalid version"
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc, closeFn, err := s.openCentral(ctx, req.Instance)
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	defer closeFn()
	v, err := svc.GetValueFor(ctx, actor, req.Project, req.Environment, req.Name, req.Version)
	if err != nil {
		s.logCentral("read failed", req.Instance, err)
		resp.Error = centralError(err)
		return nil
	}
	resp.Version, resp.Value = v.Version, v.Plaintext // zeroed with the reply's lifetime by the garbage collector
	return nil
}

func (s *AgentServer) centralRollback(req *api.CentralRollbackRequest, resp *api.CentralRollbackResponse, actor string) error {
	if req.ToVersion < 1 || len(req.Comment) > maxCentralComment {
		resp.Error = "invalid rollback request"
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc, closeFn, err := s.openCentral(ctx, req.Instance)
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	defer closeFn()
	n, err := svc.RollbackSecret(ctx, req.Project, req.Environment, req.Name, req.ToVersion, actor, req.Comment)
	if err != nil {
		s.logCentral("rollback failed", req.Instance, err)
		// Only a refusal or a missing/invalid source is known to have changed nothing.
		resp.Uncertain = !errors.Is(err, audit.ErrSecretNotAuthorized) && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, centralsvc.ErrIntegrity)
		resp.Error = centralError(err)
		return nil
	}
	resp.NewVersion = n
	return nil
}

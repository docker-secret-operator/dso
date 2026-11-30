package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/rpc"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/providers"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker-secret-operator/dso/pkg/observability"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"go.uber.org/zap"
)

// peerIdentity, peerAuthorized and readPeerIdentity live in peercred.go and the
// platform-specific peercred_linux.go / peercred_other.go files. SO_PEERCRED is
// Linux-only, so the credential read is build-tagged to keep the package
// compiling on darwin and other platforms (the agent targets Linux in production).

func prepareSocketPath(socketPath string, perm os.FileMode) error {
	if socketPath == "" {
		return fmt.Errorf("socket path cannot be empty")
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), perm); err != nil {
		return fmt.Errorf("failed to create socket directory: %w", err)
	}
	return nil
}

type AgentServer struct {
	Cache  *SecretCache
	Store  *providers.SecretStoreManager
	Logger *zap.Logger
	Config *config.Config
	Events []string // Simple in-memory event log for 'watch'
	mu     sync.Mutex

	// Trigger backs TriggerReconciliation/GetStatus with the agent's real
	// rotation/state machinery. Set by the caller after both are
	// constructed (see internal/cli/agent.go), mirroring the existing
	// TriggerEngine.Server back-reference. May be nil in tests that only
	// exercise GetSecret/GetEvents; TriggerReconciliation and GetStatus
	// degrade gracefully when it is.
	Trigger *TriggerEngine

	// ModeFunc reports the agent's current audit-foundation mode (H2-D.5 restricted mode). Nil (the default,
	// including every test that does not set it) means "not gated": every method ipcMethodTiers admits is
	// reachable, exactly as before this field existed. Set by the caller (see internal/cli/agent.go) once the
	// audit foundation is started. This is deliberately a func, not a stored value: the mode changes at
	// runtime (an incident clears, a writer degrades), and every call must see the current one.
	ModeFunc func() auditgate.Mode
}

// ipcMethodCapability maps each IPC method to the auditgate.Capability it exercises, for the mode check in
// agentConn.authorize. A method absent here (there is none today; every entry in ipcMethodTiers has a match,
// enforced by TestAgentConn_EveryRPCMethodHasACapability) is treated as always denied when ModeFunc is set --
// never as always permitted -- so adding a new IPC method without updating this map fails closed, not open.
var ipcMethodCapability = map[string]auditgate.Capability{
	"GetEvents":                 auditgate.CapRecoveryStatus,
	"GetStatus":                 auditgate.CapHealthStatus,
	"TriggerReconciliation":     auditgate.CapNewRotation,
	"GetSecret":                 auditgate.CapSecretFetch,
	"CheckProviderConnectivity": auditgate.CapAdministrativeMutation,
	"InterruptOperation":        auditgate.CapProtectiveRollback,
	"VaultGet":                  auditgate.CapVaultDisclosure,
	"VaultSet":                  auditgate.CapVaultMutation,
	"VaultList":                 auditgate.CapSecretFetch,
}

func (s *AgentServer) Emit(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Events = append(s.Events, fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
	if len(s.Events) > 100 {
		s.Events[0] = ""
		s.Events = s.Events[1:]
	}
}

func (s *AgentServer) GetEvents(req *api.AgentRequest, resp *api.AgentResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Logger.Debug("Streaming events to watcher")
	resp.Data = map[string]string{}
	for i, e := range s.Events {
		resp.Data[fmt.Sprintf("%d", i)] = e
	}
	return nil
}

// GetSecret is the net/rpc-registered entry point used by the Unix-socket IPC
// path. It is overridden per-connection by agentConn.GetSecret (see below),
// which supplies the real, SO_PEERCRED-authenticated caller identity for
// audit attribution; this exported method (reachable directly, not via RPC,
// from StartDriverServer's HTTP path -- ServeHTTP has no peer-credential
// concept of its own) attributes audit entries to that distinct caller instead.
func (s *AgentServer) GetSecret(req *api.AgentRequest, resp *api.AgentResponse) error {
	// DENIED (H2-D.3): the secret driver socket carries no authenticated caller identity, so no release can be
	// authorized for it.
	if audit.RequireSecret(context.Background(), "", "") != nil {
		audit.Log(context.Background(), "secret_fetch", "docker-secret-driver", "", req.Secret, "", "failed")
		resp.Error = errAuditModeRefused.Error()
		return errAuditModeRefused
	}
	return s.getSecret(req, resp, "docker-secret-driver")
}

// TriggerReconciliation re-fetches one (or, if req.Secret is empty, all)
// configured secrets from their providers right now, rotating any whose
// value actually changed. This backs `docker dso sync`, which previously
// fabricated a success response without contacting the agent at all.
// InterruptOperation is H2-D.5's safe operation interruption and explicit protective rollback, unified into
// one action: it reuses the SAME conservative recovery engine performAutomaticRecovery already runs at
// startup (newRecoveryHandler, recoverSingleRotation), applied on demand to one named operation. This is a
// protective action (never gated by audit.Admit -- it must stay available during audit failure, per
// ClassProtective) and it never acquires or delivers a new secret value; it only ever restores the original
// or recognizes an already-complete state. An ambiguous or uncertain result is reported as unresolved, never
// as a successful rollback.
func (s *AgentServer) InterruptOperation(req *api.InterruptRequest, resp *api.InterruptResponse) error {
	if s.Trigger == nil || s.Trigger.StateTracker == nil {
		return fmt.Errorf("recovery engine not available on this agent")
	}
	before := s.Trigger.StateTracker.recordByID(req.RotationID)
	if before == nil {
		resp.Found = false
		return nil
	}
	resp.Found = true
	ar := s.Trigger.newRecoveryHandler()
	ar.recoverSingleRotation(context.Background(), before)

	after := s.Trigger.StateTracker.recordByID(req.RotationID)
	if after == nil {
		// Recognized as retired by a committed rotation and no longer tracked: a safe end state.
		resp.Resolved = true
		return nil
	}
	resp.Status, resp.OperationState = after.Status, after.OperationState
	switch after.Status {
	case "critical_error":
		resp.Resolved = false
		resp.Reason = after.OperationState
	case "in_progress", "rollback_required":
		// Unchanged: the engine stood down (an incomplete observation or a cancelled pass) rather than
		// guess. Re-observed on the next pass; this attempt established nothing.
		resp.Resolved = false
		resp.Reason = "no safe end state was established; unchanged, retry or escalate to manual recovery"
	default:
		resp.Resolved = true
	}
	audit.Log(context.Background(), "operation_interrupt", "", "", "", req.RotationID,
		map[bool]string{true: "resolved", false: "unresolved"}[resp.Resolved])
	return nil
}

// VaultGet is H2-D.6's agent-mediated local vault disclosure: the bare CLI has no durable audit writer of its
// own (see internal/cli/secret_denied.go), so this runs inside the agent, which does. Project fills
// audit.ReleaseSecret's provider slot; Path is the secret. The vault is opened fresh per call (LoadDefault,
// the same call the CLI used to make directly) -- no plaintext is cached here beyond this one response.
func (s *AgentServer) VaultGet(req *api.VaultGetRequest, resp *api.VaultGetResponse) error {
	v, err := vault.LoadDefault()
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	err = audit.ReleaseSecret(context.Background(), "agent", req.Project, req.Path, func(context.Context) (string, error) {
		sec, gerr := v.Get(req.Project, req.Path)
		if gerr != nil {
			return audit.SecretAcquisitionFailed, gerr
		}
		resp.Value, resp.Meta = sec.Value, sec.Meta
		return audit.SecretDelivered, nil
	})
	if err != nil {
		resp.Error = err.Error()
	}
	return nil
}

// VaultSet is H2-D.6's agent-mediated local vault creation/modification. It reuses audit.ReleaseSecret's
// Critical-operation contract (durable per-operation authorization, outcome accounting) for the write
// direction too, rather than adding a second authorization primitive for the opposite direction of the same
// sensitive boundary (decrypting and persisting the vault file).
func (s *AgentServer) VaultSet(req *api.VaultSetRequest, resp *api.VaultSetResponse) error {
	v, err := vault.LoadDefault()
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	err = audit.ReleaseSecret(context.Background(), "agent", req.Project, req.Path, func(context.Context) (string, error) {
		if serr := v.Set(req.Project, req.Path, req.Value); serr != nil {
			return audit.SecretDeliveryFailed, serr
		}
		return audit.SecretDelivered, nil
	})
	if err != nil {
		resp.Error = err.Error()
	}
	return nil
}

// VaultList is H2-D.6's agent-mediated vault metadata inspection: it discloses secret NAMES only, never a
// value, so it is gated by the coarser secret-fetch admission check TriggerReconciliation also uses, not a
// per-secret Release authorization. The vault storage format decrypts the whole project blob to list its keys
// (pkg/vault has no per-secret encryption) -- a documented architectural limitation, not something this
// change introduces or can resolve by itself; no value from that decryption ever leaves this function.
func (s *AgentServer) VaultList(req *api.VaultListRequest, resp *api.VaultListResponse) error {
	if err := audit.Admit(audit.AdmitSecretFetch); err != nil {
		resp.Error = err.Error()
		return nil
	}
	v, err := vault.LoadDefault()
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	paths, err := v.List(req.Project)
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	resp.Paths = paths
	audit.Log(context.Background(), "vault_list", "agent", req.Project, "", "", "success")
	return nil
}

func (s *AgentServer) TriggerReconciliation(req *api.ReconcileRequest, resp *api.ReconcileResponse) error {
	if s.Trigger == nil {
		return fmt.Errorf("trigger engine not available on this agent")
	}
	if audit.Admit(audit.AdmitSecretFetch) != nil || audit.Admit(audit.AdmitRotation) != nil {
		return errAuditModeRefused
	}

	for _, sec := range s.Config.Secrets {
		if req.Secret != "" && sec.Name != req.Secret {
			continue
		}

		result := api.ReconcileResult{Secret: sec.Name}

		pCfg, ok := s.Config.Providers[sec.Provider]
		if !ok {
			result.Error = fmt.Sprintf("provider %q not found in config", sec.Provider)
			resp.Results = append(resp.Results, result)
			continue
		}

		resp.SecretsChecked++

		provider, err := s.Store.GetProvider(sec.Provider, pCfg)
		if err != nil {
			result.Error = fmt.Sprintf("provider unreachable: %v", err)
			s.Store.MarkProviderFailure(sec.Provider)
			resp.Results = append(resp.Results, result)
			continue
		}

		var data map[string]string
		err = audit.ReleaseSecret(context.Background(), "agent-reconcile", sec.Provider, sec.Name, func(context.Context) (string, error) {
			var ferr error
			if data, ferr = provider.GetSecret(sec.Name); ferr != nil {
				return audit.SecretAcquisitionFailed, ferr
			}
			return audit.SecretAcquired, nil
		})
		if err != nil {
			result.Error = fmt.Sprintf("fetch failed: %v", err)
			s.Store.MarkProviderFailure(sec.Provider)
			resp.Results = append(resp.Results, result)
			continue
		}
		s.Store.MarkProviderHealthy(sec.Provider)

		// The engine reports what it decided (design 8.3, BQ-3 option b), so the
		// response says whether THIS call started a rotation. A value that is
		// adopted as a baseline (first observation, ledger adoption or a
		// degraded ledger), unchanged, or deferred did not rotate anything.
		if s.Trigger.ExecuteRotationDecision(sec.Provider, sec.Name, data, sec) == RotationDispatched {
			result.Rotated = true
			resp.SecretsRotated++
		}
		resp.Results = append(resp.Results, result)
	}

	return nil
}

// GetStatus reports real, currently-known agent state: cache size, pending
// rotations (from the crash-recovery state tracker), and per-provider
// health as actually observed by SecretStoreManager. This backs
// `docker dso status`, which previously returned hardcoded example data
// regardless of the agent's actual state.
func (s *AgentServer) GetStatus(_ *api.StatusRequest, resp *api.StatusResponse) error {
	resp.CacheEntries = len(s.Cache.ListKeys())

	if s.Trigger != nil && s.Trigger.StateTracker != nil {
		resp.PendingRotations = len(s.Trigger.StateTracker.GetPendingRotations())
	}

	// Phase 7 / P2-5: expose the live agent's degraded-service state so
	// `dso doctor` (a separate process) can report on it -- this is
	// in-memory-only state (internal/watcher's ReloaderController.degraded),
	// so the running agent process is the only place it can come from.
	if s.Trigger != nil && s.Trigger.Reloader != nil {
		for _, d := range s.Trigger.Reloader.DegradedServices() {
			resp.DegradedServices = append(resp.DegradedServices, api.DegradedServiceInfo{
				Service: d.Service,
				Reason:  d.Reason,
			})
		}
	}

	// Applied-version ledger availability (active / disabled with a cause code and
	// remediation / not configured) through the same status RPC.
	if s.Trigger != nil {
		resp.Ledger = s.Trigger.LedgerStatus()
	}

	for name := range s.Config.Providers {
		info := api.ProviderStatusInfo{Name: name}
		healthy, known := s.Store.Health(name)
		info.Known = known
		info.Healthy = healthy
		switch {
		case !known:
			info.Message = "not yet contacted"
		case healthy:
			info.Message = "healthy"
		default:
			info.Message = "unhealthy (stale or consecutive failures)"
		}
		resp.Providers = append(resp.Providers, info)
	}

	return nil
}

// CheckProviderConnectivity attempts a real connection to the given
// provider configuration — which is not necessarily one the agent has
// already loaded, since this backs `docker dso apply`'s pre-flight check
// against a config the agent may not have applied yet. A single attempt
// (no retry backoff) keeps a pre-flight check from blocking for the same
// multi-attempt backoff window a real rotation would tolerate.
//
// PE-11: the check runs on an ephemeral, never-cached provider instance, so
// it can neither be answered by nor replace the connection the agent uses
// for rotation. Over IPC it is a privileged (root / agent UID) method: the
// caller chooses the provider type and endpoint, which the root agent then
// loads (see ipcMethodTiers).
func (s *AgentServer) CheckProviderConnectivity(req *api.ProviderCheckRequest, resp *api.ProviderCheckResponse) error {
	if audit.Admit(audit.AdmitProviderAdmin) != nil {
		resp.Reachable = false
		resp.Error = errAuditModeRefused.Error()
		return errAuditModeRefused
	}
	pCfg := config.ProviderConfig{
		Type:   req.Type,
		Region: req.Region,
		Config: req.Config,
	}
	if req.AuthMethod != "" {
		pCfg.Auth = config.AuthConfig{Method: req.AuthMethod, Params: req.AuthParams}
	}

	if err := s.Store.CheckConnectivity(pCfg); err != nil {
		resp.Reachable = false
		resp.Error = fmt.Sprintf("provider %s initialization %v", req.ProviderName, err)
		return nil
	}

	resp.Reachable = true
	return nil
}

// errIPCPermissionDenied is returned (wrapped) for every request the agent
// refuses on authorization grounds.
var errIPCPermissionDenied = errors.New("permission denied")

// errAuditModeRefused is the stable IPC and driver error of the operational-mode barrier.
var errAuditModeRefused = errors.New("operation_unavailable")

// resolveConfiguredProvider maps a GetSecret request onto a provider name
// defined in the agent's own dso.yaml. PE-28: callers may only NAME a
// provider; they can never define one. An empty req.Provider is resolved
// from the secret's own mapping (when it names exactly one provider) or, if
// the agent has a single provider, to that provider.
func (s *AgentServer) resolveConfiguredProvider(req *api.AgentRequest) (string, config.ProviderConfig, error) {
	pName := req.Provider
	if pName == "" {
		explicit := map[string]struct{}{}
		for _, sec := range s.Config.Secrets {
			if sec.Name == req.Secret && sec.Provider != "" {
				explicit[sec.Provider] = struct{}{}
			}
		}
		switch {
		case len(explicit) == 1:
			for name := range explicit {
				pName = name
			}
		case len(s.Config.Providers) == 1:
			for name := range s.Config.Providers {
				pName = name
			}
		default:
			return "", config.ProviderConfig{}, fmt.Errorf("%w: no provider specified and it cannot be resolved unambiguously", errIPCPermissionDenied)
		}
	}

	pCfg, ok := s.Config.Providers[pName]
	if !ok {
		return "", config.ProviderConfig{}, fmt.Errorf("%w: provider %q is not configured on this agent", errIPCPermissionDenied, pName)
	}
	return pName, pCfg, nil
}

// secretConfigured reports whether dso.yaml maps secretName to providerName.
// A mapping without an explicit provider is served by every configured
// provider, matching how TriggerEngine.StartAll polls it.
func (s *AgentServer) secretConfigured(providerName, secretName string) bool {
	for _, sec := range s.Config.Secrets {
		if sec.Name == secretName && (sec.Provider == "" || sec.Provider == providerName) {
			return true
		}
	}
	return false
}

func (s *AgentServer) getSecret(req *api.AgentRequest, resp *api.AgentResponse, auditUser string) error {
	auditCtx, producingDone := audit.Producing(context.Background())
	defer producingDone()
	// PE-11 / PE-28: default-deny authorization BEFORE the cache is consulted
	// or any provider is loaded. Authorization applies to the operation, not
	// merely to the provider lookup that populates the cache: a value cached
	// by an earlier authorized call (or by the agent's own pollers) must never
	// be returned to a caller this check would refuse. The provider must be
	// defined in this agent's dso.yaml (the former "legacy one-off" branch,
	// which built a provider of caller-chosen type from caller-supplied
	// req.Config inside the root agent, is gone), and the secret must be one
	// dso.yaml maps to that provider. req.Config is never used.
	if aerr := audit.Admit(audit.AdmitSecretRelease); aerr != nil {
		s.Logger.Warn("Secret request refused by the audit mode", zap.String("user", auditUser))
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "failed")
		resp.Error = errAuditModeRefused.Error()
		return errAuditModeRefused
	}
	pName, pCfg, err := s.resolveConfiguredProvider(req)
	if err == nil && !s.secretConfigured(pName, req.Secret) {
		err = fmt.Errorf("%w: secret %q is not configured for provider %q", errIPCPermissionDenied, req.Secret, pName)
	}
	if err != nil {
		s.Logger.Warn("Denied secret request", zap.String("user", auditUser), zap.Error(err))
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "failed")
		resp.Error = err.Error()
		return err
	}
	if len(req.Config) > 0 {
		s.Logger.Debug("Ignoring caller-supplied provider config; the agent only uses its own configuration",
			zap.String("provider", pName))
	}

	// Keyed by the RESOLVED provider name, the same "<provider>:<secret>"
	// form the agent's pollers write, so an authorized request that left
	// req.Provider empty still hits the poller-populated entry.
	cacheKey := fmt.Sprintf("%s:%s", pName, req.Secret)

	// One durable, single-use authorization covers this release, cache hit or provider fetch alike.
	err = audit.ReleaseSecret(auditCtx, auditUser, pName, req.Secret, func(ctx context.Context) (string, error) {
		data, err := s.acquireSecret(ctx, req, pName, pCfg, cacheKey, auditUser)
		if err != nil {
			return audit.SecretAcquisitionFailed, err
		}
		resp.Data = data
		return audit.SecretAcquired, nil
	})
	if errors.Is(err, audit.ErrSecretNotAuthorized) {
		s.Logger.Warn("Secret release was not authorized", zap.String("user", auditUser), zap.Error(err))
		resp.Data = nil
		resp.Error = errAuditModeRefused.Error()
		return errAuditModeRefused
	}
	if err != nil {
		resp.Error = err.Error()
	}
	return err
}

// acquireSecret reads the value from the cache or the provider. It works only inside the authorized release of
// exactly this secret.
func (s *AgentServer) acquireSecret(auditCtx context.Context, req *api.AgentRequest, pName string, pCfg config.ProviderConfig, cacheKey, auditUser string) (map[string]string, error) {
	if err := audit.RequireSecret(auditCtx, pName, req.Secret); err != nil {
		return nil, err
	}
	// fast path cache (only reachable after authorization above).
	if data, found := s.Cache.Get(cacheKey); found {
		s.Logger.Debug("Cache hit", zap.String("secret", req.Secret))
		observability.SecretCacheHitsTotal.WithLabelValues(req.Secret).Inc()
		observability.SecretRequestsTotal.WithLabelValues(req.Provider, "success").Inc()
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "success")
		return data, nil
	}

	observability.SecretCacheMissesTotal.Inc()

	s.Logger.Info("Fetching secret from provider", zap.String("provider", pName), zap.String("secret", req.Secret))

	// slow path provider lookup. GetProvider's config-digest check (PE-11)
	// still guarantees the provider instance matches pCfg.
	timer := observability.SecretFetchLatency.WithLabelValues(req.Provider)
	start := time.Now()

	prov, err := s.Store.GetProvider(pName, pCfg)
	if err != nil {
		observability.SecretRequestsTotal.WithLabelValues(req.Provider, "error").Inc()
		observability.BackendFailuresTotal.WithLabelValues(req.Provider, "load_fail").Inc()
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "failed")
		return nil, err
	}

	type fetchResult struct {
		data map[string]string
		err  error
	}
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer fetchCancel()

	fetchCh := make(chan fetchResult, 1)
	go func() {
		d, e := prov.GetSecret(req.Secret)
		select {
		case fetchCh <- fetchResult{d, e}:
		case <-fetchCtx.Done():
			// timeout already fired; nobody is reading fetchCh, exit cleanly
		}
	}()

	var data map[string]string
	select {
	case res := <-fetchCh:
		data = res.data
		err = res.err
	case <-fetchCtx.Done():
		timer.Observe(time.Since(start).Seconds())
		observability.SecretRequestsTotal.WithLabelValues(req.Provider, "error").Inc()
		observability.BackendFailuresTotal.WithLabelValues(req.Provider, "timeout").Inc()
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "failed")
		return nil, fmt.Errorf("provider timed out fetching secret %q", req.Secret)
	}

	timer.Observe(time.Since(start).Seconds())
	if err != nil {
		observability.SecretRequestsTotal.WithLabelValues(req.Provider, "error").Inc()
		observability.BackendFailuresTotal.WithLabelValues(req.Provider, "fetch_fail").Inc()
		audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "failed")
		return nil, err
	}

	observability.SecretRequestsTotal.WithLabelValues(req.Provider, "success").Inc()
	audit.Log(auditCtx, "secret_fetch", auditUser, req.Provider, req.Secret, "", "success")

	s.Cache.Set(cacheKey, data)
	return data, nil
}

// ipcTier is the privilege class of an authenticated IPC peer, and the
// minimum class an IPC method requires (PE-11 method-level authorization).
type ipcTier int

const (
	// tierNone is never granted; it marks the zero value as "no access".
	tierNone ipcTier = iota
	// tierRestricted: a member of the dso group (or, on platforms without
	// SO_PEERCRED, any peer the socket's root:dso file mode admitted).
	tierRestricted
	// tierPrivileged: root, or the agent's own UID.
	tierPrivileged
)

func (t ipcTier) String() string {
	switch t {
	case tierRestricted:
		return "restricted"
	case tierPrivileged:
		return "privileged"
	default:
		return "none"
	}
}

// ipcMethodTiers is the complete IPC authorization table. A method absent
// from this table is denied to everyone (default deny). Every RPC method
// agentConn exposes must have an entry; TestAgentConn_EveryRPCMethodHasATier
// enforces this.
var ipcMethodTiers = map[string]ipcTier{
	"GetEvents":             tierRestricted,
	"GetStatus":             tierRestricted,
	"TriggerReconciliation": tierRestricted,
	// Restricted to provider/secret pairs defined in dso.yaml (getSecret).
	"GetSecret": tierRestricted,
	// Loads a provider of caller-chosen type and endpoint inside the root
	// agent, so only callers who are already root may use it.
	"CheckProviderConnectivity": tierPrivileged,
	// H2-D.5: protective, root-only -- this can restore an original container or recognize completion, so it
	// gets the same trust level as the other privileged-only method, not the restricted tier.
	"InterruptOperation": tierPrivileged,
	// H2-D.6: local vault operations. Disclosure and creation/modification are privileged (same boundary as
	// CheckProviderConnectivity/InterruptOperation); metadata listing is restricted, matching GetSecret.
	"VaultGet":  tierPrivileged,
	"VaultSet":  tierPrivileged,
	"VaultList": tierRestricted,
}

// peerTier classifies an already-authenticated peer.
func peerTier(p peerIdentity, selfUID int) ipcTier {
	if p.uid == 0 || int(p.uid) == selfUID {
		return tierPrivileged
	}
	return tierRestricted
}

// agentConn is the net/rpc receiver registered for one accepted IPC
// connection. net/rpc dispatches calls by reflecting on a single registered
// receiver value with no per-call hook for connection-scoped data, so each
// connection gets its own *rpc.Server and its own agentConn value carrying
// that connection's SO_PEERCRED-derived audit identity (AUDIT-1) and
// privilege tier (PE-11).
//
// The *AgentServer is held in an unexported field rather than embedded, so no
// AgentServer method is ever promoted onto the IPC surface implicitly: every
// method below is an explicit wrapper that checks ipcMethodTiers first.
type agentConn struct {
	srv       *AgentServer
	auditUser string
	tier      ipcTier
}

// authorize enforces ipcMethodTiers for one call, then, when the agent's ModeFunc is wired, the current
// auditgate mode on top (H2-D.5): a peer tier that would otherwise qualify is still denied a method the
// current mode does not permit (e.g. GetSecret in ModeRestricted). The reverse never happens: a mode
// permission never substitutes for the peer-tier check above it.
func (c *agentConn) authorize(method string) error {
	auditCtx, producingDone := audit.Producing(context.Background())
	defer producingDone()
	required, ok := ipcMethodTiers[method]
	if !ok || required == tierNone || c.tier < required {
		c.srv.Logger.Warn("Denied IPC method call",
			zap.String("method", method),
			zap.String("user", c.auditUser),
			zap.Stringer("peer_tier", c.tier),
			zap.Stringer("required_tier", required))
		audit.Log(auditCtx, "ipc_call", c.auditUser, "", method, "", "denied")
		return fmt.Errorf("%w: %s requires %s access", errIPCPermissionDenied, method, required)
	}
	if c.srv.ModeFunc == nil {
		return nil
	}
	mode := c.srv.ModeFunc()
	wantCap, capOK := ipcMethodCapability[method]
	if !capOK || !auditgate.Permits(mode, wantCap) {
		c.srv.Logger.Warn("Denied IPC method call: not permitted in the agent's current mode",
			zap.String("method", method), zap.String("user", c.auditUser), zap.Stringer("mode", mode))
		audit.Log(auditCtx, "ipc_call", c.auditUser, "", method, "", "denied")
		return fmt.Errorf("%w: %s is not permitted while the agent is in %s mode", errIPCPermissionDenied, method, mode)
	}
	return nil
}

func (c *agentConn) GetEvents(req *api.AgentRequest, resp *api.AgentResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("GetEvents"); err != nil {
		return err
	}
	return c.srv.GetEvents(req, resp)
}

func (c *agentConn) GetStatus(req *api.StatusRequest, resp *api.StatusResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("GetStatus"); err != nil {
		return err
	}
	return c.srv.GetStatus(req, resp)
}

func (c *agentConn) TriggerReconciliation(req *api.ReconcileRequest, resp *api.ReconcileResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("TriggerReconciliation"); err != nil {
		return err
	}
	return c.srv.TriggerReconciliation(req, resp)
}

func (c *agentConn) InterruptOperation(req *api.InterruptRequest, resp *api.InterruptResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("InterruptOperation"); err != nil {
		return err
	}
	return c.srv.InterruptOperation(req, resp)
}

func (c *agentConn) VaultGet(req *api.VaultGetRequest, resp *api.VaultGetResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("VaultGet"); err != nil {
		return err
	}
	return c.srv.VaultGet(req, resp)
}

func (c *agentConn) VaultSet(req *api.VaultSetRequest, resp *api.VaultSetResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("VaultSet"); err != nil {
		return err
	}
	return c.srv.VaultSet(req, resp)
}

func (c *agentConn) VaultList(req *api.VaultListRequest, resp *api.VaultListResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("VaultList"); err != nil {
		return err
	}
	return c.srv.VaultList(req, resp)
}

func (c *agentConn) GetSecret(req *api.AgentRequest, resp *api.AgentResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("GetSecret"); err != nil {
		resp.Error = err.Error()
		return err
	}
	return c.srv.getSecret(req, resp, c.auditUser)
}

func (c *agentConn) CheckProviderConnectivity(req *api.ProviderCheckRequest, resp *api.ProviderCheckResponse) error {
	defer audit.TrackProducer()()
	if err := c.authorize("CheckProviderConnectivity"); err != nil {
		return err
	}
	return c.srv.CheckProviderConnectivity(req, resp)
}

// StartSocketServer starts the internal IPC RPC server on a Unix domain socket.
//
// CQ-C2: the accept loop is bound to ctx. When ctx is cancelled (SIGTERM) the
// listener is closed, which unblocks Accept and lets the loop exit; the returned
// shutdown function additionally force-closes any in-flight connections and waits
// (via a WaitGroup) for every goroutine to finish, so no goroutine survives
// shutdown.
//
// SEC-C2: every accepted connection's peer credentials (PID/UID/GID) are read via
// SO_PEERCRED, authorized against a least-privilege policy, and recorded in the
// audit log before the connection is served. AUDIT-1: the resolved identity is
// also attributed to every audit_event this connection's GetSecret calls emit
// (see agentConn above), rather than a fixed placeholder.
// modeFunc (H2-D.5) is installed on the server BEFORE the listener is created below, closing the startup race
// where a connection could otherwise be accepted and dispatched while the mode policy was not yet wired: nil
// is accepted (preserves ModeFunc's documented "not gated" meaning for callers, mainly tests, that pass it),
// but the production caller must pass a real func so no live agent ever starts ungated by omission.
func StartSocketServer(ctx context.Context, socketPath string, cache *SecretCache, store *providers.SecretStoreManager, logger *zap.Logger, cfg *config.Config, modeFunc func() auditgate.Mode) (*AgentServer, func(), error) {
	server := &AgentServer{
		Cache:    cache,
		Store:    store,
		Logger:   logger,
		Config:   cfg,
		ModeFunc: modeFunc,
	}

	if err := prepareSocketPath(socketPath, 0750); err != nil {
		return nil, nil, fmt.Errorf("failed to prepare socket path %s: %w", socketPath, err)
	}

	// Note: no process-wide rpc.RegisterName here. Each connection registers
	// its own agentConn on its own *rpc.Server in the accept loop below, so
	// GetSecret can carry that connection's authenticated peer identity.

	// Pre-bind check: is there another agent already running?
	if _, err := os.Stat(socketPath); err == nil {
		conn, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("another DSO agent is already responsive on %s", socketPath)
		}
		// Stale socket, remove it
		logger.Warn("Removing stale Unix socket", zap.String("path", socketPath))
		if err := os.Remove(socketPath); err != nil {
			logger.Warn("Failed to remove stale socket", zap.String("path", socketPath), zap.Error(err))
		}
	}

	logger.Info("Starting local Unix socket", zap.String("path", socketPath))
	// Tighten umask before creating the socket file to close the TOCTOU window
	// between net.Listen (which creates the file) and the os.Chmod below.
	// Without this, the kernel creates the socket with umask-derived permissions
	// (often 0755) giving any local user a brief connection window.
	listener, err := listenUnixRestricted(socketPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to listen on socket %s: %w", socketPath, err)
	}

	// Set socket permissions: 0660 root:dso so dso group members can connect without sudo.
	// Fall back to 0600 (root only) if the dso group doesn't exist yet.
	socketMode := os.FileMode(0600)
	socketGID := -1
	if grp, err := user.LookupGroup("dso"); err == nil {
		if gid, err := strconv.Atoi(grp.Gid); err == nil {
			socketGID = gid
			socketMode = 0660
		}
	} else {
		logger.Warn("dso group not found; socket access restricted to root. Add users to 'dso' group for non-root access.")
	}
	if socketGID >= 0 {
		if err := os.Chown(filepath.Dir(socketPath), 0, socketGID); err != nil {
			logger.Warn("Failed to chown socket directory to dso group", zap.String("path", filepath.Dir(socketPath)), zap.Error(err))
		}
		if err := os.Chown(socketPath, 0, socketGID); err != nil {
			logger.Warn("Failed to chown socket to dso group", zap.String("path", socketPath), zap.Error(err))
		}
	}
	if err := os.Chmod(socketPath, socketMode); err != nil {
		_ = listener.Close()
		logger.Error("FATAL: Failed to set socket permissions. Agent cannot start securely.",
			zap.String("path", socketPath),
			zap.Error(err))
		return nil, nil, fmt.Errorf("failed to secure socket permissions: %w", err)
	}

	selfUID := os.Getuid()
	dsoGID := socketGID // -1 when the dso group does not exist

	// Track in-flight connections so the shutdown path can force-close them and
	// every serving goroutine can be awaited. rpc.ServeConn returns as soon as the
	// connection is closed, so closing tracked conns reliably unblocks them.
	var (
		wg        sync.WaitGroup
		connMu    sync.Mutex
		conns     = make(map[net.Conn]struct{})
		shutdown  bool
		closeOnce sync.Once
		stopOnce  sync.Once
		stopWatch = make(chan struct{})
	)
	closeListener := func() { closeOnce.Do(func() { _ = listener.Close() }) }
	stopWatcher := func() { stopOnce.Do(func() { close(stopWatch) }) }

	// Close the listener when ctx is cancelled (or shutdown is requested) to
	// unblock Accept(). The stopWatch channel lets shutdownFn release this
	// goroutine even if ctx has not yet been cancelled, so wg.Wait() never hangs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
		case <-stopWatch:
		}
		closeListener()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				// A closed listener (shutdown) surfaces here as an error; exit cleanly.
				select {
				case <-ctx.Done():
					logger.Info("IPC socket accept loop shutting down")
					return
				default:
				}
				connMu.Lock()
				closing := shutdown
				connMu.Unlock()
				if closing {
					return
				}
				logger.Error("Socket accept error", zap.Error(err))
				continue
			}

			// SEC-C2: authenticate and audit the peer before serving. AUDIT-1:
			// connUser also becomes this connection's audit-log identity.
			var connUser string
			var connTier ipcTier
			peer, perr := readPeerIdentity(conn)
			switch {
			case errors.Is(perr, errPeerCredUnsupported):
				// Non-Linux platform: peer-credential auth is unavailable, so we
				// fall back to the socket's filesystem permissions (the same guard
				// the code had before SEC-C2). Production runs on Linux where the
				// full check applies. Without a verified UID the peer cannot be
				// proven privileged, so it gets the restricted tier (PE-11).
				logger.Warn("Peer credential check unsupported on this platform; relying on socket file permissions")
				connUser = "unknown(peer-cred-unsupported)"
				connTier = tierRestricted
			case perr != nil:
				logger.Warn("Rejecting IPC connection: cannot read peer credentials",
					zap.Error(perr))
				_ = conn.Close()
				continue
			case !peerAuthorized(peer, selfUID, dsoGID):
				logger.Warn("Rejecting unauthorized IPC connection",
					zap.Int32("peer_pid", peer.pid),
					zap.Uint32("peer_uid", peer.uid),
					zap.Uint32("peer_gid", peer.gid))
				_ = conn.Close()
				continue
			default:
				logger.Info("IPC connection authorized",
					zap.Int32("peer_pid", peer.pid),
					zap.Uint32("peer_uid", peer.uid),
					zap.Uint32("peer_gid", peer.gid))
				connUser = resolveAuditUser(peer)
				connTier = peerTier(peer, selfUID)
			}

			connMu.Lock()
			if shutdown {
				connMu.Unlock()
				_ = conn.Close()
				continue
			}
			conns[conn] = struct{}{}
			connMu.Unlock()

			wg.Add(1)
			go func(c net.Conn, auditUser string, tier ipcTier) {
				defer wg.Done()
				defer func() {
					connMu.Lock()
					delete(conns, c)
					connMu.Unlock()
					_ = c.Close()
				}()
				// Per-connection *rpc.Server + agentConn: see the agentConn doc
				// comment above for why this can't be the shared, process-wide
				// registration net/rpc normally uses.
				connServer := rpc.NewServer()
				if err := connServer.RegisterName("Agent", &agentConn{srv: server, auditUser: auditUser, tier: tier}); err != nil {
					logger.Error("Failed to register per-connection RPC service", zap.Error(err))
					return
				}
				connServer.ServeConn(c)
			}(conn, connUser, connTier)
		}
	}()

	shutdownFn := func() {
		connMu.Lock()
		shutdown = true
		for c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
		stopWatcher() // release the listener-watcher goroutine if ctx is still live
		closeListener()
		wg.Wait()
	}

	return server, shutdownFn, nil
}

// ServeHTTP handles Docker V2 Secret Driver requests (POST /SecretDriver.Get)
func (s *AgentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer audit.TrackProducer()()
	if r.Method != http.MethodPost || r.URL.Path != "/SecretDriver.Get" {
		http.NotFound(w, r)
		return
	}

	var req api.DockerV2SecretRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.Logger.Error("Failed to decode driver request", zap.Error(err))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.Logger.Info("Docker Driver request", zap.String("name", req.Name))

	// Attempt to get from cache or default provider
	fetchReq := &api.AgentRequest{Secret: req.Name}
	fetchResp := &api.AgentResponse{}

	err := s.GetSecret(fetchReq, fetchResp)

	resp := api.DockerV2SecretResponse{}
	if err != nil || fetchResp.Error != "" {
		errorMsg := "secret not found"
		if err != nil {
			errorMsg = err.Error()
		} else if fetchResp.Error != "" {
			errorMsg = fetchResp.Error
		}
		resp.Err = errorMsg
	} else {
		valBytes, _ := json.Marshal(fetchResp.Data)
		resp.Value = valBytes
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.Logger.Warn("Failed to encode driver response", zap.Error(err))
	}
}

// driverPeerCheckedListener is H2-D.6's authentication boundary for the Docker V2 Secret Driver socket: every
// connection is verified, before any HTTP request on it is processed, against the SAME peerAuthorized policy
// the main IPC socket uses with no dso-group case (root, or this agent process's own UID -- the only
// legitimate caller, dockerd, runs as root). A platform without peer credentials falls back to the
// pre-existing 0600 filesystem-permission guard alone, exactly like the main socket's own fallback.
type driverPeerCheckedListener struct {
	net.Listener
	selfUID int
	logger  *zap.Logger
}

func (l *driverPeerCheckedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		peer, perr := readPeerIdentity(conn)
		switch {
		case errors.Is(perr, errPeerCredUnsupported):
			l.logger.Warn("Driver socket: peer credential check unsupported on this platform; relying on socket file permissions")
			return conn, nil
		case perr != nil:
			l.logger.Warn("Rejecting driver socket connection: cannot read peer credentials", zap.Error(perr))
			_ = conn.Close()
			continue
		case !peerAuthorized(peer, l.selfUID, -1):
			l.logger.Warn("Rejecting unauthorized driver socket connection",
				zap.Int32("peer_pid", peer.pid), zap.Uint32("peer_uid", peer.uid))
			_ = conn.Close()
			continue
		default:
			return conn, nil
		}
	}
}

// StartDriverServer starts the Docker V2 Secret Driver HTTP server on a Unix
// socket.
//
// CQ-C3: Serve() previously ran synchronously and blocked its caller until
// process death, with no Shutdown path. It now starts serving in an internal
// goroutine and returns immediately. The server is drained via http.Shutdown
// when ctx is cancelled, and the returned shutdown function lets the caller
// drain it explicitly on SIGTERM. The function returns only setup errors; a
// post-startup serve error is logged.
func StartDriverServer(ctx context.Context, socketPath string, cache *SecretCache, store *providers.SecretStoreManager, logger *zap.Logger, cfg *config.Config) (func(), error) {
	server := &AgentServer{
		Cache:  cache,
		Store:  store,
		Logger: logger,
		Config: cfg,
	}

	if err := prepareSocketPath(socketPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to prepare driver socket path %s: %w", socketPath, err)
	}

	if _, err := os.Stat(socketPath); err == nil {
		if err := os.Remove(socketPath); err != nil {
			logger.Warn("Failed to remove existing driver socket", zap.String("path", socketPath), zap.Error(err))
		}
	}

	logger.Info("Starting Docker Secret Driver socket", zap.String("path", socketPath))
	listener, err := listenUnixRestricted(socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on driver socket %s: %w", socketPath, err)
	}
	// H2-D.6: the 0600 file permission below restricts which UID can even open the socket, but ServeHTTP
	// itself called GetSecret directly with no further identity check -- an unauthenticated generic
	// secret-fetch surface for any process sharing that UID. Wrap the listener with the SAME peer-credential
	// check the main IPC socket uses (root or this process's own UID; no dso-group case, since the only
	// legitimate caller is dockerd, which runs as root): every accepted connection is now verified before a
	// single byte of HTTP is processed, on Linux. On a platform without peer credentials this falls back to
	// the pre-existing filesystem-permission guard, exactly as the main socket does.
	listener = &driverPeerCheckedListener{Listener: listener, selfUID: os.Getuid(), logger: logger}

	// CRITICAL: Socket permissions MUST be restrictive (0600).
	// If chmod fails, the socket may be world-readable, exposing secrets.
	// Fail fast rather than silently operating with insecure permissions.
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = listener.Close()
		logger.Error("FATAL: Failed to set driver socket permissions. Agent cannot start securely.",
			zap.String("path", socketPath),
			zap.Error(err))
		return nil, fmt.Errorf("failed to secure driver socket permissions: %w", err)
	}

	httpServer := &http.Server{
		Handler:           server,
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	// Serve in the background so the caller regains control immediately.
	go func() {
		if serveErr := httpServer.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			logger.Error("Docker Driver server error", zap.Error(serveErr))
		}
	}()

	// Drain on context cancellation.
	// #nosec G118 -- this goroutine only runs after ctx.Done(), so deriving the
	// shutdown timeout from ctx would make it immediately Done too, giving
	// Shutdown() zero grace period. A fresh Background() context is required.
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Driver server shutdown error", zap.Error(err))
		}
	}()

	shutdownFn := func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Driver server shutdown error", zap.Error(err))
		}
	}

	return shutdownFn, nil
}

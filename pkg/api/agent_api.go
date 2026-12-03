package api

type AgentRequest struct {
	Provider string
	Config   map[string]string
	Secret   string
}

type AgentResponse struct {
	Data  map[string]string
	Error string
}

// AgentAPI is the interface exposed by the DSO agent daemon over Unix socket.
type AgentAPI interface {
	GetSecret(req *AgentRequest, resp *AgentResponse) error
	TriggerReconciliation(req *ReconcileRequest, resp *ReconcileResponse) error
	GetStatus(req *StatusRequest, resp *StatusResponse) error
	CheckProviderConnectivity(req *ProviderCheckRequest, resp *ProviderCheckResponse) error
	InterruptOperation(req *InterruptRequest, resp *InterruptResponse) error
	VaultGet(req *VaultGetRequest, resp *VaultGetResponse) error
	VaultSet(req *VaultSetRequest, resp *VaultSetResponse) error
	VaultList(req *VaultListRequest, resp *VaultListResponse) error
	VaultDelete(req *VaultDeleteRequest, resp *VaultDeleteResponse) error
	InjectSecret(req *InjectRequest, resp *InjectResponse) error
	CentralGet(req *CentralGetRequest, resp *CentralGetResponse) error
	CentralRollback(req *CentralRollbackRequest, resp *CentralRollbackResponse) error
}

// H2-D.6: local vault operations go through the agent, which owns the durable audit writer the bare CLI
// process does not; a vault secret is identified by (Project, Path), authorized the same way a provider secret
// is (audit.ReleaseSecret), with Project filling the provider slot.

// VaultGetRequest asks the agent to decrypt and disclose one vault secret.
type VaultGetRequest struct {
	Project, Path string
	// Destination optionally names where the caller will deliver the value ("compose:<project>/<service>/<key>");
	// it is recorded with the authorization.
	Destination string
}

// VaultGetResponse carries the decrypted value. Error is set, Value left empty, when the secret does not
// exist or the operation was refused -- the caller distinguishes "not found" from "refused" by the message.
type VaultGetResponse struct {
	Value string
	Meta  map[string]string
	// NotFound distinguishes an absent secret from a refusal or failure.
	NotFound bool
	Error    string
}

// VaultSetRequest asks the agent to create or overwrite one vault secret's value.
type VaultSetRequest struct {
	Project, Path, Value string
}

type VaultSetResponse struct {
	Error string
}

// CentralGetRequest asks the agent to disclose one version (0: the newest) of a secret held by a central
// store configured on the agent (OD-D44). It names no path, key or connection.
type CentralGetRequest struct {
	Instance, Project, Environment, Name string
	Version                              int
}

// CentralGetResponse carries the value to the authenticated caller. Error is empty only on success.
type CentralGetResponse struct {
	Version int
	Value   []byte
	Error   string
}

// CentralRollbackRequest asks the agent to create a new version equal to an explicit older version.
type CentralRollbackRequest struct {
	Instance, Project, Environment, Name string
	ToVersion                            int
	Comment                              string
}

// CentralRollbackResponse reports the created version. Uncertain: the change may have been committed; check
// the version list before doing anything else. It is never retried.
type CentralRollbackResponse struct {
	NewVersion int
	Uncertain  bool
	Error      string
}

// InjectRequest asks the agent to write one value into one running container's tmpfs (OD-D41). The agent
// resolves the container with its own Docker endpoint, re-validates every field and authorizes exactly this
// file and container. It carries no command, host path or environment.
type InjectRequest struct {
	Container   string // name, ID or unique ID prefix
	Mount, Name string // an existing tmpfs directory in the container and a plain file name
	Value       string
	UID, GID    int
}

// InjectResponse reports the resolved container. Error is empty only for a confirmed write; Uncertain means the
// write may have happened and must not be repeated blindly.
type InjectResponse struct {
	ContainerID string
	Uncertain   bool
	Error       string
}

// VaultDeleteRequest asks the agent to permanently remove one vault secret.
type VaultDeleteRequest struct {
	Project, Path string
}

// VaultDeleteResponse reports the result. Error is empty only for a confirmed deletion. NotFound marks a
// secret that does not exist; Uncertain marks a deletion that was committed but not confirmed durable.
type VaultDeleteResponse struct {
	NotFound, Uncertain bool
	Error               string
}

// VaultListRequest asks the agent for the names of every secret in one project, without disclosing any value.
type VaultListRequest struct {
	Project string
}

type VaultListResponse struct {
	Paths []string
	Error string
}

// InterruptRequest asks the agent to safely interrupt one named rotation: the same conservative recovery
// engine that runs automatically at startup (observe-before-mutate, escalate on any ambiguity, never replay a
// completed or uncertain external action), run on demand for one operation instead of every unresolved one.
// This is also DSO's explicit protective rollback: when the engine finds the candidate unverified, it restores
// the original exactly as it would after a crash; it never delivers a new secret value.
type InterruptRequest struct {
	// RotationID is the journal key shown by 'dso recovery list' / 'dso recovery explain'.
	RotationID string
}

// InterruptResponse reports what the attempt actually established, never an assumed outcome. Found is false
// when RotationID names no record this agent's state tracker holds (nothing to interrupt). Resolved is true
// only when the engine positively established a safe end state (the original preserved and verified, or the
// rotation independently found already complete); false means it is unchanged and requires manual recovery or
// reconciliation (uncertain external action, ambiguous ownership, cancelled observation), in which case Reason
// explains why, and the caller must never treat that as a successful rollback.
type InterruptResponse struct {
	// Cancelled: the operation was executing and its cancellation was accepted (no further forward step).
	Cancelled      bool
	Found          bool
	Resolved       bool
	Status         string // the record's resulting Status (unchanged if Found is false)
	OperationState string
	Reason         string
}

// ReconcileRequest asks the agent to re-fetch and, if changed, re-rotate one
// or all configured secrets right now instead of waiting for the next poll.
type ReconcileRequest struct {
	// Secret restricts reconciliation to a single secret by name. Empty
	// means "all secrets configured on the agent".
	Secret string
}

// ReconcileResult reports the outcome for a single secret checked during
// reconciliation.
type ReconcileResult struct {
	Secret  string
	Rotated bool // true if the fetched value differed from cache and a rotation was triggered
	Error   string
}

type ReconcileResponse struct {
	SecretsChecked int
	SecretsRotated int
	Results        []ReconcileResult
}

// StatusRequest carries no fields; it exists so GetStatus fits net/rpc's
// func(argType, *replyType) error calling convention.
type StatusRequest struct{}

// ProviderStatusInfo reports what the agent's own SecretStoreManager
// currently knows about one configured provider's health. "Known" is false
// when the agent has never actually contacted that provider yet (e.g. it
// backs no currently-used secret), which is a distinct state from unhealthy.
type ProviderStatusInfo struct {
	Name    string
	Known   bool
	Healthy bool
	Message string
}

// DegradedServiceInfo mirrors watcher.DegradedService's wire shape --
// service identifier and safe reason text only, never a secret value.
type DegradedServiceInfo struct {
	Service string
	Reason  string
}

type StatusResponse struct {
	CacheEntries     int
	PendingRotations int
	Providers        []ProviderStatusInfo
	// DegradedServices lists services the running agent's ReloaderController
	// currently considers degraded (Phase 7 / P2-5, for `dso doctor`'s
	// operational-visibility check). Empty when nothing is degraded or when
	// no Reloader is wired (e.g. an older/minimal agent build).
	DegradedServices []DegradedServiceInfo
	// Ledger reports the applied-version ledger's availability (additive: an
	// older agent leaves it zero, State == ""). See LedgerStatusInfo.
	Ledger LedgerStatusInfo
}

// Ledger availability states for LedgerStatusInfo.State.
const (
	LedgerActive        = "active"
	LedgerDisabled      = "disabled"
	LedgerNotConfigured = "not_configured"
)

// LedgerStatusInfo is the applied-version ledger's availability as the running
// agent sees it. It never carries key material, secret values or version
// identities: only a state, a cause code and operator guidance.
type LedgerStatusInfo struct {
	// State is LedgerActive, LedgerDisabled or LedgerNotConfigured ("" when the
	// agent predates this field).
	State string
	// Code is the cause: "active", "not_configured", or for a disabled ledger one
	// of unsafe_permissions, key_lost, corrupt_state, unsupported_schema,
	// lock_held, unsupported_platform, invalid_directory, unavailable.
	Code string
	// Message names the cause (the unsafe path with actual and expected owner/mode
	// when permissions are the cause).
	Message string
	// Remediation is the supported fix (disabled only).
	Remediation string
	// Degraded states the behaviour that applies while it is disabled.
	Degraded string
}

// ProviderCheckRequest carries the exact provider configuration to test —
// not necessarily one the agent has already loaded, since this backs
// `docker dso apply`'s pre-flight check against a NEW config the agent hasn't
// applied yet.
type ProviderCheckRequest struct {
	ProviderName string
	Type         string
	Region       string
	Config       map[string]string
	AuthMethod   string
	AuthParams   map[string]string
}

type ProviderCheckResponse struct {
	Reachable bool
	Error     string
}

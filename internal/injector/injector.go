package injector

import (
	"context"
	"fmt"
	"net/rpc"
	"time"

	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/config"
)

type AgentClient struct {
	client         *rpc.Client
	requestTimeout time.Duration
}

func NewAgentClient(socketPath string) (*AgentClient, error) {
	return NewAgentClientWithTimeout(socketPath, 30*time.Second)
}

func NewAgentClientWithTimeout(socketPath string, timeout time.Duration) (*AgentClient, error) {
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	client, err := rpc.Dial("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the DSO agent socket at %s: %w", socketPath, err)
	}
	return &AgentClient{
		client:         client,
		requestTimeout: timeout,
	}, nil
}

func (ac *AgentClient) FetchSecret(providerName string, config map[string]string, secretName string) (map[string]string, error) {
	return ac.FetchSecretWithContext(context.Background(), providerName, config, secretName)
}

func (ac *AgentClient) FetchSecretWithContext(ctx context.Context, providerName string, config map[string]string, secretName string) (map[string]string, error) {
	// Apply timeout if no deadline already set
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ac.requestTimeout)
		defer cancel()
	}

	req := &api.AgentRequest{
		Provider: providerName,
		Config:   config,
		Secret:   secretName,
	}

	if ac.client == nil {
		return nil, fmt.Errorf("agent client not initialized")
	}

	// Check if context is already done before starting RPC
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("secret fetch timeout for provider %s secret %s: %w", providerName, secretName, ctx.Err())
	default:
	}

	respCh := make(chan error, 1)
	var resp api.AgentResponse
	go func() {
		respCh <- ac.client.Call("Agent.GetSecret", req, &resp)
	}()

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("secret fetch timeout for provider %s secret %s: %w", providerName, secretName, ctx.Err())
	case err := <-respCh:
		if err != nil {
			return nil, fmt.Errorf("rpc call failed: %w", err)
		}
		if resp.Error != "" {
			return nil, fmt.Errorf("agent error: %s", resp.Error)
		}
		// CRITICAL: Validate response data is populated
		if resp.Data == nil {
			return nil, fmt.Errorf("agent returned empty response for secret %s from provider %s", secretName, providerName)
		}
		return resp.Data, nil
	}
}

// FetchAllEnvs aggregates all secrets mapped to environments for a given config.
func (ac *AgentClient) FetchAllEnvs(cfg *config.Config) (map[string]string, error) {
	return ac.FetchAllEnvsWithContext(context.Background(), cfg)
}

// FetchAllEnvsWithContext aggregates all secrets mapped to environments with context propagation.
func (ac *AgentClient) FetchAllEnvsWithContext(ctx context.Context, cfg *config.Config) (map[string]string, error) {
	envs := make(map[string]string)
	for _, sec := range cfg.Secrets {
		if sec.Inject.Type == "env" || sec.Inject.Type == "" { // default to env
			pName := sec.Provider
			if pName == "" {
				// Default to first provider if none specified
				for k := range cfg.Providers {
					pName = k
					break
				}
			}
			pCfg, ok := cfg.Providers[pName]
			if !ok {
				return nil, fmt.Errorf("provider %s not found for secret %s", pName, sec.Name)
			}

			data, err := ac.FetchSecretWithContext(ctx, pName, pCfg.Config, sec.Name)
			if err != nil {
				return nil, err
			}
			for mapKey, envName := range sec.Mappings {
				if val, ok := data[mapKey]; ok {
					envs[envName] = val
				} else {
					return nil, fmt.Errorf("key %s not found in secret %s", mapKey, sec.Name)
				}
			}
		}
	}
	return envs, nil
}

func (ac *AgentClient) GetEvents() (*api.AgentResponse, error) {
	req := &api.AgentRequest{}
	var resp api.AgentResponse
	if err := ac.client.Call("Agent.GetEvents", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// TriggerReconciliation asks the running agent to re-fetch and, if changed,
// re-rotate one (or, if secret is empty, all) configured secrets right now.
func (ac *AgentClient) TriggerReconciliation(secret string) (*api.ReconcileResponse, error) {
	req := &api.ReconcileRequest{Secret: secret}
	var resp api.ReconcileResponse
	if err := ac.client.Call("Agent.TriggerReconciliation", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetStatus retrieves the agent's real, currently-known operational state.
func (ac *AgentClient) GetStatus() (*api.StatusResponse, error) {
	req := &api.StatusRequest{}
	var resp api.StatusResponse
	if err := ac.client.Call("Agent.GetStatus", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CheckProviderConnectivity asks the agent to attempt a real connection to
// the given provider configuration, which need not be one the agent has
// already loaded.
func (ac *AgentClient) CheckProviderConnectivity(req *api.ProviderCheckRequest) (*api.ProviderCheckResponse, error) {
	var resp api.ProviderCheckResponse
	if err := ac.client.Call("Agent.CheckProviderConnectivity", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// InterruptOperation asks the running agent to safely interrupt one named rotation (H2-D.5: safe operation
// interruption and explicit protective rollback, unified). See api.InterruptRequest/InterruptResponse.
func (ac *AgentClient) InterruptOperation(rotationID string) (*api.InterruptResponse, error) {
	req := &api.InterruptRequest{RotationID: rotationID}
	var resp api.InterruptResponse
	if err := ac.client.Call("Agent.InterruptOperation", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VaultGet asks the running agent to decrypt and disclose one vault secret (H2-D.6).
func (ac *AgentClient) VaultGet(project, path string) (*api.VaultGetResponse, error) {
	var resp api.VaultGetResponse
	if err := ac.client.Call("Agent.VaultGet", &api.VaultGetRequest{Project: project, Path: path}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VaultSet asks the running agent to create or overwrite one vault secret's value (H2-D.6).
func (ac *AgentClient) VaultSet(project, path, value string) (*api.VaultSetResponse, error) {
	var resp api.VaultSetResponse
	if err := ac.client.Call("Agent.VaultSet", &api.VaultSetRequest{Project: project, Path: path, Value: value}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VaultDelete asks the running agent to permanently remove one vault secret (OD-D37). It is never retried.
func (ac *AgentClient) VaultDelete(project, path string) (*api.VaultDeleteResponse, error) {
	var resp api.VaultDeleteResponse
	if err := ac.client.Call("Agent.VaultDelete", &api.VaultDeleteRequest{Project: project, Path: path}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CentralGet asks the running agent to disclose one central secret version.
func (ac *AgentClient) CentralGet(req *api.CentralGetRequest) (*api.CentralGetResponse, error) {
	var resp api.CentralGetResponse
	if err := ac.client.Call("Agent.CentralGet", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CentralRollback asks the running agent to roll one central secret back. It is never retried.
func (ac *AgentClient) CentralRollback(req *api.CentralRollbackRequest) (*api.CentralRollbackResponse, error) {
	var resp api.CentralRollbackResponse
	if err := ac.client.Call("Agent.CentralRollback", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// InjectSecret asks the running agent to write one value into one container (OD-D41). It is never retried.
func (ac *AgentClient) InjectSecret(req *api.InjectRequest) (*api.InjectResponse, error) {
	var resp api.InjectResponse
	if err := ac.client.Call("Agent.InjectSecret", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VaultGetFor is VaultGet with the delivery destination recorded in the authorization.
func (ac *AgentClient) VaultGetFor(project, path, destination string) (*api.VaultGetResponse, error) {
	var resp api.VaultGetResponse
	if err := ac.client.Call("Agent.VaultGet", &api.VaultGetRequest{Project: project, Path: path, Destination: destination}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VaultList asks the running agent for one project's secret names, without disclosing any value (H2-D.6).
func (ac *AgentClient) VaultList(project string) (*api.VaultListResponse, error) {
	var resp api.VaultListResponse
	if err := ac.client.Call("Agent.VaultList", &api.VaultListRequest{Project: project}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Close closes the RPC connection and releases resources
func (ac *AgentClient) Close() error {
	if ac.client != nil {
		return ac.client.Close()
	}
	return nil
}

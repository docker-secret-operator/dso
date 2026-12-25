package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/internal/resolver"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// Agent mediation (OD-D41). While an agent runs it is the only audit writer, so 'up', 'migrate' and 'inject'
// perform their sensitive steps through it. Standalone execution is used only when there is no agent socket at
// all; it still needs exclusive ownership of the ledger. Once a socket exists, no failure -- connection,
// authentication, refusal or restricted mode -- ever leads to standalone execution.

func agentSocketPath() string {
	if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
		return custom
	}
	return "/run/dso/dso.sock"
}

// runningAgent returns a client when an agent socket exists, (nil, nil) when none does.
func runningAgent() (*injector.AgentClient, error) {
	p := agentSocketPath()
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("cannot examine the agent socket %s; nothing was done: %w", p, err)
	}
	client, err := injector.NewAgentClient(p)
	if err != nil {
		return nil, fmt.Errorf("an agent socket exists at %s but the agent cannot be used; nothing was done and there is no standalone fallback (remove a stale socket only after confirming no agent runs): %w", p, err)
	}
	return client, nil
}

// requireAgentDocker refuses to mediate when the operator pointed this command at another Docker endpoint: the
// agent acts only on its own.
func requireAgentDocker() error {
	if os.Getenv("DOCKER_HOST") != "" {
		return errors.New("DOCKER_HOST is set, but a running agent performs deliveries only on its own Docker endpoint; unset it or stop the agent")
	}
	return nil
}

func agentInject(client *injector.AgentClient, req *api.InjectRequest) (string, error) {
	resp, err := client.InjectSecret(req)
	if err != nil {
		return "", fmt.Errorf("the agent did not complete the request (if it was sent, the outcome is unknown; check the container before retrying): %w", err)
	}
	switch {
	case resp.Uncertain:
		return resp.ContainerID, fmt.Errorf("the write may have partly happened; check the container before retrying: %s", resp.Error)
	case resp.Error != "":
		return resp.ContainerID, errors.New(resp.Error)
	}
	return resp.ContainerID, nil
}

// agentSecrets resolves vault references through the agent, each one authorized there.
func agentSecrets(client *injector.AgentClient) resolver.SecretFetcher {
	return func(project, secret, destination string) (string, error) {
		resp, err := client.VaultGetFor(project, secret, destination)
		if err != nil {
			return "", fmt.Errorf("the agent did not answer: %w", err)
		}
		if resp.Error != "" {
			return "", errors.New(resp.Error)
		}
		return resp.Value, nil
	}
}

// agentDeliverer delivers a compose service's file secrets through the agent, one authorized file at a time. It
// stops at the first failure; nothing is retried.
func agentDeliverer(client *injector.AgentClient) func(context.Context, string, string, resolver.ServiceSecrets, func(string) (string, bool)) error {
	return func(_ context.Context, _, containerID string, ss resolver.ServiceSecrets, value func(hash string) (string, bool)) error {
		for filePath, hash := range ss.FileSecrets {
			v, ok := value(hash)
			if !ok {
				return errors.New("secret missing from cache pool")
			}
			if _, err := agentInject(client, &api.InjectRequest{Container: containerID, Mount: path.Dir(filePath),
				Name: path.Base(filePath), Value: v, UID: ss.UID, GID: ss.GID}); err != nil {
				return err
			}
		}
		return nil
	}
}

// agentVaultLookup compares a candidate with the agent's vault. A refusal or failure is an error, never
// "absent".
func agentVaultLookup(client *injector.AgentClient) vaultLookupFunc {
	return func(project, key, candidate string) (bool, bool, error) {
		resp, err := client.VaultGetFor(project, key, "")
		switch {
		case err != nil:
			return false, false, fmt.Errorf("the agent did not answer: %w", err)
		case resp.NotFound:
			return false, false, nil
		case resp.Error != "":
			return false, false, errors.New(resp.Error)
		}
		return true, resp.Value != candidate, nil
	}
}

func agentVaultSet(client *injector.AgentClient) func(project, key, value string) error {
	return func(project, key, value string) error {
		resp, err := client.VaultSet(project, key, value)
		if err != nil {
			return fmt.Errorf("outcome unknown, check 'docker dso secret list %s' before retrying: %w", project, err)
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		return nil
	}
}

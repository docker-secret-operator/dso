package cli

import (
	"errors"
	"fmt"
	"net/rpc"
	"os"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// central secret get and rollback beside a running agent (OD-D44). done is false only when no agent socket
// exists, in which case the standalone path (exclusive ledger ownership) applies. Once a socket exists the
// agent decides: nothing opens the store directly after a failure or refusal.
func (f *centralFlags) mediate(run func(*injector.AgentClient) error) (done bool, err error) {
	client, err := runningAgent()
	if err != nil {
		return true, err
	}
	if client == nil {
		if f.instance != "" {
			return true, errors.New("--instance names a store configured on a running agent, and no agent is running; use --db and the key flags")
		}
		return false, nil
	}
	defer func() { _ = client.Close() }()
	if f.db != "" || f.keyFile != "" || f.provider != "" || f.passphraseFile != "" {
		return true, errors.New("an agent is running: it opens only the central stores in its own configuration. Use --instance and drop --db, --key-provider, --key-file and --passphrase-file")
	}
	if f.instance == "" {
		return true, errors.New("an agent is running: name a central store configured on it with --instance")
	}
	return true, run(client)
}

func (f *centralFlags) mediatedGet(cmd *cobra.Command, args []string, version int) (bool, error) {
	return f.mediate(func(c *injector.AgentClient) error {
		resp, err := c.CentralGet(&api.CentralGetRequest{Instance: f.instance, Project: args[0], Environment: args[1], Name: args[2], Version: version})
		if err != nil {
			return fmt.Errorf("the agent did not complete the read: %w", err)
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		defer clear(resp.Value)
		_, err = cmd.OutOrStdout().Write(resp.Value)
		if err == nil && term.IsTerminal(int(os.Stdout.Fd())) { // #nosec G115 -- a terminal file descriptor is a small non-negative OS value
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
		}
		return err
	})
}

func (f *centralFlags) mediatedRollback(cmd *cobra.Command, args []string, to int, comment string, asJSON bool) (bool, error) {
	return f.mediate(func(c *injector.AgentClient) error {
		unknown := func(detail string) error {
			return fmt.Errorf("the rollback outcome is unknown; check 'central secret versions' before doing anything else: %s", detail)
		}
		resp, err := c.CentralRollback(&api.CentralRollbackRequest{Instance: f.instance, Project: args[0], Environment: args[1],
			Name: args[2], ToVersion: to, Comment: comment})
		switch {
		case errors.As(err, new(rpc.ServerError)):
			return fmt.Errorf("the agent refused the rollback; nothing was changed: %w", err)
		case err != nil:
			return unknown(err.Error())
		case resp.Uncertain:
			return unknown(resp.Error)
		case resp.Error != "":
			return errors.New(resp.Error)
		}
		if asJSON {
			return writeCentralJSON(cmd, secretRollbackJSON{Project: args[0], Environment: args[1], Name: args[2], FromVersion: to, NewVersion: resp.NewVersion})
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Rolled back %s to version %d (created version %d)\n", args[2], to, resp.NewVersion)
		return nil
	})
}

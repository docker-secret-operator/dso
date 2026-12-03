package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// parseKey helper: splits "project/path" into "project" and "path" securely.
func parseKey(input string) (string, string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", "", fmt.Errorf("input cannot be empty")
	}

	parts := strings.SplitN(input, "/", 2)
	var project, path string

	if len(parts) == 1 {
		project = "global"
		path = parts[0]
	} else {
		project = parts[0]
		path = parts[1]
	}

	project = strings.TrimSpace(project)
	path = strings.TrimSpace(path)

	if project == "" || path == "" {
		return "", "", fmt.Errorf("invalid format: project and path cannot be empty")
	}
	if strings.Contains(path, "..") {
		return "", "", fmt.Errorf("invalid format: path cannot contain directory traversal '..'")
	}

	return project, path, nil
}

// resolveKey parses "<project>/<path>" and, when the project is omitted,
// tells the operator (on stderr, so captured output is unaffected) that the
// legacy default project "global" is being used. The default itself is kept
// for compatibility: set, get, list and env import all share it.
func resolveKey(cmd *cobra.Command, arg string) (project, path string, err error) {
	project, path, err = parseKey(arg)
	if err == nil && !strings.Contains(strings.TrimSpace(arg), "/") {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: no project given; using the default project %q (write %s/%s to be explicit)\n", project, project, path)
	}
	return project, path, err
}

// NewInitCmd initializes the Native Vault
func NewInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Initialize the DSO Native Vault",
		Long:  "Creates the encrypted vault at ~/.dso/vault.enc. Must be run as a standard user (not root).",
		RunE: func(cmd *cobra.Command, args []string) error {
			// ── Privilege guard: vault must never be root-owned ─────────
			if os.Geteuid() == 0 {
				return fmt.Errorf(
					"'docker dso init' must NOT be run as root.\n" +
						"  The vault must be owned by your user account.\n" +
						"  Please re-run without sudo: docker dso init",
				)
			}
			if err := vault.InitDefault(); err != nil {
				return fmt.Errorf("failed to initialize vault: %w", err)
			}
			fmt.Println("✅ DSO Native Vault initialized successfully.")
			fmt.Println("   Next step: docker dso secret set <project>/<path>")
			return nil
		},
	}
}

// NewSecretCmd wraps all secret-related commands
func NewSecretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage DSO Native Vault secrets",
	}

	cmd.AddCommand(newSecretSetCmd())
	cmd.AddCommand(newSecretGetCmd())
	cmd.AddCommand(newSecretListCmd())
	cmd.AddCommand(newSecretDeleteCmd())

	return cmd
}

// maxSecretSize is the largest secret value `secret set` accepts.
const maxSecretSize = 1 << 20

// readSecretValue reads a secret value from in without altering it.
//
// Input handling contract:
//   - Piped/redirected stdin (including `< file`): the exact bytes are stored.
//     No whitespace, CR or LF is stripped, so PEM blocks keep their final
//     newline. Note that `echo secret | docker dso secret set ...` therefore stores
//     "secret\n"; use `printf %s` / `echo -n`, or pass trimNewline.
//   - Interactive terminal: the hidden prompt returns the typed line without
//     its terminating newline; nothing else is altered.
//   - trimNewline (--trim-newline) is the only transformation: it removes
//     exactly one trailing "\n" or "\r\n" and never other whitespace.
//
// Storage is JSON text, so values must be valid UTF-8; anything else is
// rejected rather than silently rewritten.
func readSecretValue(cmd *cobra.Command, label string, trimNewline bool) (string, error) {
	in := cmd.InOrStdin()

	var raw []byte
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) { // #nosec G115 -- file descriptors are small OS-provided values.
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Enter secret for '%s': ", label)
		b, err := term.ReadPassword(int(f.Fd())) // #nosec G115 -- see above.
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return "", fmt.Errorf("failed to read password: %w", err)
		}
		raw = b
	} else {
		b, err := io.ReadAll(io.LimitReader(in, maxSecretSize+1))
		if err != nil {
			return "", fmt.Errorf("failed to read from stdin: %w", err)
		}
		raw = b
		if trimNewline {
			if bytes.HasSuffix(raw, []byte("\r\n")) {
				raw = raw[:len(raw)-2]
			} else if bytes.HasSuffix(raw, []byte("\n")) {
				raw = raw[:len(raw)-1]
			}
		}
	}

	if len(raw) > maxSecretSize {
		return "", fmt.Errorf("secret exceeds max size of 1MB")
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("secret value is not valid UTF-8; the vault stores text only")
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("secret value cannot be empty")
	}
	return string(raw), nil
}

func newSecretSetCmd() *cobra.Command {
	var trimNewline bool
	cmd := &cobra.Command{
		Use:   "set <project>/<path>",
		Short: "Set a secret securely in the vault",
		Long: `Store a secret read from a hidden prompt or from stdin.

The value is stored byte-for-byte: leading/trailing whitespace, tabs, carriage
returns and trailing newlines are preserved. Piped input is NOT trimmed, so
'echo secret | docker dso secret set p/k' stores "secret\n". Use 'printf %s secret |',
'docker dso secret set p/k < file', or --trim-newline (removes one trailing newline).
Values must be valid UTF-8 and at most 1MB.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, path, err := resolveKey(cmd, args[0])
			if err != nil {
				return err
			}

			value, err := readSecretValue(cmd, project+"/"+path, trimNewline)
			if err != nil {
				return err
			}

			client, err := dialVaultAgent()
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			resp, err := client.VaultSet(project, path, value)
			if err != nil {
				return fmt.Errorf("vault set request failed: %w", err)
			}
			if resp.Error != "" {
				return fmt.Errorf("failed to save secret: %s", resp.Error)
			}

			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "✅ Secret '%s/%s' saved successfully.\n", project, path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&trimNewline, "trim-newline", false, "Remove one trailing newline from piped input (nothing else is trimmed)")
	return cmd
}

// dialVaultAgent connects to the running agent for the H2-D.6 vault RPCs (VaultGet/VaultSet/VaultList): the
// bare CLI process has no durable audit writer of its own, so these local-vault operations are authorized and
// performed inside the agent, the same way provider-backed secret operations already are.
func dialVaultAgent() (*injector.AgentClient, error) {
	socketPath := "/run/dso/dso.sock"
	if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
		socketPath = custom
	}
	client, err := injector.NewAgentClient(socketPath)
	if err != nil {
		return nil, fmt.Errorf("agent not available: %w\n\nEnsure 'docker dso up' or 'dso-agent' is running: local vault operations are authorized through the agent", err)
	}
	return client, nil
}

func newSecretGetCmd() *cobra.Command {
	var newline, reveal bool
	cmd := &cobra.Command{
		Use:   "get <project>/<path>",
		Short: "Retrieve a secret from the vault",
		Long: `Print a secret's value to stdout. Because plaintext on a terminal ends up in
scrollback, screen shares and CI logs, the value is printed ONLY when --reveal
is given; without it the command prints nothing sensitive and exits non-zero
(a deliberate break from earlier releases, so existing scripts fail loudly
instead of capturing a placeholder). Scripts that need the value must add
--reveal:

    TOKEN=$(docker dso secret get myapp/token --reveal)

No trailing newline is added unless -n is given.

<project>/<path> selects the secret. If no project is given the default
project "global" is used (the same default as 'secret set', 'secret list' and
'env import'); a note is written to stderr when this happens.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Refuse BEFORE touching the vault: no secret is decrypted or read
			// unless plaintext was explicitly requested.
			if !reveal {
				return errors.New("refusing to print a secret value without --reveal (e.g. `docker dso secret get <project>/<path> --reveal`)")
			}
			project, path, err := resolveKey(cmd, args[0])
			if err != nil {
				return err
			}

			client, err := dialVaultAgent()
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			resp, err := client.VaultGet(project, path)
			if err != nil {
				return fmt.Errorf("vault get request failed: %w", err)
			}
			if resp.Error != "" {
				return fmt.Errorf("failed to read secret: %s", resp.Error)
			}

			if newline {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), resp.Value)
			} else {
				_, _ = fmt.Fprint(cmd.OutOrStdout(), resp.Value)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&newline, "newline", "n", false, "Append a newline to the output")
	cmd.Flags().BoolVar(&reveal, "reveal", false, "Print the plaintext value (required)")
	return cmd
}

func newSecretListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list [project]",
		Short: "List secret paths in the vault",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project := "global"
			if len(args) == 1 {
				project = strings.TrimSpace(args[0])
			}

			client, err := dialVaultAgent()
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			resp, err := client.VaultList(project)
			if err != nil {
				return fmt.Errorf("vault list request failed: %w", err)
			}
			if resp.Error != "" {
				return fmt.Errorf("failed to list secrets: %s", resp.Error)
			}
			paths := resp.Paths

			if len(paths) == 0 {
				fmt.Printf("No secrets found for project '%s'.\n", project)
				return nil
			}

			sort.Strings(paths)

			fmt.Printf("Secrets in project '%s':\n", project)
			for _, p := range paths {
				fmt.Printf("  - %s/%s\n", project, p)
			}
			return nil
		},
	}
}

func newSecretDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <project>/<path>",
		Short: "Permanently delete a secret from the vault",
		Long: `Permanently remove one secret from the vault. The project must be written
explicitly and --yes is required: the value cannot be recovered. Deleting a
stored secret does not revoke it at its issuer or remove it from containers
that already received it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !strings.Contains(args[0], "/") {
				return errors.New("secret delete requires an explicit <project>/<path>")
			}
			project, path, err := parseKey(args[0])
			if err != nil {
				return err
			}
			if !yes {
				return fmt.Errorf("refusing to delete %s/%s without --yes", project, path)
			}
			client, err := dialVaultAgent()
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			resp, err := client.VaultDelete(project, path)
			if err != nil {
				return fmt.Errorf("vault delete request failed, outcome unknown (check 'secret list %s' before retrying): %w", project, err)
			}
			switch {
			case resp.Uncertain:
				return fmt.Errorf("deletion of %s/%s was written but not confirmed durable (check 'secret list %s'): %s", project, path, project, resp.Error)
			case resp.Error != "":
				return fmt.Errorf("failed to delete secret: %s", resp.Error)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "✅ Secret '%s/%s' deleted.\n", project, path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm permanent deletion (required)")
	return cmd
}

// NewEnvCmd is the parent command for .env file operations.
func NewEnvImportCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:   "env",
		Short: "Manage .env file operations",
	}
	parent.AddCommand(newEnvImportSubCmd())
	return parent
}

func newEnvImportSubCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "import <file> [project]",
		Short: "Import a .env file into the vault",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			project := "global"
			if len(args) == 2 {
				project = strings.TrimSpace(args[1])
			}

			safePath, err := config.IsSafePath("", filePath)
			if err != nil {
				return fmt.Errorf("invalid import file path: %w", err)
			}

			file, err := os.Open(safePath) // #nosec G304 -- safePath is constrained by config.IsSafePath.
			if err != nil {
				return fmt.Errorf("failed to open file: %w", err)
			}
			defer func() { _ = file.Close() }()

			parsed, err := parseDotEnv(file)
			if err != nil {
				return err
			}
			for _, skip := range parsed.SkippedLines {
				fmt.Printf("⚠️  Skipping %s.\n", skip)
			}
			for _, dup := range parsed.DuplicateKeys {
				fmt.Printf("⚠️  Duplicate key detected: '%s'. Overwriting with last occurrence.\n", dup)
			}

			batch := parsed.Values
			if len(batch) == 0 {
				fmt.Println("No valid secrets found to import.")
				return nil
			}

			client, err := dialVaultAgent()
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			// One VaultSet per key: each is its own authorized, individually audited Critical operation
			// (H2-D.6), rather than a single opaque batch grant covering every key in the file. A failure
			// partway stops immediately -- the keys already set are not rolled back, so a re-run after
			// fixing the cause is safe (VaultSet overwrites, it does not duplicate).
			for key, value := range batch {
				resp, serr := client.VaultSet(project, key, value)
				if serr != nil {
					return fmt.Errorf("failed to save imported secret %q: %w", key, serr)
				}
				if resp.Error != "" {
					return fmt.Errorf("failed to save imported secret %q: %s", key, resp.Error)
				}
			}

			fmt.Printf("✅ Successfully imported %d secrets to project '%s'.\n", len(batch), project)
			if len(parsed.DuplicateKeys) > 0 {
				fmt.Println("⚠️  Some keys were duplicated in the source file.")
			}
			fmt.Printf("⚠️  WARNING: Plaintext '%s' still exists on disk. Delete it securely when done.\n", filePath)
			return nil
		},
	}
}

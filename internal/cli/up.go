package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/core"
	"github.com/docker-secret-operator/dso/internal/resolver"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker/docker/client"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// staleTempComposeAge is how old an orphaned docker-compose-dso-*.yaml temp
// file must be before sweepStaleTempComposeFiles will remove it. Releases before
// M0-13 wrote the plaintext-resolved compose file there (S401); current releases
// pipe it over stdin and create no such file, but a prior version may have left
// one behind after SIGKILL or a crash, so the sweep stays. A file this
// old was almost certainly orphaned by a killed or crashed prior process
// rather than one still in use by a concurrently-running `docker dso up`.
const staleTempComposeAge = 1 * time.Hour

// sweepStaleTempComposeFiles removes orphaned local-mode temp compose files
// left behind by a prior process that was killed (SIGKILL) or crashed before
// its own signal handler or deferred cleanup could run. Only files older
// than staleTempComposeAge are removed, so a file that belongs to another
// `docker dso up` invocation currently in flight is never touched. Best-effort: any
// error here is silently ignored, since failing to sweep a stale file must
// never block the current command from proceeding.
func sweepStaleTempComposeFiles() {
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "docker-compose-dso-*.yaml"))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleTempComposeAge)
	for _, path := range matches {
		info, statErr := os.Stat(path)
		if statErr != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

// checkCloudAgent verifies the systemd agent is running and responsive.
func checkCloudAgent() error {
	socketPath := "/run/dso/dso.sock"
	if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
		socketPath = custom
	}

	conn, err := net.DialTimeout("unix", socketPath, 1*time.Second) // #nosec G704 -- this is a Unix domain socket path, not an HTTP target.
	if err == nil {
		_ = conn.Close()
		return nil
	}

	var msg strings.Builder
	msg.WriteString("failed to connect to DSO background agent.\n")
	if os.IsPermission(err) || strings.Contains(err.Error(), "permission denied") {
		fmt.Fprintf(&msg, "Reason: Permission denied accessing %s\n", socketPath)
		msg.WriteString("\nFix: Cloud mode requires elevated permissions to access the daemon.\nRun next: sudo docker dso up")
	} else {
		fmt.Fprintf(&msg, "Reason: Connection refused or socket %s is missing.\n", socketPath)
		msg.WriteString("\nFix: Cloud mode requires the systemd agent to be active.\nRun next: docker dso setup\nDiagnostics: docker dso doctor")
	}
	return errors.New(msg.String())
}

func detectMode(flagMode string, configPath string) (string, string) {
	if flagMode != "" {
		return strings.ToLower(flagMode), "flag"
	}

	if envMode := os.Getenv("DSO_MODE"); envMode != "" {
		return strings.ToLower(envMode), "env"
	}
	if envMode := os.Getenv("DSO_FORCE_MODE"); envMode != "" {
		return strings.ToLower(envMode), "env"
	}

	hasCloudEtc := fileExists(systemConfigPath)
	hasCloudLocal := fileExists("dso.yaml")
	hasCloudUser := fileExists(userConfigPath())

	// "Explicit" means the operator named a file: -c/--config on the root
	// command, or a --config value extracted from the raw args for commands
	// that disable flag parsing. A path that merely came from ResolveConfig's
	// automatic search is not explicit.
	explicit := cfgFileExplicit ||
		(configPath != "" && configPath != "dso.yaml" && configPath != systemConfigPath && configPath != userConfigPath())
	hasExplicitConfig := false
	if explicit {
		if safePath, safeErr := dsoConfig.IsSafeConfigPath(configPath); safeErr == nil {
			if _, err := os.Stat(safePath); err == nil { // #nosec G703 -- path is constrained by config.IsSafePath.
				hasExplicitConfig = true
			}
		}
	}

	hasLocalVault := false
	home, _ := os.UserHomeDir()
	if home != "" {
		if _, err := os.Stat(filepath.Join(home, ".dso", "vault.enc")); err == nil {
			hasLocalVault = true
		}
	}

	var cloudReason, cloudFile string
	switch {
	case hasExplicitConfig:
		cloudReason, cloudFile = fmt.Sprintf("explicit config (%s)", configPath), configPath
	case hasCloudEtc:
		cloudReason, cloudFile = "auto-detected (/etc/dso/dso.yaml)", systemConfigPath
	case hasCloudLocal:
		cloudReason, cloudFile = "auto-detected (./dso.yaml)", "./dso.yaml"
	case hasCloudUser:
		cloudReason, cloudFile = "auto-detected (~/.dso/dso.yaml)", "~/.dso/dso.yaml"
	}

	if cloudReason != "" {
		if hasLocalVault {
			warnMixedModeOnce(cloudFile)
		}
		return "cloud", cloudReason
	}
	if hasLocalVault {
		return "local", "auto-detected (~/.dso/vault.enc)"
	}

	// Default to cloud
	return "cloud", "default fallback"
}

var mixedModeWarned sync.Once

// warnMixedModeOnce explains, once per process, why cloud mode won although a
// local vault exists. stderr, not stdout: detectMode is called by `doctor`
// and `validate`, which support --json on stdout.
func warnMixedModeOnce(cloudFile string) {
	mixedModeWarned.Do(func() {
		fmt.Fprintf(os.Stderr, "[DSO] ⚠️ Both local vault and cloud configuration detected (%s). Defaulting to CLOUD mode; pass --mode=local (or set DSO_MODE=local) to use the vault instead.\n", cloudFile)
	})
}

// The Docker endpoint and the Compose execution of local 'up'. Variables so that integration tests can run the
// whole command against fakes; they sit after every authorization and change none.
var (
	newLocalDockerClient = func() (*client.Client, error) {
		return client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	}
	runComposeStdin = core.RunComposeUpStdin
	deliveryWait    = 30 * time.Second
)

func getProjectName(args []string) string {
	for i, arg := range args {
		if arg == "-p" || arg == "--project-name" {
			if i+1 < len(args) {
				return args[i+1]
			}
		}
		if strings.HasPrefix(arg, "--project-name=") {
			return strings.TrimPrefix(arg, "--project-name=")
		}
	}

	if envName := os.Getenv("COMPOSE_PROJECT_NAME"); envName != "" {
		return envName
	}

	dir, err := os.Getwd()
	if err == nil {
		return filepath.Base(dir)
	}
	return "default"
}

func NewUpCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "up [args...]",
		Short:              "Deploy a stack and automatically start the DSO agent",
		Long:               "The 'up' command is the primary entrypoint for DSO. It performs a Docker Compose deployment with secure secret injection.\n\nIn local mode, success means every initial container of each service with dsofile:// secrets received them; delivery to containers created or recreated later is not provided.\n\nDSO defaults to Cloud Mode (requires systemd/root configuration). Local Mode is available as an optional developer add-on by running 'docker dso init' or passing '--mode=local'.",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var composeFiles []string
			flagMode := ""
			configPath := extractConfigFromArgs(os.Args)
			if configPath == "" {
				configPath = ResolveConfig()
			}

			var dockerArgs []string
			dryRun := false

			for i := 0; i < len(args); i++ {
				arg := args[i]

				if arg == "--help" || arg == "-h" {
					_ = cmd.Help()
					return nil
				}
				if strings.HasPrefix(arg, "--mode=") {
					flagMode = strings.TrimPrefix(arg, "--mode=")
					continue
				}
				if arg == "-f" || arg == "--file" || arg == "-cf" {
					if i+1 < len(args) {
						composeFiles = append(composeFiles, args[i+1])
						i++ // Skip the value in the next iteration
					}
					continue
				}
				if strings.HasPrefix(arg, "--file=") || strings.HasPrefix(arg, "-cf=") {
					composeFiles = append(composeFiles, strings.TrimPrefix(strings.TrimPrefix(arg, "--file="), "-cf="))
					continue
				}
				if arg == "--config" || arg == "-c" {
					i++ // Skip value
					continue
				}
				if strings.HasPrefix(arg, "--config=") {
					continue
				}
				if arg == "--dry-run" {
					dryRun = true
					dockerArgs = append(dockerArgs, arg)
					continue
				}
				if arg == "--debug" {
					core.SetDebug(true)
					continue
				}
				dockerArgs = append(dockerArgs, arg)
			}

			if len(composeFiles) == 0 {
				if _, err := os.Stat("docker-compose.yml"); err == nil {
					composeFiles = []string{"docker-compose.yml"}
				} else if _, err := os.Stat("docker-compose.yaml"); err == nil {
					composeFiles = []string{"docker-compose.yaml"}
				} else {
					return fmt.Errorf("%s", "Error: No docker-compose.yml found.")
				}
			}
			composeFile := composeFiles[0] // relative paths resolve against the first file

			mode, reason := detectMode(flagMode, configPath)

			if mode == "cloud" {
				if reason == "default fallback" {
					return fmt.Errorf("%s", "No configuration found.\n\nRun next to configure:\n  docker dso setup")
				}

				fmt.Printf("[DSO] Running in CLOUD mode (%s)\n", reason)
				fmt.Printf("[DSO] Using provider config: %s\n", configPath)
				fmt.Println("[DSO] ⚠️  Secrets will be fetched from external providers")

				content, err := core.ReadComposeFiles(composeFiles)
				if err != nil {
					return fmt.Errorf("reading compose file: %w", err)
				}

				if strings.Contains(string(content), "dsofile://") {
					return fmt.Errorf("%s", "Error: dsofile:// protocol is only supported in LOCAL mode. Please migrate to the Native Vault.")
				}

				if err := checkCloudAgent(); err != nil {
					return err
				}
				err = core.RunComposeUpWithEnv(composeFiles, "", dockerArgs, configPath, dryRun)
				if err != nil {
					return fmt.Errorf("running up: %w", err)
				}
			} else {
				fmt.Printf("[DSO] Running in LOCAL mode (%s)\n", reason)
				fmt.Println("[DSO] Resolving secrets...")

				// Best-effort cleanup of any temp compose file orphaned by a
				// prior `docker dso up` that was killed or crashed (LIFECYCLE-2).
				sweepStaleTempComposeFiles()

				// M0-13 (S401): the fully resolved compose configuration contains
				// plaintext for dso:// environment secrets. It is piped to
				// `docker compose -f -` over STDIN and never written to disk
				// (it used to go to a temp file in /tmp). SIGINT/SIGTERM
				// cancel the compose child gracefully.
				sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
				defer stopSignals()

				// OD-D41: a running agent is the audit writer and authorizes every secret and delivery. With no
				// agent socket this process takes exclusive ownership of the ledger itself, before touching the
				// vault; a ledger owned by another process refuses.
				projectName := getProjectName(dockerArgs)
				agentClient, err := runningAgent()
				if err != nil {
					return err
				}
				var v *vault.Vault
				if agentClient != nil {
					defer func() { _ = agentClient.Close() }()
					if err := requireAgentDocker(); err != nil {
						return err
					}
				} else {
					_, auditTeardown, aerr := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: localAuditPath()})
					if aerr != nil {
						return fmt.Errorf("durable audit ownership is required for local vault operations: %w", aerr)
					}
					defer auditTeardown()
					if v, err = openLocalVault(sigCtx, "vault:up", projectName, false); err != nil {
						return fmt.Errorf("loading native vault: %w", err)
					}
				}

				fmt.Println("🚀 Starting DSO agent...")
				cli, err := newLocalDockerClient()
				if err != nil {
					return fmt.Errorf("connecting to Docker API: %w", err)
				}

				content, err := core.ReadComposeFiles(composeFiles)
				if err != nil {
					return fmt.Errorf("reading compose file: %w", err)
				}

				var root yaml.Node
				if err := yaml.Unmarshal(content, &root); err != nil {
					return fmt.Errorf("parsing YAML AST: %w", err)
				}

				resolveCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				var mutatedRoot *yaml.Node
				var seed *resolver.AgentSeed
				if agentClient != nil {
					mutatedRoot, seed, err = resolver.ResolveComposeFrom(resolveCtx, cli, &root, agentSecrets(agentClient), projectName)
				} else {
					mutatedRoot, seed, err = resolver.ResolveCompose(resolveCtx, cli, &root, v, projectName)
				}
				cancel()
				if err != nil {
					return fmt.Errorf("resolving compose secrets: %w", err)
				}

				// OD-D51: establish the expected initial containers before anything runs; refuse what cannot be
				// established.
				expected, err := expectedReplicas(&root, seed, dockerArgs)
				if err != nil {
					return err
				}

				agentDaemon := agent.NewAgent(cli)
				agentDaemon.ExpectReplicas(expected)
				if agentClient != nil {
					agentDaemon.SetDeliverer(agentDeliverer(agentClient))
				}
				agentDaemon.GetCache().Seed(seed)

				ctx, cancel := context.WithCancel(context.Background())
				agentDone := make(chan struct{})
				// Before the audit writer or agent client is released, the in-process agent has stopped.
				defer func() {
					cancel()
					select {
					case <-agentDone:
					case <-time.After(15 * time.Second):
						fmt.Fprintln(os.Stderr, "Warning: the delivery agent did not stop in time")
					}
				}()

				go func() {
					defer close(agentDone)
					if err := agentDaemon.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
						fmt.Fprintf(os.Stderr, "Agent error: %v\n", err)
					}
				}()

				// Wait for agent to be ready (listening for events)
				select {
				case <-agentDaemon.Ready:
					// Ready to proceed
				case <-time.After(5 * time.Second):
					fmt.Fprintln(os.Stderr, "Warning: Agent startup timed out, proceeding anyway...")
				}

				var resolved bytes.Buffer
				enc := yaml.NewEncoder(&resolved)
				enc.SetIndent(2)
				if err := enc.Encode(mutatedRoot); err != nil {
					return fmt.Errorf("encoding resolved compose configuration: %w", err)
				}
				if err := enc.Close(); err != nil {
					return fmt.Errorf("finalizing resolved compose configuration: %w", err)
				}

				absCompose, err := filepath.Abs(composeFile)
				if err != nil {
					return fmt.Errorf("resolving compose file path: %w", err)
				}

				fmt.Println("🐳 Running docker compose...")

				// The project name and --project-directory are passed explicitly:
				// with `-f -` compose cannot derive them from a file path, and
				// relative bind mounts, build contexts, .env and env_file must
				// resolve against the directory of the ORIGINAL compose file.
				if err := runComposeStdin(sigCtx, resolved.Bytes(), core.ComposeStdinOptions{
					ProjectName: projectName,
					ProjectDir:  filepath.Dir(absCompose),
					Args:        dockerArgs,
					Stdout:      os.Stdout,
					Stderr:      os.Stderr,
				}); err != nil {
					return fmt.Errorf("docker compose failed: %w", err)
				}
				// 'up' succeeds only when every expected initial container received its file secrets. The in-process
				// agent stops afterwards: containers created later are not covered.
				if len(expected) > 0 {
					waitCtx, stopWait := context.WithTimeout(sigCtx, deliveryWait)
					defer stopWait()
					if err := agentDaemon.AwaitInitialDeliveries(waitCtx, seed.ProjectName, expected); err != nil {
						return err
					}
					fmt.Println("[DSO] File secrets delivered to the initial containers. Containers created or recreated later get none: run 'docker dso up' again.")
				}
			}
			return nil
		},
	}
}

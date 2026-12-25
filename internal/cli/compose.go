package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/docker-secret-operator/dso/internal/core"
	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/spf13/cobra"
)

func extractConfigFromArgs(osArgs []string) string {
	for i, arg := range osArgs {
		if arg == "--config" || arg == "-c" {
			if i+1 < len(osArgs) {
				return osArgs[i+1]
			}
		}
		if strings.HasPrefix(arg, "--config=") {
			return strings.TrimPrefix(arg, "--config=")
		}
	}
	return ""
}

func splitEnv(e string) (string, string) {
	for i := 0; i < len(e); i++ {
		if e[i] == '=' {
			return e[:i], e[i+1:]
		}
	}
	return e, ""
}

func validateDockerArgs(args []string) error {
	allowedCmds := map[string]bool{
		"up": true, "down": true, "ps": true, "logs": true,
		"stop": true, "restart": true, "pull": true,
	}

	for _, arg := range args {
		// Reject shell metacharacters (G204)
		if strings.ContainsAny(arg, ";&|$`\"") {
			return fmt.Errorf("invalid character in arguments: %s", arg)
		}
	}
	if i := subcommandIndex(args); i >= 0 && !allowedCmds[args[i]] {
		return fmt.Errorf("unsupported docker compose command: %s", args[i])
	}
	return nil
}

// composeValueFlags are the docker compose global flags whose value is the next argument.
var composeValueFlags = map[string]bool{
	"-f": true, "--file": true, "-p": true, "--project-name": true, "--profile": true,
	"--env-file": true, "--project-directory": true, "--ansi": true, "--progress": true, "--parallel": true,
}

// subcommandIndex returns the position of the compose subcommand, or -1.
func subcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		if composeValueFlags[args[i]] {
			i++
		} else if !strings.HasPrefix(args[i], "-") {
			return i
		}
	}
	return -1
}

// upGlobals checks the arguments of an 'up'. DSO builds that compose command
// itself, so a global flag it cannot carry over is refused rather than dropped.
func upGlobals(dockerArgs []string) (project string, profiles []string, err error) {
	up := subcommandIndex(dockerArgs)
	for i := 0; i < len(dockerArgs); i++ {
		name, value, inline := strings.Cut(dockerArgs[i], "=")
		isFile := name == "-f" || name == "--file"
		if i == up || (i > up && !isFile) {
			continue
		}
		if !inline && composeValueFlags[name] && i+1 < len(dockerArgs) {
			i++
			value = dockerArgs[i]
		}
		switch {
		case isFile:
		case name == "-p" || name == "--project-name":
			project = value
		case name == "--profile":
			profiles = append(profiles, value)
		default:
			return "", nil, fmt.Errorf("%s before 'up' is not supported by 'docker dso compose'", name)
		}
	}
	return project, profiles, nil
}

// extractUpArgs detects whether dockerArgs contains an "up" subcommand and, if so,
// returns the compose files (every -f/--file, in order), the args that follow
// "up", and true. The file flags are stripped from extraArgs since
// RunComposeUpWithEnv receives the files separately.
func extractUpArgs(dockerArgs []string) (files, extraArgs []string, isUp bool) {
	upIdx := subcommandIndex(dockerArgs)
	if upIdx == -1 || dockerArgs[upIdx] != "up" {
		return nil, nil, false
	}
	for i := 0; i < len(dockerArgs); i++ {
		arg := dockerArgs[i]
		switch {
		case i == upIdx:
		case (arg == "-f" || arg == "--file") && i+1 < len(dockerArgs):
			i++
			files = append(files, dockerArgs[i])
		case strings.HasPrefix(arg, "--file="):
			files = append(files, strings.TrimPrefix(arg, "--file="))
		case i > upIdx:
			extraArgs = append(extraArgs, arg)
		}
	}
	return files, extraArgs, true
}

func NewComposeCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "compose [args...]",
		Short:              "Wrapper around docker compose that injects secrets",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath := extractConfigFromArgs(os.Args)
			if configPath == "" {
				configPath = ResolveConfig()
			}

			var dockerArgs []string
			skip := false
			for _, arg := range args {
				if skip {
					skip = false
					continue
				}
				if arg == "--config" || arg == "-c" {
					skip = true
					continue
				}
				if strings.HasPrefix(arg, "--config=") {
					continue
				}
				dockerArgs = append(dockerArgs, arg)
			}

			// Validate after removing DSO's own flags, so their values are not read as a subcommand.
			if err := validateDockerArgs(dockerArgs); err != nil {
				return fmt.Errorf("%w", err)
			}

			// For 'up', delegate to RunComposeUpWithEnv which injects DSO labels
			// (dso.reloader, dso.secrets, dso.compose.path) into every service so
			// the rotation agent can track containers without manual config.
			composeFiles, upExtraArgs, isUp := extractUpArgs(dockerArgs)
			if isUp {
				project, profiles, err := upGlobals(dockerArgs)
				if err != nil {
					return err
				}
				if len(profiles) > 0 {
					// The compose child inherits this; it is the flag's documented equivalent.
					if err := os.Setenv("COMPOSE_PROFILES", strings.Join(profiles, ",")); err != nil {
						return err
					}
				}
				if len(composeFiles) == 0 {
					if _, err := os.Stat("docker-compose.yml"); err == nil {
						composeFiles = []string{"docker-compose.yml"}
					} else if _, err := os.Stat("docker-compose.yaml"); err == nil {
						composeFiles = []string{"docker-compose.yaml"}
					} else {
						return fmt.Errorf("%s", "Error: No docker-compose.yml or docker-compose.yaml found.")
					}
				}
				if err := core.RunComposeUpWithEnv(composeFiles, project, upExtraArgs, configPath, false); err != nil {
					return fmt.Errorf("%w", err)
				}
				return nil
			}

			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				return fmt.Errorf("loading config: %v\nTip: Create /etc/dso/dso.yaml or pass --config /path/to/dso.yaml", err)
			}

			socketPath := "/run/dso/dso.sock"
			if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
				socketPath = custom
			}

			client, err := injector.NewAgentClient(socketPath)
			if err != nil {
				return fmt.Errorf("agent connection failed. Is the DSO agent running? Error: %w", err)
			}
			defer func() { _ = client.Close() }()

			injectedEnvs, err := client.FetchAllEnvs(cfg)
			if err != nil {
				return fmt.Errorf("fetching secrets: %w", err)
			}

			envMap := make(map[string]string)
			for _, e := range os.Environ() {
				k, v := splitEnv(e)
				envMap[k] = v
			}
			for k, v := range injectedEnvs {
				envMap[k] = v
			}

			var finalEnvs []string
			for k, v := range envMap {
				finalEnvs = append(finalEnvs, fmt.Sprintf("%s=%s", k, v))
			}

			dockerPath, err := exec.LookPath("docker")
			if err != nil {
				return fmt.Errorf("%s", "docker executable not found in PATH")
			}

			fullArgs := append([]string{"docker", "compose"}, dockerArgs...)
			// #nosec G204 -- docker execution uses strictly validated arguments
			if err := syscall.Exec(dockerPath, fullArgs, finalEnvs); err != nil {
				return fmt.Errorf("exec failed: %w", err)
			}
			return nil
		},
	}
}

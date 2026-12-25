# DSO CLI Reference (Phase 1-6)

> **Docker Secret Operator CLI Plugin**
>
> All commands are invoked as `docker dso <command>`. DSO provides four phases of functionality:
> - **Quick Start** — Run `docker dso setup` for an interactive setup wizard (recommended)
> - **Phase 1: Bootstrap** — Initialize local or agent mode with `docker dso bootstrap [local|agent]` (manual alternative)
> - **Phase 2: Diagnose** — Check environment health with `docker dso doctor`
> - **Phase 3: Monitor** — View status and manage configuration with `docker dso status` and `docker dso config`
> - **Phase 4: Operate** — Manage systemd service with `docker dso system`

---

## Command Tree

```
docker dso
├── setup                   # ★ Interactive setup wizard (recommended, Phase 1)
│   ├── --auto-detect      # Auto-detect cloud provider
│   ├── --mode [local|agent] # Specify deployment mode
│   ├── --provider <name>  # Specify cloud provider
│   └── --enable-nonroot   # Add your user to the dso group
├── bootstrap               # Initialize DSO runtime (Phase 1, manual alternative)
│   ├── local              # Setup local development mode (~/.dso/)
│   └── agent              # Setup production agent mode with systemd
├── doctor                 # Check environment health and connectivity (Phase 2)
│   ├── --level [default|full]  # Detail level
│   └── --json             # Machine-readable output
├── repair                 # Explicit, narrowly scoped repairs
│   └── permissions        # Inspect/repair the directory permission contract
│       ├── --dry-run      # Show current vs expected; change nothing (no root)
│       └── --json         # Machine-readable output
├── status                 # View real-time system metrics (Phase 3)
│   ├── --watch            # Auto-refresh every 2 seconds
│   └── --json             # Machine-readable output
├── config                 # Manage configuration (Phase 3)
│   ├── show               # Display current configuration
│   ├── edit               # Open configuration in $EDITOR
│   ├── validate           # Validate configuration syntax
└── system                 # Systemd service management (Phase 4)
    ├── status             # Show service status and logs
    ├── enable             # Enable and start dso-agent service
    ├── disable            # Stop and disable service
    ├── restart            # Restart dso-agent service
    ├── setup              # Verify installed plugins and record hashes (does not install)
    └── logs               # View journald logs with filtering
        ├── -f             # Follow logs in real-time
        ├── -n <lines>     # Show last N lines
        ├── -p <level>     # Filter by level (err, warning, etc)
        └── --since <time> # Show logs since time (e.g., 1h, 30m)
```

---

## Quick Start: Interactive Setup Wizard

**Recommended for first-time users.** The setup wizard guides you through configuration with auto-detection and validation.

### Basic Usage
```bash
docker dso setup
```

The wizard will:
1. Auto-detect your cloud provider (AWS, Azure, Vault, Huawei, or local)
2. Suggest deployment mode (local for development or agent for production)
3. Install required provider plugins
4. Generate a pre-configured `dso.yaml` file
5. Show next steps

### Flags
- `--auto-detect` — Auto-detect cloud provider without prompting
- `--mode local|agent` — Skip mode selection, use specified mode
- `--provider <name>` — Skip provider detection, use specified provider
- `--enable-nonroot` — Add the user who ran `sudo` to the `dso` group (agent mode only; setup itself still needs root)
- `--replace-config` — Replace an existing `dso.yaml` or a modified `dso-agent.service` (a backup is kept)

### Examples
```bash
# Interactive setup (recommended)
docker dso setup

# Auto-detect cloud provider
docker dso setup --auto-detect

# Force local development mode
docker dso setup --mode local

# Force AWS provider
docker dso setup --provider aws

# Complete setup in one command
sudo docker dso setup --mode agent --provider aws --enable-nonroot
```

---

## Phase 1: Bootstrap (Manual Alternative)

Initialize DSO for local development or production deployment manually.

**Note:** Most users should use `docker dso setup` instead. Manual bootstrap is for advanced users who need more control.

### Local Bootstrap (Development)
```bash
docker dso bootstrap local
```
- Creates `~/.dso/` directory structure
- Generates encrypted local vault
- Creates development configuration
- No root required, non-root user only

**Success output:**
```
✓ DSO local environment initialized
✓ Configuration: ~/.dso/dso.yaml
✓ Next steps:
  - Initialize vault: docker dso init
  - Store secrets: docker dso secret set myapp/db_password
  - Deploy: docker dso up -d
  - Verify: docker dso doctor
```

**Note:** `docker dso setup --mode local` is recommended for most users as it handles initialization in one step. Use `bootstrap` only if you need manual control.

### Agent Bootstrap (Production)
```bash
sudo docker dso bootstrap agent
# Bootstrap never builds or downloads provider plugins: install them from a release
# archive first. An existing plugin hash manifest that disagrees is left unchanged.
# For Vault, put VAULT_TOKEN=<token> in /etc/dso/agent.env (root, 0600); no token goes in dso.yaml.
# --enable-nonroot applies to the user who ran sudo (SUDO_USER).
```
- Creates `/etc/dso/` and `/var/lib/dso/` directories
- Generates production configuration
- Creates systemd service file
- Requires root and systemd
- Does NOT start the service yet

**Success output:**
```
✓ DSO agent initialized
✓ Configuration: /etc/dso/dso.yaml
✓ Service: /etc/systemd/system/dso-agent.service
✓ Next steps:
  - Review config: docker dso config show
  - Enable service: sudo docker dso system enable
  - Monitor: docker dso system logs -f
```

---

## Phase 2: Doctor (Environment Diagnostics)

Check system health and provider connectivity.

### Basic Health Check
```bash
docker dso doctor
```

Output includes:
- Docker connectivity status
- Runtime environment validation
- Provider availability checks
- System permissions
- systemd service state (if agent mode)

### Detailed Diagnostics
```bash
docker dso doctor --level full
```

Includes:
- All basic checks
- Provider connection details
- Container health status
- Cache effectiveness
- System resource usage

### Machine-Readable Output
```bash
docker dso doctor --json
```

Returns JSON with all diagnostic data for integration with monitoring systems.

---

### Repair Directory Permissions

`docker dso repair permissions` is the dedicated entry point for the permission repair that `docker dso doctor` recommends (`DSO-DOCTOR-025` and the directory checks). It is **not** run automatically.

```bash
docker dso repair permissions --dry-run   # current vs expected, changes nothing, no root needed
sudo docker dso repair permissions        # apply the directory-level corrections
```

Checked paths, and only these:

| Path | Expected |
|------|----------|
| `/etc/dso` | `root:dso` `0750` |
| `/var/lib/dso` | `root:dso` `0750` |
| `/var/run/dso` (`/run/dso`) | `root:dso` `0750` (exact) |
| `/var/lib/dso/ledger` | `root` `0700` |
| `/var/lib/dso/ledger/ledger.key` | `root` `0400` (`0600` accepted) |
| `/usr/local/lib/dso/plugins` | root-owned, no group/world write |

`root:root` replaces `root:dso` when the host has no `dso` group. `/var/log/dso` (`0770`) is outside this command.

Example dry-run output (before `sudo` is used; nothing is modified):

```
DSO permission contract (dry run: nothing is modified)

PATH                              CURRENT         EXPECTED                                STATUS
/etc/dso                          root:dso 0775   root:dso 0750                           change
/var/lib/dso                      root:dso 0770   root:dso 0750                           change
/var/run/dso                      root:dso 0750   root:dso 0750                           ok
/var/lib/dso/ledger               root:root 0700  root 0700                               ok
/var/lib/dso/ledger/ledger.key    root:root 0400  root 0400 (0600 accepted)               ok
/usr/local/lib/dso/plugins        root:root 0755  root-owned, no group/world write (0755) ok

Changes required: 2

Details:
  /etc/dso: mode 0775, expected 0750
  /var/lib/dso: mode 0770, expected 0750

Configuration files will not be rewritten
Ledger keys will not be regenerated
No recursive permission changes will be performed
```

What it does: sets the owner and mode of the directories above, one directory at a time, through a descriptor opened with `O_NOFOLLOW|O_DIRECTORY` (`fchown`/`fchmod`). A symlink, or a regular file where a directory is expected, is refused and reported as `manual`. A path that already conforms is not touched, so a second run changes nothing. A directory that is *stricter* than the contract (except `/var/run/dso`, which is exact) is never loosened.

What it never does: recursive chmod/chown; read, rewrite or replace `dso.yaml` or any configuration file; create, regenerate, rename or remove the ledger key; reset authentication state; restart the agent (restart the `dso-agent` service yourself afterwards); modify unrelated files; print key material.

The ledger key is only ever *inspected*. A missing key beside existing ledger state, a key owned by someone other than root, a hard-linked or symlinked key, or a file that is not a ledger key (wrong size or header) is reported as `manual` with a diagnostic and left untouched. Only the mode of a key that is verifiably a ledger key owned by root is tightened (to `0400`). The plugin directory is only repaired when it is root-owned, and only its group/world write bits are removed.

Existing installs created by earlier builds have `/etc/dso` at `0775`; this command is how they are corrected (upgrading the binary does not change them).

Applying requires root: a non-root `docker dso repair permissions` (without `--dry-run`) is refused before anything changes, with a message saying to use `sudo`.

| Exit status | Meaning |
|-------------|---------|
| `0` | Every path conforms, or every required correction was applied and nothing needs manual action (also what a second run returns) |
| `1` | Not root (apply), one or more corrections failed (the table shows which paths changed and which failed), or another error |
| `12` | `--dry-run` only: corrections are required (nothing was changed) |
| `13` | A path needs manual action (symlink, wrong owner, missing/corrupt/unsafe key) that this command never performs |

Precedence when several apply: `1`, then `12`, then `13`. `--json` prints the same report as JSON (paths, owners, modes, statuses; never file contents).

---

## Phase 3: Status (Real-Time Monitoring)

View current system metrics and state.

### Current Status
```bash
docker dso status
```

Shows:
- Runtime information and uptime
- Provider health status
- Container information
- Cache hit rates and size
- Rotation statistics
- System metrics

### Live Monitoring
```bash
docker dso status --watch
```

Auto-refreshes every 2 seconds. Press Ctrl+C to exit.

### Machine-Readable Status
```bash
docker dso status --json
```

Returns structured JSON for scripting and monitoring integration.

---

## Phase 3: Config (Configuration Management)

View, edit, and validate configuration.

### Show Configuration
```bash
docker dso config show
```

Displays current configuration from:
1. `/etc/dso/dso.yaml` (agent mode)
2. `~/.dso/config.yaml` (local mode)
3. `./dso.yaml` (current directory)

### Edit Configuration
```bash
docker dso config edit
```

Opens configuration in `$EDITOR`. After saving:
- Validates YAML syntax
- Confirms changes are valid
- Suggests next steps (usually `docker dso system restart`)
- Exits 1 if the saved file fails validation

**Typical workflow:**
```bash
docker dso config edit
# Make changes, save and exit
docker dso config validate    # Verify syntax
sudo docker dso system restart # Apply changes
```

### Validate Configuration
```bash
docker dso config validate
```

Runs the same validation the agent applies when it loads the file (`pkg/config`):
- YAML syntax and schema decoding; unknown keys are rejected
- `version` and `runtime` are optional; `runtime.mode`, if present, must be `local` or `agent`
- Providers: type must be `aws`, `azure`, `huawei`, `vault`, `file` or `env`. `file` accepts only `config.path` (default `/etc/dso/secrets`); `env` accepts no config. Neither accepts `region` or `auth`.
- Secrets: name, injection type/path/UID/GID, rotation strategy, provider reference
- WebUI credentials when the WebUI is enabled
- Docker socket presence (`DOCKER_HOST`, or `/var/run/docker.sock`)

Provider credentials and connectivity are not checked; use `docker dso doctor`. DSO does not expand `${VAR}` references in `dso.yaml`.

Exit code 0 = valid, non-zero = errors with details.

---

## Rotate and Recovery

### Rotate one secret
```bash
docker dso rotate <secret> [--json] [--timeout 30s] [--agent-socket /run/dso/dso.sock]
```

A thin wrapper over the same agent call as `docker dso sync --secret <name>` (`internal/cli/rotate.go`). The agent fetches the secret and, **only when the provider value differs from the one it last applied**, dispatches a rotation through its normal engine. It does not force a restart when the value is unchanged (`no_rotation`). The only forced path is the REST/WebUI endpoint `POST /api/secrets/{name}/rotate`. `rotated: true` means a rotation was started; the outcome is reported asynchronously (`docker dso logs`, `docker dso watch`, WebUI). A rotation refused by the operation guard (an unresolved recovery record) currently also appears as `no_rotation`; check `docker dso recovery list`. `DSO_SOCKET_PATH` overrides the default socket.

Exit codes: `0` reconciled (rotated or unchanged), `1` usage/other failure, `14` agent socket unreachable, `15` no such secret in the agent config, `16` agent error or timeout, `17` IPC authorization refused.

### Inspect recovery records (read-only)
```bash
docker dso recovery list [--json] [--state-dir /var/lib/dso/state]
docker dso recovery explain <rotation-id|journal-key> [--json] [--state-dir ...]
```

Strictly read-only (`internal/cli/recovery.go`, `internal/recoveryview`): the journal is opened read-only and never quarantined, migrated or modified; no Docker resource is touched. There is no operator override command, and editing the journal by hand is not a supported recovery path. `blocks_new_rotations` is `yes` (critical_error), `possibly` (in_progress: blocks only if inherited from a previous agent process and not resolved) or `no` (rollback_required, unrecognized statuses).

Exit codes: `0` nothing blocks, `1` usage/other failure, `20` a record blocks or may block new rotations, `21` journal could not be inspected, `22` (explain only) no record with that id/key.

See [Manual Recovery Runbook](operations/MANUAL-RECOVERY-RUNBOOK.md) and [Real-process crash tests](testing/REAL-PROCESS-CRASH-TESTS.md).

---

## Phase 4: System (Systemd Service Management)

Manage the dso-agent systemd service (agent mode only).

### Service Status
```bash
docker dso system status
```

Read-only; root not required; no `--json`. Reports systemd LoadState, ActiveState, SubState and UnitFileState. The service is "running" only when ActiveState=`active` and SubState=`running`.

Exit status: `0` running, `3` installed but not running, `4` not installed, `1` state could not be determined (systemd unavailable, permission denied, unexpected error).
- Last activity timestamp

### Enable Service
```bash
sudo docker dso system enable
```

Enables and starts the dso-agent service:
```
sudo systemctl enable dso-agent
sudo systemctl start dso-agent
```

### Disable Service
```bash
sudo docker dso system disable
```

Stops and disables the service:
```
sudo systemctl disable dso-agent
sudo systemctl stop dso-agent
```

### Restart Service
```bash
sudo docker dso system restart
```

Restarts the service. Use after:
- Configuration changes
- Plugin updates
- Recovery from errors

### View Logs
```bash
docker dso system logs
```

Shows last 20 lines from journald.

**Common log filters:**
```bash
docker dso system logs -f                    # Follow in real-time
docker dso system logs -n 100                # Last 100 lines
docker dso system logs -p err                # Errors only
docker dso system logs -p warning            # Warnings and errors
docker dso system logs --since 1h            # Last hour
docker dso system logs --since 1h -p err     # Errors in last hour
```

---

## Global Flags

Available on all commands:

| Flag | Short | Default | Description |
|---|---|---|---|
| `--help` | `-h` | - | Show help for command |
| `--version` | `-v` | - | Show version information |

| Variable | Description |
|---|---|
| `DSO_MODE` | Force execution mode: `cloud` or `local` |
| `DSO_FORCE_MODE` | Alias for `DSO_MODE` |
| `DSO_SOCKET_PATH` | Override the agent Unix socket path (default: `/var/run/dso.sock`) |
| `DSO_PLUGIN_DIR` | Override the provider plugin directory (default: `/usr/local/lib/dso/plugins`) |

---

## Mode Detection

`docker dso up` and `docker dso compose` auto-detect mode using this priority:

1. `--mode=<cloud|local>` flag
2. `DSO_MODE` or `DSO_FORCE_MODE` env var
3. `/etc/dso/dso.yaml` exists → **Cloud**
4. `./dso.yaml` exists → **Cloud**
5. `~/.dso/vault.enc` exists → **Local**
6. No config found → guided error with setup instructions

If both a vault and cloud config are found, **Cloud wins** with a conflict warning.

---

## Core Commands

---

### `docker dso up`

**Deploy a Docker Compose stack with automatic secret injection.**

This is the primary DSO entrypoint. It detects mode, validates configuration, connects to or verifies the agent, injects secrets, and launches your stack.

#### Usage

```bash
docker dso up [flags] [docker compose args...]
```

#### Flags (DSO-specific)

| Flag | Description |
|---|---|
| `--mode=<cloud\|local>` | Force a specific execution mode |
| `--debug` | Enable verbose debug output |
| `--dry-run` | Parse and resolve secrets without actually starting containers |
| `-f <file>`, `--file=<file>` | Specify the docker-compose file (default: auto-detected) |
| `-c <path>`, `--config=<path>` | Specify the dso.yaml config path |

All other flags are passed directly to `docker compose up`. `-f` may be repeated: the files are merged by `docker compose config` (the Docker CLI must be installed), and relative paths resolve against the first file's directory.

#### Mode Behavior

| Condition | Mode | What Happens |
|---|---|---|
| `/etc/dso/dso.yaml` present | Cloud | Connects to systemd agent via `/var/run/dso.sock` |
| `./dso.yaml` present | Cloud | Same as above |
| `~/.dso/vault.enc` present | Local | Resolves secrets from encrypted vault in-process |
| Both vault + cloud config | Cloud | Warns user, defaults to Cloud |
| No config at all | — | Exits with guided setup message |

#### Examples

```bash
# Auto-detect mode, use docker-compose.yml in current directory
docker dso up

# Cloud mode, detached
docker dso up -d

# Force local mode explicitly
docker dso up --mode=local

# Use a specific compose file
docker dso up -f my-stack.yml

# Dry run (resolve secrets, don't start containers)
docker dso up --dry-run
```

#### Cloud Mode Output

```
[DSO] Running in CLOUD mode (auto-detected (/etc/dso/dso.yaml))
[DSO] Using provider config: /etc/dso/dso.yaml
[DSO] ⚠️  Secrets will be fetched from external providers
```

#### Requirements

| | Cloud Mode | Local Mode |
|---|---|---|
| Requires root | Socket access required (auto-checked) | No |
| Requires config | `/etc/dso/dso.yaml` or `./dso.yaml` | `~/.dso/vault.enc` |
| Requires agent | Yes (systemd `dso-agent`) | No |

---

### `docker dso down`

**Stop and remove containers, networks, images, and volumes.**

A thin, security-hardened wrapper around `docker compose down`. Rejects shell-injection characters in arguments.

#### Usage

```bash
docker dso down [docker compose down flags...]
```

#### Examples

```bash
# Stop and remove containers
docker dso down

# Remove containers and volumes
docker dso down -v

# Remove containers, images, and volumes
docker dso down --rmi all -v
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ✅ Yes | No | No |

---

### `docker dso init`

**Initialize the DSO Native Vault (Local Mode setup).**

Creates the encrypted vault file at `~/.dso/vault.enc`. This is the first step to use Local Mode. Must be run as a regular user — never as root.

#### Usage

```bash
docker dso init
```

#### Examples

```bash
docker dso init
# ✅ DSO Native Vault initialized successfully.
# Next step: docker dso secret set <project>/<path>
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ❌ No | ✅ Yes (sets up Local) | ❌ Must NOT be root | No |

---

### `docker dso compose`

**Secret-injecting wrapper for `docker compose` subcommands.**

Fetches secrets from the running DSO agent and merges them into the process environment before exec-ing `docker compose`. Supported subcommands: `up`, `down`, `ps`, `logs`, `stop`, `restart`, `pull`.

#### Usage

```bash
docker dso compose <subcommand> [args...]
```

#### Examples

```bash
# Bring up stack with injected secrets
docker dso compose up -d

# Check stack status
docker dso compose ps

# View logs
docker dso compose logs -f
```

Before `up`, only `-f`/`--file` (repeatable, merged in order), `-p`/`--project-name` and `--profile` are supported; other global flags are refused. Other subcommands receive all flags unchanged.

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No (agent-dependent) | No | Yes (`dso.yaml`) |

> **Note:** This command requires the agent to be running. Use `docker dso up` for Local Mode deployments.

---

## Secret Management (Local Mode)

---

### `docker dso secret set`

**Store a secret securely in the Local Vault.**

Accepts input interactively (hidden terminal prompt) or via stdin pipe. Vault must be initialized first with `docker dso init`.

#### Usage

```bash
docker dso secret set <project>/<path>
```

Key format: `<project>/<path>`
- If no `/` is provided, project defaults to `global`.
- Path cannot contain `..` (directory traversal blocked).
- Max secret size: **1MB**.

#### Examples

```bash
# Interactive (hidden input prompt)
docker dso secret set myapp/db_password

# Pipe from stdin
echo "s3cr3t" | docker dso secret set myapp/db_password

# Global namespace (no project prefix)
docker dso secret set api_key
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ❌ No | ✅ Yes | No | No (vault must exist) |

---

### `docker dso secret get`

**Retrieve a secret from the Local Vault.**

Prints the raw secret value to stdout **only when `--reveal` is given**. Without it the command exits non-zero and prints nothing sensitive (and does not read the vault), so plaintext cannot end up in terminal scrollback or CI logs by accident. No trailing newline by default (for safe piping).

> **Breaking change:** earlier releases printed the value without any flag. Add `--reveal` to existing scripts: `MY_SECRET=$(docker dso secret get myapp/db_password --reveal)`. Scripts that are not updated now fail with a non-zero exit instead of capturing a value.

#### Usage

```bash
docker dso secret get <project>/<path> [flags]
```

#### Flags

| Flag | Short | Default | Description |
|---|---|---|---|
| `--reveal` | | `false` | Print the plaintext value (required) |
| `--newline` | `-n` | `false` | Append a newline character to the output |

#### Examples

```bash
# Print secret (no trailing newline)
docker dso secret get myapp/db_password --reveal

# Print with trailing newline
docker dso secret get myapp/db_password --reveal -n

# Capture in a variable
MY_SECRET=$(docker dso secret get myapp/db_password --reveal)
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ❌ No | ✅ Yes | No | No (vault must exist) |

---

### `docker dso secret list`

**List all secret paths stored in the Local Vault.**

Lists paths within a project namespace. Does not expose values.

#### Usage

```bash
docker dso secret list [project]
```

If `project` is omitted, defaults to `global`.

#### Examples

```bash
# List all global secrets
docker dso secret list

# List secrets for a specific project
docker dso secret list myapp
```

#### Output

```
Secrets in project 'myapp':
  - myapp/db_password
  - myapp/api_key
  - myapp/redis_url
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ❌ No | ✅ Yes | No | No (vault must exist) |

---

### `docker dso env import`

**Bulk-import secrets from a `.env` file into the Local Vault.**

Parses standard `KEY=VALUE` format. Strips surrounding quotes. Skips empty lines and `#` comments. Warns on duplicate keys (last value wins). Warns on malformed lines. Max per-line value: 1MB.

#### Usage

```bash
docker dso env import <file> [project]
```

If `project` is omitted, secrets are stored under `global`.

#### Examples

```bash
# Import into global namespace
docker dso env import .env.production

# Import into a named project
docker dso env import .env.staging myapp

# After importing, delete the plaintext file securely
shred -u .env.production
```

#### Output

```
✅ Successfully imported 12 secrets to project 'myapp'.
⚠️  WARNING: Plaintext '.env.production' still exists on disk. Delete it securely when done.
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ❌ No | ✅ Yes | No | No (vault must exist) |

---

## Cloud Diagnostics & Operations

---

### `docker dso fetch`

**Manually fetch and display a secret from the running agent.**

Connects to the agent via Unix socket, resolves a named secret from `dso.yaml`, and prints its key-value pairs. Without an argument, lists all secrets defined in the config.

#### Usage

```bash
docker dso fetch [secret-name]
```

#### Examples

```bash
# List all secrets defined in dso.yaml
docker dso fetch

# Fetch a specific named secret
docker dso fetch db_credentials
```

#### Output

```
Secret: db_credentials
  DB_HOST: prod-db.example.com
  DB_PASS: ********
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No | No | Yes (`dso.yaml`, agent must run) |

---

### `docker dso export`

**Export resolved secrets to a local file for CI/testing.**

Connects to the agent, fetches all secrets, and writes them to a file in `.env` format. Emits a warning to gitignore the output file.

#### Usage

```bash
docker dso export [flags]
```

#### Flags

| Flag | Short | Default | Description |
|---|---|---|---|
| `--format` | `-f` | `env` | Output format (`env`) |
| `--output` | `-o` | `.env.local` | Output file path |

#### Examples

```bash
# Export to .env.local (default)
docker dso export

# Export to a custom path
docker dso export -o /tmp/ci-secrets.env

# Use in CI pipelines
docker dso export -o .env.ci && docker compose --env-file .env.ci up
```

The env format has no quoting, so export fails (and writes nothing) if any value contains a line break or NUL byte. Use file injection for such secrets.

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No | No | Yes (agent must run) |

> ⚠️ **Security:** Exported files contain plaintext secrets. Always add them to `.gitignore` and delete them after use.

---

### `docker dso inspect`

**Inspect the environment variables and secret mounts of a running container.**

Uses the Docker API to inspect a container's environment. Automatically masks values of variables with sensitive-sounding names (containing: `pass`, `secret`, `key`, `token`, `auth`, `cred`).

#### Usage

```bash
docker dso inspect <container-id>
```

#### Examples

```bash
# Inspect by container ID
docker dso inspect a3f9b2c1d4e5

# Inspect by container name
docker dso inspect my-app-container
```

#### Output

```
Container Environment Variables for /my-app (a3f9b2c1d4):
  DB_HOST=prod-db.example.com
  DB_PASSWORD=******** (Masked)
  NODE_ENV=production

Mounted Secret Files (/run/secrets):
  Mount: /var/run/dso/secrets -> /run/secrets
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ✅ Yes | No | No |

---

### `docker dso watch`

**Real-time monitor of secret rotations and Docker container lifecycle events.**

Subscribes to the Docker event stream and periodically polls the agent for DSO-specific rotation events. Displays both streams in a unified colourised view.

#### Usage

```bash
docker dso watch [flags]
```

#### Flags

| Flag | Short | Default | Description |
|---|---|---|---|
| `--debug` | `-d` | `false` | Enable raw event payload output |
| `--strategy` | — | `auto` | Rotation strategy label: `auto`, `rolling`, `restart` |

#### Examples

```bash
# Start monitoring
docker dso watch

# Enable raw payload debugging
docker dso watch --debug

# Filter to a specific rotation strategy
docker dso watch --strategy rolling
```

#### Output

```
DSO Watcher Active (Strategy: auto) - Monitoring live container events...
-----------------------------------------------------------------------------------
[DSO ROTATION] [14:22:01] Secret 'db_password' rotated for container my-app
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ✅ Yes | No | No |

---

### `docker dso logs`

**View logs from the DSO Agent service.**

Reads from `journald` if available on the system, with automatic fallback to the agent REST API. Supports log level filtering, time windows, and live following.

#### Usage

```bash
docker dso logs [flags]
```

#### Flags

| Flag | Short | Default | Description |
|---|---|---|---|
| `--follow` | `-f` | `false` | Follow log output in real-time |
| `--tail` | `-n` | `100` | Number of lines to show from end |
| `--since` | — | — | Show logs since timestamp/duration (e.g. `"10 minutes ago"`, `"2026-04-07 10:00:00"`) |
| `--level` | — | — | Filter by level: `debug`, `info`, `warn`, `error`, `fatal` |
| `--api` | — | `false` | Use the agent REST API instead of journald |
| `--api-addr` | — | `http://localhost:8471` | Agent REST API address (when `--api` is used) |

#### Examples

```bash
# Show last 100 lines
docker dso logs

# Follow live output
docker dso logs -f

# Show last 50 lines
docker dso logs -n 50

# Filter errors only
docker dso logs --level error

# Logs from last 10 minutes
docker dso logs --since "10 minutes ago"

# Use REST API (non-systemd systems)
docker dso logs --api

# Combine: follow errors from REST API
docker dso logs --api -f --level error
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No | No (sudo for full journal) | No |

> **Tip:** If `journalctl` requires elevated permissions, run `sudo docker dso logs`, or use `--api` as an alternative.

---

### `docker dso validate`

**Validate the DSO configuration file.**

Loads and parses the resolved `dso.yaml`. Exits `0` on success, `1` on parse/schema failure.

#### Usage

```bash
docker dso validate [--config <path>]
```

#### Examples

```bash
# Validate the auto-resolved config
docker dso validate

# Validate a specific file
docker dso validate --config /etc/dso/dso.yaml

# Use in CI
docker dso validate || exit 1
```

#### Output

```bash
✅ Configuration /etc/dso/dso.yaml is valid.
# or
❌ Validation failed for /etc/dso/dso.yaml: unknown provider 'vault2'
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No | No | Yes (`dso.yaml`) |

---

### `docker dso diff`

**Show structural differences between local configuration and the deployed stack.**

Compares provider mapping keys from `dso.yaml` against the deployed stack state. Does **not** compare or expose secret values (by design).

#### Usage

```bash
docker dso diff [stack-name]
```

If `stack-name` is omitted, defaults to `default`.

#### Examples

```bash
# Diff the default stack
docker dso diff

# Diff a named stack
docker dso diff my-production-stack
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ❌ No | No | Yes (`dso.yaml`) |

---

## System Commands

---

### `docker dso system setup`

**Verify installed provider plugins and record their hashes.**

Checks that the requested provider plugins are installed in the plugin directory and writes their SHA-256 hashes to the plugin hash manifest (`hashes.txt`), which the agent requires before it launches a plugin. It does **not** download or build plugins, write or start the systemd unit, or need a Go toolchain. Plugins must already be installed from a release archive (for example with `scripts/install.sh`).

#### Usage

```bash
sudo docker dso system setup --provider vault [--provider aws ...] [--dry-run] [--replace-manifest]
```

| Flag | Meaning |
|---|---|
| `--provider` | Plugin(s) to verify: `aws`, `azure`, `vault`, `huawei` (repeatable or comma-separated) |
| `--dry-run` | Report what would be recorded without writing the manifest |
| `--replace-manifest` | Overwrite manifest entries whose recorded hash differs from the installed binary |

- Plugin directory: `$DSO_PLUGIN_DIR`, default `/usr/local/lib/dso/plugins` (non-root no longer falls back to `~/.dso/plugins`).
- Manifest: `$DSO_PLUGIN_HASH_MANIFEST`, default `<plugin directory>/hashes.txt`.
- Exit status: `0` when every requested plugin is installed and the manifest is written (or would be, with `--dry-run`); `1` otherwise. Nothing is written when a requested plugin is missing or invalid.
- The manifest pins the binaries currently on disk; it does not prove where they came from. If an existing entry has a different hash (for example after installing a newer release) the command refuses unless `--replace-manifest` is given.

> **Known limitation:** `scripts/install.sh` does not yet write `hashes.txt`, so `system setup` is the step that creates it after an install.

Source: `internal/cli/utils.go`; flags and behaviour: `docker dso system setup --help`.

---

### `docker dso system doctor`

**Diagnose the DSO installation and runtime environment (read-only).**

**Deprecated: use `docker dso doctor`** (this alias runs the same checks; the output below is from the older implementation).

Checks the binary, effective UID, mode detection, config file, vault file, systemd service status, and all provider plugin paths + executability. Produces a tabular report.

#### Usage

```bash
docker dso system doctor
```

#### Examples

```bash
# Run diagnostics
docker dso system doctor

# Use as a post-install check
sudo docker dso system setup && docker dso system doctor
```

#### Output

```
DSO System Diagnostics — latest
════════════════════════════════════════════════════════════════════
Component         Status     Detail
────────────────────────────────────────────────────────────────────
Binary            OK         /usr/local/lib/docker/cli-plugins/docker-dso (latest)
Effective UID     0 (root)
Detected Mode     CLOUD      Reason: auto-detected (/etc/dso/dso.yaml)
Config            OK         /etc/dso/dso.yaml
Vault             NOT FOUND  /home/user/.dso/vault.enc
Systemd Service   OK         File: /etc/systemd/system/dso-agent.service | Runtime: active
Plugin: aws       OK         /usr/local/lib/dso/plugins/dso-provider-aws (version: latest)
Plugin: azure     OK         /usr/local/lib/dso/plugins/dso-provider-azure (version: latest)
Plugin: vault     OK         /usr/local/lib/dso/plugins/dso-provider-vault (version: latest)
Plugin: huawei    OK         /usr/local/lib/dso/plugins/dso-provider-huawei (version: latest)
════════════════════════════════════════════════════════════════════
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ✅ Yes | No | No |

---

### `docker dso version`

**Print the DSO binary version.**

#### Usage

```bash
docker dso version
```

#### Output

```
Docker Secret Operator (DSO) latest
```

---

## Utility Commands

---

### `docker dso completion`

**Generate shell completion script for bash, zsh, fish, or powershell.**

Enables tab-completion support for your shell. After installing the completion script, you can tab-complete DSO subcommands and flags.

#### Usage

```bash
docker dso completion <shell>
```

Supported shells: `bash`, `zsh`, `fish`, `powershell`

#### Installation

**Bash:**
```bash
docker dso completion bash | sudo tee /etc/bash_completion.d/dso
# Then reload: source ~/.bashrc
```

**Zsh:**
```bash
docker dso completion zsh | sudo tee /usr/share/zsh/site-functions/_dso
# Then reload: exec zsh
```

**Fish:**
```bash
docker dso completion fish | sudo tee /usr/share/fish/vendor_completions.d/dso.fish
# Then reload: exec fish
```

**PowerShell:**
```powershell
docker dso completion powershell | Out-String | Invoke-Expression
# Make permanent by adding to your PowerShell profile:
docker dso completion powershell >> $PROFILE
```

#### Examples

```bash
# Generate bash completion script
docker dso completion bash

# Install for current user (bash)
docker dso completion bash >> ~/.bash_completion

# Install for current user (zsh)
docker dso completion zsh >> ~/.zshrc
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| ✅ Yes | ✅ Yes | No | No |

---

### `docker dso inject`

**Inject one secret file into a running container's tmpfs (administrative command).**

Writes a single secret as a file into a directory that is already a `tmpfs` mount of the **running** target container. It does not touch the vault or any configuration; use configuration for persistent changes. Delivery uses `docker exec` plus an atomic rename (the older tar/archive upload is no longer used).

> **Verification status:** implemented and unit-tested; guarded runtime scenarios exist but have not been executed. Managed zero-persistence delivery is not runtime-verified (finding N19 is open; managed config-driven rotation now reuses this injector behind a startup gate, see [design note](design/n19-managed-delivery.md), but that is also runtime-unverified). Do not treat this command as evidence that the managed path is verified.

#### Usage

```bash
docker dso inject --container <id|name> --secret <file-name> [flags]
```

#### Flags

| Flag | Default | Description |
|---|---|---|
| `--container` | (required) | Target container ID or name |
| `--secret` | (required) | Secret file name: letters, digits, `.`, `_`, `-`; no path separators |
| `--value` | | **Unsafe for real secrets**: visible in shell history, process lists and CI logs. A warning is printed. Mutually exclusive with `--value-stdin` |
| `--value-stdin` | `false` | Read the exact bytes from stdin (nothing trimmed) |
| `--trim-newline` | `false` | Remove one trailing newline from stdin input (nothing else is trimmed) |
| `--mount` | `/run/secrets/dso` | Absolute, clean, non-root directory inside the container; must lie inside a declared tmpfs mount |

With no value flag, the value is read from a hidden prompt on a terminal, or from piped stdin.

#### Authorization boundary

This is an administrative command. It acts on whichever container you name through the Docker endpoint in your environment (`DOCKER_HOST`, default `/var/run/docker.sock`). Access to that endpoint is the authority; the container does not need a DSO owner label and does not need to be DSO-managed.

#### Requirements

- The target must be **running**. Stopped, paused and restarting containers are refused.
- The destination directory must lie inside a tmpfs mount **declared in the container configuration** (`HostConfig.Tmpfs` or `Mounts`). The deepest declared mount covering the directory decides, so a bind mount or volume nested under a tmpfs refuses.
- The image must provide `sh`, `mktemp`, `base64` and `sha256sum`. Images lacking them (for example distroless or scratch images) are **not supported** by this command.
- `--container` must resolve to exactly one container (name, full ID or unique ID prefix). An ambiguous reference is refused; the first match is never chosen.

#### Supported and refused configurations

| Configuration | Result |
|---|---|
| Running container with a declared tmpfs covering the destination | Supported |
| Stopped, paused or restarting container | Refused |
| No tmpfs declared at the destination | Refused |
| Destination on a bind mount or volume (including nested under a tmpfs) | Refused |
| Ambiguous or unknown container reference | Refused |
| Invalid `--secret` name or `--mount` directory | Refused before any Docker call |

#### File ownership and mode

The file is currently written as owner `root:root`, mode `0400`. A non-root application process therefore cannot read it. This behaviour is under review (finding N16); do not rely on the file being readable by the application's user.

#### Failure behaviour

On any refusal or failure the command exits non-zero. When refused, nothing is written. The injector removes its temporary file on failure, and a previously existing file at the destination is left intact (the final step is an atomic rename).

#### Security limitations

- A tmpfs removes **host-disk persistence only**. Host root, anyone with access to the Docker socket, swap and core dumps can still expose the value.
- With `--value`, the secret appears in the command's argument list. Prefer the prompt or `--value-stdin`.
- A container whose filesystem an adversary controls can race the destination directory. The in-container `/proc/mounts` check performed by the injector is the authority; the pre-check against the container configuration only fails early.

#### Examples (synthetic values)

```bash
# Hidden prompt
docker dso inject --container my-app --secret api_key

# From stdin, exact bytes
printf %s "example-value-123" | docker dso inject --container my-app --secret api_key --value-stdin

# From a file, into a custom tmpfs directory
docker dso inject --container my-app --secret tls_key --value-stdin --mount /run/tls < example-key.pem

# Throwaway test value only (unsafe)
docker dso inject --container my-app --secret scratch --value "test-only-value"
```

The container must declare the tmpfs, for example in Compose:

```yaml
services:
  my-app:
    tmpfs:
      - /run/secrets/dso
```

#### Mode Compatibility

| Cloud Mode | Local Mode | Requires Root | Requires Config |
|---|---|---|---|
| Not verified | Not verified | Not verified (the command needs access to the Docker endpoint) | Not verified |

The command reads no DSO configuration or vault in the code path reviewed (`internal/cli/inject.go`), and
needs only Docker access, but its behaviour in each mode has not been tested; this table will be filled in
after the guarded runtime scenarios have been executed.

---

## Hidden / Internal Commands

These commands are not shown in `--help` output.

### `docker dso legacy-agent`

**Run the DSO background reconciliation engine directly (Cloud Mode daemon).**

This is the process that the `dso-agent` systemd service executes. Not intended for direct user invocation — use `docker dso system setup` instead.

#### Flags

| Flag | Default | Description |
|---|---|---|
| `--socket` | `/var/run/dso.sock` | IPC socket path |
| `--api-addr` | `:8471` | REST API address for health/monitoring |

---

### `docker dso docker-cli-plugin-metadata`

**Return Docker CLI plugin metadata (internal use).**

Used by the Docker CLI to discover and register the plugin. Hidden from users.

---

## Stub Commands (Not Yet Implemented)

The following commands exist in the CLI tree and are registered, but return `not yet implemented`. Do not use in production.

| Command | Description |
|---|---|
| `docker dso apply` | Apply a DSO configuration file |
| `docker dso sync` | Synchronize secrets manually against cloud providers |

---

## Workflow Examples

### Fresh User — Local Mode

```bash
# 1. Install DSO
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | bash

# 2. Initialize vault
docker dso init

# 3. Store secrets
docker dso secret set myapp/db_password
docker dso secret set myapp/api_key

# 4. Or import from an existing .env file
docker dso env import .env myapp

# 5. Deploy
docker dso up
```

### Cloud Mode Setup

```bash
# 1. Install DSO globally
curl -fsSL ... | sudo bash

# 2. Configure Cloud Mode
sudo docker dso system setup --provider <name>   # plugins must already be installed (install.sh)

# 3. Create /etc/dso/dso.yaml (with your provider config)
# 4. Deploy
docker dso up

# 5. Monitor
docker dso logs -f
docker dso watch
```

### Troubleshooting

```bash
# Verify everything is installed and running
docker dso system doctor

# Validate your config file
docker dso validate

# Check agent logs
docker dso logs --level error

# Inspect a running container's secrets
docker dso inspect <container-id>
```

---

## Cross-References

- **Getting Started**: See [`README.md`](../README.md)
- **Cloud Setup**: See [System Setup](#docker-dso-system-setup)
- **Local Vault**: See [`docker dso init`](#docker-dso-init) → [`docker dso secret set`](#docker-dso-secret-set)
- **Troubleshooting**: Run [`docker dso system doctor`](#docker-dso-system-doctor)
- **Config Format**: See [`docs/docker-compose.md`](docker-compose.md)
- **Architecture**: See [`ARCHITECTURE.md`](architecture.md)

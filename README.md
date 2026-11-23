<p align="center">
  <img src="docs/assets/brand/dso-horizontal.svg" alt="DSO — Docker Secret Operator" width="420">
</p>

# Docker Secret Operator (DSO)

**Runtime secret injection and automatic rotation for Docker Compose — as a Docker CLI Plugin**

[![Latest Release](https://img.shields.io/github/v/release/docker-secret-operator/dso?label=latest)](https://github.com/docker-secret-operator/dso/releases/latest)
[![License](https://img.shields.io/github/license/docker-secret-operator/dso)](LICENSE)
[![Go Report](https://goreportcard.com/badge/github.com/docker-secret-operator/dso)](https://goreportcard.com/report/github.com/docker-secret-operator/dso)
[![Code Coverage](https://codecov.io/gh/docker-secret-operator/dso/branch/main/graph/badge.svg)](https://codecov.io/gh/docker-secret-operator/dso)

> **Current version: latest**  
> **Governance**: [View GOVERNANCE.md](GOVERNANCE.md) | **Roadmap**: [View ROADMAP.md](ROADMAP.md)

> **Status: not production-qualified.** DSO is under active development. Its
> production-qualification gates (real-Docker verification across environments,
> live systemd, release approval) are open; see
> [deferred-production-qualification.md](docs/milestones/deferred-production-qualification.md).
> Real-Docker integration tests run in hosted CI for some scenarios only, and
> not every run has been green. Evaluate it on non-critical workloads first.

---

## What is DSO?

DSO is a runtime secret injection daemon for Docker and Docker Compose. It solves a concrete operational problem: **how to rotate secrets in containerized applications safely without exposing them to the host filesystem or Docker's metadata layers**.

**In 30 seconds:**
- Inject secrets from AWS Secrets Manager, Azure Key Vault, HashiCorp Vault, or local encrypted storage
- Automatically recreate, roll or signal containers when secrets change (the default strategy is `restart`, which has a brief outage; see [Rotation Strategies](#rotation-strategies))
- Keep secrets off host disk; file injection (`dsofile://`) keeps them out of `docker inspect` too
- Single Docker host per agent (no Kubernetes required)

---

## Core Features

| Feature | Description |
|---------|-------------|
| **Provider Polling** | The agent polls each secret whose rotation is enabled at `agent.watch.polling_interval` (default `5m`). While the value is unchanged the interval grows by 1.5× per poll up to 4× the base, and it returns to the base after a change (`internal/agent/trigger.go`). The separate `SmartPoller` component is **not wired** into the agent; see [Smart Polling](docs/SMART_POLLING.md). |
| **Rotation Triggers** | A rotation is triggered by provider polling, by the signed webhook `POST /api/events/secret-update`, by `docker dso rotate` / `docker dso sync --secret`, or by the WebUI/REST manual rotation. Docker container events register and track containers; they do not detect provider-side secret changes. See [Event-Driven Rotation](docs/EVENT_DRIVEN_ROTATION.md). |
| **Zero-Persistence (Cloud Mode)** | Plaintext secrets never written to disk; held only in process memory and tmpfs. File injection (`dsofile://`) also keeps secrets out of `docker inspect`; env injection (`dso://`) is intentionally visible there. Local Mode makes a narrower guarantee — see [Security Model](#security-model) |
| **Rolling Rotation** | Opt-in (`strategy: rolling`). A candidate container starts beside the original, must pass health checks, and only then replaces it. Refused before any change for containers with Docker-published host ports or host networking; designed to avoid an outage only when the DSO proxy owns the ports or the service publishes none. Zero downtime is **not** claimed as verified; see [Rotation Strategies](#rotation-strategies). |
| **Multi-Provider** | Works with AWS Secrets Manager, Azure Key Vault, HashiCorp Vault, Huawei Cloud, or local encrypted storage |
| **Non-Root Operation** | Members of the `dso` group can run all standard commands without `sudo` |
| **Rollback on Failure** | A failed rotation attempts to restore the previous container. States DSO cannot resolve safely are preserved for manual recovery and block further rotations of that service (`docker dso recovery list`) |
| **TCP Proxy** | DSO can own host port bindings (e.g. MySQL 3306) so a rolling rotation can switch traffic to the new container. The proxy runs inside the agent process, so proxied connections do not survive an agent restart |
| **Crash Recovery** | On start the agent resolves rotations interrupted by a crash from its rotation journal, or preserves them for manual recovery when it cannot do so safely |
| **Transactional Setup** | `docker dso setup` runs a Detect → Validate → Plan → Preview → Apply pipeline; every operation is recorded and rolled back automatically on failure |
| **Doctor & Repair** | `docker dso doctor` runs named diagnostic checks (`DSO-DOCTOR-*`); `docker dso repair` applies narrowly scoped fixes |
| **Operations Tooling** | systemd unit, rotation journal and crash recovery, Prometheus metrics, structured logs, audit log. Not production-qualified (see the status note above) |
| **No Swarm/Kubernetes** | Works with standard `docker compose` on any machine |

---

## Quick Start

### For Local Development (2-3 minutes)

```bash
# 1. Install DSO
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | bash

# 2. Run setup (detects environment, generates config, rolls back on failure)
docker dso setup --mode local

# 3. Verify the installation is healthy
docker dso doctor

# 4. Initialize the local vault
docker dso init

# 5. Store a secret
docker dso secret set myapp/db_password

# 6. Add secret references to docker-compose.yaml
# services:
#   app:
#     image: myapp:latest
#     environment:
#       DB_PASSWORD: dso://myapp/db_password

# 7. Deploy
docker dso up -d

# 8. Check status
docker dso status
```

### Agent Mode with a Cloud Provider

```bash
# 1. Install DSO system-wide
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | sudo bash

# 2. Run setup (auto-detects cloud provider, writes config, installs and starts systemd service)
docker dso setup

# 3. Verify the installation is healthy
docker dso doctor

# 4. Configure your secrets
sudo vi /etc/dso/dso.yaml

# 5. Restart the agent after editing config
sudo docker dso system restart

# 6. Check agent status
docker dso status

# 7. (Optional) Turn on the browser dashboard: creates the operator login, offers the
#    restart, and prints the URL once it is actually serving
docker dso ui enable
```

The dashboard is served by the agent, so it needs agent mode; local mode has none.
`docker dso ui` shows its state and `docker dso ui status` the details. See
**[Web UI](docs/webui.md)** for credentials, the restart, and remote access over an SSH tunnel.

Provider plugins come from the release archive installed by `scripts/install.sh`.
`sudo docker dso system setup --provider <name>` only verifies that a plugin is
installed in `/usr/local/lib/dso/plugins` (or `$DSO_PLUGIN_DIR`) and records its
hash in `hashes.txt`, which the agent requires before it launches the plugin.

### Local Development (no systemd)

```bash
# 1. Install DSO
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | bash

# 2. Run setup
docker dso setup --mode local

# 3. Verify the installation
docker dso doctor

# 4. Initialize the local vault
docker dso init

# 5. Set a secret
docker dso secret set app/db_password

# 6. Use in docker-compose.yaml
# services:
#   postgres:
#     image: postgres:15
#     environment:
#       POSTGRES_PASSWORD_FILE: dsofile://app/db_password

# 7. Deploy
docker dso up -d
```

### Advanced: Script-Friendly Setup

```bash
# Local mode — specify everything, no prompts
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | bash
docker dso setup --mode local
docker dso init

# Agent mode — specify provider directly, no prompts
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | sudo bash
docker dso setup --mode agent --provider aws

# Preview the install plan before applying anything
docker dso setup --mode agent --provider aws --dry-run
```

Local mode does not run the agent, so it has no browser dashboard (see `docker dso ui`).

---

### Migrating an Existing Project

Already have a `docker-compose.yml` and a `.env` file? DSO's onboarding
path is one guided flow, not four unrelated commands:

```
docker dso doctor      # check your local environment and this project
      ↓
docker dso migrate     # preview, then import .env secrets + generate a DSO-managed compose file
      ↓
docker dso validate    # confirm the result is correct (safe for CI, --json for scripts)
      ↓
GitHub Actions         # run the same validate check on every PR — see below
      ↓
docker dso up
```

`docker dso migrate --dry-run` never touches your vault or filesystem; a
real migration never overwrites your original `docker-compose.yml` or
`.env` — it writes a new `docker-compose.dso.yml` alongside them.

### CI / GitHub Actions

Run the same `docker dso validate` check on every pull request with the
[DSO Validate action](docs/github-action.md) — a thin wrapper that
installs a signature-verified DSO release and runs `validate`, nothing
more:

```yaml
- uses: actions/checkout@v4

- uses: docker-secret-operator/dso/.github/actions/validate@vX.Y.Z
  with:
    version: vX.Y.Z
```

See [docs/github-action.md](docs/github-action.md) for inputs, version
pinning, and the release-signature verification model.

---

## How It Works

```
Secret Backend (AWS / Azure / Vault / Local)
    ↓ polling (watch interval with backoff) or signed webhook
DSO Agent detects secret change
    ↓
Acquire distributed lock (prevent concurrent rotation)
    ↓
Recreate container (restart) or start candidate (rolling)
    ↓
Health check candidate (if rolling)
    ↓
Swap container (restart / atomic swap)
    ↓
Optional: DSO TCP Proxy re-routes traffic to new container
    ↓
Stop old container
    ↓
Rollback on failure (auto-restore previous state)
```

**Result**: Secrets never written to host disk. Rolling rotation verifies candidate health before swap; restart strategy recreates container with updated env. Failed rotations attempt automatic rollback.

---

## Security Model

DSO offers two injection methods with different security trade-offs. Choose based on your threat model:

| Method | Syntax | Visible in `docker inspect`? | Visible in `/proc/<pid>/cmdline`? | Use when |
|--------|--------|------------------------------|-----------------------------------|----------|
| **File injection** | `dsofile://path` | No — written to tmpfs inside container via stdin | No — secret delivered via exec stdin, not cmdline args | Production; high-sensitivity secrets |
| **Env injection** | `dso://path` | **Yes** — env vars appear in `docker inspect` output | No | Development; lower-sensitivity config values |

> **Recommendation**: Use `dsofile://` for all production secrets. Reserve `dso://` (env injection) for development convenience where `docker inspect` access is controlled. DSO prints a warning at startup when env injection is used so the exposure is explicit.

### What DSO protects against

- Secrets written to host disk or Docker overlay layer
- Secrets in container image layers
- Secrets in compose files committed to source control

### What DSO does not protect against

- `docker inspect` output when using `dso://` env injection (by design — see table above)
- A compromised Docker daemon (DSO requires Docker socket access, which is equivalent to root)
- Host users with access to the container's `/proc` PID namespace

---

## Installation

### Prerequisites

- **Docker** 20.10+ with `docker compose`
- **Linux** (amd64, arm64) — macOS supported for local mode only
- **systemd** — required for Cloud/Agent mode
- **Non-root access** — add your user to the `dso` group after setup:
  ```bash
  sudo usermod -aG dso $USER
  # log out and back in to apply
  ```

### Install

```bash
# System-wide install (recommended for production)
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | sudo bash

# User install (local development only)
curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | bash

# Verify
docker dso version
docker dso doctor
```

See **[Getting Started Guide](docs/getting-started.md)** for detailed setup instructions.

---

## Configuration

Configuration lives at `/etc/dso/dso.yaml` (Cloud/Agent mode) or `./dso.yaml` (Local mode).  
Members of the `dso` group can read `/etc/dso/dso.yaml`; editing it requires `sudo` (the file holds credentials and is consumed by the root agent).

### Cloud Mode — AWS Example

```yaml
# /etc/dso/dso.yaml
version: v1.0.0
mode: agent

providers:
  aws:
    type: aws
    region: us-east-1
    auth:
      method: iam_role        # Uses EC2 instance role — no credentials in config
    retry:
      attempts: 3
      backoff: "1s"

agent:
  cache: true
  watch:
    mode: polling
    polling_interval: "30s"   # How often to check for secret changes
  rotation:
    enabled: true
    strategy: rolling         # Zero-downtime blue-green swap (default)
    health_check_timeout: "30s"

defaults:
  inject:
    type: env
  rotation:
    enabled: true
    strategy: rolling

secrets:
  - name: database_credentials
    provider: aws
    rotation:
      enabled: true
      strategy: rolling       # rolling | restart | signal | none
    targets:
      containers:
        - mysql               # Container name (matches dso.reloader label)
    mappings:
      MYSQL_ROOT_PASSWORD: prod/mysql/root_password
      MYSQL_PASSWORD: prod/mysql/app_password
```

### Cloud Mode — HashiCorp Vault Example

```yaml
version: v1.0.0
mode: agent

providers:
  vault:
    type: vault
    config:
      # HTTPS required for non-loopback hosts (http://127.0.0.1:8200 permitted for dev)
      address: https://vault.example.com:8200
      # Static token auth only. Put literal token here and keep file 0600/0640.
      token: REPLACE_WITH_VAULT_TOKEN
      mount: secret

agent:
  watch:
    polling_interval: "30s"

secrets:
  - name: app_secrets
    provider: vault
    mappings:
      DB_PASSWORD: secret/data/prod/database/password
      API_KEY: secret/data/prod/api/key
```

### Local Mode

```yaml
# ./dso.yaml
version: v1.0.0
mode: local

providers:
  local:
    type: local
    vault_file: ~/.dso/vault.enc
    master_key_file: ~/.dso/master.key

secrets: {}
```

See **[Configuration Reference](docs/configuration.md)** for all options.

---

## Docker Compose Integration

Label your containers so DSO knows which ones to manage:

```yaml
# docker-compose.yaml
services:
  mysql:
    image: mysql:8
    labels:
      dso.reloader: "true"                  # DSO will manage this container
      dso.secrets: "database_credentials"   # Which secret to inject
      dso.update.strategy: "rolling"        # Zero-downtime swap (default)
      dso.host_ports: "3306:3306"           # DSO TCP Proxy owns this port binding
    environment:
      MYSQL_ROOT_PASSWORD: ""               # Injected at runtime by DSO
      MYSQL_PASSWORD: ""
    expose:
      - "3306"                              # Expose internally; DSO proxy handles host binding

  app:
    image: myapp:latest
    labels:
      dso.reloader: "true"
      dso.secrets: "database_credentials"
      dso.update.strategy: "rolling"
    environment:
      DB_PASSWORD: ""                       # Injected at runtime by DSO
```

Start with:
```bash
docker dso compose up    # Injects DSO labels and starts containers
```

---

## Non-Root Access

After running `docker dso setup`, all DSO directories and the agent socket are group-owned by `dso`:

| Path | Permissions | Notes |
|------|------------|-------|
| `/etc/dso/` | `0750 root:dso` | Group members can list and read; only root can write |
| `/etc/dso/dso.yaml` | `0640 root:dso` | Group members can read; only root can edit |
| `/run/dso/dso.sock` | `0660 root:dso` | Group members can connect to agent |

Add your user to the `dso` group once and all DSO commands work without `sudo`:

```bash
sudo usermod -aG dso $USER
newgrp dso                   # Apply immediately without logout

# These now work without sudo:
docker dso watch
docker dso status
docker dso compose up

# These still require sudo (system-level operations):
sudo vi /etc/dso/dso.yaml
sudo docker dso system enable
sudo systemctl restart dso-agent
```

---

## Architecture Overview

```
Secret Backends (AWS / Azure / Vault / Local)
                ↓  polling / webhooks
        DSO Agent Process  (systemd: dso-agent.service)
    ┌──────────────────────────────────┐
    │  Trigger Engine  (polling loop)  │
    │  Reloader Controller             │
    │  TCP Proxy Manager               │
    │  State Tracker + Lock Manager    │
    │  Provider Plugin System          │
    │  Crash Recovery                  │
    └──────────────────────────────────┘
         │              │              │
    IPC Socket     REST API      Docker Plugin Socket
  /run/dso/dso.sock  :8471      /run/docker/plugins/dso.sock
         │
    Docker Host Containers
```

**Ports & Sockets**:

| Endpoint | Default | Purpose |
|----------|---------|---------|
| `127.0.0.1:8471` | TCP | REST API — health, metrics, events, webhook |
| `/run/dso/dso.sock` | Unix | IPC — CLI→agent communication |
| `/run/docker/plugins/dso.sock` | Unix | Docker V2 secret driver plugin |
| Dynamic (e.g. `3306`) | TCP | DSO TCP Proxy — owns container host port bindings |

**Design principles**:
- Single agent per Docker host
- Timer-based adaptive polling (backs off up to 4× when no changes detected)
- Blue-green rolling rotation with atomic container swap
- Local state persistence for crash recovery
- Plugin-based provider system (separate binaries per provider)

See **[Architecture Guide](docs/architecture.md)** for details.

---

## Operations

### Monitor Status

```bash
# Real-time status
docker dso status

# Watch metrics continuously
docker dso status --watch

# JSON output for scripting
docker dso status --json
```

### Watch Rotations Live

```bash
# Live event stream (Docker events + DSO rotation events)
docker dso watch

# With raw event payloads
docker dso watch --debug
```

### View Logs

```bash
# Follow agent logs (via journald)
docker dso system logs -f

# View errors only
docker dso system logs -p err

# Last hour
docker dso system logs --since 1h

# Via REST API (when journald unavailable)
docker dso system logs --api --api-addr http://localhost:8471
```

### Health Check & Repair

```bash
# Quick health check — pass/warn/fail for every diagnostic category
docker dso doctor

# Full diagnostics — all 17+ checks with root cause and recovery steps
docker dso doctor --level full

# Machine-readable output for scripts and CI
docker dso doctor --json

# Preview what the repair engine would fix (no changes applied)
docker dso repair --dry-run

# Apply repairs — safe fixes are automatic; moderate/destructive ones prompt for confirmation
docker dso repair

# REST health endpoint
curl http://localhost:8471/health

# Validate config
docker dso config validate
```

### Service Management

```bash
# Start / stop / restart
sudo systemctl start dso-agent
sudo systemctl stop dso-agent
sudo systemctl restart dso-agent

# Enable / disable autostart
sudo docker dso system enable
sudo docker dso system disable

# View service status
sudo docker dso system status
```

See **[Operational Guide](docs/operational-guide.md)** for day-2 operations, monitoring, and recovery procedures.

---

## Rotation Strategies

| Strategy | Behaviour | Use Case |
|----------|-----------|---------|
| `restart` | Stop old container, start new container with updated env. Brief downtime. | **Default** — simple, deterministic container recreation |
| `rolling` | Candidate container starts beside original, health-checked, then replaces it. Requires proxy or non-published ports. | Production workloads where port proxying is configured |
| `signal` | Send reload signal (e.g. SIGHUP) to running container (no restart). | Applications that support configuration reload |
| `none` | Update secret cache only, no container action. | Manual rotation workflows |

Configure per-secret or globally in `dso.yaml`:

```yaml
defaults:
  rotation:
    strategy: restart           # applies to all secrets unless overridden

secrets:
  - name: api_keys
    rotation:
      strategy: signal          # override for this secret only
```

Or per-container via label:

```yaml
labels:
  dso.update.strategy: "rolling"
```

---

## Limitations

DSO is optimized for **single-host Docker Compose environments**:

| Limit | Details |
|-------|---------|
| **Scope** | Single Docker host per agent (no multi-host coordination) |
| **State** | Local persistence only (no distributed consensus) |
| **Locking** | File-based locking (scales to ~100s of secrets) |
| **Recovery** | Some edge cases require manual operator recovery (documented) |
| **Isolation** | Assumes Docker daemon is trusted and secure |

**Not recommended for**: Kubernetes (use ExternalSecrets Operator), multi-host setups, 1000+ secrets per agent, multi-tenant strict isolation.

---

## Security Model

**Core principle**: Plaintext secrets never touch the host filesystem — fully
true in **Cloud Mode**. **Local Mode** briefly writes the resolved compose
file (containing plaintext secret values) to a `0600` temp file in `/tmp` for
the duration of `docker compose up`; see
[Secret Lifecycle → Local Mode](SECURITY.md#local-mode-developmentci) in
SECURITY.md for the exact guarantee and cleanup behavior.

- Cloud Mode: secrets held only in process memory and container tmpfs, never written to a host file
- Local Mode: secrets held in process memory, with a brief `0600` temp-file window during `docker compose up`
- AES-256-GCM encryption for local vault
- Log redaction (secrets never appear in logs)
- File injection invisible to `docker inspect`
- Agent IPC socket restricted to `root:dso` group (`0660`)
- Docker plugin socket restricted to root only (`0600`)
- Automatic cleanup on container stop/restart

See **[Security Model](SECURITY.md)** for detailed threat analysis and guarantees.

---

## Examples

Working examples for common providers:

- **Local Development** — [examples/](examples/)
- **AWS Secrets Manager** — [examples/aws-compose/](examples/aws-compose/)
- **Azure Key Vault** — [examples/azure-compose/](examples/azure-compose/)
- **HashiCorp Vault** — [examples/hashicorp-vault/](examples/hashicorp-vault/)
- **Huawei Cloud KMS** — [examples/huawei-compose/](examples/huawei-compose/)

---

## Documentation

| Document | Purpose |
|----------|---------|
| **[Getting Started](docs/getting-started.md)** | Installation & first deployment |
| **[CLI Reference](docs/cli.md)** | Complete command reference |
| **[Configuration](docs/configuration.md)** | YAML schema & all options |
| **[Providers](docs/providers.md)** | Provider-specific setup guides |
| **[Smart Polling](docs/SMART_POLLING.md)** | Adaptive polling interval component and its current implementation status |
| **[Event-Driven Rotation](docs/EVENT_DRIVEN_ROTATION.md)** | Two-tier triggering, event batching, deduplication, real-world scenarios |
| **[Architecture](docs/architecture.md)** | System design & internals |
| **[Operational Guide](docs/operational-guide.md)** | Day-2 operations & monitoring |
| **[Recovery Procedures](docs/RECOVERY_PROCEDURES.md)** | Failure recovery & troubleshooting |
| **[Security Model](SECURITY.md)** | Threat analysis & guarantees |
| **[Persistence Model](docs/PERSISTENCE_MODEL.md)** | What data DSO persists |
| **[GitHub Action](docs/github-action.md)** | CI validation via `docker dso validate`, version pinning, security model |
| **[Notifications](docs/notifications.md)** | Rotation/recovery event webhooks, payload, delivery semantics, security model |
| **[Web UI](docs/webui.md)** | Optional browser dashboard: enabling it, pages, authentication, security model |

---

## Support & Contributing

- **Issues**: [Report bugs](https://github.com/docker-secret-operator/dso/issues)
- **Discussions**: [Community Q&A](https://github.com/docker-secret-operator/dso/discussions)
- **Security**: umairmd385@gmail.com
- **Contributing**: [CONTRIBUTING.md](CONTRIBUTING.md)

---

## License

DSO is licensed under the **[Apache 2.0](LICENSE)**.

---

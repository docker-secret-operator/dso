# Web UI

DSO's agent can optionally serve a small browser dashboard alongside its
REST API. It is a **read-mostly client of the existing DSO backend** —
login, dashboard, events, secrets (metadata), containers, audit, drift,
integrations, and configuration are all read-only views — not a second
backend, not a second authentication system, and not a replacement for
`DSO_AUTH_TOKEN`.

It does support exactly three write operations, each a thin entry point
into existing backend functionality (see [Write operations](#write-operations)
below): triggering a manual secret rotation, sending a test notification,
and revoking the operator's other sessions. It does not support creating,
editing, or viewing secrets; editing provider configuration; redeploying
Compose workloads; restarting arbitrary containers; rolling back a
rotation; or any other mutation beyond those three.

## Enabling it

Disabled by default — an existing deployment never starts serving a web UI
(or listening on a new address) just because a new DSO version was
installed.

### The quick way: `docker dso ui`

The dashboard is served by the DSO **agent** (the `dso-agent` systemd service), so
this applies to agent mode. After `docker dso setup` has installed the agent:

```bash
docker dso ui           # concise, read-only: is it enabled? serving? what next?
docker dso ui enable    # enable it and create the operator login
docker dso ui status    # detailed, read-only evidence behind those answers
docker dso ui disable   # turn it off again
```

`docker dso ui enable`:

1. checks that the environment can serve the dashboard (it stops with an explanation in
   local mode, in a container, or without systemd) and that this `dso` binary embeds it;
2. reads and validates the effective configuration (`/etc/dso/dso.yaml` by default) and
   refuses to touch one that is invalid or has a structure it cannot edit with certainty;
3. adds or updates **only** the `webui:` section. Comments, key order, quoting and every
   other setting are preserved byte for byte, and an existing username or password hash
   is never changed unless you ask (`--reset-password`);
4. backs the file up (`dso.yaml.bak-<UTC timestamp>`, mode 0600), writes the new version
   atomically with the original owner, group and permissions, and verifies the result;
5. tells you whether the agent must be restarted and, only with your consent, restarts it;
6. re-checks the dashboard and prints its URL **only once it is actually answering**.
   Writing the configuration is never reported as "available".

Running it again changes nothing.

#### Credentials

When the configuration has no password hash, a random 28-character password is generated
(bcrypt cost 12) and **shown once, on your controlling terminal only** — never on standard
output, in a log, in an argument or in the environment. The configuration stores only the
bcrypt hash. Store the password in a password manager when it is shown; a terminal
recording or your scrollback can capture it.

* No terminal (a cron job, CI, `setsid`)? A password is never generated and discarded;
  supply one instead. There is deliberately no `--password` argument and no password
  environment variable, so a password cannot end up in shell history or the process list.
  * `--password-stdin` reads a pipe (`printf %s "$PW" | docker dso ui enable --password-stdin`).
    If standard input is a **terminal**, the password is read with echo disabled and must be
    typed twice; it is never read through an echoing path.
  * `--password-file <path>` must be a regular file, opened without following symlinks, that
    is owned by you or by root and has **no group or other permissions** (`chmod 600`;
    `0600` and `0400` are accepted, `0640` is not). When root runs the command through
    `sudo`, the invoking user's own file is accepted too. Anything else is refused before
    the file is read.
* Forgot it, or want a new one: `docker dso ui enable --reset-password`. Replacing
  credentials is always explicit. After the restart the old password stops working and all
  sessions end.
* The username defaults to `operator`; an existing username is kept.

#### Privileges and the restart

`/etc/dso/dso.yaml` is owned by root and the `dso` group. When changing it needs root,
`docker dso ui enable` can re-run itself with `sudo`, but only if it can establish that root
would be running code nobody else could have altered: the `dso` executable (after resolving
every symlink) and every directory above it must be owned by root and not writable by
group, others, or you, and `sudo` is taken from a fixed absolute path (`/usr/bin/sudo`,
`/usr/local/bin/sudo`, `/bin/sudo`, `/usr/sbin/sudo`) that passes the same check, never
from `PATH`. If that cannot be shown (for example a per-user install under `~/.local/bin`),
nothing is offered and you are given the exact `sudo docker dso …` command to run yourself.

> **Group-writable `/usr/local` (for example Debian and Ubuntu).** Some distributions
> install `/usr/local` as `root:staff` with mode `2775`, which is writable by a group. A
> `dso` installed under `/usr/local/bin` then fails the rule above, because a member of
> that group could replace what root would run. Automatic elevation is refused and the
> printed manual command is shown instead. This is an intentional security refusal, not a
> sign that the installation is damaged, and the check is not relaxed for such
> directories. Either run the printed `sudo docker dso …` command yourself, or install
> `dso` where it and every directory above it are root-owned and not group- or
> world-writable (for example `/usr/bin`).

When it is offered, you are asked first (the default is no, and no flag answers for you).
The re-run is given the config path explicitly (`--config <absolute path>`), a minimal
environment, and no secret: it generates and shows its own credentials. Without a terminal
the command is printed instead. Nothing escalates silently.

The agent reads its configuration only when it starts, so a **running agent must be
restarted** to pick the change up. You are asked first, because a restart briefly
interrupts managed traffic through DSO's in-process proxy and ends all dashboard sessions.
It uses the existing `docker dso system restart` and touches no other service.

| Option | Meaning |
|---|---|
| `--restart` | Authorise the agent restart without asking. The only non-interactive way to restart; nothing else implies it |
| `--no-restart` | Write the configuration but do not restart; apply later with `sudo docker dso system restart` |
| `--reset-password` | Replace existing credentials with a new password |
| `--password-stdin`, `--password-file` | Provide the password instead of generating one |

Without `--restart` or `--no-restart`, an interactive run asks (default no) and a
non-interactive run does not restart and prints the command to run.

A **stopped** agent is never started: the configuration is enabled and you are told to
start the agent yourself, after which `docker dso ui status` shows the result.

#### Disabling

`docker dso ui disable` sets `webui.enabled: false` and keeps the username, password hash
and all other settings (`--purge-credentials` also removes the stored username and hash,
after confirmation). The same backup and atomic replacement apply. A running agent keeps
serving the dashboard until it is restarted, and you are asked before that restart. The
agent itself is never stopped.

The two decisions are independent: `--yes` confirms the credential purge only and never
authorises a restart; `--restart` authorises the restart only. For example
`docker dso ui disable --purge-credentials --yes --no-restart` works in a script, and
`--yes` on its own never restarts anything.

#### Reaching it, and what is not supported

The dashboard listens on loopback (`127.0.0.1:8471`) and stays there; `docker dso ui`
never binds it to a public interface. For a remote server use an SSH tunnel, then open the
local address:

```bash
ssh -L 8471:127.0.0.1:8471 user@host
# then browse to http://127.0.0.1:8471/
```

* **Local mode** (`docker dso setup --mode local`, `docker dso up`) does not run the
  agent, so it has **no dashboard**. `docker dso ui` says so and points to agent mode.
* **The Docker image** does not provide the dashboard today; run the agent on a Linux host
  with systemd.
* macOS has no systemd agent service; the commands report that instead of guessing.

Discovery only ever talks to the local agent: `--api-addr` must be a loopback IP address
(`127.0.0.1` or `::1`) with a port; names (including `localhost`), remote hosts and unusual
forms are rejected before any network request, and no credentials are sent.

`docker dso ui` and `docker dso ui status` recognise the agent and the dashboard by plain
requests to `/health` and `/login`. That shows an endpoint *responds like* DSO; it is a
convenience check, not proof of the identity of the process behind it.

#### Configurations `docker dso ui enable` will not edit

It refuses, and leaves the file untouched, when it cannot change the file with certainty:
a top-level YAML merge key (`<<`) or alias (`*name`) (they can supply `webui` settings that an
added block would silently override), a `webui` section written in flow style, with anchors,
aliases, tags or multi-line values, a file with more than one YAML document, or one that does
not validate. Edit those by hand (below). The files `docker dso ui enable` writes are replaced
whole with their original owner, group and mode; extended attributes and POSIX ACLs are not
carried over, and a configuration that is a hard link has that link replaced.

If the final directory sync fails after the file has been replaced and verified, the command
says so (the new configuration is in place, durability unconfirmed), still shows a generated
password, and never reports the file as unchanged.

### Manual configuration

The same result can be configured by hand. Add (or edit) this section of
`dso.yaml`, then restart the agent with `sudo docker dso system restart`:

```yaml
webui:
  enabled: true
  username: operator
  password_hash: "$2a$12$..."   # bcrypt hash; generate with `htpasswd -bnBC 12 "" '<password>' | tr -d ':\n'`
  session_idle_timeout: 30m     # optional, defaults to 30m
```

Once enabled, the UI is served from the same listener as the REST API
(`--api-addr`, default `127.0.0.1:8471`) — there is no separate port to
open or expose. If `listen_address` is set to something other than empty,
that field is currently accepted but not wired to a second listener; leave
it unset.

Open `http://<api-addr>/` in a browser and log in with the configured
operator credential.

> **Development note (unreleased):** WebUI login requires a durably recorded authorization. It answers `503`
> `{"error":"authentication_unavailable"}` for every password while the agent's audit writer cannot provide one,
> including on any audit ledger without schema v2, whose production activation is not yet authorized.

## Pages

| Page | What it shows | Write action |
|---|---|---|
| `/login` | Operator login | — |
| `/dashboard` | Agent health, secret count, webhook capability flag | — |
| `/secrets` | Secret metadata (name, provider, status, injection type, rotation flag) — **never plaintext** | **Trigger rotation** (see below) |
| `/containers` | Container status (name, image, health, strategy, secret count) | — |
| `/events` | Recent rotation/recovery events + a live feed over `/api/events/ws` | — |
| `/audit` | Audit log | — |
| `/drift` | Config-vs-runtime drift status (diagnostic only) | — |
| `/integrations` | Configured notification integrations | **Send test notification** (see below) |
| `/users` | Access & Authentication: enforced session policy, active sessions (browser-reported User-Agent and login address, server-computed expiry), WebUI cookie vs API-token authentication (token never shown), recent authentication events from the audit trail | **Sign out one or all other sessions**, **sign out this session** (see below) |
| `/alerts` | Current alerts (auto-resolve when the underlying condition clears; no manual acknowledge) | — |
| `/analytics` | Rotation/health metrics | — |
| `/configuration` | Read-only view of `/api/config/raw` (redacted — secret names and provider names only) | — |
| `/logs` | Log tail (same underlying event store as `/events`) | — |
| `/settings` | Connection/auth status | — |

Every page above other than the three write actions is read-only: it
displays data DSO already tracks and cannot mutate agent, secret,
provider, or container state.

Deliberately not shipped: anything requiring functionality DSO doesn't
have today (autonomy, forecasting, correlation, scheduling, plugins,
policy engines, drift *reconciliation*, full multi-user/RBAC account
management). Specifically out of scope for the web UI: creating or
editing secrets, revealing plaintext secret values, changing provider
configuration, applying or redeploying Compose workloads, restarting an
arbitrary container, rolling back a rotation, changing rotation strategy,
changing `owner_id` or adopting ownerless containers, managing Compose
projects, and acknowledging/resolving alerts. A container/secret
discovery UI is also deferred — it doesn't correspond to any existing
backend feature.

## Write operations

The web UI's three write actions are thin, audited entry points into
functionality that already exists independently of the UI (the same
underlying mechanisms the CLI and REST API already use) — the UI does
not implement a second copy of any of this logic.

- **Manual secret rotation** — `POST /api/secrets/{name}/rotate`, exposed
  from the `/secrets` page. Triggering it calls the same rotation
  machinery used by scheduled/automatic rotation. The request is
  asynchronous: the POST response only confirms the request was
  accepted, not that rotation succeeded. The page's displayed status
  (in progress / succeeded / failed) reflects the real
  `rotation_succeeded`/`rotation_failed` event delivered over the
  existing `/api/events/ws` stream, not a fabricated timer. This action
  never exposes, returns, or logs the secret's value — only its name and
  the rotation outcome.

  Rotation only ever runs through the agent's managed rotation engine
  (operation guard, rotation journal, applied-version ledger, audit
  attribution, delivery verification). If the engine is not available
  the endpoint **fails closed**: after authentication, the Origin/CSRF
  check and input validation it answers `503 Service Unavailable` with
  `{"error":"rotation_engine_unavailable","message":"..."}` and starts
  nothing. There is no alternate engine-less rotation path. Other
  refusals: `404` unknown secret or no managed container uses it, `409`
  another rotation of the secret is in progress.
- **Test notification** — `POST /api/integrations/notifications/test`,
  exposed from the `/integrations` page. Sends one real, synthetic test
  event through your already-configured notification destination(s), so
  you can confirm delivery is working. It does not let you add, edit, or
  remove a notification destination from the UI — that remains a
  `dso.yaml` configuration change.
- **Revoke other sessions** — `POST /api/sessions/revoke-others`, exposed
  from the `/users` page. Invalidates every session for the single
  configured operator identity other than the current one. This is
  session housekeeping, not user/RBAC administration — there is still
  only one operator identity (see Authentication below).

Every write action is logged to the audit trail (`manual_rotation_triggered`,
`test_notification_sent`) with the actor, target name, and outcome — never
a secret value or credential.

## Authentication

The web UI uses a separate, minimal session layer from the token that
protects the REST API for non-browser consumers:

- **Model**: a single configured operator identity (`username` +
  `password_hash`), not a multi-user account system. There is no
  database — sessions live in memory and are lost on agent restart
  (operators simply log in again).
- **Login**: `POST /api/auth/login` with `{"username", "password"}`.
  On success, the response body is `{"status":"ok"}` — the session token
  is **never** returned in the body. It is only ever set via
  `Set-Cookie`, `HttpOnly` + `SameSite=Strict`, plus `Secure` whenever the listener is not
  loopback (`webui.cookie_secure`: `auto` by default, `always` or `never`). The browser
  never has JavaScript-visible access to it, and it is never written to
  `localStorage`/`sessionStorage`.
- **Session check**: `GET /api/auth/session` returns `200` if the cookie
  is valid, `401` otherwise. No user-profile data is exposed beyond that.
- **Logout**: `POST /api/auth/logout` invalidates the session and clears
  the cookie.
- **Idle expiry**: sessions expire after `session_idle_timeout` of
  inactivity (default 30m).
- **Both auth mechanisms coexist.** `/api/secrets*`, `/api/events`,
  `/api/events/ws`, `/api/discovery`, `/api/config/raw` all accept
  *either* a valid `DSO_AUTH_TOKEN` bearer token *or* a valid session
  cookie — enabling the web UI does not weaken or replace the existing
  token-based protection for scripted/API consumers.
- **WebSocket auth**: `/api/events/ws` is gated by the same check during
  the upgrade handshake; an invalid or missing session is rejected before
  the connection is established.

## Security model

- Secret plaintext is structurally unreachable from the web UI: the
  backend's `/api/secrets` handler has no plaintext field to return, and
  the frontend has no code path that would render one even if a
  malformed response contained it.
- `/api/config/raw` never returns provider configuration verbatim — only
  secret names, their provider, and the list of configured provider
  *names*. It requires a valid session (or bearer token) like every other
  protected route; in this single-operator model, "authenticated" and
  "authorized" are the same check.
- No config data is ever logged to the browser console, sent to any
  analytics, encoded into a URL, or persisted to `localStorage`/
  `sessionStorage`.
- The static frontend assets are embedded into the DSO binary at build
  time (`go:embed`) — there is no Node.js runtime dependency in
  production, no separate frontend process or container, and no
  server-side Next.js API routes.

## Development

The frontend lives under `web/` (Next.js 14, App Router, static export).
`web/next.config.js` sets `output: 'export'`, so there is no
`next start`/`next dev` server involved in production — the Go binary
embeds a static export and serves it directly.

### Source → build → embed

1. Edit the frontend under `web/`.
2. Regenerate the embedded assets: `make webui-build` (this runs
   `scripts/build-webui.sh`, which does a deterministic `npm ci` +
   `npm run build` in `web/` and copies the static export output from
   `web/out/` into `internal/webui/assets/`, which
   `internal/webui/embed.go` embeds via `//go:embed assets/*`).
3. Commit the resulting diff in `internal/webui/assets/` together with
   your `web/` source change.

Do not hand-edit files under `internal/webui/assets/` or copy `web/out/`
into it manually — always go through `make webui-build` so the two stay
byte-for-byte reproducible from the same source.

CI (`.github/workflows/ci.yml`, `webui` job) reruns `scripts/build-webui.sh`
on every push/PR and fails the build if the regenerated
`internal/webui/assets/` differs from what's committed, so a stale or
hand-edited build cannot merge unnoticed. `scripts/build-release.sh` runs
the same script before packaging a release, so a release build never
trusts whatever happens to be checked in.

**Development builds with audit enforcement:** signal rotation and some standalone-container restart rotations are restored; rolling and Compose rotation,
manual file and environment injection and the CLI-local vault commands are denied. Secret retrieval and rotation need an
audit ledger that production builds cannot yet activate. Do not deploy these builds.

Audit-enforced builds currently restore signal, standalone restart (including gated originals), rolling rotation
and gated re-delivery; multi-secret containers are supported. Compose-based rotation is still refused.

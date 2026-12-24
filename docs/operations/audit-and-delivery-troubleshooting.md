# Troubleshooting: audit file and secret delivery

Read-only first steps. None of the commands below changes agent state.

## 1. Is the durable audit file working?

| Question | How to check |
|---|---|
| Is a durable file active? | Web UI Audit page note, or `GET /api/audit/status` (`durable_enabled`, `write_failures`). This does not verify the chain. |
| Is the chain consistent? | `dso audit verify` (add `--json` for a stable document; `--file PATH` to check a copy). |
| Get a copy for review | `dso audit export` (stdout) or `--output FILE` (new file, mode 0600, never overwritten). It verifies the whole chain first and writes nothing on exit 10 or 11. Same format as `GET /api/audit/export`. |
| Is it in a healthy state on the host? | `dso doctor` check `DSO-DOCTOR-032` (agent mode; run as root or the agent user so the file can be read). |
| Can I get the records? | `GET /api/audit/export` (verified NDJSON). It answers 503 if the file is not active and 500, with no content, if the chain fails. |

The Web UI table browses only the bounded in-memory runtime event log. It does not browse individual durable ledger records. The supported Web UI operation for the durable ledger is whole-file verification and verified NDJSON export; inspect exported records with a local NDJSON viewer or command-line tools. The `0600` mode applies to the durable audit file and to a new file created by `dso audit export --output FILE`; it does not describe or constrain the browser's downloaded file permissions.

The Audit page's integrity result describes the most recent verification request only: `0` means that check found no chain discrepancies, `1` means that check found an integrity failure, and `Unverified` means no result is available. It is not a historical count of failures.

`dso audit verify` exit status: `0` verified, `10` integrity failure, `11` verification unavailable (missing, unreadable or non-regular file; not evidence of tampering), `1` any other failure.

### Symptoms

| Symptom | Likely cause | What to do |
|---|---|---|
| Audit page says no durable file is active | The agent could not open `/var/lib/dso/state/audit.jsonl` (permissions, a broken chain, or a full disk) | Read the agent log for "Durable audit file unavailable", fix the cause, restart the `dso-agent` service. Until then events are logged only. |
| `write_failures` or `dso_audit_durable_write_failures_total` is above 0 | Disk full, I/O error or fsync failure while appending | Free space or fix the device. Those events exist only in the log stream. Failed appends are rolled back, so the file stays verifiable. |
| `dso audit verify` exits 10 | A record was edited, reordered, removed mid-file, or the file was damaged | Keep the file as evidence, move it aside and restart the `dso-agent` service to start a new chain. Do not edit it. |
| `DSO-DOCTOR-032` WARN: mode accessible to group or other | The file was created or changed with loose permissions | `chmod 600` the file and restart; the agent refuses to open a file that group or other can access. |
| Doctor shows INFO "cannot be read as this user" | The file is 0600 and owned by the agent | Re-run doctor as root or the agent user. |

### What a "verified" result means

The chain is unkeyed and best effort. A verified file is internally consistent. It does not prove who wrote it, and it cannot show that the newest records were not deleted, that it was not replaced by an older valid copy, or that no event was lost while persistence was unavailable. The audit "user" for bearer-token callers is a credential fingerprint, not a verified person. See `docs/design/m3-control-plane-decisions.md`.

## 2. Secret delivery and rotation state

Existing read-only tools:

- `dso status`: running agent, pending rotations and ledger state.
- `dso doctor`: checks `DSO-DOCTOR-018` to `DSO-DOCTOR-024` cover rotations awaiting recovery, leftover rotation containers, proxy port conflicts, file-mode destination reachability, unmanaged containers and the applied-version ledger.
- Web UI Events, Logs and Containers pages for the live rotation event stream.
- `docs/RECOVERY_PROCEDURES.md` and `docs/operations/MANUAL-RECOVERY-RUNBOOK.md` for recovery steps.

Remember that a rotation request accepted over REST (HTTP 202) means it started, not that it succeeded; the outcome arrives as `rotation_succeeded` or `rotation_failed` events.

## 3. Modes, incidents and protective recovery

**Never delete, edit or replace `audit.lock`, the ledger, the state marker, an evidence file or the rotation journal to get past a refusal.** Preserve them; each refusal below exists because their state cannot be trusted automatically.

### 3.1 Read-only inspection (safe while the agent runs)

| Command | Shows |
|---|---|
| `dso audit status` | From the marker: initialized or not (fresh/adopted), schema version, last checkpoint, writer lifecycle, open incident, evidence file count. Not live writer health. |
| `dso audit incident` | Open incident (id, lifecycle, severity, reason) and the last acknowledgment. |
| `dso audit evidence` | Preserved torn-tail evidence files (names and sizes only; the limit is 32). |
| `dso audit verify` | Whether the hash chain verifies (exit 0 / 10 integrity failure / 11 unavailable). |
| `dso audit export [--output FILE]` | Verified NDJSON. Records are staged privately first: a failure writes nothing. |
| `dso recovery status` / `list` / `explain <id>` | Rotation journal summary, unresolved records, one record. Exit 20 blocked, 21 uninspectable, 22 not found. |

### 3.2 Healthy, degraded, broken and the agent mode

| Writer / mode | Meaning | What works |
|---|---|---|
| Healthy, ready | Writer healthy and eligible to authorize. | Everything the ledger schema permits. Per-operation secret, vault, delivery and rotation authorization additionally requires **schema v2** (3.9); on a v1 ledger these are refused with "the audit schema cannot carry a durable operation identity". |
| Degraded, or recovery required (`unresolved_incident`) | An incident exists (for example mandatory event loss or an unknown persistence outcome). | Status, recovery inspection, logout, session revocation, `dso recovery interrupt`. New authorizations are refused. |
| Restricted (`recorder_start_failed`, `writer_not_eligible`) | No eligible writer, but the ledger was opened safely. | Same list as above. Vault, `GetSecret`, `inject` and reconcile calls are refused. |
| Broken | Terminal for this process: every append is rejected (interference or failed rollback). | Investigate the storage and files, then restart; startup decides what is recoverable. |

The agent logs the mode and reason code at startup. The following reasons refuse to start at all (no restricted fallback):

| Reason | Action |
|---|---|
| `not_initialized` | New installation: `dso audit init --ledger <abs path> --confirm-new-installation`. Existing pre-marker ledger: inspect it, then `dso audit adopt` with `--expect-records`, `--expect-tip` and `--confirm-legacy-provenance` (root). Never initialize over a ledger you expected to exist. |
| `schema_activation_pending` | An activation was interrupted. See 3.9; the agent never completes it by itself. |
| `ownership_conflict` | Another process owns the ledger (an agent, or a local-mode `up`, `migrate` or `inject`). Find and stop it. Do not remove the lock file. |
| `ledger_missing`, `ledger_replaced`, `ledger_truncated`, `ledger_invalid` | Treat as a possible loss or tampering event. Preserve the whole state directory and escalate; nothing is recreated or adopted automatically. |
| `marker_invalid`, `unsafe_path`, `unrecoverable_incident`, `writer_open_failed` | Preserve the state directory; check ownership, modes (directory not group/other writable, files 0600) and storage; escalate. |

### 3.3 Failure situations

| Situation | Signal | Response |
|---|---|---|
| Recorder failure | `recorder_start_failed`, restricted mode | Check storage and logs, restart the agent. |
| Storage stall | `dso_audit_write_in_progress_seconds` rising; `dso_audit_verification_age_seconds` rising; authorizations time out | Fix the storage. A blocked write cannot be cancelled; shutdown may report pending and the next start require recovery. |
| Queue saturation | `dso_audit_queue_depth` near `dso_audit_queue_capacity`; `dso_audit_dropped_events` rising | Usually a stall or an event flood. Mandatory losses open an incident. |
| Mandatory event loss | `dso_audit_lost_events` or `dso_audit_rejected_events` above 0; open incident | The events cannot be reconstructed. Record the window, fix the cause, acknowledge (3.4). |
| Unknown persistence outcome | `dso_audit_unknown_events` above 0 | Check the ledger for the operation id. Do not assume it was, or was not, recorded or executed. |
| Torn tail at startup | New evidence file; the incomplete final line is removed after the evidence is durable | Review with `dso audit evidence`; keep the file. |
| Evidence quota exhausted (32 files) | Startup refuses with "torn-tail evidence could not be preserved; nothing was truncated" | Do not delete evidence on your own authority. Archive the whole state directory off-host and escalate to the owner; there is no automated rotation. Find why writes keep being torn. |
| Shutdown drain failure | "Audit shutdown is incomplete; the next start will require recovery"; `dso_audit_active_producers` stayed above 0 | Expect recovery-required on the next start; inspect the incident and the rotation journal. |

### 3.4 Acknowledging an incident

Stop the agent, then as root: `dso audit ack <incident-id> <lifecycle-id>` (both printed by `dso audit incident`). It takes the exclusive lock, so it fails while any writer runs. It repairs nothing, refuses wrong ids and is idempotent. No free-form reason is recorded.

### 3.5 Interrupting a rotation, recovery and unknown outcomes

`dso recovery interrupt <rotation-id>` (root or the agent user) is available in restricted mode.

**While the operation is executing**, the agent accepts a cancellation: the next step that would move it forward is refused before it starts. Nothing in flight is killed, no Docker call is cancelled and nothing is rolled back by the cancellation itself; the strategy handles the refused step conservatively and may restore what it changed. The command waits up to 20 seconds and reports one of: cancelled before any change (exit 0); cancelled after earlier steps (exit 20: inspect with `dso recovery explain`, then run `interrupt` again to apply the recovery engine); still in a step with unknown outcome (exit 20: check again, reconcile if it does not settle); or ended before the cancellation took effect. A step that already passed its start, including a restart's health verification followed by cleanup, completes. **Cancellation is never a confirmed rollback.**

**Supported interruption contract (owner decision OD-D47).** Cancellation is cooperative and bounded:

- Forward steps are refused at the established safe boundaries after a cancellation is accepted; cleanup and eligible protective rollback steps are never refused. Already-running external actions (a Docker call, a provider call) are not forcibly terminated.
- An operation can be interrupted only by its rotation ID, so **secret acquisition before an operation ID exists cannot be interrupted** and is outside this mechanism.
- A restart already in health verification may finish that verification and its cleanup before the operation settles; the command never reports such a wait as stopped. A rolling rotation in health verification is refused at its next forward step and the candidate is removed while the healthy original is preserved.
- An outcome that cannot be established is reported unresolved and needs reconciliation; it is never reported as a successful cancellation or rollback.
- Redelivery through the gate and local `up` are not part of the active-rotation registry and cannot be interrupted with this command.
- During agent shutdown a waiting request ends with a "shutting down" answer; the operation stays cancelled and the next start recovers it from the journal.
- Interruption is available in restricted mode and does not need durable audit persistence; reports it cannot write are counted as lost, and it never authorizes or delivers a secret.

**For a record without a worker** (inherited from an earlier process, or a settled cancellation) the same command applies the startup recovery engine to that one operation. It may restore the original container or recognize completion, never delivers a new secret, and preserves healthy workloads when ownership, provenance or the previous version cannot be established. A record the agent cannot show to have ended is left unchanged.

Exit 0 resolved; 20 unresolved; 22 no such record; 1 refused or agent unreachable.

- **Unknown delivery outcome** (`delivery_outcome`/`rotation_outcome` status `unknown`, or a vault or central write reported as not confirmed): do not retry blindly; inspect the container, `docker dso secret list <project>` or `dso central secret versions` first.
- **Manual reconciliation** (`dso_rotations_reconciliation_required` above 0, status `critical_error`): follow [MANUAL-RECOVERY-RUNBOOK.md](MANUAL-RECOVERY-RUNBOOK.md).

### 3.6 Emergency session revocation

`POST /api/sessions/emergency-revoke` (authenticated, same CSRF rules as other POSTs) removes every web session that exists at that moment, the caller's included, and does not depend on audit persistence. **It is not credential revocation or account suspension:** the long-lived bearer token (`DSO_AUTH_TOKEN`) and the operator password keep working, a later login succeeds, and no external credential is touched. If a credential may be compromised, change it and restart the agent as a separate step. DSO has a single operator identity; there is no per-user scope.

### 3.7 Returning to normal

All of: the cause is fixed; any incident is acknowledged offline; `dso audit verify` succeeds; the agent starts without a restricted or recovery warning; `dso_audit_state` is 0 and `dso_audit_incident_open` is 0; `dso recovery list` shows nothing blocking.

### 3.8 Metrics

Health (0/1): `dso_audit_healthy`, `dso_audit_recovery_required`, `dso_audit_critical_eligible`. Since process start: `dso_audit_lost_events`, `dso_audit_unknown_events`, `dso_audit_rejected_events`, `dso_audit_dropped_events`, `dso_audit_telemetry_dropped`, `dso_audit_authorization_failures_total`, `dso_audit_operation_outcomes_total{kind,outcome}`. Current: `dso_audit_state`, `dso_audit_incident_open`, `dso_audit_verification_age_seconds`, `dso_audit_queue_depth{queue}`, `dso_audit_queue_capacity{queue}`, `dso_audit_write_in_progress_seconds`, `dso_audit_active_producers`, `dso_audit_draining`, `dso_rotations_reconciliation_required` (omitted while the journal is busy persisting), `dso_audit_evidence_files` (counted at agent start), `dso_audit_evidence_files_limit`. The metrics endpoint is localhost-only by default; there is no off-host alerting in this release.

### 3.9 Schema v2 initialization and activation

> **Do not run this against a production or other real ledger until the release is qualified.** Production deployment is currently not approved.

Activation is one-way. Releases that do not understand schema v2 cannot use the ledger afterwards, and package-level downgrade protection does not exist yet. Take a copy of the whole state directory first. All commands are root-only and offline (stop the agent and any local-mode command).

| Case | Command |
|---|---|
| New installation | `dso audit init --ledger <abs path>/audit.jsonl --confirm-new-installation --schema-v2` |
| Existing initialized v1 ledger | `dso audit activate-v2 --ledger <abs path>/audit.jsonl --confirm-activation` |
| Interrupted activation | inspect with `dso audit status`, then add `--resume-pending` |

Activation is refused, with nothing changed, unless the chain verifies, the previous writer stopped cleanly (start and stop the agent once if needed), no incident is open (3.4) and there is no torn tail. Running it on an activated ledger changes nothing. `activation_uncertain` means the state may have changed: read `dso audit status`, fix the storage fault and reconcile with `--resume-pending`; do not repeat it blindly. Reconciliation may leave an open incident, which is then acknowledged as usual. If `init --schema-v2` fails after initialization, the ledger is a valid v1 ledger that authorizes nothing; finish it with `activate-v2`.

### 3.10 Commands beside a running agent

If the agent socket exists, `up` (local mode), `migrate` and `inject` act through the agent (root or the agent's user), use the agent's vault and Docker endpoint (`DOCKER_HOST` must be unset), and never fall back to standalone execution, whatever fails. Without a socket they take exclusive ownership of the ledger. A leftover socket file must be removed only after confirming no agent runs. A timed-out or interrupted request has an unknown outcome: check before retrying.

**Central stores.** With a running agent only `central secret get --reveal` and `central secret rollback` are served, with `--instance` naming a store in the agent's own configuration; paths and key flags are refused. Every other central mutation and all lifecycle commands are **offline-only** and refuse beside an agent socket; nothing falls back to standalone after a refusal. Configure on the agent:

```yaml
central:
  instances:
    main:
      database: /var/lib/dso/central/central.db   # absolute; must already be initialized
      key_provider: file                           # or passphrase (needs passphrase_file; never prompts)
      key_file: /etc/dso/central/root.key
```

The configuration file must be a regular file owned by root or the agent user and not writable by group or others, otherwise central stores are disabled. Only root or the agent user may call the two agent operations; restricted mode refuses them.

**First-time setup order.** 1. `dso audit init --schema-v2` (or initialize, then the explicit schema-v2 activation). 2. Check `dso audit status`. 3. Only then `dso central init` and administer the store. A missing, broken or unactivated ledger refuses every protected central operation; there is no bypass. Recovery from a lost ledger is not provided in this release.

**Authorization (OD-D49).** A durable per-operation authorization precedes: secret create, add-version, disable-version, delete, rollback and reveal; project and environment create, rename and delete (deletes require the object to be empty, so nothing cascades); init, migrate, adopt, backup and restore (not `restore --dry-run`). Listing commands (`project list`, `environment list`, `secret list`, `secret versions`, `audit verify`, `recovery-status`) only read. The store's own audit table is not a substitute.

**Lifecycle (OD-D50).** No ordinary command creates, migrates or adopts a store: an older schema or a missing key binding is refused and left unchanged.

| Command | Changes |
|---|---|
| `dso central init` | creates a new store; refuses an existing one |
| `dso central migrate` | upgrades the schema; first writes `<db>.pre-migration-v<N>-*.bak`, covered by the migration's authorization; adopts nothing |
| `dso central adopt` | binds a current-schema unbound store to a key that unwraps every project key; never overwrites a binding |
| `dso central backup` | writes a verified snapshot to a new file; works on older schemas; changes no source schema, binding or record (SQLite may still use its `-wal`/`-shm` files) and records only in the DSO ledger |
| `dso central restore` | replaces the store from a validated backup; refuses a store bound to another key without `--replace-unrelated` |

Order for an older store: `backup`, check the copy, `migrate`, then `adopt` if it has no binding. A failed or interrupted operation has an unknown outcome: inspect before retrying. A rollback reported with an unknown outcome may have been committed: list the versions first; it is never retried. Limits: only agent-configured instances are served; a value is disclosed only after authorization and only to the authenticated caller; Go gives no guarantee that plaintext is erased from memory.

**Local `up` delivery (OD-D51).** Before Compose runs, `up` establishes how many containers each service with `dsofile://` secrets should start with (`--scale`, else `deploy.replicas`, else `scale`, else 1). It refuses such a service if it uses `extends`, a profile, a non-replicated `deploy.mode`, or a non-literal count. After Compose returns it waits at most 30 seconds and succeeds only if each service has exactly that many containers and every one of them has a successful delivery. A failed, unknown or missing delivery, a missing container or an extra container fails the command; delivery is refused once a service runs more containers than approved. **Containers created, recreated or scaled after `up` exits receive nothing**, even beside a running agent: the agent does not hold this mapping. Run `up` again. Re-running `up` over containers that Compose does not restart also reports incomplete, because delivery happens at container start.

### 3.11 Compose-managed containers: container-scoped secret rotation

DSO rotates secrets in existing managed Compose containers by replacing each authorized container from its own inspected configuration, running the same image. This is not project reconciliation: Compose files are not read or applied, `docker compose` is not run, unrelated services, dependencies and orphans are untouched, and a later operator `docker compose up` may recreate containers.

**Supported consumption:** directly mapped environment variables and mapped secret files, each secret fully configured with distinct destinations. **Not supported:** anything derived from a value (connection strings, encoded or hashed copies, application-generated values). Rotation is refused when configuration or a mapping is missing or ambiguous, when the plaintext appears in another variable, a label or the command, when an anonymous volume would be lost, or when the container changed after inspection. Not finding the plaintext elsewhere does not prove no derived copy exists: DSO does not manage such copies and does not claim to detect encoded, hashed or application-derived copies.

Accepted limits (container-scoped rotation, OD-D43): Compose-file edits are never applied during a rotation; no unrelated service is recreated and no unrelated orphan is removed; the running image identity (image ID) is preserved; arbitrary transformed secret copies are unsupported. Compatibility with real Docker API versions and networks is Milestone 3 qualification and has not been run.

### 3.12 Resource limits

Verification stops with "exceeds the supported resource limit" beyond 131072 writer lifecycles (one per agent or local-command start); this is not tampering, but the agent will not start. Watch the lifecycle epoch in `dso audit status` and contact the maintainers well before the limit. Do not delete or reset ledger history to get past it; archival is not available in this release. Export refuses output above 1 GiB and writes nothing.

### 3.13 File ownership, permissions and their limits

DSO refuses unsafe files instead of repairing them. Check ownership and modes when you see these refusals:

| Object | Refused when | Fix |
|---|---|---|
| Vault master key, `vault.enc` | a symbolic link, not owned by the current user, or accessible to group or others | confirm nobody else read it, then `chmod 600` |
| Vault, audit and socket directories (and their parents) | owned by another non-root account, or writable by group or others | `chmod go-w`, or move the files |
| Database companions (`-wal`, `-shm`, `-journal`) and central lock | a link or special file, another owner, or writable by group or others | investigate before removing anything |
| Agent socket path | something other than a socket owned by root or the agent | remove it yourself after checking it |
| Provider plugin run with `DSO_PLUGIN_SKIP_HASH_VERIFY` | not owned by root or the daemon user, or the file or its directories writable by others | fix ownership and `chmod go-w`; do not skip verification |
| Agent configuration | owner is neither root nor the agent's user, or writable by everyone | `chown`, `chmod o-w` |

These checks do not protect against root or the account running DSO. Group-writable configuration is only warned about.

**Upgrading.** Check these before upgrading; each is now refused where it was accepted or silently repaired before.

- `/var/lib/dso` still `0770` from an older build: the agent and local secret commands refuse to run. Fix with
  `sudo docker dso repair permissions`.
- Vault: a `master.key` that is `0644` or a symbolic link, a symbolic-link `vault.enc`, a group-writable home or `~/.dso`,
  or running as root with another user's `HOME`.
- Agent socket in a shared directory (for example `/tmp/x.sock`) or in a group-writable directory.
- Agent configuration owned by an ordinary user while the agent runs as root, including bind mounts owned by a host user.
- User namespaces in which the host's root is not mapped (for example `unshare --map-root-user`, or bind mounts into
  rootless containers): a parent directory shown as owned by `nobody` cannot be verified and is refused.
- Systems with `umask 0002`: directories you created by hand are group-writable. Run `chmod g-w` on the DSO directory and
  any parent you own. DSO creates its own directories without group write and never changes existing ones.

**Known limitation: ledger identity between restarts.** The audit ledger is bound by device and inode number plus the
recorded checkpoint. While the agent runs, a replaced ledger is detected. After it stops, a filesystem may give a new file
the freed inode (ext4 does), and a replacement that agrees with the checkpoint is then accepted; records written after the
checkpoint could be lost unnoticed. This needs write access to the ledger directory. It is not cryptographic authenticity
or rollback detection, which remain open (G025).

### 3.14 External integrity enforcement (not qualified for production)

Signed checkpoints of the audit ledger are published to an object store. After activation, protected operations
(including web login) are refused unless that evidence is current within the limits you chose. Records written without
authorization, such as outcomes, are still written.

**Activate** (root, agent stopped, schema v2). Create the bucket with versioning and an Object Lock compliance default
retention. Give the writer put, get and list only. Run `docker dso audit integrity keygen`, record the public key away
from the host, then `docker dso audit integrity activate` with `--public-key`, `--policy`, both limits, the backend flags
and `--declare-independent-store`. Record the ledger id it prints. There is no deactivation. If it stops half way, run
the same command again.

**Policies.** `strict` also refuses until the store has been checked since the process started. `bounded` continues from
saved state within the limits. A restart or a clock set back does not renew the allowance.

**Verify from another machine** with `docker dso audit integrity verify`, using your recorded ledger id and public keys and a
separate reader credential. Alert on any non-zero status (20 stale, 21 missing, 22 conflict, 23 rollback, 24 invalid,
25 unavailable). An idle healthy agent publishes again at half the age limit.

**Violations are permanent here.** A missing, conflicting or unknown checkpoint, a rollback, or a checkpoint not signed by
a trusted key restricts the installation. No restart or command clears it. Preserve the store, the ledger and the state
directory and investigate. The same applies to a lost or compromised signing key: there is no recovery command, because
anything the compromised key signs cannot authorize its own replacement. Tell verifiers with `--revoked`.

**Rotate** a healthy key with `keygen` and `docker dso audit integrity rotate --new-public-key` (agent stopped).

**Limits.** Records after the newest checkpoint are unprotected. Root or the DSO account can restore local state and keys;
only the independent verifier and the store's retention limit that. Releases older than the audit state marker ignore
activation. No real object store has been qualified.

## 4. Verification status (owner decision OD-D48)

Five statuses are kept separate and none implies another: (1) Milestone 1 implementation completion; (2) local synthetic verification, run in the isolated runner; (3) hosted CI verification, **pending** until a separately authorized commit and push; (4) independent review, **not yet performed**; (5) production qualification, **not performed**; production deployment remains NO-GO.

## 5. Not covered

Real-Docker delivery qualification, live systemd behaviour and hosted CI have not been executed; this page describes what the code and its Docker-free tests establish.

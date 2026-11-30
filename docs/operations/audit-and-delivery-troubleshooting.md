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

## 3. Restricted mode, incidents and protective recovery (H2-D.5 / H2-E)

| Question | How to check |
|---|---|
| Is the agent running restricted? | Agent log on startup: "Durable audit is not fully healthy: the agent starts in a restricted capacity". `dso status` reports the mode. In this mode the IPC socket still answers status and recovery-inspection calls; it refuses `GetSecret`, `TriggerReconciliation`, `VaultGet`/`VaultSet` with "is not permitted while the agent is in restricted mode". Logout, session revocation and `dso recovery interrupt` (below) remain available. |
| Why did the agent refuse to start at all, rather than starting restricted? | Only two `ModeRestricted` reasons are allowed to start restricted: a failed recorder, or a not-yet-eligible writer. Every other reason -- another process already owns the ledger, the ledger was never initialized, or its state is corrupt/unverifiable/unsafe-path -- is a hard refusal with no restricted fallback, by design. Read the refusal reason in the log; it names which. |
| Is there an open incident? | `dso audit incident` (read-only, no lock; safe to run while the agent is up). It prints the incident id and lifecycle id if one is open, and the exact `dso audit ack <id> <lifecycle>` command to resolve it. |
| How do I acknowledge an incident? | `dso audit ack <incident-id> <lifecycle-id>` (shown by `dso audit incident`). This is root-only and OFFLINE: it takes the ledger's exclusive lock, so it fails while the agent is running. Stop the agent first. It never repairs or truncates anything, is idempotent, and refuses a wrong incident or lifecycle id rather than silently ignoring it. |
| An operation is stuck `in_progress` or `rollback_required` -- can I interrupt it without restarting the agent? | `dso recovery interrupt <rotation-id>` (the id shown by `dso recovery list`). Root-only, and the agent must be running (it dials the agent's IPC socket). It applies the SAME conservative recovery engine the agent runs automatically at startup, on demand, to just that one operation: it may restore the original container, recognize the operation as already complete, or -- if ownership, journal provenance or live routing cannot be positively established -- leave the record unchanged and report it `unresolved`. It never delivers a new secret value, and an unresolved result is never reported as a successful rollback. Exit 0 means resolved; exit 22 means found but unresolved (retry later, or fall back to the manual runbook below); exit 1 means it could not reach the agent or the id was invalid. |
| How do I tell an unresolved interrupt apart from a successful one? | `dso recovery interrupt`'s own exit code and printed `Resolved`/`Unresolved` line; also `dso recovery explain <id>` afterward to see the record's current state. Never infer success merely from the command returning 0 output -- check the explicit status. |
| Is export or verify going to exhaust memory on a very large ledger? | No: both `dso audit verify` and `dso audit export` stream the chain one record at a time (bounded per-record size, never the whole file in memory). `GET /api/audit/export` uses the same streaming path. |
| Are there metrics for any of this? | `dso_audit_healthy`, `dso_audit_recovery_required`, `dso_audit_critical_eligible` (gauges, 0/1), and `dso_audit_lost_events` / `dso_audit_unknown_events` / `dso_audit_rejected_events` / `dso_audit_dropped_events` / `dso_audit_telemetry_dropped` (monotonic counts since process start). None carries a secret value, a path, or an unbounded-cardinality label. |

If `dso recovery interrupt` reports `unresolved` and the operation still blocks new rotations after a retry, escalate to `docs/operations/MANUAL-RECOVERY-RUNBOOK.md`'s manual procedure -- interrupt is the fast path for the cases its engine can positively resolve, not a replacement for that runbook.

## 4. Not covered

Real-Docker delivery qualification, live systemd behaviour and hosted CI have not been executed; this page describes what the code and its Docker-free tests establish.

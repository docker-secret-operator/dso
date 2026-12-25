# Audit ledger multi-process writer: design and test plan (NOT IMPLEMENTED)

Status: design revision 3, owner decisions D1-D10 recorded in section 9. Design only; implementation needs separate authorization. Incident evidence:
`~/dso-audit-incident-20261123/` (read-only; do not modify). Attribution of the 20:19:45 overwrite stays unresolved.

## 1. Root cause (from `internal/audit/durable.go`, `internal/cli/agent.go`)
* `OpenDurable` opens `audit.jsonl` with `O_RDWR|O_CREATE` (no `O_APPEND`, no `O_NOFOLLOW`), verifies the whole chain, **truncates to the verified
  prefix**, seeks there, and keeps `seq`, `prev` (chain tip) and `off` only in process memory.
* `Append` writes at its own `off`; the sequence number and previous hash come from its memory. A `sync.Mutex` serializes goroutines of ONE process only.
* Any second process (or a long-lived one whose peers appended) therefore writes at a stale offset with a stale tip: it overwrites other
  writers' bytes (seen at seq 86/87), can duplicate sequence numbers, and forks the chain.
* The failure paths make it worse: the rollback after a failed write calls `Truncate(d.off)`, and `OpenDurable` truncates a "torn tail".
  With a second process active, either truncation can **delete another process's valid, acknowledged records**.
* No lock exists. The applied-version ledger (`internal/ledger/lock_unix.go`) already takes a process-lifetime `flock` and logs
  "locked by another process", and the agent **continued anyway** and still opened the audit sink (seen in all qualification agent logs).
  Durable audit is also deliberately "best effort": a failure to open it only logs an error (`startDurableAudit`).
* Readers (`ReadVerified`, the export, `ActivityReader`) take no lock and tolerate an unterminated tail; they assume append-only, single-writer.

## 2. Threat model
In scope: accidental concurrent agents (restart overlap, two units, a test run, a container sharing the state volume); crash mid-write; stale
lock artefacts; a local attacker who can race the state directory (swap `audit.jsonl` or the lock for a symlink); disk-full; readers during writes.
Out of scope: anyone with write access to the ledger can rebuild a valid unkeyed chain (already documented in `durable.go`; keyed chain is a
separate decision), whole-file replacement by an older valid copy, and network filesystems with unreliable `flock`.

## 3. Alternatives
| Option | Verdict |
|---|---|
| Exclusive advisory `flock` on a lock file + chain state recovered from the file under the lock | **Recommended.** Smallest change, same pattern as `internal/ledger` and the sqlite central lock; the kernel releases it on crash, so no stale locks. |
| `O_APPEND` + cross-process sequence allocation | Rejected on its own: the chain needs the previous record's hash, so a writer must read the tip and append atomically; that is a lock by another name. (Keep `O_APPEND` as defence in depth.) |
| Dedicated single-writer process/socket | Rejected: large architectural change (new daemon, IPC, auth) for a one-binary design. |
| Lock + persisted checkpoint (tip, offset) to skip the O(n) start-up scan | Optional later optimisation; not needed for correctness. |

## 4. Proposed architecture
1. **Writer ownership.** `OpenDurable` first opens `audit.lock` in the state directory (`O_CREATE|O_RDWR|O_NOFOLLOW`, mode 0600, must be a regular file owned by the
   process user), then `flock(LOCK_EX|LOCK_NB)`. Held for the sink's lifetime, released by `Close` or process exit. Failure returns a typed
   `ErrAuditLocked`. Factor the existing `ledger.lockDir` pattern into a small shared helper instead of a third copy.
2. **Only the owner may mutate.** Verification, torn-tail truncation and every append (including the failure rollback) happen strictly after the lock is
   held, so a truncate can never touch another process's data.
3. **Safe open.** Exact ordering for both the lock file and the ledger is in section 11.1. `O_APPEND` stays as defence in depth.
4. **State recovery.** Unchanged: the owner scans the chain from the file at start (O(n), streaming via `scanChain`) and continues from the verified tip.
5. **Failure policy (decided).** When durable audit is configured as an integrity requirement, a lock failure is **fatal at startup**: the agent exits with typed `ErrAuditLocked` and a diagnostic naming the state directory. It never continues without ownership and never downgrades silently. If best-effort audit remains a supported mode it must be a separate, explicit configuration value with machine-visible degraded status (`/api/audit/status` `owner:false` plus reason, `readyz` degraded, a dropped-event counter); that mode is out of scope here.
6. **Readers** remain lock-free; section 10 states exactly what they do and do not guarantee.
7. **Crash recovery.** Process death releases the flock. The next owner verifies the chain, truncates a torn unterminated tail (now safe), and continues the sequence.
   A lock file left on disk is harmless; the file's existence is never the lock.
8. **Errors and memory state.** A failed write rolls back and truncates only while owning the lock; if rollback fails the sink is marked broken (existing) and
   reports it; it never keeps appending from a stale in-memory tip.

## 5. Compatibility and migration
* No record format or hashing change; existing valid ledgers open as before. Single-process behaviour is unchanged.
* Behaviour change: a second `dso agent` on the same state directory now fails (or reports degraded) instead of silently corrupting the file.
* The damaged ledger is never auto-repaired. Recovery is a separate operator action: keep the damaged file as an immutable incident artefact (hash recorded), start a new
  ledger only after this fix ships, and make the break explicit (for example a first record naming the previous file's SHA-256 and last verified seq, or an operator-run
  `dso audit` command that does this). It must never present the new ledger as a continuation of the broken chain. The record shape for that incident marker
  is an open decision.
* NFS/SMB state directories are unsupported for the ledger (flock semantics); document and, where cheap, detect.

## 6. Failure behaviour summary
| Case | Behaviour |
|---|---|
| Two agents, same state dir | Second gets `ErrAuditLocked`; refuses to start (recommended) or reports degraded |
| Owner crashes | Kernel drops the lock; next owner recovers and continues the sequence |
| Torn/partial write | Never acknowledged; reader ignores; next owner truncates it |
| Stale lock file | Irrelevant (advisory lock, not file presence) |
| Lock or ledger is a symlink / wrong type / wrong owner | Refuse to open |
| Ledger swapped between open and lock | inode check fails; refuse |
| Permission error | Explicit error, no fallback |
| Disk full | Append fails, rollback under lock, sink marked broken or retried per policy; surfaced in status |
| Export/verify during writes | Lock-free; sees only complete, verified records |

## 7. Test plan (isolated temp directories only; never the real state dir)
Multi-process tests re-execute the test binary as helper processes (the `TestMain`/`GO_WANT_HELPER` pattern), sharing one temp state directory.
1. Two processes start against one ledger: exactly one acquires; the other returns `ErrAuditLocked` quickly.
2. Both attempt N concurrent appends: only the owner's succeed; afterwards the file verifies, seq is 1..N with no gaps or duplicates, no byte of an acknowledged record changed.
3. Owner is `SIGKILL`ed mid-append loop; a new process acquires, verifies, truncates only the torn tail, and continues with the next sequence number.
4. Release then restart: sequence continuity and chain linkage across three consecutive owners.
5. A competing process starting while the owner is mid-append never truncates or rewrites data (regression for the current truncate behaviour).
6. Failed-write rollback (injected `Write`/`Sync` error) removes only the unacknowledged bytes; later appends still verify.
7. Disk-full simulation (small tmpfs or injected `ENOSPC`): no partial record is reported valid; status reports the failure.
8. `audit.lock` and `audit.jsonl` as symlinks, directories, FIFOs, wrong owner, mode 0644: all refused.
9. Swap `audit.jsonl` (rename) between open and lock: detected and refused.
10. Concurrent `ReadVerified` / export / `ActivityReader` against a live writer: never an error from a complete record, never a partial record accepted; paginated reads never duplicate or skip.
11. Existing single-process tests and the bounded-endpoint tests pass unchanged.
12. Agent-level: second `dso agent` on a shared (temp) state directory exits non-zero (or reports degraded status per the chosen policy) and the first is unaffected.
13. `ActivityReader` integrity extras requested separately: tampered older record under the 5-minute window, same-size file replacement, bad-chain append, truncation during a read.

## 8. Outstanding risks
* Start-up cost is O(ledger size); acceptable now, checkpoints later.
* flock on unusual filesystems (NFS/SMB unsupported); containers sharing a volume across hosts remain unsupported.
* Does not address tamper-evidence limits of the unkeyed chain.
* Residual trust assumptions in section 11.4.
* Attribution of the original 20:19:45 overwrite stays unresolved; the design does not depend on it.

## 9. Decision log
| # | Decision | Status |
|---|---|---|
| D1 | Exclusive, non-blocking, process-lifetime `flock` on `audit.lock`; kernel releases it on exit | Accepted |
| D2 | Second agent fails startup with typed `ErrAuditLocked`; no silent continue, no silent downgrade (when durable audit is an integrity requirement) | Accepted |
| D3 | Best-effort audit, if kept as a product mode, is a separate explicit config with visible degraded status | Accepted in principle; the mode itself is not designed here |
| D4 | Lock before any ledger creation, truncation, rollback or append | Accepted |
| D5 | Readers lock-free; an unterminated tail is never a verified event; a transient partial tail is distinguished from corruption (section 10) | Accepted |
| D6 | Test-only state-directory override, not a production option; mount namespace is the fallback | Accepted (section 12) |
| D7 | A new ledger starts with an explicit genesis/incident record and a new chain identity (section 13) | Accepted in principle; schema unresolved |
| D8 | NFS/SMB state directories unsupported | Accepted |
| D9 | Recovery, ledger replacement and the genesis record are NOT part of this remediation | Accepted |
| Open | Exact genesis record schema, verifier treatment of the chain boundary, operator identity source | Needs a separate decision |
| Open | Whether `dso audit verify` / export must report multiple chain segments | Needs a separate decision |
| Open | Shape of the test-only override (build tag vs. internal constructor taking a directory) | Decide at implementation, within section 12 |
| D10 | `agent.audit.durable`, default `required`; see D10 below | Accepted |

### D10: Durable audit integrity requirement (accepted)
* Configuration key: `agent.audit.durable`. Default: `required`. An omitted key is equivalent to `required`.
* This remediation accepts only `required`. `best_effort` is not implemented and is rejected as an unknown value (configuration validation error) until its behaviour and
  degraded-status reporting exist. Unknown values fail configuration validation.
* When required, failure to acquire exclusive audit ownership (`ErrAuditLocked`), to verify the ledger, or to open the audit path safely is fatal to agent startup.
* `/readyz` reports `durable_audit` as required (today it is an optional item).
* A future `best_effort` mode needs its own design and implementation, explicit opt-in, and machine-visible degraded status; it is outside this remediation.

**Compatibility assessment.** No configuration key, flag or environment variable controls durable audit today. The agent currently tries to open the sink and, on failure, logs an error
and continues. The new key therefore reinterprets nothing; its default intentionally changes failure behaviour to enforce audit integrity.

**Operational dependency and sequencing.** The incident ledger on the development machine is corrupt and this remediation must never repair, truncate, rename or replace it. Deploying the
required-audit writer on a machine that uses that ledger would stop the agent from starting. Required order:
1. Record and approve the configuration decision (this entry).
2. Complete the writer remediation in isolated temporary directories only.
3. Independently review the implementation and test evidence.
4. Design and separately authorize the incident recovery procedure (genesis record semantics and the operator recovery command).
5. Review and authorize recovery of the real ledger as a distinct operation.
6. Only then qualify agent startup against the recovered state.

**Implementation status:** design decision only; no implementation authorized by this entry. Acceptance criteria added at review: `ActivityReader` tests must prove its exact documented guarantee
(including the five-minute full-verification window and same-size file replacement), and rollback (`Truncate`) must run only while the lock is held and the descriptor is confirmed to be the owned
ledger, with a failed rollback leaving the writer permanently broken and rejecting later appends.

## 10. Reader semantics
Readers (`ReadVerified`, export, `audit verify`, `ActivityReader`) take no lock and never write.
* **Guarantee:** every record a reader returns is newline-terminated and chain-verified from the start of the file (for `ActivityReader`, from the cached verified tip as documented).
* **Unterminated final line:** never returned as an event, whether or not it parses. It is a transient partial tail while a writer is mid-append, or a torn tail left by a crash.
* **Transient tail vs corruption:** a bad *final, unterminated* line is tolerated. A malformed, mis-linked or mis-hashed *terminated* line anywhere, or any change to a previously acknowledged
  record, is corruption and a hard `ErrChain`. Tests assert the two cases separately, and that a transient tail later completed by the writer is accepted on the next read.
* **Cannot guarantee:** a point-in-time snapshot across a concurrent append (a reader may legitimately miss a record being written), freshness, or detection of records rewritten by someone
  who rebuilds a valid chain. A reader's result means "verified through seq N", never "complete".

## 11. Startup ordering and file safety
### 11.1 Exact order in `OpenDurable` (state directory `D`, lock `D/audit.lock`, ledger `D/audit.jsonl`)
1. Create `D` (mode 0700) if missing; `lstat` it; require a real directory (not a symlink), owned by the process user or root, not group/other-writable. Refuse otherwise.
2. Open `audit.lock` with `O_CREAT|O_RDWR|O_NOFOLLOW|O_CLOEXEC`, mode 0600. `fstat`: regular file, link count 1, owned by the process user, no group/other permission bits. Refuse otherwise.
3. `flock(LOCK_EX|LOCK_NB)`. On EWOULDBLOCK return `ErrAuditLocked`. Nothing else has been touched: no create, no truncate.
4. Re-check the lock file: `lstat(audit.lock)` and `fstat(fd)` must have the same device+inode (replacement between open and lock). If not, release the lock and refuse.
5. Open the ledger with `O_RDWR|O_CREAT|O_NOFOLLOW|O_APPEND|O_CLOEXEC`, mode 0600 (creation is permitted only now, under the lock). `fstat`: regular file, link count 1, owner, mode.
6. `lstat(audit.jsonl)` and `fstat(fd)` must have the same device+inode; otherwise release the lock and refuse.
7. Stream-verify the chain from byte 0 (`scanChain`), recording the verified prefix length, tip hash and sequence.
8. If an unterminated tail exists, truncate to the verified prefix (permitted: lock held, descriptor verified). Any other failure is `ErrChain` and the sink does not open.
9. Install the sink with `(seq, prev, off)` and keep the lock descriptor open for the sink's lifetime. `Close` closes the ledger, then releases the lock.
Read-only inspection of the ledger before step 5 is allowed but must not influence any later decision unless repeated under the lock.
### 11.2 Writes
`Append` runs only on the owner: build the record from the owner's tip, write once to the `O_APPEND` descriptor, `Sync`, then advance memory. A failed write rolls back with `Truncate(off)`
under the lock; if rollback fails the sink is marked broken and refuses further appends (existing behaviour).
### 11.3 Crash and abnormal exit
The kernel releases the lock; the next owner repeats 11.1 and truncates only a torn tail.
### 11.4 Assumptions that remain
The state directory is owned by the service user (or root) and not writable by untrusted users. An attacker with write access to it can still replace files between the checks (narrowed, not
eliminated, by the paired lstat/fstat checks), delete the lock file, or rebuild a valid chain. `flock` is advisory: only cooperating DSO processes honour it. Containers sharing the volume must
share a kernel for the lock to work. Hard-link and bind-mount tricks by a privileged user are out of scope.

## 12. Test isolation requirements
* Production code keeps the hard-coded default (`defaultTriggerStateDir`). The override exists only for tests (a constructor taking a directory, or a build-tagged hook) and is not reachable
  from YAML, flags or environment variables in a production build.
* Helper processes (re-executed test binary) receive the same temporary directory explicitly as an argument.
* Every test resolves its directory and asserts it is under `t.TempDir()`'s root.
* A guard (itself tested) refuses destructive setup when the resolved path (after `EvalSymlinks`) is `/var/lib/dso/state`, anywhere under `/var/lib/dso`, or under `~/dso-audit-incident-*`.
* No test or DSO process opens the real incident ledger or the forensic copy. If a test-only override cannot be made safe, fall back to agent-level tests inside a user+mount namespace with a
  bind-mounted copy of `/var/lib/dso`.

## 13. Future genesis / incident record (separate decision and authorization; NOT part of this work)
A recovery would start a **new ledger with a new chain identity**, never continuing the damaged chain. Its first record is a distinct type (for example `ledger_genesis` or `ledger_recovery`)
carrying: a newly generated ledger ID; the previous ledger's preserved SHA-256 (`4de3646bb70a6620c6aac24e00557ad6a8d22a47161f8ca62db4a52d3f1f6803` for the 2026-11-23 incident); the last
verified sequence (86); the previous verification result (failed, with the malformed-record location); the recovery timestamp; an operator-supplied reason or incident reference; and the
recovering identity where DSO has a trustworthy source. The new ledger restarts its sequence and hash chain. Verifiers must treat the record as an explicit chain boundary: not an ordinary
event, not proof that the previous chain was valid, and no claim that records 87-115 were accepted or recovered (their bytes stay in the preserved forensic copy). The schema (the current
`Record` has no free-form fields), verifier changes and the recovery command are unresolved and out of scope here.

## 14. Implementation boundary (when separately authorized)
**In scope:** the writer lock and ordering of section 11.1, safe open for lock and ledger, ownership enforcement with typed `ErrAuditLocked`, fatal startup refusal in the agent when durable
audit is required, chain-state recovery under the lock, failure handling and rollback rules, reader-semantics tests (section 10), the test-only override and guards (section 12), the 13 scenarios of
section 7, and regression tests for existing single-process behaviour and the bounded endpoint.
**Out of scope:** recovering, renaming or replacing any existing ledger; the genesis record and verifier support for it; changes to the ordinary record format; the best-effort audit mode; keyed
chains; the Access page and Settings; production qualification.

## 15. Acceptance-review closure (findings 1-3)
1. **Startup ordering (closed by implementation and test).** Durable audit ownership is now taken first in `agent` startup: after the configuration is loaded and before the runtime directory, trigger engine,
   applied-version ledger, IPC socket and Docker driver socket. Clean shutdown releases it last. Regression: `test/harness/agent_audit_ownership_test.go` runs two real `dsofault` agents on one
   isolated state directory (distinct sockets, lock and ledger directories) and asserts B exits non-zero with the ownership error, creates no lock/ledger/home state and no sockets, logs none of the
   startup steps, and leaves A healthy with its acknowledged ledger bytes intact. Reverting the order makes the test fail (B then creates applied-version ledger files and starts both sockets).
2. **Broken-sink health (closed by implementation and test).** `DurableStatus` now carries `Owned`, `Healthy` and `BrokenReason`, read lock-free (atomic) so probes never wait on an append. A permanently
   broken sink makes `/readyz` report `durable_audit: failed` (not ready) and `/api/audit/status` returns `owned`, `healthy`, `broken`, `broken_reason`. A rolled-back append failure stays healthy; a reader's
   transient partial tail never affects the writer's health. Recovery is only Close, then reopen under exclusive ownership with a ledger that verifies.
3. **Wrong-owner checks (tests written; NOT executed in the development environment).** `internal/audit/owner_privileged_test.go` covers a lock file and a ledger owned by another UID, both from a root
   process and from an unprivileged helper process (credentials dropped to uid 20001). They SKIP without root and are then UNVERIFIED. Prerequisite for a CI job: root (or `sudo`) on a disposable runner,
   `make test-audit-privileged`. The job must fail if these tests report SKIP. No ownership check was weakened.

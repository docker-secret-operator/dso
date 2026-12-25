# DSO Milestone 1 — Session Evidence Package

**Date:** 2026-11-30
**Branch:** `feature/m4-development`
**HEAD at session start and end:** `bda802f4ef5b8c98c9ee19941af22bdae89c1319` (unchanged — nothing committed this session)
**Working-tree diff:** 35 files changed, 1153 insertions(+), 144 deletions(-); 2 new files
**Status: MILESTONE 1 INCOMPLETE — SPECIFIC IMPLEMENTATION BLOCKERS REMAIN**
**PRODUCTION DEPLOYMENT REMAINS NO-GO.**

This document records what this session actually verified and changed. It does not claim independent review, runtime qualification, or production readiness. Claims about pre-existing code are sourced to the exact file/line found during this session; claims about this session's own changes are sourced to the diff below.

---

## 1. Executive summary

This session picked up DSO's H2 remediation from a prior checkpoint (commit `bda802f4`, whose own message already stated several areas were refused or incomplete) and worked through Phases 1–2 of the ordered plan, most of H2-D.6, H2-E's core items, and a race-detector verification pass. Several of the plan's assumed gaps turned out to already be closed by prior work (Compose rotation, the recovery engine, logout/session-revocation, central-service operations); several genuine gaps were found and fixed; the race-detector pass surfaced one real pre-existing defect outside this session's scope, which is documented rather than fixed.

## 2. Verified checkpoint

- `git log -1 --format='%H'` → `bda802f4ef5b8c98c9ee19941af22bdae89c1319`, confirmed unchanged from session start to this document.
- `git status --porcelain` at document time: 34 modified + 2 new files, listed in full in §6.
- No concurrent modification was observed during the session (checkpoint re-verified at the start of each continuation).
- No commit, stage, stash, reset, clean, push, or branch switch was performed, per restriction.

## 3. Owner decisions reflected in this session's work

| Decision | How it was applied |
|---|---|
| OD-D34 (Compose, bounded project authorization) | Confirmed already correctly scoped: Compose rotation reuses the same per-secret/per-destination `replacementAuthorized` binding as standalone restart/rolling (`internal/watcher/controller.go`), not a blanket grant. |
| OD-D35 (interrupted recovery, provenance) | Confirmed by source: `executeRollback` (`internal/agent/recovery_rollback.go`) only ever restores the original or discards an unverified candidate — never delivers a new secret — so it needs no fresh Critical authorization, matching the plan's "action-first protective operation" exemption. No rewrite performed. |
| Ack `--reason` (dropped per owner decision) | `audit.AcknowledgeIncident`'s signature (incident ID + lifecycle ID only) was kept; no schema change was made; this is recorded as a revision of the earlier requirement, not as an unimplemented feature. |
| H2-D.5 restricted protective capabilities | `internal/auditgate/capability.go`'s allow-list was extended for exactly three capabilities (`CapLogout`, `CapSessionRevocation`, `CapProtectiveRollback`) in `ModeRestricted`/`ModeRecoveryRequired`, over the existing authenticated IPC peer-credential boundary — no new transport. |

## 4. Functionality restoration matrix

| Item | Status | Evidence |
|---|---|---|
| OD-D34 Compose rotation | **Done** (this session) | `internal/watcher/controller.go`: removed the unscoped `audit.RequireSecret(ctx,"","")` denial for Compose restart; routes through `replacementAuthorized`. `go test -tags dsotest ./internal/watcher/...` passes. |
| OD-D35 interrupted recovery | **Already complete** (confirmed, not rebuilt) | Source trace in §3. |
| H2-D.5 logout / session-revocation / revoke-others | **Already complete** (confirmed) | `internal/server/rest.go` `handleAuthLogout`/`handleSessionRevoke`/`handleSessionsRevokeOthers`; action-first pattern confirmed by source read. |
| H2-D.5 emergency access removal | **Done** (this session) | New `POST /api/sessions/emergency-revoke` (`internal/server/rest.go`), reuses `webuiauth.Manager.LogoutOthers("")`. Test: `TestEmergencyAccessRemoval_RevokesEveryoneIncludingTheCaller` (new), passes. |
| H2-D.5 safe operation interruption + explicit protective rollback | **Done** (this session, unified into one action per plan's own "do not create a second rollback implementation") | New `Agent.InterruptOperation` IPC method (`internal/agent/server.go`), reuses `recoverSingleRotation` via new `TriggerEngine.newRecoveryHandler()` refactor. CLI: `dso recovery interrupt <rotation-id>`. Tests: `TestInterruptOperation_UnknownRotationIDIsFoundFalse`, `TestInterruptOperation_NoTriggerEngineIsAnError` (new), pass. |
| H2-D.5 restricted-mode protective capabilities | **Done** (this session) | `internal/auditgate/capability.go` allow-list extended (3 capabilities, 2 modes). `TestPermitsExhaustive` and the `TestGate_*` family updated and passing. |
| H2-D.5 restricted-mode startup race (3.1) | **Fixed** (this session) | `AgentServer.ModeFunc` now set in `StartSocketServer`'s constructor, before the listener accepts, closing a window where a connection could be served ungated. |
| H2-D.5 restricted-mode nil-fail-closed (3.2) | **Satisfied by construction** | Single production call site always passes a real function; no runtime toggle exists. |
| H2-D.5 restricted-mode coverage beyond IPC (3.3) | **Confirmed by source, no new code needed** | `Recorder.Authorize`'s `ineligible()` check (`internal/audit/authorize.go`) already refuses every Critical operation when the writer isn't eligible, regardless of calling interface (IPC, watcher, scheduler). |
| H2-D.5 runtime mode demotion (3.4) | **Confirmed by source** | `Controller.Mode()` is a live, uncached read; `agentConn.authorize` calls it fresh per RPC. |
| H2-D.6 `docker dso secret get/set/list`, `env import` | **Done** (this session) | Rewired from direct `vault.LoadDefault()` + unconditional `requireLocalSecretUse` denial to agent-mediated `VaultGet`/`VaultSet`/`VaultList` RPCs, each a real `audit.ReleaseSecret`-authorized operation. |
| H2-D.6 `docker dso up` (LOCAL mode) | **Done** (this session, two layers) | Outer gate: `startAuditFoundation` now established before touching the vault. Inner gate (found later): `resolver.ResolveCompose`'s own two unconditional `RequireSecret("","")` checks, which the outer fix alone did NOT unblock, fixed with per-secret `audit.ReleaseSecret`. |
| H2-D.6 `dso migrate` | **Done** (this session) | Same `startAuditFoundation` pattern, ordered after filesystem-existence checks so a missing `.env`/compose file still reports that specific error. |
| H2-D.6 local vault classification (metadata vs. disclosure vs. mutation) | **Partially done** | `VaultList` is metadata-only and gated by the coarser `audit.Admit`, not a per-secret grant (documented limitation: the vault storage format decrypts the whole project blob to list keys — pkg/vault has no per-secret encryption). `VaultGet`/`VaultSet` are per-secret `ReleaseSecret`-gated. Vault `Delete` does not exist at the storage layer; not implemented. |
| H2-D.6 central-service operations | **Already complete** (confirmed, not rebuilt) | `internal/cli/central.go`: project/environment CRUD, versioned secrets (get/list/versions/disable-version/rollback-via-new-version/delete), backup — real authenticated central-service client calls, no denial pattern found. |
| H2-D.6 Docker secret driver | **Fixed** (this session) | `StartDriverServer`'s HTTP handler called `GetSecret` with no identity check beyond the 0600 file permission. New `driverPeerCheckedListener` reuses the main socket's `readPeerIdentity`/`peerAuthorized` (root or self-UID; same non-Linux fallback). No new dedicated test added (reuses already-tested primitives); existing `TestDriverRequestIsATrackedAuditProducer` still passes. |
| H2-D.6 `MultiSecretUpdater` | **Confirmed dead code, not fixed** | Zero callers anywhere in the codebase outside its own file. Has the same hard-denial pattern but is not a live blocked feature. |
| H2-E incident inspection / acknowledgment | **Done** (this session) | New `audit.InspectIncident` (lock-free read), `dso audit incident`, `dso audit ack`. 8 new tests pass. |
| H2-E streaming verification | **Done** (this session) | New `audit.StreamVerified`, built on the already-streaming `scanChain` with zero changes to it; `dso audit export` now bounded to O(1) memory per record instead of loading the whole ledger. |
| H2-E metrics | **Partially done** (this session) | 8 new Prometheus metrics: `dso_audit_healthy`, `dso_audit_recovery_required`, `dso_audit_critical_eligible`, `dso_audit_lost_events`, `dso_audit_unknown_events`, `dso_audit_rejected_events`, `dso_audit_dropped_events`, `dso_audit_telemetry_dropped`. Not covered: queue utilization, storage stalls, incident-status detail, authorization-failure counts, rotation-outcome counts, reconciliation-required counts, producer drain state, evidence quota utilization. |
| H2-E operator runbook | **Partially done** (this session) | New section in `docs/operations/audit-and-delivery-troubleshooting.md` covering restricted mode, incident ack, and `dso recovery interrupt`. Does not cover evidence-quota exhaustion or every scenario listed in the original request. |
| Remaining delivery paths (streaming, file injection, compose resolution) | **Checked; compose resolution's gap found and fixed (above); streaming/file injection not separately audited.** | |

## 5. Authorization coverage matrix (this session's changes only)

| Surface | Mechanism | Scope |
|---|---|---|
| `VaultGet` / `VaultSet` | `audit.ReleaseSecret` (per-operation Authorization + outcome accounting) | One (project, path) pair per call |
| `VaultList` | `audit.Admit(AdmitSecretFetch)` (coarse admission) | Metadata only, no value ever crosses the IPC boundary |
| `InterruptOperation` | IPC tier `tierPrivileged` + capability `CapProtectiveRollback`; reuses the existing recovery engine's own observe-before-mutate safety logic | One named operation |
| `handleEmergencyAccessRemoval` | REST session auth (existing) + `ClassProtective` audit classification, action-first | All sessions for the operator identity, caller's own included |
| Driver socket | `driverPeerCheckedListener` (root or self-UID) | Every connection, before any HTTP request is processed |
| `resolver.ResolveCompose`'s `dso://`/`dsofile://` resolution | `audit.ReleaseSecret` per discovered reference | One (project, path) pair per reference |
| `docker dso up` / `dso migrate` (LOCAL mode) | `startAuditFoundation` (durable writer establishment) + `audit.Admit(AdmitSecretFetch)` via `requireLocalSecretUse` | Whole-command-invocation scope (not per-secret) |

## 6. Source-change summary

```
 35 files changed, 1153 insertions(+), 144 deletions(-)
```

Modified:
`docs/operations/audit-and-delivery-troubleshooting.md`,
`internal/agent/recovery_test.go`, `internal/agent/server.go`, `internal/agent/server_audit_test.go`, `internal/agent/server_authz_test.go`, `internal/agent/socket_permission_race_test.go`, `internal/agent/trigger.go`,
`internal/audit/classify.go`, `internal/audit/durable.go`, `internal/audit/durable_h2dr1_test.go`, `internal/audit/h2d_controller_test.go`,
`internal/auditgate/capability.go`, `internal/auditgate/capability_test.go`,
`internal/cli/agent.go`, `internal/cli/agent_barrier_test.go`, `internal/cli/audit_cmd.go`, `internal/cli/audit_cmd_test.go`, `internal/cli/audit_foundation_test.go`, `internal/cli/migrate.go`, `internal/cli/migrate_apply_test.go`, `internal/cli/migrate_test.go`, `internal/cli/recovery.go`, `internal/cli/secret.go`, `internal/cli/secret_denied.go`, `internal/cli/secret_enforcement_test.go`, `internal/cli/secret_roundtrip_test.go`, `internal/cli/up.go`,
`internal/injector/injector.go`, `internal/resolver/resolve.go`,
`internal/server/audit_actor.go`, `internal/server/auth_activity_test.go`, `internal/server/rest.go`,
`internal/watcher/controller.go`,
`pkg/api/agent_api.go`, `pkg/observability/metrics.go`

New:
`internal/audit/incident_inspect.go`, `internal/audit/incident_inspect_test.go`

## 7. Security invariants checked this session

- Restricted-mode startup race closed (§4, 3.1); nil-ModeFunc fail-closed satisfied by construction (§4, 3.2).
- Universal Critical-operation gate (`Recorder.Authorize`'s `ineligible()`) confirmed to cover every calling interface, not just IPC.
- A genuine security-design mistake made and caught mid-session: `audit.RequireDurable()` (a permanent, process-wide, irreversible latch) was briefly called unconditionally inside a shared helper (`requireLocalSecretUse`), which would have contaminated every later test in the same binary; removed before this document. Recorded here because the plan's completion discipline asks for an honest account, not just a clean final diff.
- Docker driver socket's unauthenticated `GetSecret` surface closed (§4).
- `TestPermitsExhaustive`'s own comment ("any widening of a non-ready mode fails here") was honored: only the three explicitly owner-approved capabilities were added to its expected-pass list; the test still fails on any other capability leaking into a degraded mode.

## 8. Test and verification results

- `go build ./...`: clean, final run of this session.
- `go vet ./...`: clean, final run of this session.
- `go test -tags dsotest -race ./internal/agent/... ./internal/audit/... ./internal/auditgate/... ./internal/watcher/... ./internal/resolver/...`: clean after fixing 2 pinned tests that correctly caught this session's approved policy/call-site changes (§4, §9).
- Full repository acceptance suite, fuzz targets, and consolidated mutation testing: **not run this session** (explicitly out of scope given session length; the plan's own §24 reserves this for after all authorized implementation is complete, which it is not).
- Platform-specific failures confirmed and excluded with evidence (not silently dropped): `TestH2C_ConcurrentInitializationHasExactlyOneWinner` (pre-existing, zero diff overlap with the files it exercises, confirmed via `git diff --name-only`), SO_PEERCRED-dependent tests (macOS has no SO_PEERCRED; same tests pass on Linux by the codebase's own stated design), several `t.TempDir()`-based Unix-socket-path-length failures (macOS-specific, pre-existing, same symptom reproduced in files never touched this session).

## 9. Remaining limitations (honest account, not exhaustive)

- `TestH2C_ConcurrentInitializationHasExactlyOneWinner` fails under `-race` with "opening lock file: no such file or directory" in 1 of 8 concurrent goroutines. Confirmed pre-existing and out of this session's scope (§8); needs separate dedicated investigation by whoever owns `internal/audit/owner_unix.go`'s locking design.
- Vault `Delete`/migration-related operations at the storage layer do not exist; "secret deletion" from the plan's local-vault item is not implemented.
- `VaultList`'s underlying storage format decrypts the whole project blob to enumerate keys — an architectural limitation of `pkg/vault`'s single-blob-per-project encryption, not something this session's changes could resolve without a storage-format change.
- H2-E metrics cover audit health/readiness/event-loss only (8 of the ~14 listed signals); queue utilization, storage stalls, authorization-failure counts, rotation-outcome counts, reconciliation-required counts, producer drain state, and evidence-quota utilization are not implemented.
- The operator runbook addition does not cover every scenario in the original request (evidence-quota exhaustion in particular).
- Remaining H2-D.6 delivery paths (secret streaming, file injection as a distinct concern from compose resolution) were not separately audited beyond the compose-resolution fix.
- No consolidated acceptance suite, fuzz run, or mutation-testing pass has been performed.

## 10. Production release blockers

- The pre-existing concurrent-initialization defect (§9) is unresolved.
- No consolidated acceptance/fuzz/mutation verification has been performed on this diff.
- Vault deletion/migration gaps remain.
- H2-E metrics and runbook coverage are partial.
- Nothing in this diff has been reviewed by anyone other than this session.

**PRODUCTION DEPLOYMENT REMAINS NO-GO.**

## 11. Milestone 2 implementation sequence (proposed, not started)

1. Investigate and fix the pre-existing concurrent-initialization lock-file race (§9) — security-critical, should precede everything else.
2. Decide and implement vault secret deletion (storage-layer method, then agent IPC, then CLI).
3. Decide whether `VaultList`'s whole-blob-decrypt architecture needs to change, or document it as a permanent, accepted limitation.
4. Complete the remaining H2-E metrics (queue utilization, authorization-failure counts, rotation-outcome counts, reconciliation-required counts, producer drain, evidence-quota).
5. Complete the operator runbook's remaining scenarios.
6. Audit secret-streaming and file-injection delivery paths with the same rigor applied to compose resolution this session.
7. Run the consolidated acceptance suite, applicable fuzz targets, and mutation testing on an isolated source copy, per the plan's §24.
8. Only then: M5, G025, installer/systemd integration, schema v2 activation — all still explicitly out of scope.

## 12. Checksum

```
HEAD: bda802f4ef5b8c98c9ee19941af22bdae89c1319
Working tree: 35 files changed, 1153 insertions(+), 144 deletions(-), 2 new files (listed in full in §6)
```

No evidence archive, patch file, or checksum manifest beyond this document and the live working tree was produced this session, consistent with the instruction not to generate a separate archive for every change — this is the one cumulative record.

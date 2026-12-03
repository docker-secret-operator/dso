# DSO Complete Project Assessment

**Date:** 2026-11-17
**Assessor role:** independent architecture, Go, DevSecOps and reliability review (read-only)
**Repository:** `/Users/mdumair/Personal_Work/Antigravity_Work/dso`
**Assessed HEAD:** `da9dff8e095365847b0d86a1be1bb48876065159` (`feature/m4-development`)
**Nature:** analysis only. No production code, test, workflow, ADR, checkpoint or git state was changed.

## Evidence legend

Each conclusion carries one of these labels:

- **[I] Inspected:** I read the code, doc or git object myself.
- **[X] Executed:** I ran it in this assessment (Docker-free, on macOS arm64, Go 1.27.4).
- **[CI] Hosted CI:** a GitHub Actions log I read with read-only `gh` commands.
- **[R] Reported:** prior repo documentation claims it, and I could not reproduce or locate the evidence.
- **[Inf] Inferred:** reasoning from code, not executed.
- **[U] Unknown:** cannot be determined from what was available.

---

## 1. Executive summary

**Overall state.** DSO is a large and carefully defended Go codebase, about 95k lines of non-test Go and 140k+ lines of tests. The trust-critical logic is unusually well documented: the rotation journal, the applied-version ledger, the N19 gated tmpfs delivery, the central-store envelope encryption and the hash-chained audit file. Docs and code consistently mark what is unverified. Most of that work has not been qualified against a real Docker engine, though, and the M1–M4 line of development has **never run in hosted CI**. On the only hosted CI run that exists (PR #73, at `07b42b3`), 8 of 12 jobs fail.

**Architecture maturity:** strong design, weak runtime evidence. The control plane is mature at source level: IPC default-deny, REST fail-closed, sessions, CSRF, rate limiting, OpenAPI drift test, metrics and doctor. The riskiest data-plane behaviour exists only as code and fake-daemon tests: container replacement, gated tmpfs delivery, the proxy handoff and crash recovery against a live daemon.

**Key risks (ordered):**
1. **No hosted CI for 254 commits.** None of `main..HEAD` has a `Signed-off-by` trailer, so the repository's own DCO gate will fail any PR of this branch. Integration therefore needs an owner decision (§12).
2. **N19 managed file delivery is runtime-unverified.** Startup gate, tmpfs, exec-injection: the design doc itself marks the premise `[U]`. This remains an open production-release blocker.
3. **PE-10.** The TCP proxy runs inside the agent process, so any agent restart, upgrade or crash drops every proxied listener. This is still true (`internal/cli/agent.go:139`, `dsoProxy.NewManager`). There is no `dso proxy` command.
4. **Public docs overclaim.** `README.md` says "Production-Ready" (line 42) and "zero-downtime rolling swap by default" (lines 21, 34, 571, which also recommend `rolling` for "production databases"). `ROADMAP.md` lists observability as "Not yet available" and the Web UI as "planned". All of these contradict the code and the milestone records.
5. **Unkeyed, best-effort audit chain.** It is tamper-evident at best, with no protection against tail truncation or whole-file rollback (G025 deferred). This is documented honestly.
6. **The suite is Linux-only in practice.** On macOS, 145 test cases fail across 9 packages, nearly all from Linux-only primitives (ledger key management, 104-byte `sun_path`, `/var/run/docker.sock` presence). Verification is reproducible only on Linux, and the cited Linux evidence directories could not be located on this machine.

**Verdict:** a development-complete, Docker-free implementation checkpoint. **Not production-ready and not release-ready.** The milestone records themselves say exactly this, and the README contradicts them.

---

## 2. Repository and Git baseline

### 2.1 State (all [X])

| Item | Value |
|---|---|
| Branch / HEAD | `feature/m4-development` @ `da9dff8`; equal to `origin/feature/m4-development` (pushed) |
| Working tree | One untracked file: `internal/webui/assets/_next/static/chunks/app/secrets/page-53540cde54e8d714.js` (dated Sep 9, unreferenced, superseded by the tracked `page-525e597bf0f658f4.js`). An orphan build artifact; it will be embedded in local builds if the embed pattern is directory-wide. |
| Stashes | `stash@{0}` WIP on `feature/webui-phase1` @ `07b42b3`; `stash@{1}` WIP on `main` @ `0a3a2fd`. **Not touched.** The M2 freeze record speaks of "stash `9bfcc225…` … (6 entries)"; only 2 entries exist now. Either the stash was dropped after M2, or the record is wrong. [I][U] |
| `main` | `1dfc8c5` (2026-08-14). `main..HEAD` = 254 commits, 918 files, +173,800/−4,772. |
| Tags | `v3.5.2`…`v3.5.24` (on `main` lineage); no milestone tags. |
| Remote checkpoint branches | `origin/checkpoint/m1-470ab67`, `origin/checkpoint/m2-frozen` (= `8b12a81`) |

### 2.2 Checkpoint identities (all [X])

| Milestone | Given | Verified | Notes |
|---|---|---|---|
| M0 | "frozen security foundation" | **Ambiguous.** Two different things carry the name M0: (a) `origin/security/milestone-0-hardening` `c95911c` (2026-10-16, auth/redaction hardening; not an ancestor of HEAD, but `git cherry` shows its sole unique commit is patch-equivalent in HEAD), and (b) `docs/product-evolution/m0-baseline-and-reconciliation.md` (2026-11-08, "investigation and plans only — no production code"). No M0 checkpoint record exists in `docs/milestones/`. | Not a single frozen checkpoint. |
| M1 | `470ab67…` | Commit exists, 2026-11-16, "ci: raise coverage floor 30%→60%". Ancestor of HEAD. | **`origin/feature/m1-development` continued past it** (`67442c6`: N21 rollback, `dso repair permissions`, rotation fail-closed). Those commits are in M2. The M1 "checkpoint" is therefore not the tip of M1 work. No M1 record in `docs/milestones/`; the reported 74.6% coverage appears in no repo document. |
| M2 | `8b12a81` / tree `4254b9e` | Both verified (`git rev-parse 8b12a81^{tree}` = `4254b9e…`). | Freeze record `57d676d`. |
| M3 | `6ec71f7` | Verified; tree `de103d4…` matches `m3-verification-record.md`. | Freeze record `08aff5f` (= `origin/feature/m3-development`). |
| M4 | `bfd238a` / docs `da9dff8` | Verified; tree `808c621…` matches the record; `git diff bfd238a da9dff8` touches one doc file only. | Record says "local only, not pushed"; **contradicted**, because `origin/feature/m4-development` = `da9dff8`. |
| Crash fix | `e1d1aa3` | Test-only: `test/docker/crash_support_test.go` (+37/−2). Ancestor of M3 and M4. | Confirmed isolated; not reverted. |

### 2.3 Reconciling `07b42b3` (the "just landed" M1 hardening)

This **corrects the premise in the brief** [X]:

- `07b42b3` is dated **2026-11-09**. It is the head of `feature/webui-phase1` and of PR #73, which was opened 2026-11-09T16:03Z and has not been updated since.
- It is an **ancestor of `470ab67` (M1)** and of every later checkpoint: `07b42b3..470ab67` = 105 commits. The M1 checkpoint therefore *contains* `07b42b3`; it does not predate it.
- `07b42b3` is **not on `main`**.
- PR #73 therefore represents a **stale subset**. It carries none of M1's later work, including the ledger wiring (`30cca36`, 2026-11-15), nor any of M2–M4. CI results on PR #73 say nothing about the current code.
- Finding labels from the "M1 pass" that describe `07b42b3` are superseded where later commits changed the code. The clearest case is "the per-container ledger is not implemented", which is false at HEAD (§3.4).

### 2.4 Evidence directories

The verification records cite `m0-tools/evidence/verify-*` as "outside the repository, retained". **I could not locate any such directory** (`find` under `$HOME` to depth 9, `mdfind`) [X]. The 42/45-step results, the coverage figures (76.1/76.3/76.4%) and the scanner exit codes are therefore **[R] only**. I could not reproduce them, because the suite does not pass on macOS (§7).

---

## 3. Architecture assessment

### 3.1 Subsystem status overview

| Subsystem | Key code | Status |
|---|---|---|
| Provider plugins | `pkg/provider/*` (load, hash/trust verification, `resilient.go`), `cmd/plugins/dso-provider-{aws,azure,vault,huawei}` | Implemented. Out-of-process plugins over net/rpc with hash-policy and env allow-list (`load_hash_policy_test.go`, `load_env_test.go`). Context-propagating API (`pkg/provider/provider.go:30`). Plugins are small (185–271 LOC each) with 113–143 test LOC. **IMPLEMENTED-NOT-RUNTIME-QUALIFIED** against real cloud services [I]. |
| Provider manager | `internal/providers/store.go` | Process isolation per provider (`store_isolation_test.go`); native-store tests. Hardened in `07b42b3` [I]. |
| Rotation trigger | `internal/agent/trigger.go` (1,180 LOC), `operation_guard.go`, `state_tracker.go` (journal) | One managed-operation boundary (`30edb3b`), startup guard (`BeginStartup`/`StartAll`), recovery before dispatch (`trigger.go:391-394`) [I]. |
| Container engine | `internal/watcher/controller.go` (**2,528 LOC**), `managed_delivery.go`, `internal/rotation/*` | Rolling/restart/signal strategies, health gate, typed `rotation.ErrUnhealthy` (`health_check.go:20`), used to skip fallback (`controller.go:1436`). Real Docker: S1–S3 only (§7) [I][CI]. |
| Journal | `internal/agent/state_tracker.go` | `rotations.json` written temp-file, fsync, rename, dir fsync (`:746-786`, `:1170-1211`); corrupt file quarantined (`:960-976`) [I]. |
| Ledger | `internal/ledger/*` (5.2k LOC), `internal/agent/ledger_{wiring,bridge}.go` | **Wired** (`trigger.go:191` → `openLedger`) [I]. Linux-only key material (§3.4). |
| Proxy | `internal/proxy/*` (in-process) | Implemented in-agent; PE-10 open [I]. |
| Central store | `internal/centralsvc`, `internal/store/sqlite`, `internal/crypto` | CLI-only; not consumed by the agent [I]. |
| REST/WebUI | `internal/server` (rest.go 1,806 LOC), `internal/webuiauth`, `web/` (Next.js, embedded) | Fail-closed by default (§5) [I]. |
| Audit | `internal/audit/durable.go`, `audit.go` | Unkeyed SHA-256 chain, fsync per record [I]. |
| Diagnostics | `internal/setup` (doctor checks incl. DSO-DOCTOR-024, -032), `dso status`, `dso audit verify/export` | Implemented [I]. |
| Unwired code | `internal/polling` (180 LOC; M2 freeze record says "retained but not wired"); `StreamSecretToContainer` kept for diagnostics only | Dead or diagnostic surface [I][R]. |

### 3.2 Docker/Compose and N19 managed delivery

- N19 (`docs/design/n19-managed-delivery.md`) replaces archive-PUT file delivery with this sequence: a candidate created with its ENTRYPOINT wrapped by a constant `/bin/sh` gate; verification of identity, gate PID 1 and a tmpfs at every destination; delivery by `injector` over stdin with sha256 check, `chmod 0400` and atomic `mv`; a durable journal record; then a release flag [I].
- **Unsupported, and failing closed by design:** images without `/bin/sh` (distroless, scratch), images lacking `awk mktemp base64 sha256sum cut chmod mv rm`, no declared tmpfs, bind/volume destinations, a numeric non-root user ≠ `inject.uid`, and empty ENTRYPOINT+CMD (§5 of the design). Shell-less support needs alternative F4 and is not authorised.
- **Runtime evidence: none.** The hosted S1–S3 scenarios (`test/docker/scenarios_test.go`) seed the cache synthetically and cover adoption, **env** injection and strategy dispatch only. They do not exercise file/tmpfs delivery, the gate, the provider plugins, IPC, REST or the proxy. Neither the CI log text nor the test file names any tmpfs/gate path [I][CI].
- Behaviour change worth surfacing to users: the restart strategy without the proxy now has downtime that includes gate, delivery, probe and readiness (design §7).
- Classification: **IMPLEMENTED-NOT-RUNTIME-QUALIFIED.** The project already lists this as the release blocker.

### 3.3 Rotation engine

- Concurrency: one managed-operation boundary for every entry point (webhook, IPC, REST, watcher), a startup guard refusing dispatch until recovery settles, and per-container `rotation.LockManager` [I].
- Correctness hardening present at HEAD: replica sequencing (`replica_sequencing_test.go`), non-proxy fallback health gating (`rolling_fallback_safety_test.go`), no false "applied" on partial dispatch (`30edb3b`), and N21 controlled rollback (`4113082`) [I].
- Crash recovery: the journal is the single authority. `AutomaticRecovery` runs inside `StartAll` before any dispatch; unknown transitions are preserved (fail closed). Docs are honest that a crash after the original stopped means downtime until recovery or an operator acts [I].
- Crash-harness qualification against a real host: **not executed** [R]. The harness code exists (`test/docker/crash_recovery_test.go`, `e1d1aa3`).
- Debt: `controller.go` is 2,528 lines and `trigger.go`/`state_tracker.go` are over 1,100 each. That breaks the project's own 800-line guidance and concentrates risk in the hottest path.

### 3.4 Journal and applied-version ledger

- **Current state corrects the brief:** the ledger is wired at HEAD. It is keyed by (project, service, provider, secret), with per-replica delivery and adoption records, where the container ID is a replica attribute and not a key (`internal/ledger/ledger.go:37-43`). Desired/applied versions are a provider-native ID or keyed HMAC-SHA256; plaintext and unkeyed hashes are never stored. The wiring landed in M1 (`30cca36`, `fccb571`, `30edb3b`) and is absent from `07b42b3` (`git cat-file` confirms) [X][I].
- **Stale doc comment:** `internal/ledger/ledger.go:6-9` still says "INTEGRATION STATUS: UNWIRED LIBRARY. No production package imports this package", but `internal/agent/ledger_wiring.go` and `ledger_bridge.go` import it, and `trigger.go:191` calls `openLedger` [I]. This is misleading comment rot in a security-relevant package.
- Durability semantics are documented precisely. Publish-after-durable-write holds; after a failed directory fsync either document may survive a restart (`ledger.go:30-36`).
- Schema: only v3; older documents are preserved aside and the store starts fresh; a newer version leaves the file untouched and runs memory-only. No migrations are defined (none needed yet).
- **Degraded mode:** if the ledger is disabled (always on non-Linux; on Linux when the key or dir is unavailable), a provider change made while the agent was down is not detected at restart (`m1-ledger-reconciliation.md:465`). It is announced via status and DSO-DOCTOR-024, so not silent [I].
- Platform: `ledger key: unsupported platform: host-local key management requires Linux` [X]. The agent's durable version tracking is Linux-only.

### 3.5 Central store (`dso central`)

- AES-256-GCM envelope. The per-project DEK is wrapped under a root key with AAD bound to (project ID, key ID, DEK version) (`centralsvc/service.go:157,276`). Secret AAD binds (project, env, secret ID, name, version, DEK version) (`:330,:399`). The passphrase KEK is Argon2id (`crypto/keyprovider.go:229`) [I].
- Immutable versions, rollback as a new version, non-cascading delete, backup/restore with an extensive displacement, preservation and recovery-scan machinery (`store/sqlite/recovery_scan.go` 512 LOC with a 1,215-line test) and a cross-process lock (`centrallock*.go`) [I].
- **Agent consumption: NOT IMPLEMENTED.** The only non-test importers of `centralsvc`/`store/sqlite` are `internal/cli/central.go` and centralsvc itself [X]. Remote vault API: **not implemented**. No root-key rotation and no KMS/HSM (M2 checkpoint "Deferred").
- No application authentication: access is the OS permission boundary (documented).
- Known pre-existing platform failures **confirmed still present** [X]: `TestPreserve_ManifestDescribesTheCopy` (`preserve_test.go:427` "should record the file identity on this platform") and `TestDisplace_PreparedReplacementBad_IsRefusedBeforeAnythingIsMoved/same-size_corruption_with_the_mtime_restored` (detected via content hash rather than "stat signature differs", `displace_test.go:3010`). Both are macOS-specific: the safety outcome still holds (refused, nothing moved) and only the detection path differs. Not fixed, as instructed.
- **Additional Linux failures in hosted CI at `07b42b3`** [CI]: `TestDisplace_InstallRenameError_UnknownOutcome_IsNeverRolledBackAndNeverGuessed/took_effect,_then_another_file_took_the_path` and two `TestPublishDirWith_InterruptedRenameIsResolvedFromIdentity` subtests. These do not fail on macOS at HEAD. Their status on Linux at HEAD is **[U]**: there is no hosted run, and the M2–M4 records say the full suite passed, which is [R] only.

### 3.6 REST API, authentication, WebUI

See §5.2 for the security detail. Functionally: 23 OpenAPI paths (`docs/api/openapi.yaml`) with a router contract test (`b3d7338`); sessions with opaque IDs, revoke-by-ID and revoke-others; WebSocket closed on revoke and at absolute lifetime (`e3f6abc`); audit status/export endpoints. The WebUI "Users" page is explicitly *not* multi-user (an "Access & Authentication" page for the single operator: `web/components/users-content.tsx:15-20`). Analytics and drift pages call live endpoints (`/api/analytics`, `/api/drift`) [I]. 14 vitest files; the WebUI job failed at `07b42b3` [CI] and its status at HEAD is [U].

### 3.7 CLI

37 non-test CLI source files; generated reference docs. **[X]:** I accidentally ran `go run ./scripts/generate-docs.go --help`, which regenerates `docs/cli-reference/`. `git status` afterwards showed **no change**, so HEAD has no CLI-reference drift and my run left nothing modified. The CLI guard `scripts/validate-cli.sh` **fails at HEAD** [X] (exit 1, e.g. it flags `internal/setup/doctor_state.go:115`). It would fail CI.

### 3.8 Audit and observability

See §5.4. Metrics catalogue (`4cdc32f`), `dso_rest_active_sessions`, `dso_audit_durable_write_failures_total`; doctor check DSO-DOCTOR-032 [I].

---

## 4. M0–M4 milestone verification

Legend: VERIFIED / PARTIALLY VERIFIED / IMPLEMENTED-NOT-RUNTIME-QUALIFIED (INRQ) / NOT IMPLEMENTED / REGRESSION / UNKNOWN. Nothing below is VERIFIED purely from a document.

### M0 (security foundation)
| Requirement | Evidence | Class |
|---|---|---|
| Oct-16 hardening (login throttle, redaction, webhook) | `c95911c` content patch-equivalent in HEAD (`git cherry`) [X]; `internal/server`, `internal/webuiauth` tests pass on macOS [X] | PARTIALLY VERIFIED (unit level) |
| M0 investigation docs and owner approvals | `m0-owner-approval-checklist.md` lines 37–64: **every box unticked** [I], although M1–M3 later implemented items that depended on them (e.g. M1-3 IPC tiers, M2-1 ledger location) | Process gap: approvals not recorded in-repo |
| Named M0 checkpoint | none in `docs/milestones/` | UNKNOWN |

### M1 (rotation correctness and IPC/REST hardening) at `470ab67`
| Requirement | Evidence | Class |
|---|---|---|
| IPC method-tier default-deny | `internal/agent/server.go:410-460` (`ipcMethodTiers`, absent method = deny), `TestAgentConn_EveryRPCMethodHasATier` | Code VERIFIED [I]; tests are Linux/peercred-dependent, and `internal/agent` fails on macOS [X] |
| REST fail-closed (zero-value denies) | `auth_gate.go:46-71`, `access_wiring.go:160-176`, `rest_default_closed_test.go`; `internal/server` passes [X] | VERIFIED (unit) |
| Ledger wiring, no restart mass-rotation (PE-03) | `trigger.go:191`; bridge tests `TestLedgerBridge_Scenario03_RestartUnchanged` etc. | INRQ. The tests cannot run on macOS (Linux key) [X]; no real-Docker restart test |
| Health-gated fallback, `ErrUnhealthy` | `rotation/health_check.go:14-20`, `controller.go:1436`; `internal/watcher`, `internal/rotation` pass [X] | VERIFIED (unit), INRQ (Docker) |
| Coverage 74.6% / floor 60% | Floor raised in `470ab67`; 74.6% appears in no repo doc | UNKNOWN (figure) |
| Hosted CI | Only `07b42b3` ran; 8/12 jobs fail [CI] | NOT DEMONSTRATED |

### M2 (local encrypted control plane, ADR-011) at `8b12a81`
| Requirement | Evidence | Class |
|---|---|---|
| Envelope encryption, DEK per project, AAD binding | §3.5 [I]; `internal/crypto`, `internal/centralsvc` pass [X] | VERIFIED (unit) |
| Versions/rollback/rename/delete | `centralsvc` passes [X] | VERIFIED (unit) |
| Backup/restore qualification | `store/sqlite` fails 2 known macOS tests [X]; 3 different tests failed on Linux at `07b42b3` [CI] | PARTIALLY VERIFIED; Linux status at HEAD UNKNOWN |
| N19 follow-ups (bounded reconcile, ledger evidence bound to delivered version) | `managed_delivery.go`, `TestN19Ledger_*` (Linux-only) | INRQ |
| Plaintext-at-rest regression tests | present per checkpoint [R]; not executed here (Linux-dependent paths) | PARTIALLY VERIFIED |
| 42 steps, 76.1% | evidence dir not found | UNKNOWN [R] |
| Remote vault API with authn/z (original gate) | explicitly not claimed (`m2-checkpoint.md`) | NOT IMPLEMENTED (by scope) |

### M3 (control-plane security and operator UX) at `6ec71f7`
| Requirement | Evidence | Class |
|---|---|---|
| Audit login/logout/failed/rate-limit/revoke with server-derived actor | `ad90046`; `internal/server` passes [X] | VERIFIED (unit) |
| Stable session IDs, revoke endpoints, WS close | `fe72643`, `e3f6abc`; pass [X] | VERIFIED (unit) |
| OpenAPI + contract test | `b3d7338`; passes [X] | VERIFIED |
| Metrics | `4cdc32f`, `3e9d1f8`; `pkg/observability` passes [X] | VERIFIED (unit) |
| Durable audit file and export | `89dd73e`, `6ec71f7`; `internal/audit` passes [X] | VERIFIED (unit) with documented limits |
| D1/D4/G025 | not built; decisions recorded (`m3-control-plane-decisions.md`) | NOT IMPLEMENTED (by decision) |

### M4 (operator diagnostics) at `bfd238a`
| Requirement | Evidence | Class |
|---|---|---|
| `dso audit verify` / `export` | `internal/cli/audit_cmd.go` (175 LOC); `internal/cli` fails on macOS for unrelated socket-path reasons [X] | PARTIALLY VERIFIED |
| DSO-DOCTOR-032 | `internal/setup/doctor_audit.go`; `internal/setup` fails on macOS (permission-repair/Linux key tests) [X] | PARTIALLY VERIFIED |
| `GET /api/audit/status` + WebUI | `rest.go` (+20), `internal/server` passes [X] | VERIFIED (unit) |
| Troubleshooting doc | `docs/operations/audit-and-delivery-troubleshooting.md` [I] | VERIFIED (exists) |
| Test-only race fix | `bfd238a` touches only `controller_perf_test.go` + doc [X] | VERIFIED |
| 45 steps, 42 exit 0, 76.4% | evidence dir not found | UNKNOWN [R] |
| Secret-delivery diagnostics beyond status/doctor | record itself says not built | NOT IMPLEMENTED |

**No regression detected** in the areas I could execute. Areas I could not execute on macOS (agent, ledger, cli, setup) are UNKNOWN at HEAD on Linux, not "regression".

---

## 5. Security assessment

### 5.1 IPC (Unix socket)
- Socket `0660 root:dso` (or `0600` without the group), umask-restricted listen, chmod failure fatal; peer credentials via SO_PEERCRED; non-Linux peers are rejected (`server.go:552-580,634-667`) [I].
- Method tiers: `GetSecret`, `GetEvents`, `GetStatus` and `TriggerReconciliation` are open to the **restricted** tier, i.e. any member of the `dso` group. `CheckProviderConnectivity` is privileged-only (`server.go:413-421`). **Implication:** dso-group membership equals the ability to read every secret defined in `dso.yaml` and to trigger reconciliation. This is the single-operator model (D1 deferred) and should be stated as such in operator docs [Inf].
- The Docker secret-driver socket is `0600` root-only (`server.go:791-801`). `ServeHTTP` has no peer check and relies solely on the file mode, which is acceptable for root-only [I].
- Duplicate-agent guard is a dial probe (`server.go:528-540`). There is a TOCTOU window if two agents start simultaneously; low impact because the ledger has its own flock [I].

### 5.2 REST and WebUI
- **Fail-closed default verified at HEAD** [I][X]. `authenticate` returns `authNone` unless a bearer or session is valid. Anonymous `authOpen` is reachable only when `enforceCredentialPolicy` sets `allowAnonymous` after a legacy-open wiring **and** `DSO_ALLOW_UNAUTHENTICATED_LOOPBACK` is truthy. It resets to false first (`access_wiring.go:165`).
- Bearer compare is constant-time (`internal/auth/auth.go:31`). **Footgun:** `Authenticator.Verify("")` returns `nil` when no token is configured (`auth.go:27-29`). Every current caller gates on `Enabled()` first (`auth_gate.go:51`), but the API invites misuse. Recommend making `Verify` fail when no token is configured (Low).
- The webhook bypasses the global gate only for `POST /api/events/secret-update` and authenticates with HMAC plus a replay guard (`rest.go:265`, `webhook_auth.go:343`). Other methods on the path go through the gate [I].
- CSRF: origin check for unsafe methods and the WS upgrade unless bearer-authenticated (`rest.go:285-293`). Cookies are HttpOnly, SameSite=Strict, Secure configurable (default true) (`webuiauth/session.go`). Per-IP rate limit 10 rps / burst 30 (`rest.go:1685`) [I].
- Token rotation requires a restart (documented).
- **CLI vs API vs WebUI authz:** a single credential class everywhere. `dso central` has no app auth at all (OS boundary). They are consistent but coarse.

### 5.3 Secret exposure paths
- Env injection is visible in `docker inspect` by design (documented in README:33).
- N19 file delivery: no archive upload, stdin only, no host temp files, 0400 in tmpfs. The promoted container keeps the wrapper ENTRYPOINT (paths only) [I]. Runtime confirmation: none.
- Ledger/journal store only keyed identities [I]. The central store passes plaintext-at-rest regression tests [R].

### 5.4 Audit integrity: tamper-evident, **not** tamper-proof
- `internal/audit/durable.go`: unkeyed SHA-256 chain, fsync per record (`:188`), rollback-on-failed-append (`:189-201`), a torn tail discarded at open (`:157-162`), group/other-readable files refused (`:150`) [I].
- **Confirmed limits** (match `m3-control-plane-decisions.md`): anyone able to write the file can recompute the chain; tail truncation to a valid prefix and replacement with an older valid copy go undetected; events during unavailability are missing; best effort, not fail-closed.
- **New observations** [I]:
  - (a) `OpenDurable` uses `os.OpenFile(O_RDWR|O_CREATE)` with no `O_NOFOLLOW`, no regular-file check and no owner check. The `dso audit verify` CLI refuses non-regular files, but the agent sink does not. Exploitation needs write access to the root-owned state dir (Low).
  - (b) **A broken chain at startup makes the agent run with no durable audit** (`cli/agent.go:358-365`). Corrupting one byte therefore silently converts the system to non-persisted audit, which is louder in logs only. Since this is by policy (best effort), it should surface in `dso status`/doctor (DSO-DOCTOR-032 does report a broken chain as FAIL) (Medium, operational).
  - (c) The IPC and driver sockets start (`agent.go:210-225`) **before** the durable sink opens (`:230`), so IPC calls in that short window are not durably audited. Startup recovery runs later (`StartAll`, `:259`) and is covered (Low).
- **G025** (`m3-control-plane-decisions.md`): "A keyed audit chain is deferred; it needs a key-custody and recovery design." No HMAC chain exists anywhere [I]. Requirements a G025 design must settle: key custody (reuse the ledger's host-local key infrastructure, or a separate key), rotation and verification by an offline verifier, behaviour when the key is lost, and an external anchor (periodic export or remote append) to address truncation and rollback. Without an external anchor, a keyed chain still does not detect truncation by the key holder (root).

### 5.5 Supply chain and scanners
- CI's govulncheck step **already allowlists** `GO-2026-4883` and `GO-2026-4887` (`.govulncheck-allowlist.txt`, Docker daemon AuthZ advisories against `github.com/docker/docker v28.5.2`, "client-only use"). The milestone records say these are "recorded, not accepted or suppressed", but the hosted CI gate *does* suppress them. One of the two statements must change (owner decision) [I].
- gitleaks 49 findings and **N7/N8**: no document in the repository defines N7 or N8. They appear only as "owner action" references (`docs/milestones/*`, `DISPOSABLE-VM-EXECUTION-PLAN.md:6`, which forbids transferring git history while they are open). I cannot assess them. If they are real credentials in git history, history transfer and any push are already exposed (`origin` holds these branches) [I][U]. I did not run gitleaks and did not handle any credential.
- Local gosec could not run (`internal error: package "os" without types` under Go 1.27.4) [X]; govulncheck/OSV/trivy were not run (they need external vulnerability databases). **Scanner state at HEAD is therefore [R] only.**
- At `07b42b3`, the hosted Security Scan job failed (gosec findings in central-store code) [CI]. HEAD is UNKNOWN.

### 5.6 Unresolved security decisions
D1 (credential split), D4 (per-person identity), G025 (keyed audit), N7/N8 (undefined in repo), Docker advisory acceptance (contradictory state), central-store app auth (none by ADR-011).

---

## 6. Reliability and technical debt (prioritized)

| Pri | Finding | Location | Evidence | Remediation (not implemented) |
|---|---|---|---|---|
| High | PE-10: proxy in-process; agent restart drops proxied traffic | `internal/cli/agent.go:139`; no `dso proxy` cmd | [I] | ADR-006 separate supervised proxy; S12 soak |
| High | Zero hosted CI on 254 commits; DCO fails on all (0 sign-offs) | `git log main..HEAD` | [X] | Owner decision on sign-off strategy, then PR and green CI |
| High | Runtime-critical paths verified only with fake daemon | N19, crash recovery, rolling handoff | [I][CI] | Real-Docker lane beyond S1–S3 (file delivery, crash, proxy) |
| Medium | Test suite not hermetic or portable: `pkg/config` requires `/var/run/docker.sock` to exist (`config_test.go:46`); `TestResolveConfig` depends on `$HOME`; Unix socket paths built under `t.TempDir()` exceed macOS's 104-byte limit; a nil-pointer **panic** in `ledger_wiring_test.go:439` after a failed ledger open aborts the whole `internal/agent` package | various | [X] | Skip on `runtime.GOOS != "linux"` with explicit reasons; short socket dirs; `t.Fatal` before dereference |
| Medium | `test/harness` fails `go vet` on non-Linux: `ignoreTerm` defined only in `ignoreterm_linux_test.go` | `test/harness/process_test.go:49` | [X] | Add a non-Linux stub |
| Medium | Durable audit silently disabled on any open error, including a broken chain | `cli/agent.go:358-365` | [I] | Expose in `dso status`/metrics; consider refusing start under a policy flag |
| Medium | Oversized hot-path files (controller 2,528; rest 1,806; central 1,455; trigger 1,180; state_tracker 1,223 LOC) | — | [X] | Split by phase after qualification, not before |
| Medium | Stale "UNWIRED LIBRARY" package doc in a security-relevant package | `internal/ledger/ledger.go:6-9` | [I] | Doc correction |
| Low | `Authenticator.Verify` returns nil when no token is configured | `internal/auth/auth.go:27` | [I] | Return error; callers already use `Enabled()` |
| Low | Audit sink follows symlinks / accepts non-regular files | `audit/durable.go:141` | [I] | `O_NOFOLLOW`, `Lstat` regular-file check |
| Low | Known load-sensitive tests (`pkg/vault TestConcurrentWriters_DistinctKeys_AllPreserved`; the watcher batched-list test fixed in `bfd238a`) | — | [R] | Deterministic sync instead of timing |
| Low | Unwired `internal/polling` retained | — | [R][I] | Remove or wire (Phase 4 "dead surface") |
| Info | Orphan untracked WebUI chunk | §2.1 | [X] | Clean before the next asset build |

No deadlock, goroutine leak or unbounded queue was **confirmed** in this assessment. I did not run `-race` (the macOS failures prevent a clean full run), so concurrency claims rest on the reported Linux race runs [R].

---

## 7. Testing and CI assessment

### 7.1 Executed here [X] (macOS arm64, Go 1.27.4; repo pins toolchain go1.26.11 with `GOTOOLCHAIN=auto`)
- `go build ./...`: **pass**.
- `go vet ./...`: **fail** (only `test/harness`, platform stub missing).
- `gofmt -l`: **clean**.
- `go test -count=1 -short ./...`: 39 packages ok, **9 FAIL**: `internal/agent` (Linux ledger key, socket-path length, panic), `internal/cli` (socket paths, `$HOME`), `internal/core` (`/private` symlink path comparison), `internal/injector` (`TestInjectScript_RequireTmpfs`: BSD vs GNU tool exit code), `internal/ledger` (Linux key; `TestS2_StaleTemps`), `internal/setup` (Linux-only key inspection, ownership), `internal/store/sqlite` (2 known), `pkg/config` (needs docker.sock), `test/harness` (build). 145 `--- FAIL` lines. **Every failure I inspected is platform or environment-dependent; none is evidence of a Linux product defect, but none is evidence of a pass on Linux either.**
- Passing and security-relevant: `internal/server`, `internal/audit`, `internal/webuiauth`, `internal/crypto`, `internal/centralsvc`, `internal/watcher`, `internal/rotation`, `internal/proxy`, `internal/providers`, `pkg/provider`, `pkg/security`, `pkg/vault`.
- `scripts/validate-cli.sh`: **fail** at HEAD.
- CLI reference generation: no drift.

### 7.2 Hosted CI: PR #73 at `07b42b3` (2026-11-09) [CI]
| Job | Result | Cause |
|---|---|---|
| Docker Integration (S1–S3) | **pass** | `TestS1_ComposeServiceAdoption`, `TestS2_EnvSecretInjection`, `TestS3_RotationStrategies/{rolling,restart,signal}` |
| Per-Package Coverage | pass | — |
| Build & Test | fail | generated CLI docs drift (missing `docker dso system doctor` entry) |
| CLI Guard | fail | legacy-command pattern matches in docs |
| Lint | fail | errcheck in `internal/centralsvc/activestate_test.go` (many) |
| Security Scan | fail | gosec findings (central lock / restore code) |
| Web UI | fail | vitest job failed (stderr from login/secrets tests; exact assertion not extracted) |
| Code Coverage | fail | `TestAgent_RESTStartFailureUnwindsAndReturns`, `TestAgent_StartsAndShutsDownCleanlyOnCancel`, `TestAgent_RESTAddressInUseAbortsStartup`, `TestResolveConfig`, 3 sqlite displace/publish tests |
| DCO / DCO Sign-off | fail | no `Signed-off-by` |
| Coverage Gate, Stability | skipped | — |

No workflow run exists for `feature/m{1..4}-development` (`gh run list`). `integration.yml` triggers only on PRs/pushes to `main`, so the milestone branches can never get Docker CI without a PR.

### 7.3 Quality of the guarantees
- Strong: decision-table tests for auth (`rest_default_closed_test.go`), IPC tier completeness test, OpenAPI contract test, ledger bridge crash-window tests (TW1–TW15), recovery-scan matrix, plaintext-at-rest scans.
- **False-confidence risk:** every Docker interaction in the rotation and N19 suites runs against fakes. S1–S3 seed the cache directly (the doc says so in `m0-docker-ci-plan.md:102`). The guarantees most users care about (no secret in UpperDir, zero-downtime with proxy, crash during rotation) have no executed real-daemon test.
- Coverage figures (74.6–76.4%) are [R] and include large test-helper and fake-heavy packages. They should not be read as data-plane coverage.

### 7.4 The 3 "known non-zero scanner exits"
govulncheck exit 3 (2 Docker-daemon advisories, already allowlisted in CI, see §5.5); OSV exit 1 (same module, presumably); gitleaks exit 1 (49 findings tied to undefined N7/N8). **Status at HEAD: not re-run, [R].** They are neither resolved nor formally accepted; the CI allowlist is a de-facto acceptance that contradicts the records.

---

## 8. Product gaps

| Gap | Existing | Missing | Dependencies | Implications | Needed for first release? | Priority |
|---|---|---|---|---|---|---|
| PE-10 proxy lifecycle | In-process proxy, routing handoff | Separate process, control socket, upgrade without dropping listeners | ADR-006 approval; real Docker soak | Agent restart = outage for proxied ports; contradicts "zero-downtime" claims | Yes, or docs must drop the claim | High |
| Secret-delivery diagnostics | `status`, doctor, troubleshooting guide | Per-service "why isn't my secret delivered" view (gate state, tmpfs check, last delivery error, ledger desired/applied) | None (read-only) | Operator MTTR | Yes (cheap, high value) | High |
| D1 read-only/operate split | None | New authz model + ADR | Owner ADR | dso-group/bearer = full control | No, if single-operator is documented | Medium |
| D4 per-person identity | None (credential fingerprint only) | Accounts, issuance, revocation | D1 | Audit attributes credentials, not people | No | Low |
| G025 keyed audit | Unkeyed chain | Key custody, verifier, anchor | Key-custody design | Tamper-evidence weak against host root | No (document) | Medium |
| Central-store agent consumption | CLI-only store | Provider adapter, key access by agent, lock coordination | Root-key custody in agent process | Local mode and central store are separate stories | No | Medium |
| Remote vault API | None | Network API, authn/z | D1/D4 | — | No | Low |
| Enterprise RBAC/SSO/MFA | None | All | D1/D4 | — | No | Low |
| Multi-host | None | All | — | — | No | Low |
| KMS/HSM, root-key rotation | File/passphrase providers | Rotation, KMS adapters | — | Key compromise = re-encrypt manually | No (document procedure) | Medium |
| Shell-less images (N19 F4) | Fail-closed refusal | Static helper | Owner authorisation | Distroless users cannot use file mode | No (document) | Medium |
| **Newly found:** non-Linux dev/test portability | — | Platform skips | — | Contributors on macOS see 145 failures | No | Medium |
| **Newly found:** CI branch coverage | integration.yml main-only | Run on feature branches or `workflow_dispatch` use | — | Milestones verified only locally | Yes | High |

---

## 9. Production qualification (runtime and release gates, separate from development)

| Gate | Status at HEAD | Evidence |
|---|---|---|
| Real-Docker N19 qualification (gate, tmpfs, exec injection, UpperDir scan) | **Not executed** | [I] no test in hosted lane |
| Real-Docker integration beyond S1–S3 | **Not executed** for HEAD; S1–S3 passed once at `07b42b3` | [CI] |
| Crash-harness qualification | Not executed; harness fixed test-only in `e1d1aa3` | [I] |
| Live systemd | Not executed | [R] |
| Hosted CI on the release candidate | **Never run on M1–M4**; failing on PR #73 | [CI] |
| DCO compliance | 0/254 commits signed | [X] |
| N7/N8 credential review | Undefined in repo; owner action | [I] |
| Docker advisory acceptance | De-facto allowlisted in CI, "not accepted" in records | [I] |
| Release signing (keyless) | `release.yml` exists; not exercised for this line | [I] |
| Proxy restart soak (S12, 0 failed requests) | Not possible until PE-10 | [I] |
| Production release approval | Not given | [R] |

---

## 10. Documentation assessment

**Contradictions and overclaims** [I]:
1. `README.md:42` "Production-Ready" vs every milestone record ("Not production-ready").
2. `README.md:21,34,213,302,386,571`: "zero-downtime rolling … default", recommended for "production databases". This contradicts N19 §7 (zero-downtime only with proxy-owned ports; restart is not zero-downtime), PE-10 and the roadmap acceptance that stateful + rolling should be BLOCKED.
3. `README.md:32` "detect secret changes in <5s": no measured evidence found.
4. `ROADMAP.md:43-67`: "Observability … Not yet available" (metrics exist); "Optional web dashboard" planned (it exists); "Signed releases — every release binary is signed" (not exercised for this line).
5. `docs/milestones/m4-verification-record.md`: "local only, not pushed" (it is pushed).
6. Milestone records: Docker advisories "not accepted or suppressed" vs `.govulncheck-allowlist.txt`.
7. `internal/ledger/ledger.go:6-9` "UNWIRED LIBRARY" (it is wired).
8. `docs/product-evolution/current-architecture-audit.md:172` "PE-03 then rotates everything on start": superseded by the M1 ledger on Linux, still true in degraded mode.
9. **Three incompatible "M" numbering schemes:** (a) `m0-owner-approval-checklist.md` (M1 = PE-01/PE-11, M2 = ledger, M3 = eligibility, M4 = proxy/ADR-006); (b) `production-readiness-roadmap.md` Phases 0–4; (c) the executed milestones (M1 rotation/security, M2 central store, M3 control plane, M4 diagnostics). `m4-scope-inventory.md §1` acknowledges the collision.
10. M2 freeze record's stash description (6 entries) vs the current 2.

**Missing:** M0 and M1 checkpoint records; an index tying milestone → commit → evidence location; N7/N8 definitions; locatable verification evidence; a single "known unsupported configurations" page for operators (shell-less images, non-tmpfs file mode, macOS agent).

**Recommended authoritative sources:**
- Status: `docs/milestones/*` (records) together with `deferred-production-qualification.md`.
- Design contracts: `docs/design/n19-managed-delivery.md`, `m1-ledger-reconciliation.md`, `m3-control-plane-decisions.md`.
- Findings register: `docs/product-evolution/current-architecture-audit.md` with an M1–M4 status column added.
- README and ROADMAP should defer to those and stop asserting readiness.

---

## 11. Recommended next milestone

**Naming:** the repo has no single convention, so I avoid assigning "M5" unilaterally. I recommend naming it against the readiness roadmap: **"Phase Q: Operator reliability, delivery diagnostics, proxy lifecycle and qualification preparation"**. Use "M5" only if the owner confirms the executed-milestone line (c) is canonical. Product work and runtime qualification are kept in separate tracks.

### Track A: product implementation (Docker-free testable)

**A0. CI integration readiness (prerequisite).**
- *Problem:* 254 unsigned commits; CI never run; guard, lint and vet failures.
- *Scope:* fix the `test/harness` vet stub, the `validate-cli.sh` hits, the errcheck lint, platform skips with reasons, the panic in `ledger_wiring_test.go:439`; run CI on a branch via `workflow_dispatch`, or a draft PR from `feature/m4-development` superseding PR #73.
- *Acceptance:* all ci.yml/coverage.yml/integration.yml jobs green on the candidate SHA. *Tests:* existing. *Complexity:* Low–Medium. *Owner approval:* **yes** for the DCO approach and PR #73 disposition.

**A1. Secret-delivery diagnostics** (`dso diagnose delivery <service>` plus `GET /api/delivery/<service>`, read-only).
- *Existing:* status, doctor, journal, ledger, gate labels (`dso.gate`), `managed_delivery.go` reconcile.
- *Missing:* one per-service view: desired vs applied version identity (no values), last journal transition, gate state (armed/released/timed out), tmpfs presence at each destination, last delivery error class, unsupported-image reason, ledger mode (enabled/degraded + cause).
- *Acceptance:* every state in N19 §2 and every unsupported reason in §5 maps to a distinct, documented output; no secret value, path-free JSON; exit codes stable; OpenAPI updated with drift test.
- *Tests:* table tests over fake inspect data; a redaction test. *Complexity:* Medium. *Owner approval:* no (read-only, no new trust model).

**A2. Recovery and reconciliation usability.**
- *Problem:* `critical_error` and preserved-unknown transitions need operator action; the runbook (`MANUAL-RECOVERY-RUNBOOK.md`) is long.
- *Scope:* `dso recovery list/explain` (read-only), surfacing durable-audit disabled state in `dso status` (from §5.4b).
- *Acceptance:* every journal terminal or stuck state yields a runbook anchor. *Complexity:* Medium. *Owner approval:* no for read-only; **yes** for any action verb.

**A3. Bounded reliability fixes.** `Authenticator.Verify` semantics; audit sink `O_NOFOLLOW` and regular-file checks; ledger package doc; split `controller.go` only after A0 is green. *Complexity:* Low. *Owner approval:* no.

**A4. PE-10 proxy lifecycle (gated).** Implement ADR-006 only after approval: a separate `dso proxy` process without the Docker socket or secret values, a root-only control socket, the in-process proxy retained as fallback. *Acceptance:* S12 (0 failed proxied requests over agent restart at 50 rps), which needs Track B. *Complexity:* High. *Owner approval:* **yes** (M4-1/M4-2 unticked).

**A5. Documentation truth pass.** Correct README/ROADMAP claims (§10.1–4), add a milestone index and an unsupported-configurations page. *Complexity:* Low. *Owner approval:* yes for public positioning text.

D1/D4/G025: **not in this milestone**, unless the owner targets multi-operator deployments. Document the single-operator boundary (dso group = full secret read) instead.

### Track B: qualification (separate, needs infrastructure decisions)
1. Extend the hosted Docker lane: N19 file delivery on busybox/alpine/debian, with a negative test on distroless; UpperDir byte scan; restart-strategy downtime measurement.
2. Crash harness in an ephemeral runner or disposable VM (`DISPOSABLE-VM-EXECUTION-PLAN.md`), only after N7/N8 are resolved.
3. Live systemd unit test in a VM.
4. S12 soak after A4.
5. Scanner re-baseline at the candidate SHA, with an explicit accept/reject per advisory.

**Dependencies:** A0 → everything; A4 → B4; B2 → N7/N8 resolution.

---

## 12. Owner decisions (only those that genuinely need approval)

1. **Integration path and DCO.** Re-sign 254 commits (history rewrite on pushed branches), squash-merge with a signed-off squash, or waive DCO for this merge; and close or supersede PR #73 (stale at `07b42b3`). *Blocks all hosted verification.*
2. **N7/N8.** Define them in-repo and decide remediation (rotate, purge history). They already gate VM qualification, and the branches are already on `origin`.
3. **Docker advisories GO-2026-4883/4887.** Formally accept (matching the CI allowlist) or not (then CI must fail).
4. **ADR-006 / PE-10.** Approve the separate proxy process (M4-1) and the S12 exit criterion (M4-2), or approve removing "zero-downtime" claims for agent restarts.
5. **Public positioning.** Approve README/ROADMAP corrections (remove "Production-Ready", qualify "zero-downtime").
6. **Milestone naming.** Pick one canonical scheme.
7. Deferred unless multi-operator deployment is a goal: D1, D4, G025, shell-less helper (F4), central-store agent consumption.

---

## 13. Final readiness matrix

| Dimension | Rating | Basis |
|---|---|---|
| Development maturity | **High** for scope delivered | Broad, well-structured implementation; honest internal docs [I] |
| Architectural maturity | **Medium-High** | Clear authority model (journal vs ledger), fail-closed defaults; PE-10 coupling and oversized hot-path files remain [I] |
| Security maturity | **Medium** | Strong control-plane defaults and encryption; single credential class, unkeyed audit, unresolved N7/N8, scanner state unverified at HEAD [I][R] |
| Reliability maturity | **Medium (unqualified)** | Crash and recovery design thorough; no real-daemon crash or restart evidence [I] |
| Test maturity | **Medium** | Large unit suite with strong guarantees in places; Linux-only, not hermetic, data plane fake-only; 9 packages fail off-Linux [X] |
| Operational maturity | **Medium-Low** | doctor/status/audit tooling present; no delivery diagnostics, proxy outage on restart, token rotation requires restart [I] |
| Production qualification | **Not started** for HEAD | §9 all open; only S1–S3 once at a stale commit [CI] |
| Release readiness | **Not ready** | No green CI, DCO failure, open release blocker (N19), overclaiming docs, owner decisions pending |

*End of assessment.*

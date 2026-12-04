# DSO: DCO and Hosted-CI Integration Decision Record

- **Date:** 2026-11-17
- **Type:** Read-only investigation. No git history, branch, PR, workflow, setting or waiver was changed. This file is the only artifact created.
- **Scope:** How to get the M1-M4 line (`feature/m4-development`) through DCO and hosted CI into `main`. Nothing here executes that plan.
- **Evidence sources:** local `git` (read-only), `gh` read-only API calls, the workflow files at `da9dff8`, the logs of the PR #73 runs, and local Docker-free checks run on a `git archive` export of `da9dff8` in a scratch directory outside the repo.

Labels used below:
- **CONFIRMED (repo):** verified directly from this repository, its workflow files or the GitHub API.
- **DOCUMENTED (app):** the publicly documented behavior of the standard DCO GitHub App (`dcoapp/app`, check URL `probot.github.io/apps/dco/`). This repo's App installation settings can't be read through `gh`.
- **UNKNOWN:** could not be verified without a side effect or more access.

---

## A. Executive recommendation

**The safest compliant strategy is a two-stage plan. It does not rewrite any existing history and does not waive anything.**

1. **Get the CI signal first, with no history change.** Open a **draft** PR from the already-pushed `feature/m4-development` (`da9dff8`) to `main`. All CI jobs then run against the real M4 commits. Expect both DCO checks to fail on that PR. Use it only for CI signal and never merge it. Fix the real CI failures (section G) on `feature/m4-development` with new commits created with `git commit -s`.
2. **Integrate with a signed integration commit (Option B2).** Create a new branch from current `main` with one new commit (or a few logical commits) whose tree is byte-identical to the final M4 tip. The owner authors and signs it off, and the author name and email exactly match the `Signed-off-by` line. The commit message states that it imports `feature/m4-development @ <sha>` (tree `<tree-sha>`) and summarizes the AI co-author attribution. Open the real PR from that branch. Keep `feature/m4-development` and the `checkpoint/*` branches untouched as the provenance record.

This is genuinely compliant **only because every commit in `main..HEAD` has one human author and committer**: the repository owner, using 1 email address and 2 spellings of their name. It is **not** a general pattern. One person's sign-off certifies only that person's own contribution. It does not stand in for any other contributor's DCO declaration. If any other human author appears in the range, B2 is insufficient for their commits.

Before stage 2, the owner must personally confirm two things: (a) they can make the DCO certification for AI-assisted content (234 of 254 commits carry `Co-Authored-By:` AI trailers, and an AI cannot sign the DCO), and (b) their employer does not hold rights that conflict with this, since all commits use a corporate email domain.

**Rejected:**
- **Option A** (re-sign 254 commits): it rewrites every SHA that milestone evidence cites, affects 13+ branches, and risks failing the DCO App's name match.
- **Option C** (waiver): a self-waiver by the only maintainer of the project's own gate.
- **Clicking "Squash and merge" on a red PR:** this is Option B1, and it is a de-facto waiver (see C.3).

---

## B. Verified Git baseline

| Item | Value (verified 2026-11-17) | Matches prior assessment? |
|---|---|---|
| Repo root | `/Users/mdumair/Personal_Work/Antigravity_Work/dso` | n/a |
| Current branch | `feature/m4-development` | Yes |
| HEAD | `da9dff8e095365847b0d86a1be1bb48876065159` | Yes |
| HEAD tree | `e89ea47656759b2acd8ada7d336f44c753bcfc56` (record for later tree-equality checks) | new |
| `origin/feature/m4-development` | `da9dff8…` (0 ahead / 0 behind; fully pushed) | new |
| `main` = `origin/main` | `1dfc8c558eb1020f948e09a905f769466598a84c` | Yes |
| merge-base(main, HEAD) | `1dfc8c5` (M4 line is a pure fast-forward candidate) | n/a |
| Commits `main..HEAD` | 254 (0 merge commits) | Yes |
| Commits with `Signed-off-by` | 0 / 254 | Yes |
| Working tree | 2 untracked files: `docs/reviews/DSO-COMPLETE-PROJECT-ASSESSMENT.md` and a stray WebUI build chunk `internal/webui/assets/_next/static/chunks/app/secrets/page-53540cde54e8d714.js`. The committed tree references `page-525e597bf0f658f4.js`, so the stray chunk is not part of HEAD. Both left untouched. | Yes |
| Stashes | 2 (`stash@{0}` on `feature/webui-phase1 @ 07b42b3`, `stash@{1}` on `main @ 0a3a2fd`). Not touched. | new |
| Tags | `v3.5.2` … `v3.5.24` (none inside `main..HEAD`) | n/a |
| Remote | `origin` = `github.com/docker-secret-operator/dso` (public) | n/a |
| Local branches | `a-`, `feature/m4-development`, `feature/web-ui`, `feature/webui-phase1`, `main` | n/a |
| `main` branch protection | **None**: `GET /branches/main/protection` returns 404 "Branch not protected", and the rulesets list is empty | **new, material** |
| Caller's repo permission | `admin: true` (gh login is the sole Lead Maintainer listed in `MAINTAINERS.md`) | new |
| Merge methods enabled | merge, squash, rebase. The squash message is `COMMIT_MESSAGES`. `web_commit_signoff_required: false` | new |

**Branch discrepancy reconciled:** the current branch really is `feature/m4-development` at `da9dff8`. `feature/webui-phase1`, local and remote, sits at `07b42b3`. That is PR #73's head, a strict ancestor of HEAD, and **174 commits behind** it. There are 80 commits in `main..07b42b3`. The repository state **has not materially changed** since the prior assessment. All of its reported SHAs and counts reproduce exactly.

**PR #73 (read-only):** OPEN, not draft, base `main`, head `feature/webui-phase1 @ 07b42b3`, 80 commits, 577 files, +104,180/−1,125, `mergeable: MERGEABLE`, `mergeStateStatus: UNSTABLE`, no reviews, created and last updated 2026-11-09T16:03Z. It is the only open PR, and the repo has no closed or merged PRs.

**Historical context:** `main` contains only 3 signed commits out of 189 non-merge commits. DCO has never been enforced in practice, because `main` was built by direct pushes, where the in-repo DCO job does not run.

---

## C. DCO workflow analysis

**There are two independent DCO gates.** Both reported a failure on PR #73.

### C.1 In-repo Actions job: `CI / DCO Sign-off` (`.github/workflows/ci.yml`, job `dco`), CONFIRMED (repo)

| Question | Answer |
|---|---|
| Trigger | Runs only when `github.event_name == 'pull_request'`. The workflow triggers on `pull_request` to `main` (default types: opened, synchronize, reopened) and on `push` to `main`, where this job is skipped. |
| Which commits | Every commit in `git rev-list <PR base.sha>..<PR head.sha>`, not only the head commit. |
| Merge commits | Skipped (any commit with more than 1 parent). |
| Validation | Only checks that some line matches `^Signed-off-by:` (case-insensitive). **No name or email check, and no comparison with the author or committer.** |
| Squash commit | It never sees a GitHub merge-time squash commit: that commit is created on `main`, and the job doesn't run on push. A squash commit pushed as the PR head is checked like any other commit. |
| Signed squash over unsigned earlier commits | If the PR's commit list still contains the unsigned commits, it fails. If the PR's head branch contains only the signed squash, it passes. |
| Multiple authors under one sign-off | Accepts it mechanically, because it has no identity check. That is a gap in the check, not a policy permission. |
| Draft PRs | Run. `pull_request` events fire for drafts, and the job has no `draft` condition. |
| Required? | **No.** `main` has no protection, so no check is required. |

### C.2 External GitHub App: `DCO` (check-run app slug `dco`, conclusion `action_required`)

- CONFIRMED (repo): the App is installed and active on this repo. On PR #73 it reported that all 80 commits lack a sign-off. There is no `.github/dco.yml`, so the App runs with its default configuration.
- DOCUMENTED (app), not verified for this installation:
  - Runs on `pull_request` opened, synchronize and reopened, plus check re-requests.
  - Checks **every** non-merge commit in the PR.
  - Requires the `Signed-off-by` **name and email to match the commit author**. The email comparison is case-insensitive.
  - Skips bot authors. By default, repo members are not exempt.
  - Optional remediation commits (`allowRemediationCommits`) are off by default.
  - A user with write access can use a **"Set DCO to pass"** override on the check run.
  - Runs on draft PRs.
- UNKNOWN: whether this installation changes any of those defaults through org-level configuration. Also unknown: whether the App evaluates all 254 commits. GitHub's PR-commits API lists at most 250 commits, so for a PR of 254 the App's coverage of the first 4 commits is unverified.

### C.3 Answers to the 9 questions (both gates)

1. **Every commit or only HEAD?** Every commit, for both gates.
2. **Squash commit validated?** Only if the squash commit is in the PR's own commit list. The squash that GitHub creates at merge time is checked by neither gate.
3. **Signed squash with unsigned earlier commits in the PR?** Fails. Squashing at merge time does **not** clear a red DCO check on the open PR. Merging anyway is possible only because `main` is unprotected and the owner is admin. That makes it a silent waiver, not compliance.
4. **Identity relationships checked?** The Actions job: no. The App: yes, the sign-off must match the author (DOCUMENTED).
5. **One sign-off covering several authors in a squash?** The Actions job would accept it. The App sees a single commit whose author matches the signer and would accept it too. Neither gate can detect that other authors exist. **Accepting this is a legal and policy question, not a CI question.** Under the DCO, a sign-off is a personal certification.
6. **Each contributor's own sign-off required?** By policy, yes: `CONTRIBUTING.md` §4 says "All commits **must** include a `Signed-off-by` line", and the "Signed" checklist item says "Every commit has a DCO sign-off". Mechanically, only per commit, and identity is checked only by the App.
7. **Documented waiver or exception mechanism?** **None.** `CONTRIBUTING.md`, `GOVERNANCE.md`, `MAINTAINERS.md`, `.github/WORKFLOW_DOCUMENTATION.md` and the PR template contain no waiver policy. `GOVERNANCE.md` lets Lead Maintainers "Merge PRs without approval from other maintainers", but that is about reviews, not DCO.
8. **Draft PRs?** Both gates run on drafts. The Actions job: CONFIRMED by its configuration. The App: DOCUMENTED.
9. **Exact trigger event?** The Actions job runs on `pull_request` (opened, synchronize, reopened) targeting `main`. The App runs on `pull_request` webhooks, plus re-runs of its own check run.

---

## D. Three-option comparison

Facts that drive this table:
- 1 unique author email and 1 unique committer email across all 254 commits (2 name spellings, both the same human, corporate domain).
- Author email equals committer email on all 254 commits.
- 0 merge commits. 0 GPG-signed commits.
- 234 commits carry AI `Co-Authored-By:` trailers (189, 38 and 7 across three AI model names). There are no human co-author trailers.
- Commit messages contain no secrets. The 4 regex hits are prose about password-hash handling.

| | **A. Re-sign all 254 commits** (`rebase --signoff`) | **B. Signed-off squash** (B1: GitHub squash button on a red PR; **B2: pre-built signed integration commit on a new branch**) | **C. DCO waiver** |
|---|---|---|---|
| **DCO compliance** | Compliant in substance (sole human author). **Mechanical risk:** `--signoff` signs with the current `user.name` (the shorter spelling), while 246 commits' author name is the longer spelling. Under the App's documented name-match rule, those 246 could still fail unless the identity is set to the author name first. | B1: **not compliant.** The PR stays red, and merging is a de-facto waiver. B2: **compliant in substance only because there is one human author.** It passes both gates. It does **not** represent any other contributor's declaration, and none exist here. | Not compliant. The gate is bypassed. `CONTRIBUTING.md` has no waiver provision. |
| **Contributor attribution** | Preserved per commit: authors and AI co-author trailers stay on each commit. | Collapsed into one commit on `main`. B2 should carry an aggregate summary of the AI co-author attribution and a pointer to the preserved source branch. | Preserved, but each commit is unsigned. |
| **History preservation** | **Destroys SHA continuity.** All 254 SHAs change. Milestone docs and checkpoints cite SHAs (≥3 docs cite `da9dff8`, `bfd238a`, `470ab67` or `07b42b3`; 5 files under `docs/milestones` contain SHAs). 13 remote branches contain the range, including `checkpoint/m1-470ab67` and `checkpoint/m2-frozen`. Old SHAs survive only on branches nobody rewrites. | Original history kept intact on `feature/m4-development` and `checkpoint/*`. `main` gets one commit (or a few), so `git bisect` granularity on `main` is lost and the source branch must be used for archaeology. | Fully preserved. |
| **CI compatibility** | PR runs on 254 rewritten commits. Same CI result as the original tree. App coverage above 250 commits is UNKNOWN. | B2: 1 commit, no 250-commit cap issue, CI result identical to the M4 tree (verify tree-SHA equality). | Same CI as the M4 tree. DCO checks stay red, or are set to pass through the App override. |
| **Operational risk** | High: force-push or new branch for 254 commits, re-pointing references, possible identity mismatch, and stale local clones and stashes (2 stashes reference `07b42b3` and `0a3a2fd`). | B2: low. A new branch plus 1 commit. Rollback = delete the branch or close the PR. No existing ref changes. | Low technically. |
| **Governance implications** | Retroactive certification months after authoring. Acceptable for a sole author, but should be stated explicitly. | B2: explicit, auditable certification at integration time. Precedent: acceptable only for single-human-author imports, and should be written down as such. | **Highest.** The sole maintainer waives their own project's gate. That weakens any future "all PRs must pass DCO" claim and is visible in public check history. |

---

## E. Hosted CI execution plan (test the real candidate without merging)

**Workflow triggers (CONFIRMED (repo), at `da9dff8`):**

| Workflow | Triggers | `workflow_dispatch` | Notes |
|---|---|---|---|
| `ci.yml` (CI) | `push`/`pull_request` → `main` | **No** (on `main` either) | Jobs: Build & Test, Lint, CLI Guard, Security Scan, Web UI, DCO Sign-off. Stability Tests run only on push to `main`. Secrets: none. |
| `coverage.yml` (Code Coverage) | `push`/`pull_request` → `main` | **No** | Coverage job runs `go test -race ./...` (no `-short`) with a ≥60% total gate. Coverage Gate depends on it. Per-Package analysis is informational. Secrets: `CODECOV_TOKEN` (skipped for forks), `GITHUB_TOKEN`. **Side effect: posts a PR comment**, drafts included. |
| `integration.yml` (Docker Integration) | `push`/`pull_request` → `main`, `workflow_dispatch` | Declared, but the file is **not on `main`** (`main` has only ci, coverage and release) | Registered and active since PR #73's run. GitHub documents that `workflow_dispatch` requires the workflow file on the default branch, so **it cannot be dispatched now**. Not attempted. Uses the runner's real Docker; no secrets. |
| `release.yml` | tag push `v*` | n/a | Must not be triggered; tags only. |
| `ui-tests.yml` | n/a | n/a | Registered as active, but the file no longer exists at `da9dff8` (added in `eb8b288`, later removed). Stale registration; harmless. |

Answers:
1. **Draft PR to `main`:** all `pull_request` jobs run on drafts. Nothing in these workflows filters on `draft`. This is the most faithful way to exercise ci.yml, coverage.yml and integration.yml together.
2. **`workflow_dispatch`:** only integration.yml declares it, and it can't be dispatched until the file is on `main`.
3. **Dispatching ci.yml or coverage.yml against another ref:** not possible. Neither declares `workflow_dispatch` on `main`.
4. **Temporary validation branch off `main` with the M4 tree:** feasible. CI only runs if a PR to `main` is opened from it, because push triggers are `main`-only. It brings no advantage over a draft PR from the already-pushed `feature/m4-development`, and it adds a ref to clean up. Use it only as the B2 integration branch.

**Recommended procedure:**
- **E-1.** Owner opens a **draft** PR `feature/m4-development → main`, titled e.g. "CI validation only, do not merge". Expected: DCO Sign-off and the DCO App fail (known); everything else gives real Linux signal. Accept the coverage bot comment.
- **E-2.** Fix the failures on `feature/m4-development` with **`git commit -s`** commits. Each push re-runs the PR. Concurrency cancels superseded integration runs.
- **E-3.** Once everything except DCO is green, build the B2 branch: from `main`, one commit whose tree equals the green M4 tip. Check this with `git rev-parse <new>^{tree}` against `git rev-parse <m4-tip>^{tree}` (today `e89ea47…`). Owner's identity must match the sign-off. Open the real PR. Expect all checks green, DCO included.
- **E-4.** Close the E-1 draft PR as superseded.
- **Do not** edit workflows to add `workflow_dispatch`, relax `-short`, or loosen any threshold as part of this.

---

## F. PR #73 disposition (recommendation only; nothing done)

- It is a stale subset: head `07b42b3` is an ancestor of HEAD and is **174 commits behind**. It contains 80 of the 254 commits. Same merge-base (`1dfc8c5`).
- Its results: Docker Integration **passed**: S1, S2 and S3 (rolling, restart, signal) all ran with `--- PASS`, so the S1-S3 lane genuinely works on hosted runners. Build & Test, Lint, CLI Guard, Security Scan (6 gosec issues), Web UI (asset drift; 130/130 vitest passed), Code Coverage (`internal/cli` and `internal/store/sqlite` failed), DCO Sign-off and the DCO App all **failed**.
- **Retargeting it is not recommended.** Pointing `feature/webui-phase1` at a new head would mean force-pushing or advancing a shared branch. The PR's existing check history belongs to `07b42b3` and would not carry over to the new head anyway. Reviews: none to preserve. Any CI history or reviews tied to a new head start fresh in all cases.
- **Recommended sequence:**
  1. Leave it open and untouched until the E-1 draft PR exists.
  2. When the B2 PR is opened, comment on #73 "Superseded by #N" and close it without merging.
  3. Keep the `feature/webui-phase1` branch, since `stash@{0}` is based on it.

---

## G. Outstanding CI failures, reclassified

Current HEAD = `da9dff8`. Local checks ran on a `git archive` export with **go1.27.4/darwin-arm64**. CI uses go1.26.11 (go.mod `toolchain`) on ubuntu, and golangci-lint v2.12.2 versus v2.15.0 locally.

| # | Item | At stale PR #73 (`07b42b3`, hosted Linux) | At current HEAD (`da9dff8`) | Classification |
|---|---|---|---|---|
| 1 | CLI doc drift (`make docs`) | Failed | `scripts/generate-docs.go` regenerated **0 changes** | **Resolved** |
| 2 | CLI Guard (`scripts/validate-cli.sh`) | Failed | Fails: legacy `dso-agent` (service name) string in `docs/cli.md`, a DRAFT decision doc, `docs/operations/audit-and-delivery-troubleshooting.md`, `docs/product-evolution/m0-docker-ci-plan.md`, and remediation strings in `internal/setup/doctor_{audit,rotation,state}.go` | **Confirmed at current HEAD** |
| 3 | golangci-lint errcheck/staticcheck/unused | 448 errcheck, 22 staticcheck, 4 unused, 3 govet | 496 errcheck (149 in non-test files, 61 of them in `internal/cli/central.go`), 26 staticcheck, 5 unused, 4 govet (`reflect.Ptr` inline, possibly new with lint 2.15) | **Confirmed at current HEAD** (govet subset is linter-version dependent) |
| 4 | gosec | 6 issues | Local gosec (dev build) crashes under go1.27 | **Unknown** at HEAD |
| 5 | govulncheck / allowlist GO-2026-4883, -4887 | Not the failing step | The allowlist lists both IDs with a justification. The only inconsistency is a stale `ci.yml` comment citing GO-2026-5668 as an example, which the allowlist says was removed. govulncheck not run (it needs a network DB fetch). | **Previously reported, not reproduced** as a failure (cosmetic comment drift only) |
| 6 | Web UI asset drift | Failed | Not runnable without `npm ci` and a build. The committed tree is internally consistent (the stray untracked chunk is not referenced). | **Unknown** at HEAD |
| 7 | WebUI unit tests | 130/130 passed | Not run | **Previously reported, not reproduced** (they passed at #73) |
| 8 | Coverage job | Failed because tests failed (`internal/cli`, `internal/store/sqlite` on Linux) | Linux result unknown | **Confirmed only at stale PR #73**; Unknown at HEAD |
| 9 | `go vet ./...` | n/a | Fails on macOS only: `test/harness/process_test.go` uses `ignoreTerm`, which is defined only in `ignoreterm_linux_test.go` | **Confirmed at current HEAD, macOS-only.** Not a hosted-CI failure (Linux), but it breaks `go vet`/`go test` for macOS contributors |
| 10 | 9 failing Go packages (`go test -short`, no `dockerint`) | n/a | Reproduced: `internal/{agent,cli,core,injector,ledger,setup,store/sqlite}`, `pkg/config`, `test/harness` (build); 145 `--- FAIL` lines. Causes seen are macOS-environmental: "host-local key management requires Linux", unix socket path too long (`bind: invalid argument` under `/var/folders`), no `/var/run/docker.sock`, `/private` symlinked tmp, tmpfs and ownership assumptions | **Confirmed at current HEAD on macOS**; Linux status **Unknown** (E-1 will tell) |
| 11 | nil-pointer panic in `internal/agent` tests | n/a | Reproduced: `TestConvergence_V3DispatchCompleted_RedeliveryAndRepollAreStable` panics in `ledger.(*Versions).Get` after ledger-key setup fails on macOS. Test robustness defect: it should `t.Fatal`, not dereference nil | **Confirmed at current HEAD** (trigger is platform-specific; the defect is real) |
| 12 | Linux-specific assumptions | n/a | See #9-#11 | **Confirmed** |
| 13 | `go.mod` tidiness | Passed (go1.26.11) | `go mod tidy -diff` shows a diff locally (azcore, aws-sdk-go-v2, smithy-go moving to direct requirements). `go.mod` changed since `07b42b3` (+72/−139 lines incl. go.sum). | **New, likely at current HEAD.** Confirm under go1.26.11 (UNVERIFIED) |
| 14 | `gofmt -l` | n/a | `internal/store/sqlite/sqlite_tx_test.go` (map-literal alignment) | **New at current HEAD under gofmt 1.27.** May be toolchain-dependent. CI does not run gofmt directly, though golangci-lint may |
| 15 | DCO | Failed (80 commits, both gates) | 0/254 signed | **Confirmed at current HEAD** |
| 16 | `go build ./...` | n/a | Passes | **Resolved / OK** |
| 17 | Docker Integration S1-S3 | **Passed** | Not run locally (no Docker allowed) | Expected to pass; confirm in E-1 |

---

## H. Owner decisions (explicit approval needed)

1. **DCO certification scope (personal and legal).** Confirm you can certify DCO clause (a) or (b) for all 254 commits:
   - This includes the AI-assisted content (234 commits with AI co-author trailers).
   - All commits were authored under a corporate email domain, so confirm your employer does not hold rights that conflict with contributing under the project license.
   - No tool or agent can make this certification for you.
2. **Integration strategy.** Approve B2 (signed integration commit on a new branch, original history preserved) over A (rewrite 254 commits) or C (self-waiver), and approve writing down in `CONTRIBUTING.md` that single-author imports are integrated this way.
3. **Opening PRs.** Approve opening the E-1 **draft** validation PR (it triggers CI and a coverage bot comment), and later the B2 PR.
4. **PR #73 disposition.** Approve commenting "superseded" on PR #73 and closing it once the replacement PR exists.
5. **Branch protection (recommended, separate change).** `main` currently has **no protection**, so no check is actually required and admins can merge red PRs. Decide whether to require CI, Coverage, Docker Integration and DCO before the B2 merge, so that the "passed hosted CI" claim is enforced rather than merely observed.

---

## I. Exact next steps (plan only)

**Prerequisites:** H.1 confirmed; H.2 and H.3 approved. The local identity (`user.name`/`user.email`) must exactly match the name and email that will appear in `Signed-off-by` and as the commit author. Choose one of the two spellings and use it consistently.

1. **Baseline re-check** (read-only): `git fetch`; confirm `origin/feature/m4-development == da9dff8` and `origin/main == 1dfc8c5`. If either moved, redo section B.
2. **E-1:** owner opens a draft PR `feature/m4-development → main`. Record the run IDs. *Rollback:* close the PR. No refs change.
3. **Triage** the hosted results against section G:
   - Expected fixes: CLI Guard strings, errcheck/staticcheck/unused, `go mod tidy`, gofmt, Web UI assets if still drifting, gosec findings, and any Linux test failures. Also the `internal/agent` nil-deref test and the macOS `ignoreTerm` build tag (developer-experience fix).
   - Commit every fix with `git commit -s`. Never weaken a gate or allowlist without a written justification.
4. **Iterate** until every job except DCO is green on the draft PR.
5. **Freeze the candidate:** record the final M4 tip SHA and its tree SHA. Update the milestone verification record as its own signed commit, if desired.
6. **B2 integration branch:**
   - Create a branch from `origin/main`, e.g. `integrate/m1-m4`.
   - Make one commit that reproduces the frozen tree exactly, for example `git read-tree`/`checkout <tip> -- .` from a clean state. Never hand-copy files.
   - Use `git commit -s`. The message names the source branch and SHA, the tree SHA, the 254-commit range `1dfc8c5..<tip>`, and summarizes the AI co-author trailers.
   - Verify `<new>^{tree} == <tip>^{tree}` before pushing. *Rollback:* delete the local branch. Nothing has been pushed yet.
7. **Push and open the B2 PR.** Expect all checks green, including both DCO gates. *Rollback:* close the PR and delete the remote branch. `main` is unaffected.
8. **(Optional, H.5)** Enable branch protection on `main` requiring those checks before merging.
9. **Merge the B2 PR** with "Create a merge commit" or "Rebase". Both keep the single signed commit as-is. Avoid "Squash" here, because with `COMMIT_MESSAGES` it would create yet another new commit.
10. **Cleanup:** comment on and close PR #73 and the E-1 draft as superseded. **Keep** `feature/m4-development`, `feature/webui-phase1`, `checkpoint/*` and both stashes as provenance. Delete nothing.

**What not to do:**
- Do not rebase `--signoff` the 254 commits.
- Do not force-push any existing branch.
- Do not use the DCO App's "Set DCO to pass" override.
- Do not use GitHub's "Squash and merge" on a PR whose DCO check is red.

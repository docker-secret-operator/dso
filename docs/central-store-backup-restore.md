
# Central store backup and restore (Phase 2 Step 5.4)

> **Milestone 1 update (OD-D49, OD-D50).** Where this document says a command migrates or binds a store when it
> opens it, or that `backup` migrates or records an event in the store, it no longer applies. Only
> `dso central migrate` migrates and only `dso central adopt` (or `init`) binds; ordinary commands refuse such a
> store unchanged; `backup` leaves its source's schema, binding and records alone. Mutations and lifecycle
> commands need a durable authorization in the DSO audit ledger and are offline-only. Current contract:
> [troubleshooting runbook, section 3.10](operations/audit-and-delivery-troubleshooting.md).

Status: **implemented in this milestone, as approved in
`docs/reviews/2026-10-29-central-store-phase2-backup-restore-decision-resolution.md`**.
Builds on `docs/central-store-m1.md` (key hierarchy, migration-time backup)
and `docs/central-store-audit-log.md` (audit chain) -- read those for the
full rationale; this page states only what is actually implemented and what
it does and does not guarantee.

## Commands

```
dso central backup --out <path>
dso central restore --from <path> [--dry-run] [--force]
```

`backup` writes a complete, verified, self-contained snapshot of the active
database to `--out` using SQLite's own `VACUUM INTO`, the same mechanism and
verification (`PRAGMA integrity_check` plus a schema-version check) the
existing automatic pre-migration backup already relies on. It never
overwrites an existing file at `--out`, creates the destination at mode
`0600` in a directory checked with the same `securefs` discipline as the
database and key files, and removes any partial output on failure.

`restore` validates a candidate backup (path safety, SQLite integrity,
schema compatibility, full audit-chain self-consistency, and root-key
binding) and, unless `--dry-run` is given, replaces the active database with
it after creating and verifying a mandatory safety snapshot of the active
database and obtaining explicit confirmation (an interactive `[y/N]` prompt,
or `--force` to skip it for non-interactive use -- the same convention `dso
apply --force` already uses). When the active database cannot be trusted (it
carries the DSO binding but its structure does not match the DSO schema),
`restore` first preserves its files byte for byte in
`<db>.pre-restore-raw-*`, then asks a **second** `[y/N]` question before
replacing it without opening it. `--force` does **not** answer that question;
a non-interactive run must supply `y` on standard input, and otherwise fails
with the database unchanged. `--dry-run` performs every validation check
and reports the result without touching the active database, creating a
safety snapshot, or recording a restore event.

## What a backup contains, and what it never contains

A backup contains every table, including the complete audit-event hash
chain -- no table is excluded. It **never contains the root key or
passphrase**: those live entirely outside the database (see
`docs/central-store-m1.md`, "Key hierarchy, binding and lifecycle") and are
the operator's own responsibility to preserve separately. A backup without
the matching root key cannot be used to recover any secret value; both
`backup` and `restore` print a reminder of this.

Backups are **never pruned automatically**. Managing accumulated backup
files -- and their disk-usage impact -- is entirely the operator's
responsibility, exactly like the existing automatic pre-migration `.bak`
files.

## Restore validation: what it proves, and what it does not

A candidate that passes validation has been confirmed to be:
- a safe, regular, appropriately-permissioned file (the same
  `internal/securefs` discipline already applied to the database and key
  files);
- structurally sound SQLite (`PRAGMA integrity_check = "ok"`);
- at a schema version this binary supports (never newer);
- internally self-consistent across its entire audit-event hash chain
  (`VerifyAuditChain`);
- bound to the configured root key (the same canary-unwrap check
  `Service.Bind` performs for a live database, applied to the candidate
  file without modifying it).

**What this does NOT prove, stated plainly:**
- **It does not prove the candidate is the newest legitimate state.**
  Audit-chain verification checks only the events present in the candidate;
  it cannot detect that a database's tail was deleted, or that the whole
  file was replaced by an older, internally valid snapshot. Restoring an
  older backup over a database with more recent legitimate activity
  **succeeds and verifies cleanly** -- this is a known, disclosed limitation,
  not a security guarantee that rollback is detected (see
  `docs/reviews/2026-10-25-central-store-phase2-backup-restore-design.md` §7
  and the Step 5.4 decision resolution, decision 1).
- **It does not prove every secret version's ciphertext is decryptable.**
  `PRAGMA integrity_check` validates SQLite's own structural integrity, not
  AES-GCM ciphertext authenticity; a successful root-key binding proves the
  configured key matches the one the candidate is bound to, not that every
  stored ciphertext will pass its own AEAD check. Restore does not perform
  bulk decryption to verify this (Step 5.4 decision resolution, decision 2).
  Confirm a representative secret with `secret get --reveal` after a
  restore if this matters to you.

## Restore safety: the mandatory safety snapshot

Before replacing a trusted active database, `restore` takes and independently
verifies a **safety snapshot** of it, using the same mechanism as `backup`,
without migrating it (only `dso central migrate` migrates an active store). The
active database is then checkpointed -- and that checkpoint's success is
verified, not merely attempted -- and closed. The original database and its
companion files are **moved** to `<db>.replaced-<time>-<random>/`, not removed,
and a copy of the candidate is installed at the active path (the candidate
itself is never modified or deleted). The restored file is reopened through the
normal database-open path, which re-validates integrity and, if the backup is
older, migrates the restored copy forward.

An untrusted, unbound or empty active database is never opened and gets no
safety snapshot: its recovery copies are the raw preservation and the moved
originals. `restore` reports each recovery copy that exists. Neither kind is
deleted automatically.

`restore` never claims success before that reopen has succeeded. Errors on the
way name the recovery copies that were taken.

## The restore audit event

A successful restore appends one `restore`-type audit event to the
*restored* chain, as the first new event after its own tail, using the
existing hash-chained append mechanism. This event is evidence, visible
going forward, that a restore occurred -- it is **not**, and cannot be, proof
of what the restore discarded: a record written after the restore completes
cannot retroactively describe the portion of the chain that was overwritten.
The event's own `prev_hash` links it to the restored chain's own tip; no
other field is needed to identify that tip.

## Authorization

`backup` and `restore` have **no caller-specific authorization today**.
Anyone able to run `dso central` as the owning OS user can run either
command, identically to every other `dso central` operation (`project
create`, `secret get --reveal`, etc.). The intended policy -- that these
should eventually be restricted to the same "caller #1" class as
`disable-version`/`delete` -- is recorded as a policy intention only (Step
5.4 decision resolution, decision 5); it is **not enforced**, because Step
5.2's local Unix-socket/peer-credential design (`docs/reviews/2026-10-24-central-store-phase2-authn-authz-design.md`)
remains unimplemented.

## Concurrency: restore must not run alongside another process using the same database

`dso central` commands coordinate through an advisory lock file
(`<db>.central.lock`): `restore` holds it exclusively, so another `dso central`
command fails as locked instead of racing the replacement. The lock does not
stop a process that opens the database file directly, or another host. **Stop
every other user of the database before restoring**; writes made through a file
handle opened before the replacement end up in the moved originals, not in the
restored database.

## What is explicitly not implemented in this milestone

- **No external rollback-detection anchor.** Deferred (Step 5.4 decision
  resolution, decision 1) -- the limitation above is accepted, not closed.
- **No automatic backup retention or pruning.** Operator-managed (decision 4).
- **No bulk secret-decryption verification during restore** (decision 2).
- **No Step 5.2 socket authentication.** Unchanged from every other `dso
  central` command.

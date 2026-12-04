# Proposal: bounded authentication-activity endpoint (NOT IMPLEMENTED)

Status: proposal for separate approval. Nothing here is built.

## Problem
The Access page reads authentication events by fetching `GET /api/audit/export`, which
(`internal/server/rest.go` `handleAuditExport`) calls `audit.ReadVerified`: it verifies the
whole hash chain, holds every record in memory, and streams them all. The browser then
filters to four event names and keeps 25. There is no rotation in `internal/audit/durable.go`,
so the file only grows. Every page load and every Refresh pays the full cost.

Measured on this host (synthetic file, `ReadVerified` + JSON encode, single run):

| Records | Verify + load | Allocated | Response size |
|---|---|---|---|
| 2,000 | 15 ms | 3.7 MiB | 0.63 MiB |
| 10,000 | 76 ms | 20 MiB | 3.2 MiB |
| 40,000 | 282 ms | 85 MiB | 12.7 MiB |

Cost is linear (~7 us, ~2.1 KiB heap and ~320 bytes on the wire per record). Extrapolated (not
measured): ~1 M records is about 7 s, ~2 GiB allocated and ~320 MB per request.

## Proposed endpoint
`GET /api/audit/auth-activity?limit=25&before_seq=N` (read-only, behind the normal auth gate,
`Cache-Control: no-store`).

* Server-side filter to `auth_login`, `auth_logout`, `session_revoke`, `sessions_revoke_others`.
* `limit` capped (e.g. 100); cursor by `seq` for older pages.
* Response fields only: `seq`, `time`, `event`, `user` (actor), `status`. Never `hash`/`prev_hash`.
* Never bypass verification. Options, cheapest first:
  1. Verify the chain once and cache the verified tip (`seq` + hash + file size/mtime); on each
     request verify only the bytes appended since the cached tip, re-verifying fully if the file
     shrank, its prefix changed (size/mtime/inode) or the cache is older than N minutes.
  2. Read the tail from a recorded offset index and verify forward from a periodically written
     verified checkpoint. Needs a checkpoint format decision (separate change).
  3. Keep full verification per request but add an in-memory result cache with a short TTL.
* On verification failure return the same 500 as export; the page already shows a clear message.

## Needs a decision
Checkpoint trust (option 2), cache invalidation rules, and whether audit rotation is planned
(a rotation design changes the chain-continuity story). No audit record format change is proposed.

## Acceptance tests (when approved)
Pagination boundaries, filter correctness, no hash fields in output, tamper detection still
returns an error, cache invalidation on append / truncation / replaced file, and a benchmark
showing bounded work at 1 M records.

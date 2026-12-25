# Deferred production qualification and release blockers

The Docker-free checkpoints (M0, M1, M2) establish source-level and fake-daemon behavior only. The following have **not** been demonstrated and remain open:

- N19 managed file delivery on a real Docker engine (the gated startup, tmpfs mount and exec-injection premise are runtime-unverified). **Open production release blocker.**
- Real Docker functional tests and image-build tests; compiled integration scenarios are not counted as executed.
- Fault-injection crash-harness execution against a real host.
- Real traffic and availability measurements; no zero-downtime claim for restart rotations or agent crashes.
- Live systemd behavior and hosted CI.
- Factual verification of the N7 and N8 findings and acceptance of the known Docker advisories.
- Real keyless signing and production release approval.

Unsupported configurations stay explicit (for example images without a shell for gated delivery). Moving to the next milestone does not close any item above.

## Owner decisions recorded at Milestone 1 closure

- **OD-D47 (bounded cooperative interruption).** Cancellation is cooperative; forward steps are refused at safe boundaries, cleanup and protective rollback remain allowed, running external actions are not terminated, cancellation is not rollback. Accepted limits: secret acquisition before an operation ID exists, a restart already in health verification (it may finish with its cleanup), an external action in progress, and gate redelivery / local `up` (outside the registry). See `docs/operations/audit-and-delivery-troubleshooting.md` section 3.5.
- **OD-D48 (separate gates).** Implementation completion, local synthetic verification, hosted CI verification, independent review and production qualification are separate statuses. Hosted CI is **pending** until a separately authorized commit and push; independent review and production qualification have not been performed.
- **OD-D49 (central authorization).** Mandatory durable authorization for central mutations, disclosure, backup and lifecycle operations. Only reveal and rollback are served by a running agent; the rest are offline-only in Milestone 1.
- **OD-D50 (central lifecycle).** Migration and adoption are explicit commands; no other command migrates or adopts. Pre-migration backup does not change the source.
- **OD-D51 (initial delivery).** Local `up` succeeds only when every expected initial container received its file secrets. Later replicas are not covered; a persistent handover is deferred.
- **OD-D52.** Authorization tests check the earliest sensitive acquisition.

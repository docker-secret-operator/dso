## dso recovery

Inspect unresolved rotation recovery records, and safely interrupt one

### Synopsis

'list' and 'explain' inspect the agent's rotation journal (<state-dir>/rotations.json)
read-only; they change nothing and need no running agent.

'interrupt' is different (H2-D.5): it asks the RUNNING agent to apply its own
conservative recovery engine -- the same one that runs automatically at
start-up -- to one named operation right now, instead of waiting for the next
restart. It is root-only, protective (it only ever restores the original or
recognizes an already-complete state; it never delivers a new secret), and an
ambiguous result is reported as unresolved, never as a successful rollback.
This command is strictly read-only: it opens the journal read-only and never
changes it, the state directory, or any Docker resource. In particular it never
quarantines a corrupt journal or migrates a legacy one (the agent does that at
its next start).

Exit status:
  0   nothing shown blocks new rotations
  1   usage error or other failure
  20  a record blocks, or may block, new rotations (critical_error, or in_progress)
  21  the journal could not be inspected (state dir missing, unreadable, corrupt)
  22  explain only: no record has that rotation id or journal key

```
dso recovery [flags]
```

### Options

```
  -h, --help   help for recovery
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose
* [dso recovery explain](dso_recovery_explain.md)	 - Explain why a rotation record blocks and what recovery will do
* [dso recovery interrupt](dso_recovery_interrupt.md)	 - Ask the running agent to safely interrupt one rotation (root-only, protective)
* [dso recovery list](dso_recovery_list.md)	 - List unresolved, blocked and unrecognized rotation records
* [dso recovery status](dso_recovery_status.md)	 - Summarize the rotation journal: unresolved records by status (read-only)


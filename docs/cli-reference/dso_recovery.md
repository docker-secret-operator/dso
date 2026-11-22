## dso recovery

Inspect unresolved rotation recovery records (read-only)

### Synopsis

Inspect the agent's rotation journal (<state-dir>/rotations.json) read-only.

There is no operator override: a critical_error record is released only by the
agent's automatic, verified recovery at start-up (or when a later verified
rotation supersedes it). These commands explain state; they change nothing.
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
* [dso recovery list](dso_recovery_list.md)	 - List unresolved, blocked and unrecognized rotation records


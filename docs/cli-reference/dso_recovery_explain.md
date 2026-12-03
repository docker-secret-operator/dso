## dso recovery explain

Explain why a rotation record blocks and what recovery will do

### Synopsis

Explain one journal record, addressed by its rotation id (rot-...) or, for a
record without one, by its journal key as shown by 'dso recovery list'.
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
dso recovery explain <rotation-id> [flags]
```

### Options

```
  -h, --help               help for explain
      --json               Output as JSON
      --state-dir string   Agent state directory holding rotations.json (default "/var/lib/dso/state")
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso recovery](dso_recovery.md)	 - Inspect unresolved rotation recovery records, and safely interrupt one


## dso recovery interrupt

Ask the running agent to safely interrupt one rotation (root-only, protective)

### Synopsis

Asks the running agent to apply its conservative recovery engine to the named
operation (the rotation_id or journal_key shown by 'dso recovery list') right
now. The engine decides what is safe: it may restore the original container,
recognize the operation as already complete, or -- when ownership, journal
provenance or live routing cannot be positively established -- leave the
record unchanged and report it unresolved. This command never reports an
unresolved outcome as a successful rollback.

For an operation that is still executing, the request is a cooperative
cancellation (OD-D47): the next forward step is refused, cleanup and protective
rollback still run, and nothing in flight is forcibly stopped. Secret
acquisition before an operation ID exists, gate redelivery and local 'up' cannot
be interrupted this way; a restart already in health verification may finish it
before settling. Cancellation is not a rollback, and an unknown outcome needs
reconciliation.

Exit status:
  0   resolved: a safe end state was established (or the record was already
      gone, retired by a later committed rotation)
  1   usage error, or the command could not reach the agent
  20  found, but unresolved: unchanged, retry later or use manual recovery
  22  no record has that rotation id or journal key

```
dso recovery interrupt <rotation-id> [flags]
```

### Options

```
      --agent-socket string   Agent socket path (default "/run/dso/dso.sock")
  -h, --help                  help for interrupt
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso recovery](dso_recovery.md)	 - Inspect unresolved rotation recovery records, and safely interrupt one


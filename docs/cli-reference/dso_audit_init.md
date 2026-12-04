## dso audit init

Initialize NEW audit state (root, host-local, explicit)

### Synopsis

Creates the durable audit state of a NEW installation in an existing, protected
state directory. It refuses if a state marker, ledger content or recovery
evidence already exists, and never overwrites anything. An interrupted
initialization (an empty ledger without a marker) is completed.

This is not recovery. Do not use it to replace state that was lost: record that
loss and follow your recovery procedure.

```
dso audit init [flags]
```

### Options

```
      --confirm-new-installation   confirm that this is a new installation with no earlier audit history
  -h, --help                       help for init
      --json                       print the result as one JSON document
      --ledger string              absolute path of the audit ledger (no default)
      --schema-v2                  also activate schema v2, required for per-operation authorization
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


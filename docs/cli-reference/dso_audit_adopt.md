## dso audit adopt

Adopt a legacy audit ledger (root, host-local, explicit)

### Synopsis

Binds new audit state to a ledger written before the state marker existed. Under
exclusive ownership the whole chain is verified and must equal the record count
and tip hash you confirm. No ledger byte is changed; a torn tail, an invalid
record or existing state is refused.

The confirmed count and tip only identify the ledger you inspected. They do NOT
prove that it is authentic, complete or not rolled back. If you hold an
independently stored earlier record count and hash, compare it first.

```
dso audit adopt [flags]
```

### Options

```
      --confirm-legacy-provenance   confirm that this ledger is this installation's own legacy audit history
      --expect-records uint         the record count of the ledger you inspected
      --expect-tip string           the tip hash (64 lowercase hex) of the ledger you inspected
  -h, --help                        help for adopt
      --json                        print the result as one JSON document
      --ledger string               absolute path of the audit ledger (no default)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


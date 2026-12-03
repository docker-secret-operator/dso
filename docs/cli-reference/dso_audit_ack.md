## dso audit ack

Acknowledge the ledger's open incident (root-only, offline)

### Synopsis

Acknowledges the open incident named by <incident-id>, recorded in writer
lifecycle <lifecycle-id>. Both are shown by 'dso audit incident'.

This is an OFFLINE, root-only operation: it takes the ledger's exclusive lock,
so it fails while the agent is running. It never repairs, truncates or resets
anything; it only records that the incident was seen. Acknowledging the wrong
incident or lifecycle id is refused, not silently ignored. Repeating it after
success is a no-op.

```
dso audit ack <incident-id> <lifecycle-id> [flags]
```

### Options

```
      --file string   audit file whose ledger to acknowledge against (default: the agent's durable audit file)
  -h, --help          help for ack
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


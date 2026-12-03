## dso audit incident

Show the ledger's open incident and last acknowledgment, if any (read-only)

### Synopsis

Reads the agent's durable audit marker and reports whether an incident is
currently open, and the most recent acknowledgment recorded, if any. It takes
no lock and never conflicts with a running agent: unlike 'dso audit ack', this
is safe to run at any time.

An open incident's ID and lifecycle are exactly what 'dso audit ack' needs.

```
dso audit incident [flags]
```

### Options

```
      --file string   audit file whose directory to inspect (default: the agent's durable audit file)
  -h, --help          help for incident
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


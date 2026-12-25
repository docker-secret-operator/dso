## dso audit status

Show initialization, schema, lifecycle and incident state from the durable marker (read-only)

### Synopsis

Reads the durable state marker next to the audit file. It takes no lock, so it
is safe while the agent runs. It reports what is on disk, not the live health of
a running writer (see 'docker dso status' and the dso_audit_* metrics), and it
does not verify the hash chain (see 'dso audit verify').

```
dso audit status [flags]
```

### Options

```
      --file string   audit file whose directory to inspect (default: the agent's durable audit file)
  -h, --help          help for status
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


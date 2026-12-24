## dso audit integrity rotate

Move to a new signing key, authorized by the current one (root, agent stopped)

```
dso audit integrity rotate [flags]
```

### Options

```
  -h, --help                    help for rotate
      --new-public-key string   public key printed by keygen
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --ledger string   audit ledger (default: the agent's)
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit integrity](dso_audit_integrity.md)	 - External integrity enforcement for the audit ledger


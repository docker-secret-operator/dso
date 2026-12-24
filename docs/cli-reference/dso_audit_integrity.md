## dso audit integrity

External integrity enforcement for the audit ledger

### Synopsis

Signed checkpoints of the audit ledger are published to an external evidence store.
After activation, protected operations are refused unless the evidence is current
within the limits chosen at activation. There is no deactivation, and no command
clears a recorded violation.

```
dso audit integrity [flags]
```

### Options

```
  -h, --help            help for integrity
      --ledger string   audit ledger (default: the agent's)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file
* [dso audit integrity activate](dso_audit_integrity_activate.md)	 - Activate or resume external integrity enforcement (root, agent stopped)
* [dso audit integrity keygen](dso_audit_integrity_keygen.md)	 - Create a checkpoint signing key (root)
* [dso audit integrity rotate](dso_audit_integrity_rotate.md)	 - Move to a new signing key, authorized by the current one (root, agent stopped)
* [dso audit integrity status](dso_audit_integrity_status.md)	 - Show this installation's integrity state (read-only)
* [dso audit integrity verify](dso_audit_integrity_verify.md)	 - Verify published checkpoints from another machine (read-only for the audited host)


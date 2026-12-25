## dso audit

Inspect and set up the agent's durable audit file

```
dso audit [flags]
```

### Options

```
  -h, --help   help for audit
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose
* [dso audit ack](dso_audit_ack.md)	 - Acknowledge the ledger's open incident (root-only, offline)
* [dso audit activate-v2](dso_audit_activate-v2.md)	 - Activate audit schema v2 on an initialized ledger (root, offline, explicit, one-way)
* [dso audit adopt](dso_audit_adopt.md)	 - Adopt a legacy audit ledger (root, host-local, explicit)
* [dso audit evidence](dso_audit_evidence.md)	 - List preserved torn-tail evidence files (read-only; contents are not printed)
* [dso audit export](dso_audit_export.md)	 - Export the agent's durable audit file as verified NDJSON (read-only)
* [dso audit incident](dso_audit_incident.md)	 - Show the ledger's open incident and last acknowledgment, if any (read-only)
* [dso audit init](dso_audit_init.md)	 - Initialize NEW audit state (root, host-local, explicit)
* [dso audit integrity](dso_audit_integrity.md)	 - External integrity enforcement for the audit ledger
* [dso audit status](dso_audit_status.md)	 - Show initialization, schema, lifecycle and incident state from the durable marker (read-only)
* [dso audit verify](dso_audit_verify.md)	 - Verify the agent's durable audit file hash chain (read-only)


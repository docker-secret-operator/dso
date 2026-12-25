## dso diagnose delivery

Show what the rotation journal records about secret delivery for a service

### Synopsis

Report what the agent's rotation journal (<state-dir>/rotations.json) records
about secret delivery for one service. It is a record of what the agent wrote,
not a live probe: it does not contact Docker, a provider or the central ledger,
never reads a secret value, and never changes the journal or any resource.

IMPORTANT: every status describes what the journal RECORDS. "delivered_verified"
means the agent recorded having probed the delivered files when it delivered
them; it does not mean DSO has inspected the secret currently mounted in a
running container.

delivery_status:
  delivered_verified   completed, and every delivered file was recorded as probed
  reported_unverified  completed, but the journal holds no verification evidence
  pending              a rotation is recorded as in progress
  blocked              the guard refuses rotations of the service (critical_error,
                       or an unreadable/corrupt journal blocking every service)
  failed               the latest record ended in failure, partial delivery or rollback
  unknown              no journal, or no record for this service (never read as success)

Exit status:
  0   delivered_verified
  1   usage error or other failure
  30  pending, reported_unverified or unknown (delivery is not established)
  31  failed or blocked

```
dso diagnose delivery <service> [flags]
```

### Options

```
  -h, --help               help for delivery
      --json               Output as JSON
      --state-dir string   Agent state directory holding rotations.json (default "/var/lib/dso/state")
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso diagnose](dso_diagnose.md)	 - Read-only diagnostics from recorded evidence


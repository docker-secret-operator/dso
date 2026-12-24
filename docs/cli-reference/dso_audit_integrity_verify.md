## dso audit integrity verify

Verify published checkpoints from another machine (read-only for the audited host)

### Synopsis

Runs without the agent. Every trust input is supplied by you and none is read
from the audited installation: the ledger id and public keys recorded at
activation, and --trusted-state, a file this command keeps on the verifier's own
host with the newest checkpoint it has accepted. The first run needs
--accept-first, because there is nothing to compare against yet.

A history too long to list from the start needs --trusted-checkpoint
NUMBER=DIGEST, the "number" and "digest" from another verifier's trusted-state
file. Checkpoints before it are not checked.

Schedule it from your monitoring system and alert on any non-zero status:
  0 ok   20 stale   21 missing   22 conflict   23 rollback   24 invalid
  25 evidence unavailable   1 usage or other failure

Limits: freshness uses the store's timestamps. Without --ledger-copy only the
checkpoints are checked, not the records. Records after the newest checkpoint are
not covered. A holder of a trusted signing key can publish false new history.

```
dso audit integrity verify [flags]
```

### Options

```
      --accept-first                establish trusted state on the first run
      --bucket string               evidence bucket
      --ca-file string              PEM CA bundle for a private endpoint
      --credentials-file string     private JSON file with access_key_id and secret_access_key
      --endpoint string             S3-compatible endpoint (https; empty for AWS S3)
  -h, --help                        help for verify
      --json                        print the report as JSON
      --ledger-copy string          a copy of the ledger to compare records
      --ledger-id string            ledger id recorded at activation
      --max-age duration            oldest acceptable newest checkpoint, e.g. 15m
      --path-style                  use path-style addressing
      --prefix string               object prefix (default "dso")
      --public-key stringArray      trusted public key (repeat after rotation)
      --region string               region
      --revoked stringArray         PUBLICKEY=LAST_GOOD_NUMBER for a compromised key
      --trusted-checkpoint string   NUMBER=DIGEST of a checkpoint you already trust; verification starts there
      --trusted-state string        this verifier's own state file (private)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --ledger string   audit ledger (default: the agent's)
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit integrity](dso_audit_integrity.md)	 - External integrity enforcement for the audit ledger


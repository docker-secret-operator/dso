## dso audit integrity activate

Activate or resume external integrity enforcement (root, agent stopped)

### Synopsis

Requires a healthy schema v2 ledger, a key from "keygen", and a bucket with
versioning and an Object Lock compliance default retention whose writer cannot
delete or change retention. The command checks conditional writes, versioning and
the lock setting. It cannot verify that the store is administered independently:
you declare that with --declare-independent-store.

The state marker moves to format 3, which earlier audit-aware releases refuse.
Releases without any audit marker are not stopped by it. If interrupted, run the
same command again; the installation stays restricted until it completes.

```
dso audit integrity activate [flags]
```

### Options

```
      --bucket string                 evidence bucket
      --ca-file string                PEM CA bundle for a private endpoint
      --credentials-file string       private JSON file with access_key_id and secret_access_key
      --declare-independent-store     declare that this host cannot remove or alter stored evidence
      --endpoint string               S3-compatible endpoint (https; empty for AWS S3)
  -h, --help                          help for activate
      --max-age-seconds uint          age after which evidence is stale (required)
      --max-unanchored-records uint   records tolerated beyond the last checkpoint (required)
      --path-style                    use path-style addressing
      --policy string                 strict or bounded (default "strict")
      --prefix string                 object prefix (default "dso")
      --public-key string             public key printed by keygen
      --region string                 region
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --ledger string   audit ledger (default: the agent's)
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit integrity](dso_audit_integrity.md)	 - External integrity enforcement for the audit ledger


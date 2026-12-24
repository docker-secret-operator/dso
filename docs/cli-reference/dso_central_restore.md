## dso central restore

Validate, and optionally perform, a restore of the central database from a backup

### Synopsis

Validates a backup candidate (SQLite integrity, schema compatibility, full
audit-chain self-consistency, and root-key binding) and, unless --dry-run is
given, replaces the active database with it after creating and verifying a
mandatory safety snapshot of the active database and obtaining explicit
confirmation.

Known limitations:
  - audit-chain verification cannot detect that an older, internally valid
    backup is being restored over a database with more recent activity.
  - successful validation does not prove every secret version's ciphertext
    in the candidate is decryptable; it proves SQLite structural integrity
    and that the configured root key matches the candidate's binding.
  - authorization is a durable record in the DSO audit ledger, not a
    per-user permission: anyone able to run 'dso central' as the user owning
    the ledger and store can run it.
  - restoring an older backup migrates it to the current schema as part of the
    restore.
  - an active database bound to a different root key is not replaced unless
    --replace-unrelated is given.

Restore is an OFFLINE operator action. It takes an exclusive cross-process
lock on the active database for the duration of the restore (see
docs/security/restore-concurrency-design.md): any other 'dso central'
command running against the same database will fail with a clear
"database is locked" error rather than racing restore's replacement of the
file. Stop every other process that uses the active database before
restoring anyway -- the lock prevents data loss from a concurrent 'dso
central' invocation, but offers no protection against a process outside
this codebase (e.g. a script opening the database file directly).

--dry-run performs every validation check and reports the result without
touching the active database, creating a safety snapshot, recording a
restore event, or taking the exclusive lock.

```
dso central restore [flags]
```

### Options

```
      --dry-run             validate the candidate and report the result without modifying the active database
      --force               skip the first confirmation prompt (the second one, asked for an untrusted active database, is never skipped)
      --from string         path to the backup to restore from (required)
  -h, --help                help for restore
      --replace-unrelated   allow replacing an active database that is bound to a different root key
```

### Options inherited from parent commands

```
  -c, --config string            config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --db string                path to the SQLite database (required)
      --instance string          with a running agent: the central store configured on it (secret get and rollback)
      --key-file string          path to the root key file (required)
      --key-provider string      root key provider: file or passphrase (required)
      --no-color                 Disable ANSI colour in output (also honours NO_COLOR)
      --passphrase-file string   read the passphrase from this file (mode 0600) instead of prompting
```

### SEE ALSO

* [dso central](dso_central.md)	 - Local administration of the central secrets store (experimental, local-only, no authentication)


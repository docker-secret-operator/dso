## dso central migrate

Explicitly migrate an existing central store to the current schema

### Synopsis

Upgrades the schema of an existing central store. This is the only command that
migrates one. Before changing anything it writes a verified pre-migration copy of
the database beside it (<db>.pre-migration-v<N>-*.bak); the authorization for the
migration covers that copy. It does not adopt an unbound store: run
'dso central adopt' afterwards if needed.

Offline only: stop the agent. Requires an initialized, activated audit ledger
('dso audit init --schema-v2'). A failure may leave the schema partly migrated;
inspect it and the pre-migration copy before doing anything else.

```
dso central migrate [flags]
```

### Options

```
  -h, --help   help for migrate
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


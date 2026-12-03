## dso central adopt

Explicitly bind an existing unbound central store to this root key

### Synopsis

Establishes the missing key binding of a current-schema store. The key must
unwrap every project data key already in it. A store bound to another key, or
with a damaged binding, is refused and never overwritten.

Offline only: stop the agent. Requires an initialized, activated audit ledger.

```
dso central adopt [flags]
```

### Options

```
  -h, --help   help for adopt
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


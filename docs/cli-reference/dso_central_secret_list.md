## dso central secret list

List secret names and metadata (no values)

```
dso central secret list <project> <environment> [flags]
```

### Options

```
  -h, --help   help for list
      --json   print the result as one JSON document (never includes a value)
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

* [dso central secret](dso_central_secret.md)	 - Manage versioned secrets


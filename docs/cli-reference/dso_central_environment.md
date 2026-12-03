## dso central environment

Manage environments

```
dso central environment [flags]
```

### Options

```
  -h, --help   help for environment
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
* [dso central environment create](dso_central_environment_create.md)	 - Create an environment
* [dso central environment delete](dso_central_environment_delete.md)	 - Delete an environment (it must have no secrets)
* [dso central environment list](dso_central_environment_list.md)	 - List environments
* [dso central environment rename](dso_central_environment_rename.md)	 - Rename an environment's slug and/or display name


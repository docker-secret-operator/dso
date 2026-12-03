## dso secret delete

Permanently delete a secret from the vault

### Synopsis

Permanently remove one secret from the vault. The project must be written
explicitly and --yes is required: the value cannot be recovered. Deleting a
stored secret does not revoke it at its issuer or remove it from containers
that already received it.

```
dso secret delete <project>/<path> [flags]
```

### Options

```
  -h, --help   help for delete
      --yes    Confirm permanent deletion (required)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso secret](dso_secret.md)	 - Manage DSO Native Vault secrets


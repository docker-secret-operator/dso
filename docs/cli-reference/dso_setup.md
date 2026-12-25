## dso setup

Simple setup wizard for DSO

### Synopsis

Setup wizard that configures DSO for your environment.

This command provides an interactive experience to:
  - Detect cloud provider (AWS, Azure, Huawei, or Local)
  - Select deployment mode (Local or Cloud)
  - Automatically install required provider plugins
  - Generate configuration file
  - Verify your setup

Examples:
  docker dso setup              # Interactive setup wizard
  docker dso setup --auto-detect # Auto-detect cloud provider
  docker dso setup --mode local # Setup for local vault mode

```
dso setup [flags]
```

### Options

```
      --auto-detect       Auto-detect cloud provider from instance metadata
      --enable-nonroot    Add the user who ran sudo to the dso group (agent mode only)
  -h, --help              help for setup
      --mode string       Deployment mode: local or agent (cloud)
      --provider string   Cloud provider: aws, azure, vault, local
      --replace-config    Replace an existing DSO configuration with a freshly generated one (also replaces a different dso-agent.service; existing files are backed up first); without this flag setup refuses to overwrite them
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose


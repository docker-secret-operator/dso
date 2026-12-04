## dso config validate

Validate DSO configuration for errors

### Synopsis

Validate checks the DSO configuration file for syntax errors and configuration issues.

It runs exactly the validation the agent applies when it loads the file:
- YAML syntax and schema decoding
- Providers: a supported type (aws, azure, huawei, vault, file, env); the
  native file/env providers accept only the settings their backends read
- Secrets: name, injection type/path/UID/GID, rotation strategy, provider reference
- WebUI credentials when the WebUI is enabled
- Docker socket presence (DOCKER_HOST, or /var/run/docker.sock)

Provider credentials and connectivity are not checked here; see 'docker dso doctor'.

Examples:
  docker dso config validate              # Validate default config
  docker dso config validate -c custom.yaml  # Validate specific config file

```
dso config validate [flags]
```

### Options

```
  -h, --help   help for validate
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso config](dso_config.md)	 - Manage DSO configuration


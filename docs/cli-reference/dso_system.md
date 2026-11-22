## dso system

System-level DSO management

### Synopsis

Manage DSO agent and system-level operations.

System provides commands to manage the DSO agent service, view logs, and handle system-level tasks.

Examples:
  docker dso system status              # Show agent service status
  docker dso system enable              # Enable agent service
  docker dso system disable             # Disable agent service
  docker dso system restart             # Restart agent service
  docker dso system logs                # View agent logs

```
dso system [flags]
```

### Options

```
  -h, --help   help for system
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose
* [dso system disable](dso_system_disable.md)	 - Disable DSO agent service
* [dso system doctor](dso_system_doctor.md)	 - Deprecated alias of 'dso doctor'
* [dso system enable](dso_system_enable.md)	 - Enable DSO agent service
* [dso system logs](dso_system_logs.md)	 - View DSO agent service logs
* [dso system restart](dso_system_restart.md)	 - Restart DSO agent service
* [dso system setup](dso_system_setup.md)	 - Verify installed provider plugins and record their hash manifest
* [dso system status](dso_system_status.md)	 - Show DSO agent service status


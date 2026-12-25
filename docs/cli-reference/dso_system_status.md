## dso system status

Show DSO agent service status

### Synopsis

Display the current state of the dso-agent systemd service, as reported by
systemd (LoadState, ActiveState, SubState, UnitFileState). Read-only; root is
not required.

The service is reported as "running" only when systemd reports
ActiveState=active and SubState=running.

Exit status (mirrors the LSB status convention used by systemctl):
  0  the service is running
  3  the unit is installed but not running (stopped, failed, starting,
     restarting, stopping, reloading, or active without a running main process)
  4  the unit is not installed (systemd reports LoadState=not-found)
  1  the state could not be determined (systemd unavailable on this host,
     permission denied, or an unexpected systemctl error)

Examples:
  docker dso system status              # Show agent service status

```
dso system status [flags]
```

### Options

```
  -h, --help   help for status
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso system](dso_system.md)	 - System-level DSO management


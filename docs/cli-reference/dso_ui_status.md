## dso ui status

Detailed, read-only Web UI diagnostics

### Synopsis

Detailed diagnostics behind 'docker dso ui': environment and mode evidence, agent service
state, whether the Web UI is enabled in the configuration, whether authentication is
configured (never its values), the effective listening address and where it came from,
what actually answers there, port conflicts, and whether this binary embeds the
dashboard. "Responding like a DSO agent" means the endpoint answered /health the way
the agent does; it is a convenience check, not verification of identity.

Exit status:
  0   the dashboard is being served
  1   usage error or other failure
  40  the dashboard is not being served (not enabled, not installed, stopped, ...)
  41  this environment cannot serve it (local mode, a container, no systemd)

```
dso ui status [flags]
```

### Options

```
      --api-addr string   Loopback address of the agent REST API to inspect (default: from the agent's systemd unit, else 127.0.0.1:8471)
  -h, --help              help for status
      --json              Output as JSON
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso ui](dso_ui.md)	 - Show whether the Web UI is available, where, and what to do next (read-only)


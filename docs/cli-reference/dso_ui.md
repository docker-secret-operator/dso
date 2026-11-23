## dso ui

Show whether the Web UI is available, where, and what to do next (read-only)

### Synopsis

Show the state of DSO's browser dashboard: whether it is enabled, whether the
agent is running, the URL (only once the dashboard is actually seen answering) and the
next useful action.

This command is read-only. It never changes configuration or credentials, never
starts or restarts a service, and never prints a username, password hash or token. It
distinguishes what is configured from what is actually being served: a dashboard that is
enabled in the configuration is not necessarily reachable.

Detection note: the agent and the dashboard are recognised by plain requests to /health
and /login. That shows an endpoint responds like DSO; it is not proof of the identity of
the process behind it.

Use 'docker dso ui status' for the evidence behind each answer.

```
dso ui [flags]
```

### Options

```
      --api-addr string   Loopback address of the agent REST API to inspect (default: from the agent's systemd unit, else 127.0.0.1:8471)
  -h, --help              help for ui
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose
* [dso ui disable](dso_ui_disable.md)	 - Disable the Web UI (keeps the credentials by default)
* [dso ui enable](dso_ui_enable.md)	 - Enable the Web UI and set up its operator login
* [dso ui status](dso_ui_status.md)	 - Detailed, read-only Web UI diagnostics


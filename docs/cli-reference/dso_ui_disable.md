## dso ui disable

Disable the Web UI (keeps the credentials by default)

### Synopsis

Set webui.enabled to false in the agent configuration. The username, password hash and
every other setting are kept (and comments and ordering are preserved byte for byte)
unless you add --purge-credentials. The same backup and atomic replacement as enable apply.

The agent reads its configuration at start-up: until it is restarted it keeps serving the
dashboard. If it is running you are asked before it is restarted (the same warning as
enable; default no). --restart authorises it without asking and --no-restart declines it.
The agent is never stopped. --yes confirms the credential purge only; it never authorises a
restart.

Examples:
  docker dso ui disable
  sudo docker dso ui disable --restart
  sudo docker dso ui disable --purge-credentials --yes --no-restart

```
dso ui disable [flags]
```

### Options

```
      --api-addr string     Loopback address of the agent REST API to check (default: from the agent's systemd unit, else 127.0.0.1:8471)
  -h, --help                help for disable
      --no-restart          Do not restart the agent; apply the change later
      --purge-credentials   Also remove the stored username and password hash (asks for confirmation)
      --restart             Authorise restarting the agent without asking (the only non-interactive way to restart)
      --yes                 Confirm the credential purge without asking (does NOT authorise a restart)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso ui](dso_ui.md)	 - Show whether the Web UI is available, where, and what to do next (read-only)


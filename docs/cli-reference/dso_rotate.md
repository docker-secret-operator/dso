## dso rotate

Rotate one secret now through the running agent

### Synopsis

Ask the running DSO agent to rotate one secret now.

This is the CLI rotation verb. It is a thin wrapper over the same agent call as
'docker dso sync --secret <name>' (IPC Agent.TriggerReconciliation): the agent fetches
the secret from its provider and, when the value differs from the one it last
applied, dispatches a rotation through its normal rotation engine (the same
strategies, operation guard, journal and events as every other rotation). There
is no second rotation engine and no privileged path: the call is subject to the
agent socket's IPC authorization like 'docker dso sync'.

What it does NOT do: it does not force a restart when the provider value is
unchanged ("no_rotation"). The WebUI/REST force-rotate (POST
/api/secrets/{name}/rotate, bearer or session auth) is the only forced path.

'rotated: true' means a rotation dispatch was STARTED. Its outcome is reported
asynchronously (docker dso logs, docker dso watch, WebUI events). A rotation refused by the
operation guard (an unresolved recovery record for the service) is not visible in
this synchronous reply: check 'dso recovery list'.

Exit status:
  0   the agent reconciled the secret without error (rotated or unchanged)
  1   usage or validation error (bad secret name), or another failure
  14  the agent socket could not be reached
  15  the agent's configuration has no secret of that name
  16  the agent reported an error for the secret, or the call timed out
  17  the agent's IPC authorization refused the call

Examples:
  docker dso rotate db_password
  docker dso rotate db_password --json
  docker dso rotate db_password --timeout 60s

```
dso rotate <secret> [flags]
```

### Options

```
      --agent-socket string   Agent socket path (DSO_SOCKET_PATH overrides the default) (default "/run/dso/dso.sock")
  -h, --help                  help for rotate
      --json                  Output as JSON
      --timeout duration      How long to wait for the agent's reply (default 30s)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso](dso.md)	 - Docker Secret Operator (DSO) — Secret lifecycle runtime for Docker Compose


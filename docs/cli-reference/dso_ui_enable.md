## dso ui enable

Enable the Web UI and set up its operator login

### Synopsis

Enable DSO's browser dashboard in the agent configuration and create the operator
login, without installing htpasswd or editing YAML by hand.

It checks the environment, reads and validates the effective configuration, adds or
updates only the webui: section (comments, ordering and every other setting are kept
byte for byte), backs the file up, replaces it atomically with its original owner and
permissions, and then tells you whether the agent must be restarted.

Credentials. When the configuration has no password hash, a random password is generated
(28 characters, bcrypt cost 12) and shown ONCE, on your controlling terminal only -- never
on standard output, in a log, in an argument or in the environment. Without a terminal it
refuses to generate one; use --password-stdin or --password-file. Existing credentials are
never changed unless you add --reset-password.

Restart. The agent reads its configuration at start-up, so a running agent must be
restarted. You are asked first (it briefly interrupts managed traffic through the
in-process proxy and ends dashboard sessions); the default answer is no. In scripts, the
only way to restart without being asked is the explicit --restart flag; --no-restart
declines it; nothing else (in particular not --yes) authorises a restart. A stopped agent
is never started. The command re-checks the dashboard afterwards and only then reports
its URL.

Passwords. --password-stdin reads a pipe; if standard input is a terminal the password
is read with echo disabled and must be typed twice. --password-file must be a regular file
owned by you or root with no group or other permissions (chmod 600); it is opened without
following symlinks.

Privileges. If the configuration is root-owned, and this executable and sudo are both
root-owned and not writable by anyone else, you are asked before the command re-runs itself
with sudo (with an explicit --config, so the same file is edited); nothing secret passes
between the two runs. Otherwise, or without a terminal, it prints the exact sudo command
for you to run instead. The dashboard stays bound to loopback; for a remote server use an
SSH tunnel.

Examples:
  docker dso ui enable
  printf %s "$PASSWORD" | sudo docker dso ui enable --password-stdin --restart
  sudo docker dso ui enable --password-file /root/dso-ui-password --no-restart
  docker dso ui enable --reset-password

Local mode and the Docker image do not run the dashboard; this command says so and stops.

```
dso ui enable [flags]
```

### Options

```
      --api-addr string        Loopback address of the agent REST API to check (default: from the agent's systemd unit, else 127.0.0.1:8471)
  -h, --help                   help for enable
      --no-restart             Do not restart the agent; apply the change later
      --password-file string   Read the password from a file you or root own with no group/other permissions (chmod 600); never followed through a symlink
      --password-stdin         Read the password from standard input: a pipe, or (on a terminal) a hidden prompt typed twice; never an argument
      --reset-password         Replace existing credentials with a new password (never implicit)
      --restart                Authorise restarting the agent without asking (the only non-interactive way to restart)
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso ui](dso_ui.md)	 - Show whether the Web UI is available, where, and what to do next (read-only)


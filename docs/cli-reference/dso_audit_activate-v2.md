## dso audit activate-v2

Activate audit schema v2 on an initialized ledger (root, offline, explicit, one-way)

### Synopsis

Appends the explicit schema v2 activation record to an initialized ledger. Stop
the agent first: the command takes exclusive ownership. It verifies the whole
chain and refuses, changing no ledger byte, unless the previous writer stopped
cleanly, there is no open incident and there is no torn tail. Existing v1
records are never rewritten. Activation cannot be undone, and releases that do
not understand schema v2 cannot use the ledger afterwards. It never runs at
agent startup. On an already activated ledger it changes nothing.

If an activation was interrupted the agent refuses to start. Inspect the state,
then re-run with --resume-pending. An uncertain failure must be reconciled, not
repeated blindly.

```
dso audit activate-v2 [flags]
```

### Options

```
      --confirm-activation   confirm the one-way schema v2 activation of this ledger
  -h, --help                 help for activate-v2
      --json                 print the result as one JSON document
      --ledger string        absolute path of the audit ledger (no default)
      --resume-pending       reconcile an interrupted activation
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso audit](dso_audit.md)	 - Inspect and set up the agent's durable audit file


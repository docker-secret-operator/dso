## dso system setup

Verify installed provider plugins and record their hash manifest

### Synopsis

Verify that the requested provider plugins are installed where the agent
loads them from, and record their SHA-256 hashes in the plugin hash manifest
that the agent requires before it launches a plugin.

This command does NOT download or build plugins and needs no Go toolchain or
source checkout. Provider plugins ship in the signed DSO release archive and
are installed by the release installer, which verifies the signed checksum
manifest before installing:

  curl -fsSL https://raw.githubusercontent.com/docker-secret-operator/dso/main/scripts/install.sh | sudo bash

Plugin directory: $DSO_PLUGIN_DIR, or /usr/local/lib/dso/plugins.
Manifest:         $DSO_PLUGIN_HASH_MANIFEST, or <plugin directory>/hashes.txt.

The manifest records the binaries currently on disk; it pins them, it does not
prove where they came from. If the manifest already lists a plugin with a
different hash (for example after reinstalling a newer release), the command
refuses unless --replace-manifest is given.

Exit status: 0 when every requested plugin is installed and the manifest is
written (or, with --dry-run, would be); 1 otherwise. Nothing is written when a
requested plugin is missing or invalid.

Examples:
  sudo docker dso system setup --provider aws
  sudo docker dso system setup --provider aws --provider vault --dry-run
  sudo docker dso system setup --provider aws --replace-manifest

```
dso system setup [flags]
```

### Options

```
      --dry-run            Report what would be recorded without writing the manifest
  -h, --help               help for setup
      --provider strings   Provider plugin(s) to verify: aws, azure, vault, huawei (repeatable or comma-separated)
      --replace-manifest   Overwrite manifest entries whose recorded hash differs from the installed binary
```

### Options inherited from parent commands

```
  -c, --config string   config file (default search order: /etc/dso/dso.yaml, ./dso.yaml, ~/.dso/dso.yaml; see 'dso config path') (default "dso.yaml")
      --no-color        Disable ANSI colour in output (also honours NO_COLOR)
```

### SEE ALSO

* [dso system](dso_system.md)	 - System-level DSO management


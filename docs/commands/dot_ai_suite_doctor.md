## dot ai suite doctor

Check asuite and leftovers from the legacy family store

### Synopsis

Check that asuite is installed at the configured minimum version, list family
tools still served from ~/.local/share/dotfiles/tools/, and list host config
entries that still name a path inside that legacy store. Read-only: nothing is
written and no admission slot is taken. Exit 1 when asuite is missing or too
old; legacy leftovers are warnings.

```
dot ai suite doctor [flags]
```

### Examples

```
  dot ai suite doctor
  dot ai suite doctor --json
```

### Options

```
  -h, --help[=true|false]   help for doctor
      --json[=true|false]   print JSON
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai suite](dot_ai_suite.md)	 - Manage the asuite binary


## dot ai family

Manage agent family tools through asuite

### Synopsis

Delegate agent family operations to asuite. Changes use maintenance admission.
Status and dry runs do not acquire the maintenance slot.
Install the suite manager first with 'dot ai suite install'.
To adopt tools previously installed by dot, run:
  dot ai family install <ids> --adopt
Adoption replaces existing ~/.local/bin/<bin> entries, including regular files.

### Options

```
  -h, --help[=true|false]   help for family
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

* [dot ai](dot_ai.md)	 - AI CLI/config helpers and settings backup/restore
* [dot ai family install](dot_ai_family_install.md)	 - Install and activate family tools
* [dot ai family rollback](dot_ai_family_rollback.md)	 - Activate the previous family tool version
* [dot ai family status](dot_ai_family_status.md)	 - Show each family tool's current and previous versions
* [dot ai family update](dot_ai_family_update.md)	 - Update selected or active family tools


## dot ai models providers rename

Rename an OpenCode V1 provider and its references

```
dot ai models providers rename opencode <old> <new> [flags]
```

### Examples

```
dot ai models providers rename opencode old-provider new-provider --dry-run
```

### Options

```
  -h, --help[=true|false]   help for rename
      --name string         set the renamed provider's display name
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

* [dot ai models providers](dot_ai_models_providers.md)	 - Inspect and rename configured OpenCode providers


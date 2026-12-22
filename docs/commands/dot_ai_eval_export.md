## dot ai eval export

Export deterministic dot.ai.eval/v1 JSON

```
dot ai eval export [<run-id>...] [flags]
```

### Examples

```
dot ai eval export --output history.json
```

### Options

```
  -h, --help[=true|false]              help for export
      --include-private[=true|false]   include private prompts, outputs and patches
      --output string                  write a new owner-only file instead of stdout
      --quarantined[=true|false]       select quarantined records instead of accepted records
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

* [dot ai eval](dot_ai_eval.md)	 - Manage local AI evaluation records


## dot ai eval decisions export

Export every decision as dot.ai.decisions.export/v1 JSON

### Synopsis

Export every recorded decision, historical ones included, for another home.
The file contains all reasons as written. It is always the whole store, because
an import checks each decision against the ones it supersedes.

```
dot ai eval decisions export [flags]
```

### Examples

```
dot ai eval decisions export --output decisions.json
```

### Options

```
  -h, --help[=true|false]   help for export
      --output string       write a new owner-only file instead of stdout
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

* [dot ai eval decisions](dot_ai_eval_decisions.md)	 - Inspect and move offline model selections


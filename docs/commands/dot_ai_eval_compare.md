## dot ai eval compare

Compare two accepted evaluation runs

```
dot ai eval compare <baseline-id> <candidate-id> [flags]
```

### Examples

```
dot ai eval compare lab-cold lab-warm
```

### Options

```
  -h, --help[=true|false]   help for compare
      --json[=true|false]   emit a dot.ai.eval.compare/v1 JSON report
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


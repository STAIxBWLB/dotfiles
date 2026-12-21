## dot ai eval show

List evaluation runs or show a run's public observations

```
dot ai eval show [<run-id>] [flags]
```

### Examples

```
dot ai eval show lab-warm
```

### Options

```
  -h, --help[=true|false]          help for show
      --json[=true|false]          emit a dot.ai.eval.show/v1 JSON report
      --quarantined[=true|false]   select quarantined records instead of accepted records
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

